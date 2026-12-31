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
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"reflect"
	"slices"
	"strings"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// +kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases,verbs=get;list;watch;create;patch;delete

func (r *ReleaseReconciler) handleHelmRelease(op *releaseOperation, rendered *kubopackage.Rendered, helmReleaseName string, module *kubopackage.Module) (*fluxv2.HelmRelease, ReconcileError) {
	enabled := rendered.ModuleRenderedByName[module.Name].Enabled
	if !enabled {
		op.logger.V(1).Info("Disabled helmRelease", "helmReleaseName", helmReleaseName)
		delete(op.helmReleaseStates, module.Name)
		// Unwanted controlled HelmReleases (disabled or removed) are deleted in dependency order by deleteOrphanHelmReleases.
		return nil, nil
	}

	helmRelease := &fluxv2.HelmRelease{}
	err := r.Get(op.ctx, types.NamespacedName{Name: helmReleaseName, Namespace: op.release.Namespace}, helmRelease)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, NewReconcileError(fmt.Errorf("could not get HelmRelease '%s': %s", helmReleaseName, apiError(err)), false, "HelmReleaseAccess")
		}
		// Must create it
		op.logger.V(0).Info("Will create helmRelease", "name", helmReleaseName, "namespace", op.release.Namespace, "module", module.Name)
		err := r.createHelmRelease(op, rendered, helmReleaseName, module)
		if err != nil {
			return nil, helmReleaseReconcileError(err, "HelmReleaseCreate")
		}
		r.Event(op.release, "Normal", "HelmReleaseCreated", fmt.Sprintf("Created HelmRelease %q", helmReleaseName))
		op.logger.V(1).Info("Launched helmRelease", "helmReleaseName", helmReleaseName)
		op.helmReleaseStates[module.Name] = kv1alpha1.HelmReleaseState{
			Ready:  metav1.ConditionUnknown,
			Status: "",
		}
		return helmRelease, nil
	}
	if !metav1.IsControlledBy(helmRelease, op.release) {
		return nil, NewReconcileError(fmt.Errorf("HelmRelease '%s' exists and is not controlled by this Release", helmReleaseName),
			false, "HelmReleaseOwner")
	}
	if !helmRelease.DeletionTimestamp.IsZero() {
		op.helmReleaseStates[module.Name] = computeHelmReleaseState(helmRelease)
		return helmRelease, nil
	}
	changed, err := patchHelmRelease(r, op, helmRelease, rendered, module)
	if err != nil {
		return nil, helmReleaseReconcileError(err, "HelmReleasePatch")
	}
	if changed {
		op.logger.V(0).Info("HelmRelease updated", "name", helmReleaseName, "namespace", op.release.Namespace, "module", module.Name)
	} else {
		op.logger.V(1).Info("HelmRelease unchanged", "name", helmReleaseName, "namespace", op.release.Namespace, "module", module.Name)
	}
	op.helmReleaseStates[module.Name] = computeHelmReleaseState(helmRelease)
	return helmRelease, nil
}

// deleteOrphanHelmReleases uninstalls controlled HelmReleases that are no longer
// enabled (either removed from the package or disabled) in reverse dependency order,
// respecting DependsOn edges among unwanted controlled HelmReleases. It inspects
// the cached client first and confirms via the uncached APIReader only when orphans
// are present or the Release is waiting on HelmReleases, avoiding namespace-wide
// uncached LIST calls during steady-state reconciles. Deletions always carry a UID
// precondition. Returns the sorted names of unwanted HelmReleases still present.
func isSteadyReadyRevision(op *releaseOperation) bool {
	if op.release.Status.Phase != kv1alpha1.ReleasePhaseReady ||
		op.release.Status.ObservedGeneration != op.release.Generation {
		return false
	}
	return op.pckContainer == nil || op.release.Status.ProtectedRevision == op.pckContainer.Revision
}

