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

//nolint:goconst // test inputs read better inline
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"slices"
	"strings"
	"testing"
	"time"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
)

// invalidDuration is the Duration decoded from the text given.
func invalidDuration(t *testing.T, text string) *kv1alpha1.Duration {
	t.Helper()
	d := &kv1alpha1.Duration{}
	raw, _ := json.Marshal(text)
	if err := json.Unmarshal(raw, d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestAnInvalidDurationIsReportedOnItsReleaseWithoutRetry(t *testing.T) {
	cases := map[string]struct {
		change func(*kv1alpha1.Release)
		want   string
	}{
		"package interval": {func(r *kv1alpha1.Release) { r.Spec.Package.Interval = *invalidDuration(t, "9999999h") },
			`spec.package.interval: "9999999h" is not a duration of at most about 2562047h, such as 90s or 2m30s`},
		"package timeout": {func(r *kv1alpha1.Release) { r.Spec.Package.Timeout = invalidDuration(t, "9999999999m") },
			`spec.package.timeout: "9999999999m" is not a duration`},
		"module timeout": {func(r *kv1alpha1.Release) {
			r.Spec.ModuleOverrides = []kv1alpha1.ModuleOverrideSpec{{Module: "main", Timeout: invalidDuration(t, "9999999h")}}
		}, `spec.moduleOverrides[0].timeout: "9999999h" is not a duration`},
		"module interval": {func(r *kv1alpha1.Release) {
			r.Spec.ModuleOverrides = []kv1alpha1.ModuleOverrideSpec{{Module: "main", Interval: invalidDuration(t, "garbage")}}
		}, `spec.moduleOverrides[0].interval: "garbage" is not a duration`},
		"negative module timeout": {func(r *kv1alpha1.Release) {
			r.Spec.ModuleOverrides = []kv1alpha1.ModuleOverrideSpec{{Module: "main", Timeout: invalidDuration(t, "-5m")}}
		}, `spec.moduleOverrides[0].timeout: "-5m0s" is a negative duration`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			testbed := newReleaseTestbed(t, fmt.Sprintf(afterRenderPackage, "", ""), "", "")
			changeRelease(t, testbed, c.change)
			got := testbed.reconcile(t)
			state := stateOf(t, testbed)
			if got.err != nil || got.result.RequeueAfter != 0 || state.phase != kv1alpha1.ReleasePhaseError || !strings.HasPrefix(got.status, c.want) {
				t.Fatalf("got the error %v, the result %+v, %s and the status %q, want ERROR %q without retry", got.err, got.result, state,
					got.status, c.want)
			}
			if state.ready == nil || state.ready.Status != metav1.ConditionFalse || state.ready.Reason != "Failed" ||
				state.ready.Message != got.status || state.observed != 1 {
				t.Fatalf("got %s, want Ready False for the generation 1", state)
			}
			if !slices.ContainsFunc(got.events, func(e string) bool { return strings.Contains(e, "InvalidDuration") }) {
				t.Fatalf("got the events %q, want the InvalidDuration one", got.events)
			}
			source := &sourcev1.OCIRepository{}
			if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "kcd-demo"}, source); err != nil {
				t.Fatal(err)
			}
			if source.Spec.URL != "" || source.Spec.Interval.Duration != 0 {
				t.Fatalf("got the OCIRepository spec %+v, want it untouched", source.Spec)
			}
			// The text the user wrote stays in the Release
			release := &kv1alpha1.Release{}
			if err := testbed.client.Get(context.Background(), demoKey, release); err != nil {
				t.Fatal(err)
			}
			if err := release.Spec.ValidateDurations(); err == nil || !strings.HasPrefix(err.Error(), c.want) {
				t.Fatalf("got %v, want the invalid duration kept", err)
			}
		})
	}
}

