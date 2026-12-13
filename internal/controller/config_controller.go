/*
Copyright 2025 Kubotal

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// ConfigReconciler load all configs to sore in configstore.ConfigStore
type ConfigReconciler struct {
	client.Client
	record.EventRecorder
	Logger         logr.Logger
	ConfigStore    configstore.ConfigStore
	MyPodNamespace string
	// Published, when set, gets an event once a configuration is published.
	// On a buffered channel, a send that would block is dropped: the event
	// already waiting is handled later, when the store holds this
	// configuration.
	Published chan<- event.GenericEvent
}

// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=configs,verbs=get;list;watch,namespace=kubocd,roleName=config-reader-role

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.20.0/pkg/reconcile
func (r *ConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := r.Logger.WithValues("namespace", req.Namespace, "name", req.Name)
	logger.V(1).Info(fmt.Sprintf("vv..............vv  %s:%s", req.NamespacedName.Namespace, req.NamespacedName.Name))
	result, err := r.reconcile2(ctx, req, logger)
	// result := ctrl.Result{}
	// var err error = nil
	logger.V(1).Info("^^..............^^", "result", result)
	return result, err
}

func (r *ConfigReconciler) reconcile2(ctx context.Context, req ctrl.Request, logger logr.Logger) (ctrl.Result, error) {
	if req.Namespace != r.MyPodNamespace {
		return ctrl.Result{}, nil
	}
	configs := &kv1alpha1.ConfigList{}
	err := r.List(ctx, configs, client.InNamespace(r.MyPodNamespace))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("could not list Configs: %s", apiError(err))
	}
	prevVersion := r.ConfigStore.Version()
	err = r.ConfigStore.AddConfigs(configs, r.MyPodNamespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if r.Published != nil && r.ConfigStore.Version() != prevVersion {
		select {
		case r.Published <- event.GenericEvent{Object: &kv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Namespace: r.MyPodNamespace, Name: req.Name}}}:
		default:
		}
	}
	return ctrl.Result{}, nil
}