func (r *ReleaseReconciler) deleteOrphanHelmReleases(op *releaseOperation, enabledNames map[string]struct{}) ([]string, ReconcileError) {
	list := &fluxv2.HelmReleaseList{}
	if err := r.List(op.ctx, list, client.InNamespace(op.release.Namespace)); absentKind(err) {
		return nil, nil
	} else if err != nil {
		return nil, NewReconcileError(fmt.Errorf("could not list the HelmReleases of the Release: %s", apiError(err)), false, "HelmReleaseAccess")
	}
	unwanted, present := collectControlledHelmReleases(list.Items, op.release, enabledNames)
	if len(unwanted) == 0 && isSteadyReadyRevision(op) {
		return nil, nil
	}
	if r.APIReader != nil {
		liveList := &fluxv2.HelmReleaseList{}
		if err := r.APIReader.List(op.ctx, liveList, client.InNamespace(op.release.Namespace)); absentKind(err) {
			return nil, nil
		} else if err != nil {
			return nil, NewReconcileError(fmt.Errorf("could not list the HelmReleases of the Release: %s", apiError(err)), false, "HelmReleaseAccess")
		}
		unwanted, present = collectControlledHelmReleases(liveList.Items, op.release, enabledNames)
	}
	if len(unwanted) == 0 {
		return nil, nil
	}
	// Enforce chart-source and execution-identity invariants on every live unwanted HelmRelease
	// (including orphans blocked by DependsOn or waiting on another uninstall) before any Delete.
	var firstBoundaryErr ReconcileError
	for _, child := range unwanted {
		if !child.DeletionTimestamp.IsZero() {
			continue
		}
		if rerr := r.ensureHelmReleasePolicy(op, child); rerr != nil {
			if errors.Is(rerr, kubopackage.ErrNamespaceBoundary) {
				if firstBoundaryErr == nil {
					firstBoundaryErr = rerr
				}
				continue
			}
			return nil, rerr
		}
	}
	if firstBoundaryErr != nil {
		return nil, firstBoundaryErr
	}
	unwantedPresent := make(map[string]bool, len(unwanted))
	for _, child := range unwanted {
		unwantedPresent[child.Name] = true
	}
	dependencies := make(map[string][]string)
	waitAll := false
	for _, child := range unwanted {
		for _, dependency := range child.Spec.DependsOn {
			namespace := misc.Ternary(dependency.Namespace == "", child.Namespace, dependency.Namespace)
			if namespace != op.release.Namespace || dependency.Name == child.Name {
				continue
			}
			if unwantedPresent[dependency.Name] {
				dependencies[child.Name] = append(dependencies[child.Name], dependency.Name)
			} else if !present[dependency.Name] && !child.DeletionTimestamp.IsZero() {
				waitAll = true
			}
		}
	}
	blocked := blockedHelmReleases(dependencies)
	remaining := make([]string, 0, len(unwanted))
	var failed ReconcileError
	for _, child := range unwanted {
		if !child.DeletionTimestamp.IsZero() || blocked[child.Name] || waitAll {
			remaining = append(remaining, child.Name)
			continue
		}
		op.logger.V(0).Info("Deleting orphan HelmRelease", "name", child.Name)
		err := r.Delete(op.ctx, child, deletePreconditions(child))
		if apierrors.IsNotFound(err) {
			continue
		}
		remaining = append(remaining, child.Name)
		if err != nil {
			op.logger.Error(errors.New(apiError(err)), "Failed to delete orphan HelmRelease", "helmRelease", child.Name)
			if failed == nil {
				failed = NewReconcileError(fmt.Errorf("error while deleting HelmRelease '%s': %s", child.Name, apiError(err)), false, "HelmReleaseDelete")
			}
		}
	}
	slices.Sort(remaining)
	return remaining, failed
}

func collectControlledHelmReleases(
	items []fluxv2.HelmRelease,
	release *kv1alpha1.Release,
	enabledNames map[string]struct{},
) ([]*fluxv2.HelmRelease, map[string]bool) {
	unwanted := make([]*fluxv2.HelmRelease, 0)
	present := make(map[string]bool)
	for i := range items {
		if !metav1.IsControlledBy(&items[i], release) {
			continue
		}
		hr := &items[i]
		present[hr.Name] = true
		if _, wanted := enabledNames[hr.Name]; !wanted {
			unwanted = append(unwanted, hr)
		}
	}
	return unwanted, present
}

// ValidateExecutionIdentity checks that identity is empty or a valid Kubernetes ServiceAccount name (DNS-1123 subdomain).
func ValidateExecutionIdentity(identity string) error {
	if identity == "" {
		return nil
	}
	if errs := validation.IsDNS1123Subdomain(identity); len(errs) > 0 {
		return fmt.Errorf("invalid execution identity %q: %s", identity, strings.Join(errs, ", "))
	}
	return nil
}

func deletePreconditions(obj client.Object) client.Preconditions {
	uid := obj.GetUID()
	pre := client.Preconditions{UID: &uid}
	if rv := obj.GetResourceVersion(); rv != "" {
		pre.ResourceVersion = &rv
	}
	return pre
}

func disallowedHelmReleaseReason(hr *fluxv2.HelmRelease, helmRepositoryName, execID string) string {
	switch {
	case execID != "" && hr.Spec.KubeConfig != nil:
		return "kubeConfig set"
	case hr.Spec.ChartRef != nil:
		return "chartRef set"
	case hr.Spec.Chart != nil:
		src := hr.Spec.Chart.Spec.SourceRef
		if src.Namespace != "" && src.Namespace != hr.Namespace {
			return "cross-namespace chart sourceRef set"
		}
		if src.Kind != sourcev1.HelmRepositoryKind || src.Name != helmRepositoryName ||
			(src.APIVersion != "" && src.APIVersion != sourcev1.GroupVersion.String()) {
			return "non-companion chart sourceRef set"
		}
	}
	return ""
}

