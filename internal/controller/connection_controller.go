package controller

import (
	"context"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"reflect"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// Aim of this controller is to validate its spec against its ClusterContract and handle error.

type ConnectionReconciler struct {
	client.Client
	record.EventRecorder
	Logger logr.Logger
}

// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=connections,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=connections/status,verbs=patch

func (r *ConnectionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := r.Logger.WithValues("namespace", req.Namespace, "name", req.Name)
	logger.V(1).Info(fmt.Sprintf("vv..............vv  %s:%s", req.NamespacedName.Namespace, req.NamespacedName.Name))
	result, err := r.reconcile2(ctx, req, logger)
	logger.V(1).Info("^^..............^^", "result", result)
	return result, err
}

func (r *ConnectionReconciler) reconcile2(ctx context.Context, req ctrl.Request, logger logr.Logger) (ctrl.Result, error) {
	connection := &kv1alpha1.Connection{}
	err := r.Get(ctx, req.NamespacedName, connection)
	if err != nil {
		logger.V(1).Info("Unable to fetch resource. Seems deleted")
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// NB: As there is no non-k8s related object, there is no need for finalizer

	var finalError error
	previous := connection.DeepCopy()
	connection.Status.ObservedGeneration = connection.Generation

	if err := kv1alpha1.ValidateAllowedNamespaces(connection.Spec.AllowedNamespaces); err != nil {
		message := truncateStatusMessage(err.Error())
		if connection.Status.Message != message {
			r.Event(connection, "Warning", "Status", message)
		}
		connection.Status.Phase = kv1alpha1.ConnectionPhaseError
		connection.Status.ContractKind = ""
		connection.Status.ContractGeneration = 0
		connection.Status.ContractUID = ""
		connection.Status.Message = message
	} else {
		contract, err := findContract(ctx, r, connection)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := connectionError(contract, connection); err != nil {
			if contract != nil {
				logger.V(0).Error(err, "unable to validate connection", "connection", req.String())
				connection.Status.ContractGeneration = contract.GetGeneration()
				connection.Status.ContractUID = contract.GetUID()
				connection.Status.ContractKind = contract.GetKind()
			} else {
				connection.Status.ContractKind = ""
				connection.Status.ContractGeneration = 0
				connection.Status.ContractUID = ""
			}
			connection.Status.Phase = kv1alpha1.ConnectionPhaseError
			message := truncateStatusMessage(err.Error())
			if connection.Status.Message != message {
				r.Event(connection, "Warning", "Status", message)
			}
			connection.Status.Message = message
			finalError = err
		} else {
			if previous.Status.Phase != kv1alpha1.ConnectionPhaseReady {
				r.Event(connection, "Normal", "Status", "Connection ready")
			}
			connection.Status.Phase = kv1alpha1.ConnectionPhaseReady
			connection.Status.Message = ""
			connection.Status.ContractGeneration = contract.GetGeneration()
			connection.Status.ContractUID = contract.GetUID()
			connection.Status.ContractKind = contract.GetKind()
		}
	}
	switch connection.Status.ContractKind {
	case kv1alpha1.KindClusterContract:
		connection.Status.ContractDisplay = fmt.Sprintf("[%s]", connection.Spec.Contract)
	default:
		connection.Status.ContractDisplay = fmt.Sprintf("%s?", connection.Spec.Contract)
	}
	if owner := metav1.GetControllerOf(connection); owner != nil {
		connection.Status.Parent = owner.Name
	} else {
		connection.Status.Parent = ""
	}
	if reflect.DeepEqual(previous.Status, connection.Status) {
		return ctrl.Result{}, finalError
	}
	err = r.Status().Patch(ctx, connection, mergeFromWithUIDAndResourceVersion(previous))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("could not update the Connection status: %s", apiError(err))
	}
	return ctrl.Result{}, finalError
}

// findContract returns the ClusterContract that connection names, or nil when missing.
// A refused read gives the reason of the answer only, as an output renders the
// name of its contract.
func findContract(ctx context.Context, reader client.Reader, connection *kv1alpha1.Connection) (*kv1alpha1.ClusterContract, error) {
	return findContractNamed(ctx, reader, connection.Spec.Contract)
}

// findContractNamed returns the ClusterContract of the given name, or nil when missing.
func findContractNamed(ctx context.Context, reader client.Reader, name string) (*kv1alpha1.ClusterContract, error) {
	clusterContract := &kv1alpha1.ClusterContract{}
	err := reader.Get(ctx, types.NamespacedName{Name: name}, clusterContract)
	if err == nil {
		return clusterContract, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("could not get the ClusterContract: %s", apiError(err))
	}
	return nil, nil
}

// connectionError checks connection against contract. Every Connection requires
// an existing READY ClusterContract, even when spec.values is empty.
func connectionError(contract *kv1alpha1.ClusterContract, connection *kv1alpha1.Connection) error {
	if contract == nil {
		return errors.New("the ClusterContract named in spec.contract is missing")
	}
	return checkConnection(contract, connection)
}

// checkConnection validates the values of connection against contract. Its
// errors give a place and a category, never a key or a value of the values,
// which a Release renders for its outputs.
func checkConnection(contract *kv1alpha1.ClusterContract, connection *kv1alpha1.Connection) error {
	_, err := checkConnectionWithDefaults(contract, connection)
	return err
}

func isClusterContractReady(contract *kv1alpha1.ClusterContract) bool {
	if contract == nil || !contract.DeletionTimestamp.IsZero() ||
		contract.GetStatusPhase() != kv1alpha1.ContractPhaseReady {
		return false
	}
	return contract.Status.ObservedGeneration == 0 || contract.Status.ObservedGeneration == contract.GetGeneration()
}

// checkConnectionWithDefaults validates connection against contract and returns
// the cached ClusterContract schema defaults so consumers can merge defaults
// consistently with validation and Claim evaluation.
func checkConnectionWithDefaults(contract *kv1alpha1.ClusterContract, connection *kv1alpha1.Connection) (map[string]interface{}, error) {
	entry, _, err := checkConnectionWithEntry(contract, connection)
	if err != nil {
		return nil, err
	}
	return entry.defaultValues, nil
}

func checkConnectionWithEntry(
	contract *kv1alpha1.ClusterContract, connection *kv1alpha1.Connection,
) (compiledContractEntry, int, error) {
	if !isClusterContractReady(contract) {
		return compiledContractEntry{}, 0, fmt.Errorf("contract is not ready")
	}
	entry := resolveContractEntry(contract)
	if entry.err != nil {
		return compiledContractEntry{}, len(contract.GetSchemaRaw()), fmt.Errorf("contract in error: %w", entry.err)
	}
	if _, err := resolveContractClaim(contract); err != nil {
		return compiledContractEntry{}, max(entry.defaultBytes, len(contract.GetSchemaRaw())), fmt.Errorf("contract in error: %w", err)
	}
	values := make(map[string]interface{})
	if raw := connection.GetValuesRaw(); raw != nil {
		if len(raw) > MaxConnectionValuesBytes {
			return compiledContractEntry{}, entry.defaultBytes, errors.New("connection values exceed maximum size limit")
		}
		if err := misc.CheckJSONBounds(raw, MaxCRDJSONDepth, MaxCRDJSONNodes); err != nil {
			return compiledContractEntry{}, entry.defaultBytes, errors.New("connection values exceed maximum nesting depth or node limit")
		}
		if yaml.UnmarshalStrict(raw, &values) != nil {
			return compiledContractEntry{}, entry.defaultBytes, errors.New("unable to parse connection values: they are not a map with distinct keys")
		}
	}
	values = misc.MergeMaps(entry.defaultValues, values)
	validate, err := entry.goSchema.Validate(values)
	if err != nil {
		return compiledContractEntry{}, entry.defaultBytes, errors.New("unable to check connection values against the contract")
	}
	if len(validate.Errors()) > 0 {
		return compiledContractEntry{}, entry.defaultBytes, fmt.Errorf("validation error on values: %s", kubopackage.SchemaError(validate, entry.schema, values))
	}
	return entry, entry.defaultBytes, nil
}
