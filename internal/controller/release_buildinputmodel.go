package controller

import (
	"context"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"sort"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

type BuildInputModelHelper interface {
	client.Client
	FindOutputConnectionsFromRelease(ctx context.Context, release *kv1alpha1.Release) ([]kv1alpha1.Connection, ReconcileError)
	FindConnectionsFromContract(ctx context.Context, namespace string, contract string) ([]kv1alpha1.Connection, ReconcileError)
}

const (
	// MaxWatchedInputConnections caps distinct input Connections tracked on a Release status.
	MaxWatchedInputConnections = 256
	// MaxConnectionEvaluations caps distinct candidate Connection schema validations per BuildInputModel pass.
	MaxConnectionEvaluations = 512
	// MaxConnectionEvalBytes caps cumulative raw candidate Connection.spec.values bytes
	// validated during eligibility checks in one BuildInputModel pass.
	MaxConnectionEvalBytes = 4 * MaxConnectionValuesBytes
	// MaxMaterializedInputBytes caps cumulative merged input values (including cloned
	// ClusterContract defaults and InputListModel occurrences) materialized in memory.
	MaxMaterializedInputBytes = MaxConnectionValuesBytes
	// MaxMaterializedInputNodes caps cumulative merged input nodes (including cloned
	// ClusterContract defaults and InputListModel occurrences) materialized in memory.
	MaxMaterializedInputNodes = MaxMergedContextNodes
)

type connectionEligibilityKey struct {
	namespace       string
	name            string
	resourceVersion string
	generation      int64
}

type connectionEligibilityEntry struct {
	eligible      bool
	contract      *kv1alpha1.ClusterContract
	defaultValues map[string]interface{}
	defaultBytes  int
	defaultNodes  int
}

type BuildInputModelResult struct {
	// The map to be inserted in the data model
	InputModel map[string]interface{}
	// For multiple result (When allowMultiple)
	InputListModel map[string]interface{}
	// A list of the input connection, used to managed reconciliation triggering.
	WatchedInputConnections []kv1alpha1.InputConnectionReference
	// Array by input#. The selected connection for each input
	EffectiveInputConnections []kv1alpha1.InputConnectionReference `json:"effectiveInputConnections"`
	// A list of missing (unmanaged) connection, to be set in status for human display
	Messages []string
	// ClaimMessages records bound Claim targets whose live Connection no longer satisfies
	// the Claim requirements during resolution so Release waits in WAIT_CLAIMS.
	ClaimMessages []string

	decodedValueBytes    int
	evalValueBytes       int
	materializedBytes    int
	materializedNodes    int
	watchedConnCount     int
	watchedContractCount int
	watchedSet           map[kv1alpha1.InputConnectionReference]struct{}
	eligibleCache        map[connectionEligibilityKey]connectionEligibilityEntry
	evalCount            int
}

func (r *BuildInputModelResult) chargeMaterialized(idx, addBytes, addNodes int) ReconcileError {
	if r == nil {
		return nil
	}
	if addBytes > MaxMaterializedInputBytes-r.materializedBytes || addNodes > MaxMaterializedInputNodes-r.materializedNodes {
		return NewReconcileError(
			fmt.Errorf("input#%d: materialized connection values exceed maximum budget of %d bytes / %d nodes",
				idx+1, MaxMaterializedInputBytes, MaxMaterializedInputNodes),
			true, "InputTooLarge")
	}
	r.materializedBytes += addBytes
	r.materializedNodes += addNodes
	return nil
}

func (r *BuildInputModelResult) addWatchedInputConnection(idx int, ref kv1alpha1.InputConnectionReference) ReconcileError {
	if r.watchedSet == nil {
		r.watchedSet = make(map[kv1alpha1.InputConnectionReference]struct{})
	}
	if _, exists := r.watchedSet[ref]; exists {
		return nil
	}
	if ref.Kind == kv1alpha1.KindClusterContract {
		if r.watchedContractCount >= MaxWatchedInputConnections {
			return NewReconcileError(
				fmt.Errorf("input#%d: watched input contracts exceed maximum of %d entries", idx+1, MaxWatchedInputConnections),
				true, "InputTooLarge")
		}
		r.watchedContractCount++
	} else {
		if r.watchedConnCount >= MaxWatchedInputConnections {
			return NewReconcileError(
				fmt.Errorf("input#%d: watched input connections exceed maximum of %d entries", idx+1, MaxWatchedInputConnections),
				true, "InputTooLarge")
		}
		r.watchedConnCount++
	}
	r.watchedSet[ref] = struct{}{}
	r.WatchedInputConnections = append(r.WatchedInputConnections, ref)
	return nil
}

func (r *BuildInputModelResult) addWatchedInputContract(idx int, namespace, contract string) ReconcileError {
	if namespace == "" || contract == "" {
		return nil
	}
	return r.addWatchedInputConnection(idx, kv1alpha1.InputConnectionReference{
		Kind:      kv1alpha1.KindClusterContract,
		Namespace: namespace,
		Name:      contract,
	})
}

func (r *BuildInputModelResult) checkEligible(
	ctx context.Context, helper BuildInputModelHelper, consumerNamespace string, idx int, connection *kv1alpha1.Connection,
) (connectionEligibilityEntry, ReconcileError) {
	if r.eligibleCache == nil {
		r.eligibleCache = make(map[connectionEligibilityKey]connectionEligibilityEntry)
	}
	key := connectionEligibilityKey{
		namespace:       connection.Namespace,
		name:            connection.Name,
		resourceVersion: connection.ResourceVersion,
		generation:      connection.Generation,
	}
	if entry, ok := r.eligibleCache[key]; ok {
		return entry, nil
	}
	if r.evalCount >= MaxConnectionEvaluations {
		return connectionEligibilityEntry{}, NewReconcileError(
			fmt.Errorf("input#%d: candidate connection evaluations exceed maximum of %d", idx+1, MaxConnectionEvaluations),
			true, "InputTooLarge")
	}
	r.evalCount++
	if connection.IsReady() {
		if raw := connection.GetValuesRaw(); raw != nil {
			if len(raw) > MaxConnectionEvalBytes-r.evalValueBytes {
				return connectionEligibilityEntry{}, NewReconcileError(
					fmt.Errorf("input#%d: candidate connection values exceed maximum evaluation budget of %d bytes", idx+1, MaxConnectionEvalBytes),
					true, "InputTooLarge")
			}
			r.evalValueBytes += len(raw)
		}
	}
	eligible, contract, contractEntry, evalDefaultBytes, err := isConnectionEligibleWithContract(ctx, helper, consumerNamespace, connection)
	if err != nil {
		return connectionEligibilityEntry{}, NewReconcileError(fmt.Errorf("input#%d: %w", idx+1, err), false, "")
	}
	if evalDefaultBytes > 0 {
		if evalDefaultBytes > MaxConnectionEvalBytes-r.evalValueBytes {
			return connectionEligibilityEntry{}, NewReconcileError(
				fmt.Errorf("input#%d: candidate connection values exceed maximum evaluation budget of %d bytes", idx+1, MaxConnectionEvalBytes),
				true, "InputTooLarge")
		}
		r.evalValueBytes += evalDefaultBytes
	}
	if eligible && (contractEntry.defaultBytes > MaxMaterializedInputBytes || contractEntry.defaultNodes > MaxMaterializedInputNodes) {
		return connectionEligibilityEntry{}, NewReconcileError(
			fmt.Errorf("input#%d: contract default values exceed maximum budget of %d bytes / %d nodes",
				idx+1, MaxMaterializedInputBytes, MaxMaterializedInputNodes),
			true, "InputTooLarge")
	}
	entry := connectionEligibilityEntry{
		eligible:      eligible,
		contract:      contract,
		defaultValues: contractEntry.defaultValues,
		defaultBytes:  contractEntry.defaultBytes,
		defaultNodes:  contractEntry.defaultNodes,
	}
	r.eligibleCache[key] = entry
	return entry, nil
}

// BuildInputModel builds '.Inputs' in the data model for rendering values.
// Cross-namespace consumption is restricted to explicit connectionRef inputs
// authorized by Connection.spec.allowedNamespaces and governed by a live ClusterContract.
func BuildInputModel(
	ctx context.Context,
	helper BuildInputModelHelper,
	consumerNamespace string,
	inputs []*kubopackage.InputRendered,
) (*BuildInputModelResult, ReconcileError) {
	if len(inputs) > MaxWatchedInputConnections {
		return nil, NewReconcileError(
			fmt.Errorf("package inputs exceed maximum of %d entries", MaxWatchedInputConnections),
			true, "InputTooLarge")
	}
	resultCollector := &BuildInputModelResult{
		InputModel:                make(map[string]interface{}),
		InputListModel:            make(map[string]interface{}),
		WatchedInputConnections:   make([]kv1alpha1.InputConnectionReference, 0, len(inputs)),
		EffectiveInputConnections: make([]kv1alpha1.InputConnectionReference, len(inputs)),
		Messages:                  make([]string, 0, len(inputs)),
		watchedSet:                make(map[kv1alpha1.InputConnectionReference]struct{}, len(inputs)),
		eligibleCache:             make(map[connectionEligibilityKey]connectionEligibilityEntry),
	}
	for idx, input := range inputs {
		if input.ConnectionRef.Name != "" {
			err := bimHandleConnectionRef(ctx, idx, consumerNamespace, input, helper, resultCollector)
			if err != nil {
				return resultCollector, err
			}
		} else if input.ReleaseRef.Name != "" {
			err := bimHandleReleaseRef(ctx, idx, consumerNamespace, input, helper, resultCollector)
			if err != nil {
				return resultCollector, err
			}
		} else if input.GetContractLookupNamespace() != "" {
			err := bimHandleContractConnection(ctx, idx, consumerNamespace, input, helper, resultCollector)
			if err != nil {
				return resultCollector, err
			}
		} else {
			// Should never happen, see input rendering
			return nil, NewReconcileError(fmt.Errorf("input[%d]: Missing information", idx), true, "InputError")
		}
	}
	return resultCollector, nil
}

func bimHandleConnectionRef(ctx context.Context, idx int, consumerNamespace string, input *kubopackage.InputRendered, helper BuildInputModelHelper, resultCollector *BuildInputModelResult) ReconcileError {
	ns := input.ConnectionRef.Namespace
	if ns == "" {
		ns = consumerNamespace
	}
	nsName := types.NamespacedName{Namespace: ns, Name: input.ConnectionRef.Name}
	// Record watch reference upfront for all outcomes (NotFound, disallowed, wrong contract, or ready)
	// so creating, authorizing, or fixing the Connection triggers Release reconciliation.
	if rerr := resultCollector.addWatchedInputConnection(idx, kv1alpha1.InputConnectionReference{
		Kind:      kv1alpha1.KindConnection,
		Name:      nsName.Name,
		Namespace: nsName.Namespace,
	}); rerr != nil {
		return rerr
	}
	connection := &kv1alpha1.Connection{}
	err := helper.Get(ctx, nsName, connection)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return bimFilterConnection(ctx, helper, consumerNamespace, nil, idx, input, resultCollector)
		}
		return NewReconcileError(fmt.Errorf("input#%d: could not get the %s: %s", idx+1, kv1alpha1.KindConnection, apiError(err)), false, "")
	}
	// Anti-oracle gate: a cross-namespace Connection that does not allow consumerNamespace
	// must behave identically to NotFound (same status, message, and optional handling).
	if !connection.AllowsNamespace(consumerNamespace) {
		return bimFilterConnection(ctx, helper, consumerNamespace, nil, idx, input, resultCollector)
	}
	if connection.Spec.Contract != input.Contract {
		return NewReconcileError(fmt.Errorf("input#%d: the connection has another contract than the input", idx+1), false, "")
	}
	return bimFilterConnection(ctx, helper, consumerNamespace, []*kv1alpha1.Connection{connection}, idx, input, resultCollector)
}

