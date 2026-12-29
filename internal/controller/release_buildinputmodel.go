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
)

type connectionEligibilityKey struct {
	namespace       string
	name            string
	resourceVersion string
	generation      int64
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

	decodedValueBytes int
	watchedSet        map[kv1alpha1.InputConnectionReference]struct{}
	eligibleCache     map[connectionEligibilityKey]bool
	evalCount         int
}

func (r *BuildInputModelResult) addWatchedInputConnection(idx int, ref kv1alpha1.InputConnectionReference) ReconcileError {
	if r.watchedSet == nil {
		r.watchedSet = make(map[kv1alpha1.InputConnectionReference]struct{})
	}
	if _, exists := r.watchedSet[ref]; exists {
		return nil
	}
	if len(r.WatchedInputConnections) >= MaxWatchedInputConnections {
		return NewReconcileError(
			fmt.Errorf("input#%d: watched input connections exceed maximum of %d entries", idx+1, MaxWatchedInputConnections),
			true, "InputTooLarge")
	}
	r.watchedSet[ref] = struct{}{}
	r.WatchedInputConnections = append(r.WatchedInputConnections, ref)
	return nil
}

func (r *BuildInputModelResult) checkEligible(
	ctx context.Context, helper BuildInputModelHelper, consumerNamespace string, idx int, connection *kv1alpha1.Connection,
) (bool, ReconcileError) {
	if r.eligibleCache == nil {
		r.eligibleCache = make(map[connectionEligibilityKey]bool)
	}
	key := connectionEligibilityKey{
		namespace:       connection.Namespace,
		name:            connection.Name,
		resourceVersion: connection.ResourceVersion,
		generation:      connection.Generation,
	}
	if eligible, ok := r.eligibleCache[key]; ok {
		return eligible, nil
	}
	if r.evalCount >= MaxConnectionEvaluations {
		return false, NewReconcileError(
			fmt.Errorf("input#%d: candidate connection evaluations exceed maximum of %d", idx+1, MaxConnectionEvaluations),
			true, "InputTooLarge")
	}
	r.evalCount++
	eligible, err := isConnectionEligible(ctx, helper, consumerNamespace, connection)
	if err != nil {
		return false, NewReconcileError(fmt.Errorf("input#%d: %w", idx+1, err), false, "")
	}
	r.eligibleCache[key] = eligible
	return eligible, nil
}