// ensureHelmReleasePolicy enforces chart-source boundaries unconditionally and, when
// executionIdentity is set, re-pins serviceAccountName and strips cross-namespace dependsOn
// on the exact live HelmRelease object (updating hr in place so callers retain the latest
// ResourceVersion for optimistic delete preconditions).
func (r *ReleaseReconciler) ensureHelmReleasePolicy(op *releaseOperation, hr *fluxv2.HelmRelease) ReconcileError {
	execID := r.OCIRepositoryOptions.ExecutionIdentity
	if reason := disallowedHelmReleaseReason(hr, op.helmRepositoryName, execID); reason != "" {
		if !hr.Spec.Suspend {
			patch := mergeFromWithUIDAndResourceVersion(hr)
			hr.Spec.Suspend = true
			if err := r.Patch(op.ctx, hr, patch); err != nil && !apierrors.IsNotFound(err) {
				return NewReconcileError(fmt.Errorf("error while suspending HelmRelease '%s' with %s: %s", hr.Name, reason, apiError(err)), false, "HelmReleasePatch")
			}
		}
		return NewReconcileError(
			fmt.Errorf("%w: existing HelmRelease '%s' has %s", kubopackage.ErrNamespaceBoundary, hr.Name, reason),
			true,
			"NamespaceBoundary",
		)
	}
	if execID == "" {
		return nil
	}
	hasCrossNsDep := slices.ContainsFunc(hr.Spec.DependsOn, func(dep fluxv2.DependencyReference) bool {
		return dep.Namespace != "" && dep.Namespace != op.release.Namespace
	})
	if hr.Spec.ServiceAccountName == execID && !hasCrossNsDep {
		return nil
	}
	patch := mergeFromWithUIDAndResourceVersion(hr)
	hr.Spec.ServiceAccountName = execID
	if hasCrossNsDep {
		var kept []fluxv2.DependencyReference
		for _, dep := range hr.Spec.DependsOn {
			if dep.Namespace == "" || dep.Namespace == op.release.Namespace {
				kept = append(kept, dep)
			}
		}
		hr.Spec.DependsOn = kept
	}
	if err := r.Patch(op.ctx, hr, patch); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return NewReconcileError(fmt.Errorf("error while patching HelmRelease '%s': %s", hr.Name, apiError(err)), false, "HelmReleasePatch")
	}
	op.logger.V(0).Info("Synced HelmRelease execution identity", "name", hr.Name, "serviceAccountName", execID)
	return nil
}

// syncOwnedHelmReleaseExecutionIdentity enforces chart-source boundaries unconditionally and, when
// executionIdentity is set, re-pins pre-existing controlled HelmReleases and strips cross-namespace
// DependsOn entries before any early return (deletion, invalid durations, WAIT_OCI, WAIT_HELM_REPO,
// or Suspended). If an existing controlled HelmRelease violates chart-source or kubeConfig rules,
// it is suspended in place, sibling local-cluster HelmReleases are still re-pinned, and
// reconciliation fails closed before advancing package sources or deleting children.
func (r *ReleaseReconciler) syncOwnedHelmReleaseExecutionIdentity(op *releaseOperation) ReconcileError {
	listReader := client.Reader(r.Client)
	if !op.release.DeletionTimestamp.IsZero() {
		listReader = r.reader()
	}
	if listReader == nil {
		return nil
	}
	list := &fluxv2.HelmReleaseList{}
	if err := listReader.List(op.ctx, list, client.InNamespace(op.release.Namespace)); err != nil {
		if apierrors.IsNotFound(err) || absentKind(err) {
			return nil
		}
		return NewReconcileError(fmt.Errorf("could not list the HelmReleases of the Release: %s", apiError(err)), false, "HelmReleaseAccess")
	}
	var firstBoundaryErr ReconcileError
	for i := range list.Items {
		hr := &list.Items[i]
		if !metav1.IsControlledBy(hr, op.release) || !hr.DeletionTimestamp.IsZero() {
			continue
		}
		if rerr := r.ensureHelmReleasePolicy(op, hr); rerr != nil {
			if errors.Is(rerr, kubopackage.ErrNamespaceBoundary) {
				if firstBoundaryErr == nil {
					firstBoundaryErr = rerr
				}
				continue
			}
			return rerr
		}
	}
	return firstBoundaryErr
}

func helmReleaseReconcileError(err error, defaultReason string) ReconcileError {
	if errors.Is(err, kubopackage.ErrNamespaceBoundary) {
		return NewReconcileError(err, true, "NamespaceBoundary")
	}
	if errors.Is(err, errSpecPatchInvalid) {
		return NewReconcileError(err, true, defaultReason)
	}
	return NewReconcileError(err, false, defaultReason)
}