// listError describes a failed lookup of the connections of an input by the
// index of the input and apiError, as the request holds rendered text.
func listError(idx int, kind kv1alpha1.Kind, rErr ReconcileError) ReconcileError {
	return NewReconcileError(fmt.Errorf("input#%d: could not list the %ss: %s", idx+1, kind, apiError(rErr.GetBaseError())), rErr.IsFatal(), rErr.GetEventReason())
}

func bimHandleReleaseRef(ctx context.Context, idx int, consumerNamespace string, input *kubopackage.InputRendered, helper BuildInputModelHelper, resultCollector *BuildInputModelResult) ReconcileError {
	ns := input.ReleaseRef.Namespace
	if ns == "" {
		ns = consumerNamespace
	}
	if ns != consumerNamespace {
		return NewReconcileError(fmt.Errorf("input#%d: %w: cross-namespace releaseRef is not allowed", idx+1, kubopackage.ErrNamespaceBoundary), true, "NamespaceBoundary")
	}
	if rerr := resultCollector.addWatchedInputContract(idx, ns, input.Contract); rerr != nil {
		return rerr
	}
	targetRelease := &kv1alpha1.Release{}
	if err := helper.Get(ctx, types.NamespacedName{Namespace: ns, Name: input.ReleaseRef.Name}, targetRelease); err != nil {
		if k8serrors.IsNotFound(err) {
			return bimFilterConnection(ctx, helper, consumerNamespace, nil, idx, input, resultCollector)
		}
		return NewReconcileError(fmt.Errorf("input#%d: could not get the Release: %s", idx+1, apiError(err)), false, "")
	}
	cnx, err := helper.FindOutputConnectionsFromRelease(ctx, targetRelease)
	if err != nil {
		return listError(idx, kv1alpha1.KindConnection, err)
	}
	candidates := make([]*kv1alpha1.Connection, 0, len(cnx))
	for i := range cnx {
		if !metav1.IsControlledBy(&cnx[i], targetRelease) {
			continue
		}
		candidates = append(candidates, &cnx[i])
	}
	return bimFilterConnection(ctx, helper, consumerNamespace, candidates, idx, input, resultCollector)
}

