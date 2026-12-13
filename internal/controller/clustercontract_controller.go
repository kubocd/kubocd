package controller

import (
	"context"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"reflect"

	"github.com/go-logr/logr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.20.0/pkg/reconcile
func (r *ClusterContractReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := r.Logger.WithValues("namespace", req.Namespace, "name", req.Name)
	logger.V(1).Info(fmt.Sprintf("vv..............vv  %s:%s", req.NamespacedName.Namespace, req.NamespacedName.Name))
	result, err := r.reconcile2(ctx, req, logger)
	logger.V(1).Info("^^..............^^", "result", result)
	return result, err
}

func (r *ClusterContractReconciler) reconcile2(ctx context.Context, req ctrl.Request, logger logr.Logger) (ctrl.Result, error) {
	// We don't use logger provided by the manager, as it is quite verbose
	//logger := log.FromContext(ctx)
	//logger := r.Logger.WithValues("namespace", req.Namespace, "name", req.Name)

	clusterContract := &kv1alpha1.ClusterContract{}
	err := r.Get(ctx, req.NamespacedName, clusterContract)
	if err != nil {
		logger.V(1).Info("Unable to fetch resource. Seems deleted")
		// we'll ignore not-found errors, since they can't be fixed by an immediate requeue
		// (we'll need to wait for a new notification), and we can get them on deleted requests.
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
		// Status unmodified. End of works (Using Patch does not prevent an unnecessary round trip)
		return ctrl.Result{}, nil
	}
	err = r.Status().Patch(ctx, clusterContract, mergeFromWithUIDAndResourceVersion(previous))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("could not update the ClusterContract status: %s", apiError(err))
	}
	// Even in case of error, we don't retry, as the only way to fix is to update object.
	return ctrl.Result{}, nil
}