// validateHelmReleaseBoundary verifies post-decode that specPatch overrides did not
// redirect the chart source away from the Release's companion HelmRepository and packaged chart,
// did not diverge HelmRelease.spec.targetNamespace from the Release's effective targetNamespace,
// and, when executionIdentity is set, enforces uniform ServiceAccount execution without kubeConfig
// or cross-namespace dependsOn escapes.
func validateHelmReleaseBoundary(
	spec *fluxv2.HelmReleaseSpec,
	release *kv1alpha1.Release,
	helmRepositoryName string,
	chartRef kubopackage.ChartRef,
	executionIdentity string,
) error {
	effectiveTargetNamespace := release.Spec.TargetNamespace
	if effectiveTargetNamespace == "" {
		effectiveTargetNamespace = release.Namespace
	}
	if spec.TargetNamespace != effectiveTargetNamespace && (spec.TargetNamespace != "" || effectiveTargetNamespace != release.Namespace) {
		return fmt.Errorf("%w: helmRelease targetNamespace must match the Release targetNamespace", kubopackage.ErrNamespaceBoundary)
	}
	if spec.ChartRef != nil {
		return fmt.Errorf("%w: chartRef is not allowed", kubopackage.ErrNamespaceBoundary)
	}
	if spec.Chart == nil {
		return fmt.Errorf("%w: chart spec is required", kubopackage.ErrNamespaceBoundary)
	}
	src := spec.Chart.Spec.SourceRef
	if src.Kind != sourcev1.HelmRepositoryKind {
		return fmt.Errorf("%w: chart sourceRef.kind must be HelmRepository", kubopackage.ErrNamespaceBoundary)
	}
	if src.Name != helmRepositoryName {
		return fmt.Errorf("%w: chart sourceRef.name must match the Release HelmRepository", kubopackage.ErrNamespaceBoundary)
	}
	if src.Namespace != "" && src.Namespace != release.Namespace {
		return fmt.Errorf("%w: chart sourceRef.namespace must match the Release namespace", kubopackage.ErrNamespaceBoundary)
	}
	if src.APIVersion != "" && src.APIVersion != sourcev1.GroupVersion.String() {
		return fmt.Errorf("%w: chart sourceRef.apiVersion must be empty or %s", kubopackage.ErrNamespaceBoundary, sourcev1.GroupVersion.String())
	}
	if spec.Chart.Spec.Chart != chartRef.Name || spec.Chart.Spec.Version != chartRef.Version {
		return fmt.Errorf("%w: chart name and version must match the package chart", kubopackage.ErrNamespaceBoundary)
	}
	if executionIdentity != "" {
		if spec.ServiceAccountName != "" && spec.ServiceAccountName != executionIdentity {
			return fmt.Errorf("%w: helmRelease serviceAccountName must match executionIdentity %q", kubopackage.ErrNamespaceBoundary, executionIdentity)
		}
		if spec.KubeConfig != nil {
			return fmt.Errorf("%w: helmRelease kubeConfig is not allowed when executionIdentity is set", kubopackage.ErrNamespaceBoundary)
		}
		for _, dep := range spec.DependsOn {
			if dep.Namespace != "" && dep.Namespace != release.Namespace {
				return fmt.Errorf("%w: helmRelease dependsOn namespace must be empty or match the Release namespace", kubopackage.ErrNamespaceBoundary)
			}
		}
	}
	return nil
}

// computeHelmReleaseState returns the readiness of the HelmRelease and the
// sanitized reason code of its last Helm action. Free-form Flux condition
// messages are never copied into Release status or Events because they may
// contain rendered Helm manifest snippets or values. A Ready condition of an
// older generation gives Unknown and no status. A Ready Unknown gives no
// status either while helm-controller runs an action or awaits tests.
func computeHelmReleaseState(helmRelease *fluxv2.HelmRelease) kv1alpha1.HelmReleaseState {
	if !helmRelease.DeletionTimestamp.IsZero() {
		return kv1alpha1.HelmReleaseState{Ready: metav1.ConditionUnknown}
	}
	if staleReady(helmRelease.Status.Conditions, helmRelease.Status.ObservedGeneration, helmRelease.Generation) {
		return kv1alpha1.HelmReleaseState{Ready: metav1.ConditionUnknown}
	}
	result := kv1alpha1.HelmReleaseState{}
	readyReason := ""
	releasedReason := ""
	for _, condition := range helmRelease.Status.Conditions {
		if condition.Type == "Ready" {
			result.Ready = condition.Status
			readyReason = sanitizeConditionReason(condition.Reason)
		}
		if condition.Type == "Released" {
			releasedReason = sanitizeConditionReason(condition.Reason)
		}
	}
	if result.Ready == metav1.ConditionTrue || result.Ready == metav1.ConditionFalse {
		if releasedReason != "" {
			result.Status = releasedReason
		} else {
			result.Status = readyReason
		}
	}
	return result
}