func bimHandleContractConnection(ctx context.Context, idx int, consumerNamespace string, input *kubopackage.InputRendered, helper BuildInputModelHelper, resultCollector *BuildInputModelResult) ReconcileError {
	ns := input.GetContractLookupNamespace()
	if ns != consumerNamespace {
		return NewReconcileError(fmt.Errorf("input#%d: %w: cross-namespace contract discovery is not allowed", idx+1, kubopackage.ErrNamespaceBoundary), true, "NamespaceBoundary")
	}
	if rerr := resultCollector.addWatchedInputContract(idx, ns, input.Contract); rerr != nil {
		return rerr
	}
	cnx, err := helper.FindConnectionsFromContract(ctx, ns, input.Contract)
	if err != nil {
		return listError(idx, kv1alpha1.KindConnection, err)
	}
	candidates := make([]*kv1alpha1.Connection, 0, len(cnx))
	for i := range cnx {
		candidates = append(candidates, &cnx[i])
	}
	return bimFilterConnection(ctx, helper, consumerNamespace, candidates, idx, input, resultCollector)
}

// isConnectionEligibleWithContract checks whether connection is ready for consumerNamespace
// and returns both the verified ClusterContract and cached schema defaults when governed by a contract.
// Cross-namespace consumption requires live ClusterContract readiness and schema validation;
// same-namespace consumption also re-verifies ContractGeneration, ContractUID, and schema
// compliance whenever the referenced ClusterContract exists in the cluster.
func isConnectionEligibleWithContract(
	ctx context.Context, reader client.Reader, consumerNamespace string, connection *kv1alpha1.Connection,
) (bool, *kv1alpha1.ClusterContract, compiledContractEntry, int, error) {
	if !connection.IsReady() {
		return false, nil, compiledContractEntry{}, 0, nil
	}
	contract, err := findContract(ctx, reader, connection)
	if err != nil {
		return false, nil, compiledContractEntry{}, 0, err
	}
	if contract == nil {
		return connection.Namespace == consumerNamespace &&
			connection.Status.ContractKind == "" &&
			connection.Status.ContractGeneration == 0 &&
			connection.Status.ContractUID == "", nil, compiledContractEntry{}, 0, nil
	}
	if connection.Status.ContractGeneration != contract.GetGeneration() ||
		(contract.GetUID() != "" && connection.Status.ContractUID != contract.GetUID()) {
		return false, nil, compiledContractEntry{}, 0, nil
	}
	entry, evalDefBytes, err := checkConnectionWithEntry(contract, connection)
	if err != nil {
		return false, nil, compiledContractEntry{}, evalDefBytes, nil
	}
	return true, contract, entry, evalDefBytes, nil
}