func TestARenderedDurationOutOfRangeIsReportedOnItsRelease(t *testing.T) {
	manifest := fmt.Sprintf(afterRenderPackage, "", `    timeout: "{{ .Context.timeout }}"`)
	got := reconcileRelease(t, manifest, "", `{"timeout":"9999999h"}`)
	want := "error on rendering: module 'main': could not render 'timeout' template: the rendered text is not a duration (such as 90s or 2m30s)"
	if got.status != want || got.err == nil || strings.Contains(got.err.Error(), "panic") {
		t.Fatalf("got the status %q and the error %v, want %q", got.status, got.err, want)
	}
}

func TestADurationOutOfRangeInASpecPatchIsReportedOnItsRelease(t *testing.T) {
	override := kv1alpha1.ModuleOverrideSpec{Module: "main", SpecPatch: &apiextensionsv1.JSON{Raw: []byte(`{"timeout":"9999999h"}`)}}
	got := reconcileRelease(t, fmt.Sprintf(afterRenderPackage, "", ""), "", "", withOverride(t, override))
	want := "failed to populate HelmRelease 'demo-main': failed to unmarshal spec into HelmRelease for module 'main': " +
		"the spec merged from the package, the configuration and the Release has a value of the wrong type or format"
	if got.status != want || got.err == nil {
		t.Fatalf("got the status %q and the error %v, want %q", got.status, got.err, want)
	}
}

func TestShortIntervalsAreClampedToMinReconcileIntervalAndNotFoundClearsRoles(t *testing.T) {
	testbed := newReleaseTestbed(t, fmt.Sprintf(afterRenderPackage, "", "    interval: 1ms"), "", "")
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		r.Spec.Package.Interval = kv1alpha1.NewDuration(1 * time.Millisecond)
		r.Spec.Roles = []string{"db-provider"}
		r.Spec.ModuleOverrides = []kv1alpha1.ModuleOverrideSpec{{
			Module:   "main",
			Interval: invalidDuration(t, "5ms"),
			SpecPatch: &apiextensionsv1.JSON{Raw: []byte(
				`{"interval":"2ms","install":{"strategy":{"name":"RetryOnFailure","retryInterval":"3ms"}},` +
					`"upgrade":{"strategy":{"name":"RetryOnFailure","retryInterval":"4ms"}}}`,
			)},
		}}
	})
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("reconcile failed: %v (status=%q)", got.err, got.status)
	}

	oci := &sourcev1.OCIRepository{}
	if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "kcd-demo"}, oci); err != nil {
		t.Fatal(err)
	}
	if oci.Spec.Interval.Duration != MinReconcileInterval {
		t.Fatalf("OCIRepository interval = %v, want %v", oci.Spec.Interval.Duration, MinReconcileInterval)
	}

	hrRepo := &sourcev1.HelmRepository{}
	if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "kcd-demo"}, hrRepo); err != nil {
		t.Fatal(err)
	}
	if hrRepo.Spec.Interval.Duration != MinReconcileInterval {
		t.Fatalf("HelmRepository interval = %v, want %v", hrRepo.Spec.Interval.Duration, MinReconcileInterval)
	}

	hr := getDemoMain(t, testbed)
	if hr.Spec.Interval.Duration != MinReconcileInterval {
		t.Fatalf("HelmRelease interval = %v, want %v", hr.Spec.Interval.Duration, MinReconcileInterval)
	}
	if hr.Spec.Chart == nil || hr.Spec.Chart.Spec.Interval == nil || hr.Spec.Chart.Spec.Interval.Duration != MinReconcileInterval {
		t.Fatalf("HelmRelease chart interval = %v, want %v", hr.Spec.Chart, MinReconcileInterval)
	}
	if hr.Spec.Install == nil || hr.Spec.Install.Strategy == nil || hr.Spec.Install.Strategy.RetryInterval == nil ||
		hr.Spec.Install.Strategy.RetryInterval.Duration != MinReconcileInterval {
		t.Fatalf("HelmRelease install retryInterval = %+v, want %v", hr.Spec.Install, MinReconcileInterval)
	}
	if hr.Spec.Upgrade == nil || hr.Spec.Upgrade.Strategy == nil || hr.Spec.Upgrade.Strategy.RetryInterval == nil ||
		hr.Spec.Upgrade.Strategy.RetryInterval.Duration != MinReconcileInterval {
		t.Fatalf("HelmRelease upgrade retryInterval = %+v, want %v", hr.Spec.Upgrade, MinReconcileInterval)
	}

	// Verify NotFound reconciliation unregisters stale role entries even if finalizer was force-removed,
	// and a Release never satisfies its own role dependency.
	rs := testbed.reconciler.RoleStore
	peerKey := types.NamespacedName{Namespace: demoKey.Namespace, Name: "peer-consumer"}
	rs.RegisterRelease(demoKey, []string{"db-provider"})
	if got := rs.MissingDependency(demoKey, []string{"db-provider"}); got != "db-provider" {
		t.Fatalf("expected Release not to satisfy its own role dependency, got missing=%q", got)
	}
	if got := rs.MissingDependency(peerKey, []string{"db-provider"}); got != "" {
		t.Fatalf("expected pre-registered role to satisfy peer dependency, got missing=%q", got)
	}
	rel := &kv1alpha1.Release{}
	if err := testbed.client.Get(context.Background(), demoKey, rel); err != nil {
		t.Fatal(err)
	}
	rel.Finalizers = nil
	if err := testbed.client.Update(context.Background(), rel); err != nil {
		t.Fatal(err)
	}
	if err := testbed.client.Delete(context.Background(), rel); err != nil {
		t.Fatal(err)
	}
	if _, err := testbed.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: demoKey}); err != nil {
		t.Fatalf("NotFound reconcile failed: %v", err)
	}
	if got := rs.MissingDependency(peerKey, []string{"db-provider"}); got != "db-provider" {
		t.Fatalf("expected NotFound reconciliation to unregister stale Release roles, got missing=%q", got)
	}
}