// BuildInputModel builds '.Inputs' in the data model for rendering values.
// Cross-namespace consumption is restricted to explicit connectionRef inputs
// authorized by Connection.spec.allowedNamespaces and governed by a live ClusterContract.
func BuildInputModel(ctx context.Context, helper BuildInputModelHelper, consumerNamespace string, inputs []*kubopackage.InputRendered) (*BuildInputModelResult, ReconcileError) {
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
		eligibleCache:             make(map[connectionEligibilityKey]bool),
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
	connection := &kv1alpha1.Connection{}
	err := helper.Get(ctx, nsName, connection)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// Record watch reference even if missing so creation triggers reconciliation.
			if rerr := resultCollector.addWatchedInputConnection(idx, kv1alpha1.InputConnectionReference{
				Kind:      kv1alpha1.KindConnection,
				Name:      nsName.Name,
				Namespace: nsName.Namespace,
			}); rerr != nil {
				return rerr
			}
			return bimFilterConnection(ctx, helper, consumerNamespace, nil, idx, input, resultCollector)
		}
		return NewReconcileError(fmt.Errorf("input#%d: could not get the %s: %s", idx+1, kv1alpha1.KindConnection, apiError(err)), false, "")
	}
	// Anti-oracle gate: a cross-namespace Connection that does not allow consumerNamespace
	// must behave identically to NotFound (same status, message, and optional handling).
	if !connection.AllowsNamespace(consumerNamespace) {
		if rerr := resultCollector.addWatchedInputConnection(idx, kv1alpha1.InputConnectionReference{
			Kind:      kv1alpha1.KindConnection,
			Name:      nsName.Name,
			Namespace: nsName.Namespace,
		}); rerr != nil {
			return rerr
		}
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

// isConnectionEligible checks whether connection is ready for consumerNamespace.
// Cross-namespace consumption requires live ClusterContract readiness and schema validation;
// same-namespace consumption also re-verifies ContractGeneration, ContractUID, and schema
// compliance whenever the referenced ClusterContract exists in the cluster.
func isConnectionEligible(ctx context.Context, reader client.Reader, consumerNamespace string, connection *kv1alpha1.Connection) (bool, error) {
	if !connection.IsReady() {
		return false, nil
	}
	contract, err := findContract(ctx, reader, connection)
	if err != nil {
		return false, err
	}
	if contract == nil {
		return connection.Namespace == consumerNamespace &&
			connection.Status.ContractKind == "" &&
			connection.Status.ContractGeneration == 0 &&
			connection.Status.ContractUID == "", nil
	}
	if connection.Status.ContractGeneration != contract.GetGeneration() ||
		(contract.GetUID() != "" && connection.Status.ContractUID != contract.GetUID()) {
		return false, nil
	}
	if err := checkConnection(contract, connection); err != nil {
		return false, nil
	}
	return true, nil
}

func bimFilterConnection(ctx context.Context, helper BuildInputModelHelper, consumerNamespace string, connections []*kv1alpha1.Connection, idx int, input *kubopackage.InputRendered, resultCollector *BuildInputModelResult) ReconcileError {
	electedConnections := make([]*kv1alpha1.Connection, 0, len(connections))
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
		eligible, rerr := resultCollector.checkEligible(ctx, helper, consumerNamespace, idx, connection)
		if rerr != nil {
			return rerr
		}
		if eligible {
			electedConnections = append(electedConnections, connection)
		}
	}
	if len(electedConnections) == 0 {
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
		values, err := parseValue(idx, electedConnections[0], resultCollector)
		if err != nil {
			return err
		}
		resultCollector.InputModel[input.Alias] = values
		resultCollector.EffectiveInputConnections[idx] = kv1alpha1.InputConnectionReference{
			Kind:      kv1alpha1.KindConnection,
			Name:      electedConnections[0].Name,
			Namespace: electedConnections[0].Namespace,
		}
		return nil
	}
	sort.Slice(electedConnections, func(i, j int) bool {
		if electedConnections[i].Spec.Priority == electedConnections[j].Spec.Priority {
			return electedConnections[i].Name > electedConnections[j].Name
		}
		return electedConnections[i].Spec.Priority > electedConnections[j].Spec.Priority
	})
	values, err := parseValue(idx, electedConnections[0], resultCollector)
	if err != nil {
		return err
	}
	resultCollector.InputModel[input.Alias] = values
	resultCollector.EffectiveInputConnections[idx] = kv1alpha1.InputConnectionReference{
		Kind:      kv1alpha1.KindConnection,
		Name:      electedConnections[0].Name,
		Namespace: electedConnections[0].Namespace,
	}
	inputList := make([]map[string]interface{}, len(electedConnections))
	inputList[0] = values
	for i := 1; i < len(electedConnections); i++ {
		itemValues, err := parseValue(idx, electedConnections[i], resultCollector)
		if err != nil {
			return err
		}
		inputList[i] = itemValues
	}
	resultCollector.InputListModel[input.Alias] = inputList
	return nil
}

func parseValue(idx int, conn *kv1alpha1.Connection, resultCollector *BuildInputModelResult) (map[string]interface{}, ReconcileError) {
	values := make(map[string]interface{})
	raw := conn.GetValuesRaw()
	if raw != nil {
		if resultCollector != nil {
			if len(raw) > MaxConnectionValuesBytes-resultCollector.decodedValueBytes {
				return nil, NewReconcileError(
					fmt.Errorf("input#%d: cumulative connection values exceed maximum of %d bytes", idx+1, MaxConnectionValuesBytes),
					true, "InputTooLarge")
			}
			resultCollector.decodedValueBytes += len(raw)
		}
		if err := misc.CheckJSONBounds(raw, MaxCRDJSONDepth, MaxCRDJSONNodes); err != nil {
			return nil, NewReconcileError(
				fmt.Errorf("input#%d: connection values exceed safe parsing bounds: %w", idx+1, err),
				true, "InputTooLarge")
		}
		err := yaml.UnmarshalStrict(raw, &values)
		if err != nil {
			return nil, NewReconcileError(fmt.Errorf("input#%d: the values of the connection are not a map", idx+1), false, "")
		}
	}
	return values, nil
}
