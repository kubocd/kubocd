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
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"strings"
	"testing"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var demoKey = types.NamespacedName{Namespace: "apps", Name: "demo"}

func demoRelease(t *testing.T, testbed *releaseTestbed) *kv1alpha1.Release {
	t.Helper()
	release := &kv1alpha1.Release{}
	if err := testbed.client.Get(context.Background(), demoKey, release); err != nil {
		t.Fatal(err)
	}
	return release
}

// settle reconciles the Release demo until a reconciliation leaves it as it
// was.
func settle(t *testing.T, testbed *releaseTestbed) {
	t.Helper()
	for range 10 {
		before := demoRelease(t, testbed).ResourceVersion
		testbed.reconcile(t)
		if demoRelease(t, testbed).ResourceVersion == before {
			return
		}
	}
	t.Fatalf("the Release still changes after 10 reconciliations")
}

// clearPrintProtected empties status.printProtected of the Release demo, and
// keeps the rest of its status.
func clearPrintProtected(t *testing.T, testbed *releaseTestbed) {
	t.Helper()
	release := demoRelease(t, testbed)
	release.Status.PrintProtected = ""
	if err := testbed.client.Status().Update(context.Background(), release); err != nil {
		t.Fatal(err)
	}
}

// withMissingContext makes the Release demo use a Context that does not exist.
func withMissingContext(t *testing.T) func(*ReleaseReconciler) {
	return func(r *ReleaseReconciler) {
		release := &kv1alpha1.Release{}
		if err := r.Get(context.Background(), demoKey, release); err != nil {
			t.Fatal(err)
		}
		release.Spec.Contexts = []kv1alpha1.NamespacedName{{Namespace: "apps", Name: "missing"}}
		if err := r.Update(context.Background(), release); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheProtectionOfAReleaseIsWrittenWhenItsPrintedFormChanges(t *testing.T) {
	unprotected := fmt.Sprintf(reconciledPackage, "replicaCount: 1")
	protected := strings.Replace(unprotected, "tag: 0.1.0\n", "tag: 0.1.0\nprotected: true\n", 1)
	cases := map[string]struct {
		manifest string
		options  []func(*ReleaseReconciler)
		phase    kv1alpha1.ReleasePhase
		want     string
	}{
		"package without protection":         {unprotected, nil, kv1alpha1.ReleasePhaseWaitHelmReleases, "-"},
		"protected package":                  {protected, nil, kv1alpha1.ReleasePhaseWaitHelmReleases, "X"},
		"error after the protection is read": {unprotected, []func(*ReleaseReconciler){withMissingContext(t)}, kv1alpha1.ReleasePhaseError, "-"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			testbed := newReleaseTestbed(t, c.manifest, "", "", c.options...)
			settle(t, testbed)
			if release := demoRelease(t, testbed); release.Status.Phase != c.phase || release.Status.PrintProtected != c.want {
				t.Fatalf("got the phase %q and printProtected %q once settled, want %q and %q", release.Status.Phase,
					release.Status.PrintProtected, c.phase, c.want)
			}
			clearPrintProtected(t, testbed)
			testbed.reconcile(t)
			if release := demoRelease(t, testbed); release.Status.Phase != c.phase || release.Status.PrintProtected != c.want {
				t.Fatalf("got the phase %q and printProtected %q, want %q and %q", release.Status.Phase,
					release.Status.PrintProtected, c.phase, c.want)
			}
		})
	}
}

func TestAProtectionWhoseStatusWriteFailedIsWrittenByTheNextReconciliation(t *testing.T) {
	testbed := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
	settle(t, testbed)
	clearPrintProtected(t, testbed)
	refused := 0
	testbed.reconciler.Client = interceptor.NewClient(testbed.client, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*kv1alpha1.Release); ok && refused == 0 {
				refused++
				return errors.New("the API server is not reachable")
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})
	testbed.reconcile(t)
	if got := demoRelease(t, testbed).Status.PrintProtected; refused != 1 || got != "" {
		t.Fatalf("got %d refused writes and printProtected %q, want the write refused and the marker still empty", refused, got)
	}
	testbed.reconcile(t)
	if got := demoRelease(t, testbed).Status.PrintProtected; got != "-" {
		t.Fatalf("got printProtected %q after the retry, want -", got)
	}
}