func PopulateHelmRelease(
	helmRelease *fluxv2.HelmRelease,
	release *kv1alpha1.Release,
	pckContainer *kubopackage.PckContainer,
	rendered *kubopackage.Rendered,
	helmRepositoryName string,
	module *kubopackage.Module,
	helmReleaseNameByModuleName map[string]string,
	configStore configstore.Configuration,
	executionIdentity string,
) error {
	if err := ValidateExecutionIdentity(executionIdentity); err != nil {
		return err
	}
	// One configuration for the spec, and for the check of its specPatch
	configuration := configstore.Snapshot(configStore)
	// Get chart reference for the module
	chartRef, ok := pckContainer.Status.ChartByModule[module.Name]
	if !ok {
		return fmt.Errorf("chart not found for module '%s'", module.Name)
	}

	// Get rendered module configuration
	moduleRendered, ok := rendered.ModuleRenderedByName[module.Name]
	if !ok {
		return fmt.Errorf("rendered module not found for module '%s'", module.Name)
	}

	// Build dependencies list (omit disabled modules, which have no HelmRelease)
	dependsOn := make([]map[string]string, 0, len(moduleRendered.DependsOn))
	for idx, dep := range moduleRendered.DependsOn {
		rn, ok := helmReleaseNameByModuleName[dep]
		if !ok {
			return fmt.Errorf("dependsOn[%d] not found for module '%s'", idx, module.Name)
		}
		if depRendered, ok := rendered.ModuleRenderedByName[dep]; ok && !depRendered.Enabled {
			continue
		}
		dependsOn = append(dependsOn, map[string]string{
			"name":      rn,
			"namespace": helmRelease.Namespace, // All helmRelease of a release are in the same namespace
		})
	}

	spec, err := helmReleaseSpec(helmRelease, release, chartRef, moduleRendered, dependsOn, helmRepositoryName, module, configuration,
		moduleRendered.SpecPatch)
	if err != nil {
		return err
	}
	current := retainedSpec(&helmRelease.Spec, spec)
	if err := decodeHelmReleaseSpec(spec, current); err != nil {
		// Checked on failure only, as a later patch can replace what specPatch sets
		withoutSpecPatch, buildErr := helmReleaseSpec(helmRelease, release, chartRef, moduleRendered, dependsOn, helmRepositoryName,
			module, configuration, nil)
		if buildErr == nil && decodeHelmReleaseSpec(withoutSpecPatch, &fluxv2.HelmReleaseSpec{}) == nil {
			return fmt.Errorf("specPatch of module '%s' has %w", module.Name, err)
		}
		return fmt.Errorf("failed to unmarshal spec into HelmRelease for module '%s': the spec merged from the package, the "+
			"configuration and the Release has %w", module.Name, err)
	}
	if err := validateHelmReleaseBoundary(current, release, helmRepositoryName, chartRef, executionIdentity); err != nil {
		return fmt.Errorf("module '%s': %w", module.Name, err)
	}
	if executionIdentity != "" {
		current.ServiceAccountName = executionIdentity
	}
	current.Interval = clampMinInterval(current.Interval)
	if current.Chart != nil && current.Chart.Spec.Interval != nil {
		clamped := clampMinInterval(*current.Chart.Spec.Interval)
		current.Chart.Spec.Interval = &clamped
	}
	if current.Install != nil && current.Install.Strategy != nil && current.Install.Strategy.RetryInterval != nil {
		clamped := clampMinInterval(*current.Install.Strategy.RetryInterval)
		current.Install.Strategy.RetryInterval = &clamped
	}
	if current.Upgrade != nil && current.Upgrade.Strategy != nil && current.Upgrade.Strategy.RetryInterval != nil {
		clamped := clampMinInterval(*current.Upgrade.Strategy.RetryInterval)
		current.Upgrade.Strategy.RetryInterval = &clamped
	}
	helmRelease.Spec = *current
	return nil
}

