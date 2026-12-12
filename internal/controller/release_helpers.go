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
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func HandleParameters(release *kv1alpha1.Release, kcontext map[string]interface{}, configStore configstore.ConfigStore, pckContainer *kubopackage.PckContainer) (map[string]interface{}, error) {

	var parametersStr string
	if release.Spec.Parameters == nil || release.Spec.Parameters.Raw == nil || len(release.Spec.Parameters.Raw) == 0 {
		parametersStr = "{}"
		//return pckContainer.DefaultParameters, nil
	} else {
		parametersStr = string(release.Spec.Parameters.Raw)
	}

	var err error
	jsonObject := strings.HasPrefix(parametersStr, "{")
	if strings.Contains(parametersStr, "\\n") && parametersStr[0:1] != "{" { // If there is some '\n' and this is not JSON.
		parametersStr, err = strconv.Unquote(parametersStr)
		if err != nil {
			return nil, fmt.Errorf("could not unquote parameter value: %w", err)
		}
	}

	parametersTmpl, err := tmpl.NewFromAny("", parametersStr, "", tmpl.ReleaseFunctions())
	if err != nil && jsonObject {
		// The text that parses as stored is kept, as a JSON escape can also be a Go escape in an action
		if written := actionsAsWritten(parametersStr); written != parametersStr {
			parametersTmpl, err = tmpl.NewFromAny("", written, "", tmpl.ReleaseFunctions())
		}
	}
	if err != nil {
		return nil, fmt.Errorf("could not create template from parameters: %w", err)
	}
	pModel, err := BuildModel(kcontext, nil, release, configStore)
	if err != nil {
		return nil, err
	}

	releaseParameters, err := parametersTmpl.RenderToMap(pModel)
	if err != nil {
		return nil, fmt.Errorf("could not render parameters template: %w", err)
	}

	parameters := misc.MergeMaps(pckContainer.DefaultParameters, releaseParameters)
	if len(pckContainer.ParamConnectionDecls) > 0 || len(pckContainer.ParamClaimDecls) > 0 {
		// The merge shares subtrees with the cached package defaults: the
		// in-place substitution of resolved connections needs an owned copy
		parameters = DeepCopyTree(parameters)
	}
	if len(pckContainer.ParamConnectionDecls) > 0 {
		// Templated defaults of connectionRef parameters are rendered against
		// the Context (a literal default is rejected at groom time)
		err = RenderRefDefaults(pckContainer.ParamConnectionDecls, parameters, releaseParameters, pModel)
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

// ComputeContext is aimed to be called by this reconciler, but also by the render CLI command
func ComputeContext(ctx context.Context, k8sClient client.Client, release *kv1alpha1.Release, store configstore.ConfigStore, defaultContext map[string]interface{}) (map[string]interface{}, []kv1alpha1.NamespacedName, ReconcileError) {
	type contextEntry struct {
		ref               kv1alpha1.NamespacedName
		optional          bool
		isPlatformDefault bool
	}

	contextList := make([]contextEntry, 0, 3)
	if !release.Spec.SkipDefaultContext {
		for _, defCtx := range store.GetDefaultContexts() {
			contextList = append(contextList, contextEntry{ref: defCtx, isPlatformDefault: true})
		}
		for _, nsContextName := range store.GetDefaultNamespaceContexts() {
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
		contextList = append(contextList, contextEntry{ref: ref})
	}
	effectiveContextList := make([]kv1alpha1.NamespacedName, 0, len(contextList))
	resultContext := defaultContext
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
			return nil, nil, NewReconcileError(err, false, "ContextRetrieval")
		}
		if !entry.isPlatformDefault && !contextObj.AllowsNamespace(release.GetNamespace()) {
			return nil, nil, NewReconcileError(fmt.Errorf("context '%s' not found or not accessible", entry.ref.String()), true, "ContextNotFound")
		}
		if contextObj.Status.Phase != kv1alpha1.ContextPhaseReady {
			return nil, nil, NewReconcileError(fmt.Errorf("context '%s' is in error", entry.ref.String()), true, "ContextRetrieval")
		}
		// OK. Merge our info on top
		ctxData := contextObj.Status.Context
		if ctxData == nil {
			ctxData = contextObj.Spec.Context
		}
		resultContext, err = mergeContext(resultContext, ctxData)
		if err != nil {
			return nil, nil, NewReconcileError(fmt.Errorf("unable to merge context: %w", err), true, "ContextMerge")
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

// GroomRelease is aimed to be called by this reconciler, but also by the render CLI command
func GroomRelease(release *kv1alpha1.Release, logger logr.Logger, configStore configstore.ConfigStore) {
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
	if misc.IsZero(release.Spec.Package.Interval) {
		release.Spec.Package.Interval = kv1alpha1.NewDuration(configStore.GetDefaultPackageInterval())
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
	store configstore.ConfigStore) (map[string]interface{}, error) {
	releaseMap, err := misc.ObjectToMap(release)
	if err != nil {
		return nil, errReleaseModel
	}
	model := map[string]interface{}{
		"Context":              context,
		"Parameters":           parameters,
		"Release":              releaseMap,
		tmpl.ImageRedirectsKey: tmpl.ImageRedirectTable(store.GetImageRedirects()),
	}
	return model, nil
}
