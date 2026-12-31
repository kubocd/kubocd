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

// This file host helper function for release controller.
// Most of these function are also used by the 'render' CLI command.
// This is why they are not implemented as method of the reconciler

import (
	"context"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"
	"slices"
	"time"

	"github.com/go-logr/logr"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func HandleParameters(
	release *kv1alpha1.Release,
	kcontext map[string]interface{},
	configStore configstore.Configuration,
	pckContainer *kubopackage.PckContainer,
) (map[string]interface{}, error) {
	return HandleParametersWithOptions(release, kcontext, configStore, pckContainer, true)
}

func HandleParametersWithOptions(
	release *kv1alpha1.Release,
	kcontext map[string]interface{},
	configStore configstore.Configuration,
	pckContainer *kubopackage.PckContainer,
	withholdUserMessages bool,
) (map[string]interface{}, error) {
	configStore = configstore.Snapshot(configStore)
	var raw []byte
	if release.Spec.Parameters != nil {
		raw = release.Spec.Parameters.Raw
		if len(raw) > maxParamRenderedBytes {
			return nil, fmt.Errorf("spec.parameters exceeds maximum size of %d bytes", maxParamRenderedBytes)
		}
		if err := misc.CheckJSONBounds(raw, maxParamDepth, maxParamNodes); err != nil {
			return nil, fmt.Errorf("spec.parameters %w", err)
		}
	}
	pModel, err := BuildModel(kcontext, nil, release, configStore)
	if err != nil {
		return nil, err
	}

	state := newParamRenderState(withholdUserMessages)
	releaseParameters, err := renderParametersObjectWithState(raw, pModel, state)
	if err != nil {
		return nil, err
	}

	parameters := misc.MergeMaps(pckContainer.DefaultParameters, releaseParameters)
	if len(pckContainer.ParamConnectionDecls) > 0 || len(pckContainer.ParamClaimDecls) > 0 {
		// The merge shares subtrees with the cached package defaults: the
		// in-place substitution of resolved connections needs an owned copy
		parameters = DeepCopyTree(parameters)
	}
	if len(pckContainer.ParamConnectionDecls) > 0 {
		// Templated defaults of connectionRef parameters are rendered against
		// the Context using the same Tier 1 state as spec.parameters
		err = renderRefDefaultsWithState(pckContainer.ParamConnectionDecls, parameters, releaseParameters, pModel, state)
		if err != nil {
			return nil, err
		}
	}
	err = pckContainer.ValidateParameters(parameters)
	if err != nil {
		return nil, fmt.Errorf("could not validate parameters: %w", err)
	}
	return parameters, nil
}

// MaxReleaseContexts caps Release.spec.contexts entries to bound per-reconcile API lookups and indexing.
const MaxReleaseContexts = 256

// ComputeContext is aimed to be called by this reconciler, but also by the render CLI command
func ComputeContext(ctx context.Context, k8sClient client.Client, release *kv1alpha1.Release, store configstore.Configuration, defaultContext map[string]interface{}) (map[string]interface{}, []kv1alpha1.NamespacedName, ReconcileError) {
	store = configstore.Snapshot(store)
	if len(release.Spec.Contexts) > MaxReleaseContexts {
		return nil, nil, NewReconcileError(fmt.Errorf("spec.contexts exceeds maximum of %d entries", MaxReleaseContexts), true, "TooManyContexts")
	}
	type contextEntry struct {
		ref               kv1alpha1.NamespacedName
		optional          bool
		isPlatformDefault bool
	}

	var defaultContexts []kv1alpha1.NamespacedName
	var defaultNamespaceContexts []string
	if store != nil {
		defaultContexts = store.GetDefaultContexts()
		defaultNamespaceContexts = store.GetDefaultNamespaceContexts()
	}
	contextList := make([]contextEntry, 0, 3)
	if !release.Spec.SkipDefaultContext {
		for _, defCtx := range defaultContexts {
			contextList = append(contextList, contextEntry{ref: defCtx, isPlatformDefault: true})
		}
		for _, nsContextName := range defaultNamespaceContexts {
			nsContext := kv1alpha1.NamespacedName{
				Namespace: release.GetNamespace(),
				Name:      nsContextName,
			}
			contextList = append(contextList, contextEntry{ref: nsContext, optional: true})
		}
	}
	for _, ref := range release.Spec.Contexts {
		if ref.Namespace == "" {
			ref.Namespace = release.GetNamespace()
		}
		contextList = append(contextList, contextEntry{
			ref:               ref,
			isPlatformDefault: slices.Contains(defaultContexts, ref),
		})
	}
	effectiveContextList := make([]kv1alpha1.NamespacedName, 0, len(contextList))
	var resultContext map[string]interface{}
	if defaultContext != nil {
		// Deep-copy once up front so in-place merges never mutate cached package defaults.
		resultContext = DeepCopyTree(defaultContext)
	}
	budget := newContextMergeBudget(MaxContextRawBytes, MaxMergedContextBytes, MaxMergedContextNodes)
	for _, entry := range contextList {
		contextObj := &kv1alpha1.Context{}
		err := k8sClient.Get(ctx, entry.ref.ToObjectKey(), contextObj)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				if entry.optional {
					continue // This specific context may not exist. This is not an error
				}
				return nil, nil, NewReconcileError(fmt.Errorf("context '%s' not found or not accessible", entry.ref.String()), true, "ContextNotFound")
			}
			return nil, nil, NewReconcileError(fmt.Errorf("could not get context '%s': %s", entry.ref.String(), apiError(err)), false, "ContextRetrieval")
		}
		if !entry.isPlatformDefault && !contextObj.AllowsNamespace(release.GetNamespace()) {
			return nil, nil, NewReconcileError(fmt.Errorf("context '%s' not found or not accessible", entry.ref.String()), true, "ContextNotFound")
		}
		if !contextObj.IsReady() {
			return nil, nil, NewReconcileError(fmt.Errorf("context '%s' is in error", entry.ref.String()), true, "ContextRetrieval")
		}
		// OK. Merge our info on top
		ctxData := contextObj.Status.Context
		if ctxData == nil {
			ctxData = contextObj.Spec.Context
		}
		resultContext, err = budget.merge(resultContext, ctxData)
		if err != nil {
			reason := "ContextMerge"
			if errors.Is(err, errContextTooLarge) {
				reason = reasonContextTooLarge
			}
			return nil, nil, NewReconcileError(fmt.Errorf("unable to merge context: %w", err), true, reason)
		}
		effectiveContextList = append(effectiveContextList, entry.ref)
	}
	return resultContext, effectiveContextList, nil
}