// helmReleaseSpec merges the spec of the HelmRelease of module, in this order:
// the chart, the rendered values and settings of the module, the failure
// strategies and the patch of the configuration, specPatch, then the
// overrides of the Release.
func helmReleaseSpec(
	helmRelease *fluxv2.HelmRelease,
	release *kv1alpha1.Release,
	chartRef kubopackage.ChartRef,
	moduleRendered *kubopackage.ModuleRendered,
	dependsOn []map[string]string,
	helmRepositoryName string,
	module *kubopackage.Module,
	configuration configstore.Configuration,
	specPatch map[string]interface{},
) (map[string]interface{}, error) {
	// Build the spec configuration
	spec := map[string]interface{}{
		"chart": map[string]interface{}{
			"spec": map[string]interface{}{
				"chart":   chartRef.Name,
				"version": chartRef.Version,
				"sourceRef": map[string]interface{}{
					"kind":      "HelmRepository",
					"name":      helmRepositoryName,
					"namespace": release.Namespace,
				},
				"interval": release.Spec.Package.Interval,
			},
		},
		"values":          moduleRendered.Values,
		"targetNamespace": moduleRendered.TargetNamespace,
		"releaseName":     TruncateFluxReleaseName(helmRelease.Name), // We remove namespace from the releaseName
		"dependsOn":       dependsOn,
		"timeout":         &moduleRendered.Timeout,
		"interval":        &moduleRendered.Interval,
	}

	// --------------- Apply DefaultOnFailureStrategy if any
	defaultStrategy := configuration.GetDefaultOnFailureStrategy()
	if defaultStrategy != nil {
		spec = misc.MergeMaps(spec, defaultStrategy)
	}
	// ------------------------- Patch helmRelease OnFailureStrategy from the package
	if moduleRendered.OnFailureStrategy != "" {
		strategy := configuration.GetOnFailureStrategy(moduleRendered.OnFailureStrategy)
		if strategy == nil {
			return nil, fmt.Errorf("onFailureStrategy of module '%s' is not a known strategy", module.Name)
		}
		deleteFailureConf(spec)
		spec = misc.MergeMaps(spec, strategy)
	}
	// ------------------------------------------------ Apply global and from package patch
	var err error
	spec, err = Merge(spec, configuration.GetSpecPatch())
	if err != nil {
		return nil, fmt.Errorf("unable to merge config.specPatch on module '%s': %w", module.Name, err)
	}
	spec = misc.MergeMaps(spec, specPatch)

	var override *kv1alpha1.ModuleOverrideSpec = nil
	// ------------------------------------------------ Handle module override
	if release.Spec.ModuleOverrides != nil {
		for idx, ovr := range release.Spec.ModuleOverrides {
			if ovr.Module == module.Name {
				if override == nil {
					override = &release.Spec.ModuleOverrides[idx]
				} else {
					return nil, fmt.Errorf("%w: override for module '%s' defined twice", errSpecPatchInvalid, module.Name)
				}
			}
		}
	}
	if override != nil {
		if override.OnFailureStrategy != "" {
			onFailureStrategy := configuration.GetOnFailureStrategy(override.OnFailureStrategy)
			if onFailureStrategy == nil {
				return nil, fmt.Errorf("onFailureStrategyByModule: '%s' not found for module '%s'", override.OnFailureStrategy, module.Name)
			}
			deleteFailureConf(spec)
			spec = misc.MergeMaps(spec, onFailureStrategy)
		}
		// ------------------------- And handle generic specPatchByModule
		if override.SpecPatch != nil {
			var err error
			spec, err = Merge(spec, override.SpecPatch)
			if err != nil {
				return nil, fmt.Errorf("%w: failed to merge spec patch for module '%s': %w", errSpecPatchInvalid, module.Name, err)
			}
		}
		if override.Timeout != nil && override.Timeout.Duration > 0 {
			spec["timeout"] = override.Timeout
		}
		if override.Interval != nil && override.Interval.Duration > 0 {
			spec["interval"] = override.Interval
		}
	}
	return spec, nil
}

var (
	errUndefinedField   = errors.New("a field that HelmRelease does not define")
	errWrongValue       = errors.New("a value of the wrong type or format")
	errSpecPatchInvalid = errors.New("invalid specPatch")
)

// decodeHelmReleaseSpec decodes spec into target, rejecting the fields that
// HelmRelease does not define. Its error is a category: the decoder message
// quotes the field or the value at fault.
func decodeHelmReleaseSpec(spec map[string]interface{}, target *fluxv2.HelmReleaseSpec) error {
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return errWrongValue
	}
	strict := json.NewDecoder(bytes.NewReader(specJSON))
	strict.DisallowUnknownFields()
	if strict.Decode(target) == nil {
		return nil
	}
	if json.Unmarshal(specJSON, &fluxv2.HelmReleaseSpec{}) == nil {
		return errUndefinedField
	}
	return errWrongValue
}

