/*
Copyright 2026 Kubotal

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

package main

import (
	"context"
	"fmt"
	kubocdv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/controller"
	"slices"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// releaseController builds the controller of the Releases, with the objects
// it owns and the events of the objects that a Release reads. Releases wake on
// configuration changes solely through configPublished once the Config
// controller has published an actual normalized diff from myPodNamespace.
// Connection and Claim watches are registered only when connectionsGate is enabled.
func releaseController(mgr ctrl.Manager, reconciler reconcile.Reconciler, configStore configstore.ConfigStore,
	configPublished <-chan event.GenericEvent, myPodNamespace string, connectionsGate bool, logger logr.Logger) error {
	builder := ctrl.NewControllerManagedBy(mgr).
		For(&kubocdv1alpha1.Release{}).
		Named("kubocd-release").
		Owns(&sourcev1.OCIRepository{}).
		Owns(&sourcev1.HelmRepository{}).
		Owns(&fluxv2.HelmRelease{}).
		Watches(&kubocdv1alpha1.Context{}, handler.EnqueueRequestsFromMapFunc(
			findReleaseFromContext(mgr.GetClient(), configStore, logger))).
		WatchesRawSource(source.Channel(configPublished, handler.EnqueueRequestsFromMapFunc(
			findReleaseFromConfig(mgr.GetClient(), myPodNamespace, logger))))
	if connectionsGate {
		builder = builder.
			Owns(&kubocdv1alpha1.Connection{}).
			Owns(&kubocdv1alpha1.Claim{}).
			Watches(&kubocdv1alpha1.Connection{}, handler.EnqueueRequestsFromMapFunc(
				findReleaseFromWatchedInputConnection(mgr.GetClient(), logger)))
	}
	return builder.Complete(reconciler)
}

// The indexes of the cache, on Releases and Contexts, that the map functions
// below read.
const (
	watchedInputConnectionIndexOnRelease = "watchedInputConnectionIndexOnRelease"
	watchedInputContractIndexOnRelease   = "watchedInputContractIndexOnRelease"
	contextIndexOnRelease                = "contextIndexOnRelease"
	parentIndexOnChild                   = "parentIndexOnChild"
)

// indexReleases creates the indexes of the Releases that the map functions
// below read, and returns the first error. An index reads the Release only:
// the cache removes the keys of an object with the keys that the function
// gives at that time. The watchedInputConnection index is created only when
// connectionsGate is enabled.
func indexReleases(indexer client.FieldIndexer, connectionsGate bool) error {
	type releaseIndex struct {
		name    string
		extract client.IndexerFunc
	}
	indexes := make([]releaseIndex, 0, 3)
	if connectionsGate {
		// Releases by input Connections
		indexes = append(indexes, releaseIndex{watchedInputConnectionIndexOnRelease, func(rawObj client.Object) []string {
			release := rawObj.(*kubocdv1alpha1.Release)
			capHint := min(len(release.Status.WatchedInputConnections), controller.MaxWatchedInputConnections)
			connections := make([]string, 0, capHint)
			for _, connection := range release.Status.WatchedInputConnections {
				if connection.Kind == kubocdv1alpha1.KindConnection {
					connections = append(connections, fmt.Sprintf("%s:%s", connection.Namespace, connection.Name))
					if len(connections) >= controller.MaxWatchedInputConnections {
						break
					}
				}
			}
			return connections
		}})
		// Releases by watched input Contracts (contract discovery and releaseRef lookups)
		indexes = append(indexes, releaseIndex{watchedInputContractIndexOnRelease, func(rawObj client.Object) []string {
			release := rawObj.(*kubocdv1alpha1.Release)
			capHint := min(len(release.Status.WatchedInputConnections), controller.MaxWatchedInputConnections)
			contracts := make([]string, 0, capHint)
			for _, ref := range release.Status.WatchedInputConnections {
				if ref.Kind == kubocdv1alpha1.KindClusterContract {
					contracts = append(contracts, fmt.Sprintf("%s:%s", ref.Namespace, ref.Name))
					if len(contracts) >= controller.MaxWatchedInputConnections {
						break
					}
				}
			}
			return contracts
		}})
	}
	// Releases by the Contexts of their spec
	indexes = append(indexes, releaseIndex{contextIndexOnRelease, func(rawObj client.Object) []string {
		release := rawObj.(*kubocdv1alpha1.Release)
		if len(release.Spec.Contexts) > controller.MaxReleaseContexts {
			return nil
		}
		contexts := make([]string, 0, len(release.Spec.Contexts))
		for _, context := range release.Spec.Contexts {
			ns := context.Namespace
			if ns == "" {
				ns = release.Namespace
			}
			contexts = append(contexts, fmt.Sprintf("%s:%s", ns, context.Name))
		}
		return contexts
	}})
	for _, index := range indexes {
		if err := indexer.IndexField(context.Background(), &kubocdv1alpha1.Release{}, index.name, index.extract); err != nil {
			return fmt.Errorf("could not create the index %s of the Releases: %w", index.name, err)
		}
	}
	return nil
}

// requestsFromList requests the reconciliation of each object that reader
// lists in list with options. A failed list is logged with msg, without its
// message, which can quote the selector, made from object names.
func requestsFromList(ctx context.Context, reader client.Reader, logger logr.Logger, list client.ObjectList, msg string,
	options ...client.ListOption) []reconcile.Request {
	if err := reader.List(ctx, list, options...); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(controller.ClientError(err), msg)
		}
		return []reconcile.Request{}
	}
	items, err := apimeta.ExtractList(list)
	if err != nil {
		logger.Error(err, msg)
		return []reconcile.Request{}
	}
	requests := make([]reconcile.Request, 0, len(items))
	for _, item := range items {
		if object, ok := item.(client.Object); ok {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: object.GetName(), Namespace: object.GetNamespace()},
			})
		}
	}
	return requests
}

// selecting is the option of a list of the objects that index maps to value.
func selecting(index string, value string) client.ListOption {
	return &client.ListOptions{FieldSelector: fields.OneTermEqualSelector(index, value)}
}

// findConnectionFromContract maps a ClusterContract (cluster-wide) to the
// Connections that name it.
func findConnectionFromContract(reader client.Reader, logger logr.Logger) handler.MapFunc {
	return func(ctx context.Context, contract client.Object) []reconcile.Request {
		return requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ConnectionList{},
			"findConnectionFromContract(): Unable to find contract bindings",
			selecting(controller.ContractIndexOnConnection, contract.GetName()))
	}
}

// indexClaims creates the indexes of the Claims that name a connection, by
// contract and by connection.
func indexClaims(indexer client.FieldIndexer) error {
	indexes := []struct {
		name string
		key  func(claim *kubocdv1alpha1.Claim) string
	}{
		{controller.ClaimIndexOnContract, func(claim *kubocdv1alpha1.Claim) string {
			return claim.Spec.Contract
		}},
		{controller.ClaimIndexOnTargetConnection, func(claim *kubocdv1alpha1.Claim) string {
			return claim.Spec.Target.Connection
		}},
	}
	for _, index := range indexes {
		extract := func(rawObj client.Object) []string {
			claim := rawObj.(*kubocdv1alpha1.Claim)
			if claim.Spec.Target.Connection == "" {
				return nil
			}
			return []string{index.key(claim)}
		}
		if err := indexer.IndexField(context.Background(), &kubocdv1alpha1.Claim{}, index.name, extract); err != nil {
			return fmt.Errorf("could not create the index %s of the Claims: %w", index.name, err)
		}
	}
	return nil
}

// findClaimFromConnection maps a Connection to the Claims of its namespace
// that name it.
func findClaimFromConnection(reader client.Reader, logger logr.Logger) handler.MapFunc {
	return func(ctx context.Context, connection client.Object) []reconcile.Request {
		return requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ClaimList{},
			"findClaimFromConnection(): Unable to find claim bindings",
			client.InNamespace(connection.GetNamespace()),
			selecting(controller.ClaimIndexOnTargetConnection, connection.GetName()))
	}
}

// findClaimFromContract maps a ClusterContract (cluster-wide) to the Claims
// that name it and a connection.
func findClaimFromContract(reader client.Reader, logger logr.Logger) handler.MapFunc {
	return func(ctx context.Context, contract client.Object) []reconcile.Request {
		return requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ClaimList{},
			"findClaimFromContract(): Unable to find claim bindings",
			selecting(controller.ClaimIndexOnContract, contract.GetName()))
	}
}

// findReleaseFromWatchedInputConnection maps a Connection to the Releases that
// watch it explicitly or watch its (namespace, contract) dynamically.
func findReleaseFromWatchedInputConnection(reader client.Reader, logger logr.Logger) handler.MapFunc {
	const msg = "findReleaseFromWatchedInputConnection(): Unable to find Connection bindings"
	return func(ctx context.Context, connection client.Object) []reconcile.Request {
		key := fmt.Sprintf("%s:%s", connection.GetNamespace(), connection.GetName())
		requests := requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ReleaseList{}, msg,
			selecting(watchedInputConnectionIndexOnRelease, key))
		if conn, ok := connection.(*kubocdv1alpha1.Connection); ok && conn.Spec.Contract != "" {
			contractKey := fmt.Sprintf("%s:%s", conn.GetNamespace(), conn.Spec.Contract)
			requests = append(requests, requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ReleaseList{}, msg,
				selecting(watchedInputContractIndexOnRelease, contractKey))...)
		}
		return uniqueRequests(requests)
	}
}

// findReleaseFromContext maps a Context to the Releases that use it: those
// that name it in their spec, and, when the configuration in effect makes it
// a default Context, every Release, or every Release of its namespace.
func findReleaseFromContext(reader client.Reader, configStore configstore.ConfigStore,
	logger logr.Logger) handler.MapFunc {
	const msg = "findReleaseFromContext(): Unable to find Context bindings"
	return func(ctx context.Context, kcontext client.Object) []reconcile.Request {
		requests := requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ReleaseList{}, msg,
			selecting(contextIndexOnRelease, fmt.Sprintf("%s:%s", kcontext.GetNamespace(), kcontext.GetName())))
		configuration := configStore.Current()
		name := kubocdv1alpha1.NamespacedName{Namespace: kcontext.GetNamespace(), Name: kcontext.GetName()}
		if slices.Contains(configuration.GetDefaultContexts(), name) {
			requests = append(requests, requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ReleaseList{}, msg)...)
		} else if slices.Contains(configuration.GetDefaultNamespaceContexts(), name.Name) {
			requests = append(requests, requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ReleaseList{}, msg,
				client.InNamespace(name.Namespace))...)
		}
		return uniqueRequests(requests)
	}
}

func uniqueRequests(requests []reconcile.Request) []reconcile.Request {
	seen := make(map[reconcile.Request]bool, len(requests))
	unique := make([]reconcile.Request, 0, len(requests))
	for _, request := range requests {
		if !seen[request] {
			seen[request] = true
			unique = append(unique, request)
		}
	}
	return unique
}

// findReleaseFromConfig maps a Config in myPodNamespace to every Release.
// Config objects from foreign namespaces are ignored.
func findReleaseFromConfig(reader client.Reader, myPodNamespace string, logger logr.Logger) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		if obj != nil && obj.GetNamespace() != myPodNamespace {
			return nil
		}
		return requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ReleaseList{},
			"findReleaseFromConfig(): Unable to find releases")
	}
}

// findChildFromParent maps a Context to the Contexts whose parent it is.
func findChildFromParent(reader client.Reader, logger logr.Logger) handler.MapFunc {
	return func(ctx context.Context, parentContext client.Object) []reconcile.Request {
		return requestsFromList(ctx, reader, logger, &kubocdv1alpha1.ContextList{},
			"findChildFromParent(): Unable to find Context bindings",
			selecting(parentIndexOnChild, fmt.Sprintf("%s:%s", parentContext.GetNamespace(), parentContext.GetName())))
	}
}