type electedConnection struct {
	connection *kv1alpha1.Connection
	entry      connectionEligibilityEntry
}

func verifyClaimRequirementsOnValues(
	ctx context.Context,
	input *kubopackage.InputRendered,
	contract *kv1alpha1.ClusterContract,
	connName string,
	values map[string]interface{},
	limits ConditionLimits,
) (string, ReconcileError) {
	if contract == nil {
		return fmt.Sprintf("claim '%s': contract '%s' not found", input.ClaimName, input.Contract), nil
	}
	if !isClusterContractReady(contract) {
		return fmt.Sprintf("claim '%s': contract '%s' is not ready", input.ClaimName, input.Contract), nil
	}
	compiled, err := resolveContractClaim(contract)
	if err != nil {
		return fmt.Sprintf("claim '%s': contract '%s' is in error", input.ClaimName, input.Contract), nil
	}
	unmet, err := compiled.unmetRequirement(ctx, input.ClaimRequirements, values, limits)
	if err != nil {
		if ctx.Err() != nil {
			return "", NewReconcileError(err, false, "")
		}
		return fmt.Sprintf("claim '%s': %s", input.ClaimName, err.Error()), nil
	}
	if unmet != "" {
		return fmt.Sprintf("claim '%s': requirement '%s' is not met by connection '%s'", input.ClaimName, unmet, connName), nil
	}
	return "", nil
}