// retainedSpec returns a copy of existing that holds only what spec sets, the
// fields of spec resolved as encoding/json does. Decoding spec into it then
// gives, for the fields spec sets, what decoding spec into existing gives, and
// for the others what a new HelmRelease gets. spec.suspend stays as found when
// spec does not set it, as flux suspend sets it on the HelmRelease itself.
func retainedSpec(existing *fluxv2.HelmReleaseSpec, spec map[string]interface{}) *fluxv2.HelmReleaseSpec {
	if existing == nil || reflect.ValueOf(*existing).IsZero() {
		return &fluxv2.HelmReleaseSpec{}
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return &fluxv2.HelmReleaseSpec{}
	}
	decoder := json.NewDecoder(bytes.NewReader(specJSON))
	decoder.UseNumber()
	var tree interface{}
	if err := decoder.Decode(&tree); err != nil {
		return &fluxv2.HelmReleaseSpec{}
	}
	object, ok := tree.(map[string]interface{})
	if !ok {
		return &fluxv2.HelmReleaseSpec{}
	}
	kept := existing.DeepCopy()
	suspend := kept.Suspend
	keepSetFields(reflect.ValueOf(kept).Elem(), object)
	if !hasFieldKey(object, "suspend") {
		kept.Suspend = suspend
	}
	return kept
}

var jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()

func needsRecursiveRetention(v reflect.Value) bool {
	if v.CanAddr() && v.Addr().Type().Implements(jsonUnmarshaler) {
		return false
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return false
		}
		return needsRecursiveRetention(v.Elem())
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array:
		return true
	default:
		return false
	}
}

// keepSetFields zeroes, in v, what tree does not set, tree being the JSON that
// encoding/json decodes into v: a field or a map key that tree lacks. A value
// that decodes itself, and a value that tree sets to null or to a value of
// another kind, are kept whole. A list is kept element by element, as
// encoding/json decodes a list into the elements already there.
func keepSetFields(v reflect.Value, tree interface{}) {
	if v.CanAddr() && v.Addr().Type().Implements(jsonUnmarshaler) {
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			keepSetFields(v.Elem(), tree)
		}
	case reflect.Struct:
		object, ok := tree.(map[string]interface{})
		if !ok {
			return
		}
		for _, field := range jsonFields(v) {
			if field.value.IsZero() {
				continue
			}
			if !needsRecursiveRetention(field.value) {
				if !hasFieldKey(object, field.name) {
					field.value.SetZero()
				}
				continue
			}
			keys := fieldKeys(object, field.name)
			if len(keys) == 0 {
				field.value.SetZero()
				continue
			}
			merged := object[keys[0]]
			for _, key := range keys[1:] {
				merged = mergeUnionTree(merged, object[key])
			}
			keepSetFields(field.value, merged)
		}
	case reflect.Map:
		object, ok := tree.(map[string]interface{})
		if !ok || v.Type().Key().Kind() != reflect.String {
			return
		}
		for _, key := range v.MapKeys() {
			if _, set := object[key.String()]; !set {
				v.SetMapIndex(key, reflect.Value{})
			}
		}
	case reflect.Slice, reflect.Array:
		list, ok := tree.([]interface{})
		if !ok {
			return
		}
		for i := 0; i < min(v.Len(), len(list)); i++ {
			keepSetFields(v.Index(i), list[i])
		}
	}
}

// mergeUnionTree merges b into a in place so folding N case-colliding keys stays
// O(N) total work instead of cloning the accumulator on every key. Because the
// tree is freshly decoded inside retainedSpec, subtrees are never aliased.
func mergeUnionTree(a, b interface{}) interface{} {
	aObject, aIsObject := a.(map[string]interface{})
	bObject, bIsObject := b.(map[string]interface{})
	if aIsObject && bIsObject {
		if aObject == nil {
			return bObject
		}
		for key, value := range bObject {
			if former, ok := aObject[key]; ok {
				value = mergeUnionTree(former, value)
			}
			aObject[key] = value
		}
		return aObject
	}
	aList, aIsList := a.([]interface{})
	bList, bIsList := b.([]interface{})
	if aIsList && bIsList {
		common := min(len(aList), len(bList))
		for i := 0; i < common; i++ {
			aList[i] = mergeUnionTree(aList[i], bList[i])
		}
		if len(bList) > len(aList) {
			aList = append(aList, bList[len(aList):]...)
		}
		return aList
	}
	return nil
}