func TestStalePrintProtectedIsClearedAcrossGenerationChange(t *testing.T) {
	testbed := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
	// Reconcile initial generation to compute PrintProtected="-".
	changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Generation = 1 })
	gen1 := demoRelease(t, testbed).Generation
	settle(t, testbed)
	rel := demoRelease(t, testbed)
	if rel.Status.ObservedGeneration != gen1 || rel.Status.PrintProtected != "-" {
		t.Fatalf("gen %d status = (obs=%d, print=%q), want (%d, -)", gen1, rel.Status.ObservedGeneration, rel.Status.PrintProtected, gen1)
	}

	// Simulate spec update to next generation while OCIRepository is not ready yet (WAIT_OCI).
	oci := &sourcev1.OCIRepository{}
	ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
	if err := testbed.client.Get(context.Background(), ociKey, oci); err != nil {
		t.Fatal(err)
	}
	oci.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionUnknown, Reason: "Progressing", LastTransitionTime: metav1.Now()}}
	if err := testbed.client.Update(context.Background(), oci); err != nil {
		t.Fatal(err)
	}
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		r.Generation = gen1 + 1
		r.Spec.Package.Tag = "0.2.0"
	})
	gen2 := demoRelease(t, testbed).Generation
	if gen2 <= gen1 {
		t.Fatalf("expected generation to advance past %d, got %d", gen1, gen2)
	}

	testbed.reconcile(t)
	rel = demoRelease(t, testbed)
	if rel.Status.Phase != kv1alpha1.ReleasePhaseWaitOci {
		t.Fatalf("gen %d WAIT_OCI phase = %q, want WAIT_OCI", gen2, rel.Status.Phase)
	}
	if rel.Status.ObservedGeneration != gen2 || rel.Status.PrintProtected != "" {
		t.Fatalf("gen %d WAIT_OCI must clear stale PrintProtected: got obs=%d print=%q", gen2, rel.Status.ObservedGeneration, rel.Status.PrintProtected)
	}

	// Once OCIRepository becomes ready again, package protection is recomputed for generation 2.
	if err := testbed.client.Get(context.Background(), ociKey, oci); err != nil {
		t.Fatal(err)
	}
	oci.Status.ObservedGeneration = oci.Generation
	oci.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: oci.Generation, Reason: "Succeeded", LastTransitionTime: metav1.Now()}}
	if err := testbed.client.Update(context.Background(), oci); err != nil {
		t.Fatal(err)
	}
	testbed.reconcile(t)
	rel = demoRelease(t, testbed)
	if rel.Status.ObservedGeneration != gen2 || rel.Status.PrintProtected != "-" {
		t.Fatalf("gen %d ready status = (obs=%d, print=%q), want (%d, -)", gen2, rel.Status.ObservedGeneration, rel.Status.PrintProtected, gen2)
	}
}

func TestSuspendedReleasePreservesHelmReleaseStatusWithoutSteadyStateRewrites(t *testing.T) {
	testbed := newReleaseTestbed(t, fmt.Sprintf(afterRenderPackage, "", ""), "", afterRenderContext,
		withObjects(t, readyHelmRelease()))
	settle(t, testbed)
	readyRel := demoRelease(t, testbed)
	if readyRel.Status.Phase != kv1alpha1.ReleasePhaseReady || readyRel.Status.ReadyReleases != "1/1" ||
		readyRel.Status.HelmReleaseStates["main"].Ready != metav1.ConditionTrue {
		t.Fatalf("unexpected READY status before suspend: phase=%q ready=%q states=%+v",
			readyRel.Status.Phase, readyRel.Status.ReadyReleases, readyRel.Status.HelmReleaseStates)
	}

	statusUpdates := 0
	testbed.reconciler.Client = interceptor.NewClient(testbed.client, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*kv1alpha1.Release); ok && subResourceName == "status" {
				statusUpdates++
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Spec.Suspended = true })
	testbed.reconcile(t)
	suspended := demoRelease(t, testbed)
	if suspended.Status.Phase != kv1alpha1.ReleasePhaseSuspended {
		t.Fatalf("phase = %q, want SUSPENDED", suspended.Status.Phase)
	}
	if suspended.Status.ReadyReleases != "1/1" {
		t.Fatalf("suspended Release wiped readyReleases: got %q, want 1/1", suspended.Status.ReadyReleases)
	}
	if suspended.Status.HelmReleaseStates["main"].Ready != metav1.ConditionTrue {
		t.Fatalf("suspended Release wiped helmReleaseStates: got %+v", suspended.Status.HelmReleaseStates)
	}
	if statusUpdates != 1 {
		t.Fatalf("transition to SUSPENDED wrote status %d times, want 1", statusUpdates)
	}

	// Steady-state reconciles while suspended must perform zero status writes.
	for range 3 {
		testbed.reconcile(t)
	}
	if statusUpdates != 1 {
		t.Fatalf("steady-state suspended reconciles performed %d status writes, want 1 total", statusUpdates)
	}
}