func bimFilterConnection(
	ctx context.Context,
	helper BuildInputModelHelper,
	consumerNamespace string,
	connections []*kv1alpha1.Connection,
	idx int,
	input *kubopackage.InputRendered,
	resultCollector *BuildInputModelResult,
) ReconcileError {
	if len(connections) > 1 {
		sorted := make([]*kv1alpha1.Connection, len(connections))
		copy(sorted, connections)
		sort.Slice(sorted, func(i, j int) bool {
			if sorted[i].Namespace != sorted[j].Namespace {
				return sorted[i].Namespace < sorted[j].Namespace
			}
			return sorted[i].Name < sorted[j].Name
		})
		connections = sorted
	}
	electedConnections := make([]electedConnection, 0, len(connections))
	possibleConnectionNames := make([]string, 0, len(connections))
	for _, connection := range connections {
		if !connection.AllowsNamespace(consumerNamespace) {
			continue
		}
		if connection.Spec.Contract != input.Contract {
			continue
		}
		if input.ReleaseRef.Name != "" && input.ReleaseRef.Output != "" {
			if input.ReleaseRef.Output != connection.Spec.OutputName {
				continue
			}
		}
		possibleConnectionNames = append(possibleConnectionNames, connection.Name)
		if rerr := resultCollector.addWatchedInputConnection(idx, kv1alpha1.InputConnectionReference{
			Kind:      kv1alpha1.KindConnection,
			Name:      connection.Name,
			Namespace: connection.Namespace,
		}); rerr != nil {
			return rerr
		}
		entry, rerr := resultCollector.checkEligible(ctx, helper, consumerNamespace, idx, connection)
		if rerr != nil {
			return rerr
		}
		if entry.eligible {
			electedConnections = append(electedConnections, electedConnection{
				connection: connection,
				entry:      entry,
			})
		}
	}
	if len(electedConnections) == 0 {
		if input.CheckClaimRequirements {
			reason := fmt.Sprintf("connection '%s' not found", input.ConnectionRef.Name)
			if len(possibleConnectionNames) > 0 {
				reason = fmt.Sprintf("connection '%s' is not ready", input.ConnectionRef.Name)
			}
			resultCollector.ClaimMessages = append(resultCollector.ClaimMessages, fmt.Sprintf("claim '%s': %s", input.ClaimName, reason))
			return nil
		}
		if !input.Optional {
			mess := fmt.Sprintf("input#%d: waiting for connection", idx+1)
			if len(possibleConnectionNames) > 0 {
				mess = fmt.Sprintf("input#%d: waiting for connection (not ready)", idx+1)
			}
			resultCollector.Messages = append(resultCollector.Messages, mess)
		}
		return nil
	}
	if !input.AllowMultiple {
		if len(possibleConnectionNames) > 1 {
			resultCollector.Messages = append(resultCollector.Messages, fmt.Sprintf("input#%d: multiple matching connections", idx+1))
			return nil
		}
		values, _, _, err := parseValue(idx, electedConnections[0].connection, electedConnections[0].entry, resultCollector)
		if err != nil {
			return err
		}
		if input.CheckClaimRequirements {
			claimMsg, rerr := verifyClaimRequirementsOnValues(
				ctx, input, electedConnections[0].entry.contract, electedConnections[0].connection.Name, values, DefaultConditionLimits,
			)
			if rerr != nil {
				return rerr
			}
			if claimMsg != "" {
				resultCollector.ClaimMessages = append(resultCollector.ClaimMessages, claimMsg)
				return nil
			}
		}
		resultCollector.InputModel[input.Alias] = values
		resultCollector.EffectiveInputConnections[idx] = kv1alpha1.InputConnectionReference{
			Kind:      kv1alpha1.KindConnection,
			Name:      electedConnections[0].connection.Name,
			Namespace: electedConnections[0].connection.Namespace,
		}
		return nil
	}
	sort.Slice(electedConnections, func(i, j int) bool {
		if electedConnections[i].connection.Spec.Priority == electedConnections[j].connection.Spec.Priority {
			return electedConnections[i].connection.Name > electedConnections[j].connection.Name
		}
		return electedConnections[i].connection.Spec.Priority > electedConnections[j].connection.Spec.Priority
	})
	values, firstBytes, firstNodes, err := parseValue(idx, electedConnections[0].connection, electedConnections[0].entry, resultCollector)
	if err != nil {
		return err
	}
	if rerr := resultCollector.chargeMaterialized(idx, firstBytes, firstNodes); rerr != nil {
		return rerr
	}
	resultCollector.InputModel[input.Alias] = values
	resultCollector.EffectiveInputConnections[idx] = kv1alpha1.InputConnectionReference{
		Kind:      kv1alpha1.KindConnection,
		Name:      electedConnections[0].connection.Name,
		Namespace: electedConnections[0].connection.Namespace,
	}
	inputList := make([]map[string]interface{}, len(electedConnections))
	inputList[0] = values
	for i := 1; i < len(electedConnections); i++ {
		itemValues, _, _, err := parseValue(idx, electedConnections[i].connection, electedConnections[i].entry, resultCollector)
		if err != nil {
			return err
		}
		inputList[i] = itemValues
	}
	resultCollector.InputListModel[input.Alias] = inputList
	return nil
}