func hasFieldKey(object map[string]interface{}, name string) bool {
	if _, exact := object[name]; exact {
		return true
	}
	for key := range object {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

// fieldKeys returns the keys of object that encoding/json decodes into the
// field called name: that name, and the keys equal to it in another case.
func fieldKeys(object map[string]interface{}, name string) []string {
	keys := []string{}
	for key := range object {
		if strings.EqualFold(key, name) {
			keys = append(keys, key)
		}
	}
	return keys
}

type jsonField struct {
	name  string
	value reflect.Value
}

// jsonFields returns the fields of the struct v that encoding/json decodes,
// those of an embedded struct without a name promoted, unless a field of v has
// their name.
func jsonFields(v reflect.Value) []jsonField {
	var fields, promoted []jsonField
	for i := 0; i < v.NumField(); i++ {
		structField := v.Type().Field(i)
		tag := structField.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		value := v.Field(i)
		if structField.Anonymous && name == "" {
			embedded := value
			if embedded.Kind() == reflect.Pointer && !embedded.IsNil() {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct {
				promoted = append(promoted, jsonFields(embedded)...)
				continue
			}
		}
		if !structField.IsExported() {
			continue
		}
		if name == "" {
			name = structField.Name
		}
		fields = append(fields, jsonField{name: name, value: value})
	}
	for _, field := range promoted {
		if !slices.ContainsFunc(fields, func(f jsonField) bool { return f.name == field.name }) {
			fields = append(fields, field)
		}
	}
	return fields
}

func deleteFailureConf(spec map[string]interface{}) {
	install, ok := spec["install"].(map[string]interface{})
	if ok {
		_, ok := install["strategy"].(map[string]interface{})
		if ok {
			delete(install, "strategy")
		}
		_, ok = install["remediation"].(map[string]interface{})
		if ok {
			delete(install, "remediation")
		}
	}
	upgrade, ok := spec["upgrade"].(map[string]interface{})
	if ok {
		_, ok := upgrade["strategy"].(map[string]interface{})
		if ok {
			delete(upgrade, "strategy")
		}
		_, ok = upgrade["remediation"].(map[string]interface{})
		if ok {
			delete(upgrade, "remediation")
		}
	}
}

func (r *ReleaseReconciler) createHelmRelease(op *releaseOperation, rendered *kubopackage.Rendered, helmReleaseName string, module *kubopackage.Module) error {
	helmRelease := &fluxv2.HelmRelease{}
	helmRelease.SetName(helmReleaseName)
	helmRelease.SetNamespace(op.release.Namespace)
	err := PopulateHelmRelease(helmRelease, op.release, op.pckContainer, rendered, op.helmRepositoryName, module, op.helmReleaseNameByModuleName, r.opConfig(op), r.OCIRepositoryOptions.ExecutionIdentity)
	if err != nil {
		return fmt.Errorf("failed to populate HelmRelease '%s': %w", helmReleaseName, err)
	}
	err = ctrl.SetControllerReference(op.release, helmRelease, r.Scheme())
	if err != nil {
		return fmt.Errorf("unable to set HelmRelease '%s' owner reference: %w", helmReleaseName, err)
	}
	if err = r.Create(op.ctx, helmRelease); err != nil {
		return fmt.Errorf("error while creating HelmRelease '%s': %s", helmReleaseName, apiError(err))
	}
	return nil
}

func patchHelmRelease(r *ReleaseReconciler, op *releaseOperation, helmRelease *fluxv2.HelmRelease, rendered *kubopackage.Rendered, module *kubopackage.Module) (bool, error) {
	// Store original generation to detect changes
	originalGeneration := helmRelease.Generation

	// Create a deep copy for the patch operation
	patch := mergeFromWithUID(helmRelease)

	// Populate the HelmRelease with updated configuration
	err := PopulateHelmRelease(helmRelease, op.release, op.pckContainer, rendered, op.helmRepositoryName, module, op.helmReleaseNameByModuleName, r.opConfig(op), r.OCIRepositoryOptions.ExecutionIdentity)
	if err != nil {
		return false, fmt.Errorf("failed to populate HelmRelease '%s': %w", helmRelease.Name, err)
	}

	// Apply the patch
	err = r.Patch(op.ctx, helmRelease, patch)
	if err != nil {
		return false, fmt.Errorf("error while patching HelmRelease '%s': %s", helmRelease.Name, apiError(err))
	}

	// Check if the generation changed to determine if an update occurred
	return originalGeneration != helmRelease.Generation, nil
}

func BuildHelmReleaseName(releaseName, moduleName string) string {
	if moduleName == "noname" {
		return releaseName
	}
	return fmt.Sprintf(HelmReleaseNameFormat, releaseName, moduleName)
}

// TruncateFluxReleaseName bounds a Helm release name to Flux's 53-character
// HelmRelease.spec.releaseName limit while remaining DNS-1123 subdomain safe.
// Names up to 53 bytes are returned unchanged. Longer names keep up to the first
// 40 bytes with trailing dots and hyphens trimmed, followed by a dash and the
// first 12 hexadecimal digits of the SHA-256 of the full name.
func TruncateFluxReleaseName(name string) string {
	if len(name) <= 53 {
		return name
	}
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
	prefix := strings.TrimRight(name[:40], ".-")
	if prefix == "" {
		return "kcd-" + sum[:12]
	}
	return prefix + "-" + sum[:12]
}

func computeReadyHelmReleases(op *releaseOperation) (str string, allReady bool) {
	cnt := 0
	for _, releaseState := range op.helmReleaseStates {
		if releaseState.Ready == metav1.ConditionTrue {
			cnt++
		}
	}
	return fmt.Sprintf("%d/%d", cnt, len(op.helmReleaseStates)), cnt == len(op.helmReleaseStates)
}