func TestZeroJSONDurationInheritsDefaultsInsteadOfClampingToMinimum(t *testing.T) {
	testbed := newReleaseTestbed(t, fmt.Sprintf(afterRenderPackage, "", "    interval: 15m\n    timeout: 6m"), "", "")
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		r.Spec.Package.Interval = *invalidDuration(t, "0s")
		r.Spec.ModuleOverrides = []kv1alpha1.ModuleOverrideSpec{{
			Module:   "main",
			Interval: invalidDuration(t, "0s"),
			Timeout:  invalidDuration(t, "0s"),
		}}
	})
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("reconcile with 0s JSON durations failed: %v (status=%q)", got.err, got.status)
	}

	wantPkgInterval := testbed.reconciler.ConfigStore.GetDefaultPackageInterval()
	if wantPkgInterval != 30*time.Minute {
		t.Fatalf("unexpected defaultPackageInterval %v, want 30m", wantPkgInterval)
	}
	oci := &sourcev1.OCIRepository{}
	if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "kcd-demo"}, oci); err != nil {
		t.Fatal(err)
	}
	if oci.Spec.Interval.Duration != wantPkgInterval {
		t.Fatalf("OCIRepository interval = %v, want default %v (not clamped 30s)", oci.Spec.Interval.Duration, wantPkgInterval)
	}

	hr := getDemoMain(t, testbed)
	if hr.Spec.Interval.Duration != 15*time.Minute {
		t.Fatalf("HelmRelease interval = %v, want inherited module interval 15m", hr.Spec.Interval.Duration)
	}
	if hr.Spec.Timeout == nil || hr.Spec.Timeout.Duration != 6*time.Minute {
		t.Fatalf("HelmRelease timeout = %v, want inherited module timeout 6m", hr.Spec.Timeout)
	}
}