func measurePlainValueBounds(val interface{}, maxBytes, maxNodes int) (int, int, bool) {
	var totalBytes, totalNodes int
	var walk func(v interface{}) bool
	walk = func(v interface{}) bool {
		totalNodes++
		if totalNodes > maxNodes {
			return false
		}
		add := func(n int) bool {
			if n > maxBytes-totalBytes {
				return false
			}
			totalBytes += n
			return true
		}
		switch x := v.(type) {
		case nil:
			return add(4)
		case string:
			return add(len(x) + 2)
		case bool:
			return add(5)
		case map[string]interface{}:
			if !add(2) {
				return false
			}
			for k, item := range x {
				if !add(len(k)+2) || !walk(item) {
					return false
				}
			}
			return true
		case []interface{}:
			if !add(2) {
				return false
			}
			for _, item := range x {
				if !walk(item) {
					return false
				}
			}
			return true
		default:
			return add(24)
		}
	}
	if !walk(val) {
		return totalBytes, totalNodes, false
	}
	return totalBytes, totalNodes, true
}

func clonePlainValue(val interface{}) interface{} {
	switch v := val.(type) {
	case map[string]interface{}:
		if v == nil {
			return nil
		}
		out := make(map[string]interface{}, len(v))
		for k, item := range v {
			out[k] = clonePlainValue(item)
		}
		return out
	case []interface{}:
		if v == nil {
			return nil
		}
		out := make([]interface{}, len(v))
		for i, item := range v {
			out[i] = clonePlainValue(item)
		}
		return out
	default:
		return v
	}
}