// staleReady tells whether the Ready condition of a Flux object is about an
// older spec: set for an older generation, or True while the object records an
// older observed generation. The patch helper of Flux can give a condition the
// generation of a newer object than the one it reconciled.
func staleReady(conditions []metav1.Condition, observedGeneration int64, generation int64) bool {
	ready := apimeta.FindStatusCondition(conditions, "Ready")
	if ready == nil {
		return false
	}
	return ready.ObservedGeneration < generation || ready.Status == metav1.ConditionTrue && observedGeneration < generation
}

func buildConditionStatusByType(conditions []metav1.Condition, repoKind string, repoName string, logger logr.Logger) map[string]metav1.ConditionStatus {
	statusByType := make(map[string]metav1.ConditionStatus)
	if len(conditions) < 2 {
		logger.V(1).Info("Not enough conditions found yet", repoKind, repoName)
	}
	for _, condition := range conditions {
		logger.V(1).Info("condition", "type", condition.Type, "status", condition.Status, repoKind, repoName)
		statusByType[condition.Type] = condition.Status
	}
	return statusByType
}

// MinReconcileInterval is the minimum interval applied to generated Flux OCIRepository,
// HelmRepository, and HelmRelease objects so tenant durations such as 1ms cannot trigger
// continuous polling storms against shared Flux workers or upstream registries.
const MinReconcileInterval = 30 * time.Second

func clampMinInterval(d metav1.Duration) metav1.Duration {
	if d.Duration < MinReconcileInterval {
		return metav1.Duration{Duration: MinReconcileInterval}
	}
	return d
}

// GroomRelease is aimed to be called by this reconciler, but also by the render CLI command
func GroomRelease(release *kv1alpha1.Release, logger logr.Logger, configStore configstore.Configuration) {
	configStore = configstore.Snapshot(configStore)
	if release.Spec.TargetNamespace == "" {
		release.Spec.TargetNamespace = release.Namespace
	}
	//if release.Spec.Timeout == nil {
	//	dht := metav1.Duration{Duration: store.GetDefaultHelmTimeout()}
	//	release.Spec.Timeout = &dht
	//}
	if release.Spec.Contexts == nil {
		release.Spec.Contexts = make([]kv1alpha1.NamespacedName, 0)
	}
	if release.Spec.Roles == nil {
		release.Spec.Roles = make([]string, 0)
	}
	if release.Spec.Dependencies == nil {
		release.Spec.Dependencies = make([]string, 0)
	}
	if release.Spec.Debug == nil {
		release.Spec.Debug = &kv1alpha1.ReleaseDebug{}
	}
	if release.Spec.Package.Interval.Duration <= 0 {
		if configStore != nil {
			release.Spec.Package.Interval = kv1alpha1.NewDuration(configStore.GetDefaultPackageInterval())
		} else {
			release.Spec.Package.Interval = kv1alpha1.NewDuration(MinReconcileInterval)
		}
	} else if release.Spec.Package.Interval.Duration < MinReconcileInterval {
		release.Spec.Package.Interval = kv1alpha1.NewDuration(MinReconcileInterval)
	}
	for i := range release.Spec.Contexts {
		kCtx := &release.Spec.Contexts[i]
		if kCtx.Namespace == "" {
			logger.V(1).Info("Set namespace for context", "contextName", kCtx.Name, "contextNamespace", release.ObjectMeta.Namespace)
			kCtx.Namespace = release.ObjectMeta.Namespace
		}
	}
}

// errReleaseModel is the error of a Release that does not convert to YAML,
// without the message of the converter.
var errReleaseModel = errors.New("could not build the model of the templates: the Release does not convert to YAML")

// BuildModel builds the data given to the templates of a Release and of its
// package, without the inputs.
func BuildModel(context map[string]interface{}, parameters map[string]interface{}, release *kv1alpha1.Release,
	store configstore.Configuration) (map[string]interface{}, error) {
	store = configstore.Snapshot(store)
	var imageRedirects []*kv1alpha1.ImageRedirectSpec
	if store != nil {
		imageRedirects = store.GetImageRedirects()
	}
	releaseObj := release
	if release != nil && len(release.ManagedFields) > 0 {
		copied := *release
		copied.ManagedFields = nil
		releaseObj = &copied
	}
	releaseMap, err := misc.ObjectToMap(releaseObj)
	if err != nil {
		return nil, errReleaseModel
	}
	model := map[string]interface{}{
		"Context":              context,
		"Parameters":           parameters,
		"Release":              releaseMap,
		tmpl.ImageRedirectsKey: tmpl.ImageRedirectTable(imageRedirects),
	}
	return model, nil
}
