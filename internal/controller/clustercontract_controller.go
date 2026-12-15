package controller

import (
	"context"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kuboschema"
	"reflect"

	"github.com/go-logr/logr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// Aim of this controller is only to validate its spec and handle error

type ClusterContractReconciler struct {
	client.Client
	record.EventRecorder
	Logger logr.Logger
}

// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=clustercontracts,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=clustercontracts/status,verbs=patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *ClusterContractReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := r.Logger.WithValues("namespace", req.Namespace, "name", req.Name)
	logger.V(1).Info(fmt.Sprintf("vv..............vv  %s:%s", req.NamespacedName.Namespace, req.NamespacedName.Name))
	result, err := r.reconcile2(ctx, req, logger)
	logger.V(1).Info("^^..............^^", "result", result)
	return result, err
}

func (r *ClusterContractReconciler) reconcile2(ctx context.Context, req ctrl.Request, logger logr.Logger) (ctrl.Result, error) {
	clusterContract := &kv1alpha1.ClusterContract{}
	err := r.Get(ctx, req.NamespacedName, clusterContract)
	if err != nil {
		logger.V(1).Info("Unable to fetch resource. Seems deleted")
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// NB: As there is no non-k8s related object, there is no need for finalizer

	previous := clusterContract.DeepCopy()

	_, _, _, err = resolveContract(clusterContract)
	if err == nil {
		_, err = resolveContractClaim(clusterContract)
	}
	if err != nil {
		logger.V(0).Error(err, "Error on contract", "contract", clusterContract.Name)
		msg := truncateStatusMessage(err.Error())
		r.Event(clusterContract, "Warning", "Invalid", msg)
		clusterContract.Status.Phase = kv1alpha1.ContractPhaseError
		clusterContract.Status.Message = msg
	} else {
		if previous.Status.Phase != kv1alpha1.ContractPhaseReady {
			r.Event(clusterContract, "Normal", "OK", "contract ok")
		}
		clusterContract.Status.Phase = kv1alpha1.ContractPhaseReady
		clusterContract.Status.Message = ""
	}
	if reflect.DeepEqual(previous.Status, clusterContract.Status) {
		return ctrl.Result{}, nil
	}
	err = r.Status().Patch(ctx, clusterContract, mergeFromWithUIDAndResourceVersion(previous))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("could not update the ClusterContract status: %s", apiError(err))
	}
	return ctrl.Result{}, nil
}

// resolveContract returns the default values of the schema of contract, the
// schema in its openAPI form, and the schema compiled from it. Results for
// persisted contracts with UID and ResourceVersion are cached in a bounded LRU.
func resolveContract(contract *kv1alpha1.ClusterContract) (defaultValues map[string]interface{}, schema map[string]interface{}, goSchema *kuboschema.Schema, err error) {
	if key, ok := cacheKeyForContract(contract); ok {
		if cached, hit := compiledContractCache.get(key); hit {
			return cached.defaultValues, cached.schema, cached.goSchema, cached.err
		}
		defaultValues, schema, goSchema, err = compileContract(contract)
		compiledContractCache.put(key, compiledContractEntry{
			defaultValues: defaultValues,
			schema:        schema,
			goSchema:      goSchema,
			err:           err,
		})
		return defaultValues, schema, goSchema, err
	}
	return compileContract(contract)
}

func compileContract(contract *kv1alpha1.ClusterContract) (defaultValues map[string]interface{}, schema map[string]interface{}, goSchema *kuboschema.Schema, err error) {
	sch := make(kuboschema.KuboSchema)
	if contract.GetSchemaRaw() != nil {
		err = yaml.UnmarshalStrict(contract.GetSchemaRaw(), &sch)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("unable to parse schema: invalid YAML or JSON object")
		}
	} else {
		err = yaml.UnmarshalStrict([]byte(`{ "properties": {} }`), &sch)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("unable to parse empty schema")
		}
	}
	sch, err = kuboschema.Kubo2openAPI(sch, false)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error on kubocd schema conversion: %w", err)
	}
	goSchema, err = kuboschema.CompileSchema(sch)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error on schema compilation: %w", err)
	}
	decoded := goSchema.Decoded()
	defaultValues, err = kuboschema.Defaulter(decoded)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("error on default values setting: %w", err)
	}
	return defaultValues, decoded, goSchema, nil
}