func clonePlainMap(m map[string]interface{}) map[string]interface{} {
	if len(m) == 0 {
		return make(map[string]interface{})
	}
	return clonePlainValue(m).(map[string]interface{})
}

func parseValue(
	idx int,
	conn *kv1alpha1.Connection,
	entry connectionEligibilityEntry,
	resultCollector *BuildInputModelResult,
) (map[string]interface{}, int, int, ReconcileError) {
	if resultCollector != nil && len(entry.defaultValues) > 0 {
		if entry.defaultBytes > MaxMaterializedInputBytes-resultCollector.materializedBytes ||
			entry.defaultNodes > MaxMaterializedInputNodes-resultCollector.materializedNodes {
			return nil, 0, 0, NewReconcileError(
				fmt.Errorf("input#%d: materialized connection values exceed maximum budget of %d bytes / %d nodes",
					idx+1, MaxMaterializedInputBytes, MaxMaterializedInputNodes),
				true, "InputTooLarge")
		}
	}
	values := make(map[string]interface{})
	raw := conn.GetValuesRaw()
	if raw != nil {
		if resultCollector != nil {
			if len(raw) > MaxConnectionValuesBytes-resultCollector.decodedValueBytes {
				return nil, 0, 0, NewReconcileError(
					fmt.Errorf("input#%d: cumulative connection values exceed maximum of %d bytes", idx+1, MaxConnectionValuesBytes),
					true, "InputTooLarge")
			}
			resultCollector.decodedValueBytes += len(raw)
		}
		if err := misc.CheckJSONBounds(raw, MaxCRDJSONDepth, MaxCRDJSONNodes); err != nil {
			return nil, 0, 0, NewReconcileError(
				fmt.Errorf("input#%d: connection values exceed safe parsing bounds: %w", idx+1, err),
				true, "InputTooLarge")
		}
		err := yaml.UnmarshalStrict(raw, &values)
		if err != nil {
			return nil, 0, 0, NewReconcileError(fmt.Errorf("input#%d: the values of the connection are not a map", idx+1), false, "")
		}
	}
	if len(entry.defaultValues) > 0 {
		values = misc.MergeMaps(clonePlainMap(entry.defaultValues), values)
	}
	var valBytes, valNodes int
	if resultCollector != nil {
		var ok bool
		valBytes, valNodes, ok = measurePlainValueBounds(
			values,
			MaxMaterializedInputBytes-resultCollector.materializedBytes,
			MaxMaterializedInputNodes-resultCollector.materializedNodes,
		)
		if !ok {
			return nil, 0, 0, NewReconcileError(
				fmt.Errorf("input#%d: materialized connection values exceed maximum budget of %d bytes / %d nodes",
					idx+1, MaxMaterializedInputBytes, MaxMaterializedInputNodes),
				true, "InputTooLarge")
		}
		if rerr := resultCollector.chargeMaterialized(idx, valBytes, valNodes); rerr != nil {
			return nil, 0, 0, rerr
		}
	}
	return values, valBytes, valNodes, nil
}
