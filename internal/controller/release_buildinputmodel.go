package controller

import (
	"context"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kubopackage"
	"sort"
	"strings"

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
}

// BuildInputModel builds '.Inputs' in the data model for rendering values.
// Cross-namespace consumption is restricted to explicit connectionRef inputs
// authorized by Connection.spec.allowedNamespaces and governed by a live ClusterContract.
func BuildInputModel(ctx context.Context, helper BuildInputModelHelper, consumerNamespace string, inputs []*kubopackage.InputRendered) (*BuildInputModelResult, ReconcileError) {
	resultCollector := &BuildInputModelResult{
		InputModel:                make(map[string]interface{}),
		InputListModel:            make(map[string]interface{}),
		WatchedInputConnections:   make([]kv1alpha1.InputConnectionReference, 0, len(inputs)),
		EffectiveInputConnections: make([]kv1alpha1.InputConnectionReference, len(inputs)),
		Messages:                  make([]string, 0, len(inputs)),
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
			resultCollector.WatchedInputConnections = append(resultCollector.WatchedInputConnections, kv1alpha1.InputConnectionReference{
				Kind:      kv1alpha1.KindConnection,
				Name:      nsName.Name,
				Namespace: nsName.Namespace,
			})
			return bimFilterConnection(ctx, helper, consumerNamespace, nil, idx, input, resultCollector)
		}
		return NewReconcileError(fmt.Errorf("input#%d: could not get the %s: %s", idx+1, kv1alpha1.KindConnection, apiError(err)), false, "")
	}
	// Anti-oracle gate: a cross-namespace Connection that does not allow consumerNamespace
	// must behave identically to NotFound (same status, message, and optional handling).
	if !connection.AllowsNamespace(consumerNamespace) {
		resultCollector.WatchedInputConnections = append(resultCollector.WatchedInputConnections, kv1alpha1.InputConnectionReference{
			Kind:      kv1alpha1.KindConnection,
			Name:      nsName.Name,
			Namespace: nsName.Namespace,
		})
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
// Cross-namespace consumption additionally verifies live ClusterContract governance
// (no shadowing local Contract) and validates current values against that ClusterContract.
func isConnectionEligible(ctx context.Context, reader client.Reader, consumerNamespace string, connection *kv1alpha1.Connection) (bool, error) {
	if !connection.IsReady() {
		return false, nil
	}
	if connection.Namespace == consumerNamespace {
		return true, nil
	}
	contract, err := findContract(ctx, reader, connection)
	if err != nil {
		return false, err
	}
	if contract == nil || contract.GetKind() != kv1alpha1.KindClusterContract {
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
		resultCollector.WatchedInputConnections = append(resultCollector.WatchedInputConnections, kv1alpha1.InputConnectionReference{
			Kind:      kv1alpha1.KindConnection,
			Name:      connection.Name,
			Namespace: connection.Namespace,
		})
		eligible, err := isConnectionEligible(ctx, helper, consumerNamespace, connection)
		if err != nil {
			return NewReconcileError(fmt.Errorf("input#%d: %w", idx+1, err), false, "")
		}
		if eligible {
			electedConnections = append(electedConnections, connection)
		}
	}
	if len(electedConnections) == 0 {
		if !input.Optional {
			var mess string
			if input.ReleaseRef.Name != "" {
				mess = fmt.Sprintf("input#%d: Waiting for connection from release '%s:%s'", idx+1, input.ReleaseRef.Namespace, input.ReleaseRef.Name)
			} else if input.ConnectionRef.Name != "" {
				mess = fmt.Sprintf("input#%d: Waiting for connection '%s:%s'", idx+1, input.ConnectionRef.Namespace, input.ConnectionRef.Name)
			} else if input.GetContractLookupNamespace() != "" {
				mess = fmt.Sprintf("input#%d: Waiting for a connection with contract '%s' in namespace '%s'", idx+1, input.Contract, input.GetContractLookupNamespace())
			} else {
				mess = fmt.Sprintf("input#%d: Waiting for a connection with contract '%s'", idx+1, input.Contract)
			}
			if len(possibleConnectionNames) > 0 {
				mess = fmt.Sprintf("%s  (%s not ready)", mess, strings.Join(possibleConnectionNames, ", "))
			}
			resultCollector.Messages = append(resultCollector.Messages, mess)
		}
		return nil
	}
	if !input.AllowMultiple {
		if len(possibleConnectionNames) > 1 {
			resultCollector.Messages = append(resultCollector.Messages, fmt.Sprintf("input#%d: Too many possible connections: %s", idx+1, strings.Join(possibleConnectionNames, ",")))
			return nil
		}
		values, err := parseValue(idx, electedConnections[0])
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
	values, err := parseValue(idx, electedConnections[0])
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
	for i, electedConnection := range electedConnections {
		values, err := parseValue(idx, electedConnection)
		if err != nil {
			return err
		}
		inputList[i] = values
	}
	resultCollector.InputListModel[input.Alias] = inputList
	return nil
}

func parseValue(idx int, conn *kv1alpha1.Connection) (map[string]interface{}, ReconcileError) {
	values := make(map[string]interface{})
	if conn.GetValuesRaw() != nil {
		err := yaml.UnmarshalStrict(conn.GetValuesRaw(), &values)
		if err != nil {
			return nil, NewReconcileError(fmt.Errorf("input#%d: the values of the connection are not a map", idx+1), false, "")
		}
	}
	return values, nil
}
