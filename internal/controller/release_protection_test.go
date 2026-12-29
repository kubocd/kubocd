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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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

func TestProtectionClearsOnFloatingTagRevisionChangeAndRedirectRetarget(t *testing.T) {
	t.Run("floating-tag OCI revision change clears stale PrintProtected and ProtectedGeneration before WAIT_REPO", func(t *testing.T) {
		testbed := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
		changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Generation = 1 })
		gen := demoRelease(t, testbed).Generation
		settle(t, testbed)
		rel := demoRelease(t, testbed)
		if rel.Status.PrintProtected != "-" || rel.Status.ProtectedGeneration != gen || rel.Status.ProtectedRevision == "" {
			t.Fatalf("initial protection status unexpected: print=%q protGen=%d (want %d) protRev=%q",
				rel.Status.PrintProtected, rel.Status.ProtectedGeneration, gen, rel.Status.ProtectedRevision)
		}

		// Simulate floating tag resolving to a new OCI revision without bumping Release.Generation,
		// while HelmRepository is not ready yet (or staging fails).
		ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
		oci := &sourcev1.OCIRepository{}
		if err := testbed.client.Get(context.Background(), ociKey, oci); err != nil {
			t.Fatal(err)
		}
		newRev := "0.1.0@sha256:" + strings.Repeat("b", 64)
		oci.Status.Artifact.Revision = newRev
		if err := testbed.client.Update(context.Background(), oci); err != nil {
			t.Fatal(err)
		}
		// Force staging failure on the new revision (empty fetch URL / unreachable artifact) -> ERROR.
		oci.Status.Artifact.URL = "http://127.0.0.1:1/unreachable.tgz"
		if err := testbed.client.Update(context.Background(), oci); err != nil {
			t.Fatal(err)
		}

		testbed.reconcile(t)
		rel = demoRelease(t, testbed)
		if rel.Status.PrintProtected != "" || rel.Status.ProtectedGeneration != 0 || rel.Status.ProtectedRevision != "" {
			t.Fatalf("floating-tag revision change must clear stale protection: print=%q protGen=%d protRev=%q",
				rel.Status.PrintProtected, rel.Status.ProtectedGeneration, rel.Status.ProtectedRevision)
		}
	})

	t.Run("packageRedirect retarget without generation bump clears stale PrintProtected before WAIT_OCI", func(t *testing.T) {
		testbed := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
		changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Generation = 1 })
		gen := demoRelease(t, testbed).Generation
		settle(t, testbed)
		rel := demoRelease(t, testbed)
		if rel.Status.PrintProtected != "-" || rel.Status.ProtectedGeneration != gen {
			t.Fatalf("initial protection status unexpected: print=%q protGen=%d (want %d)", rel.Status.PrintProtected, rel.Status.ProtectedGeneration, gen)
		}

		// Add a packageRedirect matching the Release's repository without changing Release.Generation.
		if err := testbed.reconciler.ConfigStore.AddConfigs(&kv1alpha1.ConfigList{
			Items: []kv1alpha1.Config{{
				ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
				Spec: kv1alpha1.ConfigSpec{
					PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
						OldPrefix: rel.Spec.Package.Repository,
						NewPrefix: "mirror.internal/pkgs/demo",
						Interval:  kv1alpha1.NewDuration(5 * time.Minute),
					}},
				},
			}},
		}, "kubocd"); err != nil {
			t.Fatal(err)
		}

		// Make OCIRepository unready after patch (mimicking real Flux where spec change bumps generation).
		ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
		testbed.reconciler.Client = interceptor.NewClient(testbed.client, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if oci, ok := obj.(*sourcev1.OCIRepository); ok && client.ObjectKeyFromObject(oci) == ociKey {
					oci.Generation++
					return c.Update(ctx, oci)
				}
				return nil
			},
		})

		testbed.reconcile(t)
		rel = demoRelease(t, testbed)
		if rel.Status.Phase != kv1alpha1.ReleasePhaseWaitOci {
			t.Fatalf("phase = %q, want WAIT_OCI after redirect retarget", rel.Status.Phase)
		}
		if rel.Status.PrintProtected != "" || rel.Status.ProtectedGeneration != 0 || rel.Status.ProtectedRevision != "" {
			t.Fatalf("redirect retarget must clear stale protection: print=%q protGen=%d protRev=%q",
				rel.Status.PrintProtected, rel.Status.ProtectedGeneration, rel.Status.ProtectedRevision)
		}
	})
}

func TestRedirectRetargetAbortsBeforeOCIRepositoryPatchIfProtectionClearFails(t *testing.T) {
	testbed := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
	changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Generation = 1 })
	settle(t, testbed)

	if err := testbed.reconciler.ConfigStore.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
			Spec: kv1alpha1.ConfigSpec{
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
					OldPrefix: demoRelease(t, testbed).Spec.Package.Repository,
					NewPrefix: "mirror.internal/pkgs/demo",
					Interval:  kv1alpha1.NewDuration(5 * time.Minute),
				}},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}

	ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
	ociPatched := false
	failStatus := true
	printProtectedAtPatch := "unset"
	testbed.reconciler.Client = interceptor.NewClient(testbed.client, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object,
			opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*kv1alpha1.Release); ok && subResourceName == "status" && failStatus {
				return errors.New("simulated status conflict")
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if oci, ok := obj.(*sourcev1.OCIRepository); ok && client.ObjectKeyFromObject(oci) == ociKey {
				ociPatched = true
				printProtectedAtPatch = demoRelease(t, testbed).Status.PrintProtected
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				oci.Generation++
				return c.Update(ctx, oci)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	got := testbed.reconcile(t)
	if got.err == nil {
		t.Fatal("expected retryable error when clearing stale protection fails")
	}
	if ociPatched {
		t.Fatal("OCIRepository must not be retargeted while stale protection failed to clear in etcd")
	}
	failStatus = false
	testbed.reconcile(t)
	if !ociPatched {
		t.Fatal("expected OCIRepository to be patched once stale protection cleared durably")
	}
	if printProtectedAtPatch != "" {
		t.Fatalf("stale PrintProtected %q was still stored in etcd when OCIRepository was patched", printProtectedAtPatch)
	}
	if rel := demoRelease(t, testbed); rel.Status.Phase != kv1alpha1.ReleasePhaseWaitOci ||
		rel.Status.PrintProtected != "" || rel.Status.ProtectedGeneration != 0 {
		t.Fatalf("stale protection survived retry: phase=%q print=%q protGen=%d",
			rel.Status.Phase, rel.Status.PrintProtected, rel.Status.ProtectedGeneration)
	}
}

func TestSuspendedReleasePreservesHelmRepositoryAfterPodRestartWipesEmptyDir(t *testing.T) {
	testbed := newReleaseTestbed(t, fmt.Sprintf(afterRenderPackage, "", ""), "", afterRenderContext,
		withObjects(t, readyHelmRelease()))
	settle(t, testbed)
	hrKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(HelmRepositoryNameFormat, "demo")}
	beforeHR := &sourcev1.HelmRepository{}
	if err := testbed.client.Get(context.Background(), hrKey, beforeHR); err != nil {
		t.Fatal(err)
	}
	origURL := beforeHR.Spec.URL
	origRev := beforeHR.Annotations[packageRevisionAnnotation]
	if origRev == "" {
		t.Fatal("expected durable package-revision annotation on HelmRepository")
	}

	// Suspend the Release, then wipe emptyDir metadata (served-revision.txt) to simulate a controller Pod restart.
	changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Spec.Suspended = true })
	testbed.reconcile(t)
	servedFile := filepath.Join(testbed.reconciler.ServerRoot, "meta", "apps", "demo", "served-revision.txt")
	if err := os.Remove(servedFile); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	// Advance floating OCI revision while suspended (without touching served-revision.txt).
	newRev := "0.1.0@sha256:" + strings.Repeat("c", 64)
	metaFolder := filepath.Join(testbed.reconciler.ServerRoot, "meta", "apps", "demo")
	op := &releaseOperation{
		ctx:                context.Background(),
		release:            demoRelease(t, testbed),
		helmRepositoryName: hrKey.Name,
	}
	servedRev, err := testbed.reconciler.activeServedRevision(op, metaFolder)
	if err != nil || servedRev != origRev || servedRev == newRev {
		t.Fatalf("activeServedRevision after Pod restart = (%q, %v), want %q (different from %q)", servedRev, err, origRev, newRev)
	}
	afterHR := &sourcev1.HelmRepository{}
	if err := testbed.client.Get(context.Background(), hrKey, afterHR); err != nil {
		t.Fatal(err)
	}
	if afterHR.Spec.URL != origURL {
		t.Fatalf("HelmRepository URL changed unexpectedly: got %q, want %q", afterHR.Spec.URL, origURL)
	}
}

func TestClearStaleProtectionReadsLiveAPIReaderWhenInformerCacheIsStale(t *testing.T) {
	testbed := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
	changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Generation = 1 })
	settle(t, testbed)

	// Capture a stale Release snapshot where PrintProtected/ProtectedGeneration were not yet populated,
	// while etcd (testbed.client / APIReader) holds PrintProtected="-" and ProtectedGeneration=1.
	live := demoRelease(t, testbed)
	if live.Status.PrintProtected != "-" || live.Status.ProtectedGeneration != live.Generation {
		t.Fatalf("unexpected settled live status: %+v", live.Status)
	}
	stale := live.DeepCopy()
	stale.Status.PrintProtected = ""
	stale.Status.ProtectedGeneration = 0
	stale.Status.ProtectedRevision = ""

	if err := testbed.reconciler.ConfigStore.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
			Spec: kv1alpha1.ConfigSpec{
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
					OldPrefix: live.Spec.Package.Repository,
					NewPrefix: "mirror.internal/pkgs/demo",
					Interval:  kv1alpha1.NewDuration(5 * time.Minute),
				}},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}

	ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
	printProtectedAtPatch := "unset"
	servedStaleOnce := false
	testbed.reconciler.APIReader = testbed.client
	testbed.reconciler.Client = interceptor.NewClient(testbed.client, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if rel, ok := obj.(*kv1alpha1.Release); ok && key == demoKey && !servedStaleOnce {
				servedStaleOnce = true
				stale.DeepCopyInto(rel)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if oci, ok := obj.(*sourcev1.OCIRepository); ok && client.ObjectKeyFromObject(oci) == ociKey {
				printProtectedAtPatch = demoRelease(t, testbed).Status.PrintProtected
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				oci.Generation++
				return c.Update(ctx, oci)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	testbed.reconcile(t)
	if !servedStaleOnce {
		t.Fatal("expected reconciler to receive the simulated stale cached Release")
	}
	if printProtectedAtPatch != "" {
		t.Fatalf("live etcd still held PrintProtected=%q when OCIRepository was retargeted", printProtectedAtPatch)
	}
	after := demoRelease(t, testbed)
	if after.Status.PrintProtected != "" || after.Status.ProtectedGeneration != 0 || after.Status.ProtectedRevision != "" {
		t.Fatalf("expected stale protection cleared in etcd via APIReader, got print=%q protGen=%d protRev=%q",
			after.Status.PrintProtected, after.Status.ProtectedGeneration, after.Status.ProtectedRevision)
	}

	t.Run("aborts before mutating OCIRepository on live UID, Generation, or DeletionTimestamp mismatch", func(t *testing.T) {
		now := metav1.Now()
		cases := []struct {
			name   string
			mutate func(*kv1alpha1.Release)
		}{
			{"uid mismatch", func(r *kv1alpha1.Release) { r.UID = "recreated-uid" }},
			{"generation mismatch", func(r *kv1alpha1.Release) { r.Generation++ }},
			{"deleting release", func(r *kv1alpha1.Release) { r.DeletionTimestamp = &now }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tb := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
				base := demoRelease(t, tb)
				staleCopy := base.DeepCopy()
				staleCopy.Status.PrintProtected = ""
				staleCopy.Status.ProtectedGeneration = 0
				staleCopy.Status.ProtectedRevision = ""
				tb.reconciler.APIReader = interceptor.NewClient(tb.client, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if rel, ok := obj.(*kv1alpha1.Release); ok && key == demoKey {
							tc.mutate(rel)
						}
						return nil
					},
				})
				err := tb.reconciler.clearStaleProtectionBeforeSourceChange(&releaseOperation{
					ctx:     context.Background(),
					release: staleCopy,
				})
				if err == nil || !strings.Contains(err.Error(), "release changed while checking protection status") {
					t.Fatalf("expected mismatch abort error, got %v", err)
				}
			})
		}
	})
}

func TestRedirectInsecureFlipClearsStaleProtection(t *testing.T) {
	t.Run("flipping redirect insecure flag on portless target clears stale protection before patch", func(t *testing.T) {
		tb := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
		changeRelease(t, tb, func(r *kv1alpha1.Release) { r.Generation = 1 })
		settle(t, tb)
		rel := demoRelease(t, tb)
		if rel.Status.PrintProtected != "-" {
			t.Fatalf("expected settled PrintProtected='-', got %q", rel.Status.PrintProtected)
		}
		if err := tb.reconciler.ConfigStore.AddConfigs(&kv1alpha1.ConfigList{
			Items: []kv1alpha1.Config{{
				ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
				Spec: kv1alpha1.ConfigSpec{
					PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
						OldPrefix: rel.Spec.Package.Repository,
						NewPrefix: rel.Spec.Package.Repository,
						OciAddOn:  kv1alpha1.OciAddOn{Insecure: true},
						Interval:  kv1alpha1.NewDuration(5 * time.Minute),
					}},
				},
			}},
		}, "kubocd"); err != nil {
			t.Fatal(err)
		}
		ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
		printAtPatch := "unset"
		tb.reconciler.Client = interceptor.NewClient(tb.client, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if oci, ok := obj.(*sourcev1.OCIRepository); ok && client.ObjectKeyFromObject(oci) == ociKey {
					printAtPatch = demoRelease(t, tb).Status.PrintProtected
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					oci.Generation++
					return c.Update(ctx, oci)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		tb.reconcile(t)
		if printAtPatch != "" {
			t.Fatalf("stale PrintProtected %q remained in etcd when insecure flipped on portless target", printAtPatch)
		}
	})

	t.Run("flipping redirect insecure true to false via early sanitization clears stale protection before patch", func(t *testing.T) {
		tb := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "", "")
		changeRelease(t, tb, func(r *kv1alpha1.Release) { r.Generation = 1 })
		rel := demoRelease(t, tb)
		if err := tb.reconciler.ConfigStore.AddConfigs(&kv1alpha1.ConfigList{
			Items: []kv1alpha1.Config{{
				ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
				Spec: kv1alpha1.ConfigSpec{
					PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
						OldPrefix: rel.Spec.Package.Repository,
						NewPrefix: rel.Spec.Package.Repository,
						OciAddOn:  kv1alpha1.OciAddOn{Insecure: true},
						Interval:  kv1alpha1.NewDuration(5 * time.Minute),
					}},
				},
			}},
		}, "kubocd"); err != nil {
			t.Fatal(err)
		}
		settle(t, tb)
		if got := demoRelease(t, tb).Status.PrintProtected; got != "-" {
			t.Fatalf("expected settled insecure PrintProtected='-', got %q", got)
		}
		// Flip Insecure true -> false on the same portless redirect target without changing Release.Generation.
		if err := tb.reconciler.ConfigStore.AddConfigs(&kv1alpha1.ConfigList{
			Items: []kv1alpha1.Config{{
				ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
				Spec: kv1alpha1.ConfigSpec{
					PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
						OldPrefix: rel.Spec.Package.Repository,
						NewPrefix: rel.Spec.Package.Repository,
						OciAddOn:  kv1alpha1.OciAddOn{Insecure: false},
						Interval:  kv1alpha1.NewDuration(5 * time.Minute),
					}},
				},
			}},
		}, "kubocd"); err != nil {
			t.Fatal(err)
		}
		ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
		patchCount := 0
		var staleSeen []string
		tb.reconciler.Client = interceptor.NewClient(tb.client, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if oci, ok := obj.(*sourcev1.OCIRepository); ok && client.ObjectKeyFromObject(oci) == ociKey {
					patchCount++
					if pp := demoRelease(t, tb).Status.PrintProtected; pp != "" {
						staleSeen = append(staleSeen, pp)
					}
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					oci.Generation++
					return c.Update(ctx, oci)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		tb.reconcile(t)
		if patchCount == 0 {
			t.Fatal("expected at least one OCIRepository patch when flipping insecure true -> false")
		}
		if len(staleSeen) > 0 {
			t.Fatalf("stale PrintProtected %v remained in etcd during OCIRepository patch(es)", staleSeen)
		}
	})
}

func TestSuspendedReleaseDoesNotMutateOwnedClaimsOrExitSuspended(t *testing.T) {
	bed := newReleaseTestbed(t, claimPackage, `{"db": {"provisioner": "postgresql", "requirements": {"dbName": "hive"}}}`, "", withConnectionsGate)
	// First reconcile creates the owned Claim and enters WAIT_CLAIM.
	bed.reconcile(t)
	claimKey := types.NamespacedName{Namespace: "apps", Name: "demo-db"}
	before := &kv1alpha1.Claim{}
	if err := bed.client.Get(context.Background(), claimKey, before); err != nil {
		t.Fatalf("expected owned Claim before suspend: %v", err)
	}

	// Suspend the Release and stage conflicting claim target + requirements edits plus a second claim.
	changeRelease(t, bed, func(r *kv1alpha1.Release) {
		r.Spec.Suspended = true
		r.Spec.Parameters = &apiextensionsv1.JSON{
			Raw: []byte(`{"db": {"provisioner": "mysql", "requirements": {"dbName": "other"}}, "examples": {"provisioner": "postgresql"}}`),
		}
	})
	claimMutated := false
	bed.reconciler.Client = interceptor.NewClient(bed.client, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*kv1alpha1.Claim); ok {
				claimMutated = true
			}
			return c.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*kv1alpha1.Claim); ok {
				claimMutated = true
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*kv1alpha1.Claim); ok {
				claimMutated = true
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	got := bed.reconcile(t)
	if got.err != nil {
		t.Fatalf("suspended reconcile failed: %v", got.err)
	}
	if claimMutated {
		t.Fatal("suspended Release created, patched, or deleted an owned Claim")
	}
	rel := demoRelease(t, bed)
	if rel.Status.Phase != kv1alpha1.ReleasePhaseSuspended {
		t.Fatalf("phase = %q, want SUSPENDED (must not exit into WAIT_CLAIM/WAIT_ICNX)", rel.Status.Phase)
	}
	if rel.Status.ProtectedGeneration != rel.Generation || rel.Status.PrintProtected != "-" {
		t.Fatalf("suspended Release must still record protection: print=%q protGen=%d gen=%d",
			rel.Status.PrintProtected, rel.Status.ProtectedGeneration, rel.Generation)
	}
	after := &kv1alpha1.Claim{}
	if err := bed.client.Get(context.Background(), claimKey, after); err != nil {
		t.Fatalf("existing owned Claim vanished during suspended reconcile: %v", err)
	}
	if after.Spec.Target.Provisioner != "postgresql" {
		t.Fatalf("existing Claim target changed while suspended: got %q, want postgresql", after.Spec.Target.Provisioner)
	}
}

func TestSuspendedReleasePreservesProtectionAndWorksOnFloatingTagMove(t *testing.T) {
	protectedPkg := strings.Replace(fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "tag: 0.1.0\n", "tag: 0.1.0\nprotected: true\n", 1)
	testbed := newReleaseTestbed(t, protectedPkg, "", "")
	changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Generation = 1 })
	settle(t, testbed)

	settled := demoRelease(t, testbed)
	origRev := settled.Status.ProtectedRevision
	if !settled.Status.Protected || settled.Status.PrintProtected != "X" || origRev == "" {
		t.Fatalf("unexpected settled protected status: %+v", settled.Status)
	}

	// Suspend the Release and settle in SUSPENDED phase.
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		r.Spec.Suspended = true
		r.Generation++
	})
	testbed.reconcile(t)
	suspendedGen := demoRelease(t, testbed).Generation
	if rel := demoRelease(t, testbed); rel.Status.Phase != kv1alpha1.ReleasePhaseSuspended ||
		rel.Status.PrintProtected != "X" || rel.Status.ProtectedGeneration != suspendedGen || rel.Status.ProtectedRevision != origRev {
		t.Fatalf("unexpected suspended status before tag move: phase=%q print=%q protGen=%d (want %d) protRev=%q",
			rel.Status.Phase, rel.Status.PrintProtected, rel.Status.ProtectedGeneration, suspendedGen, rel.Status.ProtectedRevision)
	}

	// Advance the floating OCI tag to a new digest (with unreachable URL so any fetch/stage attempt would error).
	newDigest := strings.Repeat("d", 64)
	newRev := "0.1.0@sha256:" + newDigest
	ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
	oci := &sourcev1.OCIRepository{}
	if err := testbed.client.Get(context.Background(), ociKey, oci); err != nil {
		t.Fatal(err)
	}
	oci.Status.Artifact.Revision = newRev
	oci.Status.Artifact.URL = "http://127.0.0.1:1/unserved-unprotected.tgz"
	if err := testbed.client.Update(context.Background(), oci); err != nil {
		t.Fatal(err)
	}

	metaFolder := filepath.Join(testbed.reconciler.ServerRoot, "meta", "apps", "demo")
	origManifestBefore, err := os.ReadFile(filepath.Join(metaFolder, "original.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	// Reconcile both with served-revision.txt present and after wiping served-revision.txt (Pod restart).
	for _, step := range []string{"with_served_file", "after_emptydir_wipe"} {
		if step == "after_emptydir_wipe" {
			if err := os.Remove(filepath.Join(metaFolder, servedRevisionFileName)); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		got := testbed.reconcile(t)
		if got.err != nil {
			t.Fatalf("%s: reconcile returned unexpected error: %v", step, got.err)
		}
		rel := demoRelease(t, testbed)
		if rel.Status.Phase != kv1alpha1.ReleasePhaseSuspended ||
			!rel.Status.Protected || rel.Status.PrintProtected != "X" ||
			rel.Status.ProtectedGeneration != suspendedGen || rel.Status.ProtectedRevision != origRev {
			t.Fatalf("%s: floating tag move while suspended altered frozen status: phase=%q prot=%t print=%q protGen=%d protRev=%q",
				step, rel.Status.Phase, rel.Status.Protected, rel.Status.PrintProtected, rel.Status.ProtectedGeneration, rel.Status.ProtectedRevision)
		}
		if _, err := os.Stat(filepath.Join(testbed.reconciler.ServerRoot, "hr", "apps", "demo", newDigest)); !os.IsNotExist(err) {
			t.Fatalf("%s: unserved floating-tag digest directory must not be published in /works", step)
		}
		origManifestAfter, err := os.ReadFile(filepath.Join(metaFolder, "original.yaml"))
		if err != nil || string(origManifestAfter) != string(origManifestBefore) {
			t.Fatalf("%s: metaFolder/original.yaml changed while suspended", step)
		}
	}

	// Explicit spec.protected: false override while suspended updates status for the new generation.
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		f := false
		r.Spec.Protected = &f
		r.Generation++
	})
	overrideGen := demoRelease(t, testbed).Generation
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("reconcile after explicit spec.protected=false failed: %v", got.err)
	}
	rel := demoRelease(t, testbed)
	if rel.Status.Phase != kv1alpha1.ReleasePhaseSuspended ||
		rel.Status.Protected || rel.Status.PrintProtected != "-" ||
		rel.Status.ProtectedGeneration != overrideGen || rel.Status.ProtectedRevision != origRev {
		t.Fatalf("explicit spec.protected=false while suspended did not update cleanly: phase=%q prot=%t print=%q protGen=%d (want %d) protRev=%q",
			rel.Status.Phase, rel.Status.Protected, rel.Status.PrintProtected, rel.Status.ProtectedGeneration, overrideGen, rel.Status.ProtectedRevision)
	}
}

func TestSuspendedProtectedReleaseOverrideRemovalAndRestartAfterTagMove(t *testing.T) {
	protectedPkg := strings.Replace(fmt.Sprintf(reconciledPackage, "replicaCount: 1"), "tag: 0.1.0\n", "tag: 0.1.0\nprotected: true\n", 1)
	testbed := newReleaseTestbed(t, protectedPkg, "", "")
	changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Generation = 1 })
	settle(t, testbed)
	origRev := demoRelease(t, testbed).Status.ProtectedRevision

	// Suspend with explicit spec.protected=false after moving the floating OCI tag.
	ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
	oci := &sourcev1.OCIRepository{}
	if err := testbed.client.Get(context.Background(), ociKey, oci); err != nil {
		t.Fatal(err)
	}
	oci.Status.Artifact.Revision = "0.1.0@sha256:" + strings.Repeat("d", 64)
	oci.Status.Artifact.URL = "http://127.0.0.1:1/unserved-unprotected.tgz"
	if err := testbed.client.Update(context.Background(), oci); err != nil {
		t.Fatal(err)
	}
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		f := false
		r.Spec.Suspended = true
		r.Spec.Protected = &f
		r.Generation++
	})
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("reconcile setting suspended + spec.protected=false failed: %v", got.err)
	}

	// Removing spec.protected (false -> nil) while suspended after floating-tag move must
	// re-read original.yaml for the served revision and restore protected ("X"), never leaving "-".
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		r.Spec.Protected = nil
		r.Generation++
	})
	restoredGen := demoRelease(t, testbed).Generation
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("reconcile after removing spec.protected override failed: %v", got.err)
	}
	rel := demoRelease(t, testbed)
	if rel.Status.Phase != kv1alpha1.ReleasePhaseSuspended ||
		!rel.Status.Protected || rel.Status.PrintProtected != "X" ||
		rel.Status.ProtectedGeneration != restoredGen || rel.Status.ProtectedRevision != origRev {
		t.Fatalf("removing spec.protected override while suspended must restore served package protection X: phase=%q prot=%t print=%q protGen=%d (want %d) protRev=%q",
			rel.Status.Phase, rel.Status.Protected, rel.Status.PrintProtected, rel.Status.ProtectedGeneration, restoredGen, rel.Status.ProtectedRevision)
	}

	// After an emptyDir wipe (Pod restart) and a spec edit while suspended on protected ("X"),
	// fail-safe protection ("X") remains preserved for the new generation.
	metaFolder := filepath.Join(testbed.reconciler.ServerRoot, "meta", "apps", "demo")
	if err := os.RemoveAll(metaFolder); err != nil {
		t.Fatal(err)
	}
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		r.Spec.Description = "edited after restart"
		r.Generation++
	})
	postRestartGen := demoRelease(t, testbed).Generation
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("reconcile after restart + spec edit failed: %v", got.err)
	}
	rel = demoRelease(t, testbed)
	if rel.Status.Phase != kv1alpha1.ReleasePhaseSuspended ||
		!rel.Status.Protected || rel.Status.PrintProtected != "X" ||
		rel.Status.ProtectedGeneration != postRestartGen || rel.Status.ProtectedRevision != origRev {
		t.Fatalf("protected suspended Release after emptyDir wipe + spec edit lost X: phase=%q prot=%t print=%q protGen=%d (want %d) protRev=%q",
			rel.Status.Phase, rel.Status.Protected, rel.Status.PrintProtected, rel.Status.ProtectedGeneration, postRestartGen, rel.Status.ProtectedRevision)
	}

	// Conversely, if spec.protected=false was set and then removed (false -> nil) AFTER emptyDir wipe,
	// fail closed (PrintProtected == "") so package protection=true can never be bypassed.
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		f := false
		r.Spec.Protected = &f
		r.Generation++
	})
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("reconcile setting spec.protected=false after wipe failed: %v", got.err)
	}
	changeRelease(t, testbed, func(r *kv1alpha1.Release) {
		r.Spec.Protected = nil
		r.Generation++
	})
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("reconcile clearing spec.protected after wipe failed: %v", got.err)
	}
	rel = demoRelease(t, testbed)
	if rel.Status.PrintProtected != "" || rel.Status.ProtectedGeneration != 0 {
		t.Fatalf("clearing spec.protected=false after emptyDir wipe must fail closed (empty PrintProtected), got print=%q protGen=%d",
			rel.Status.PrintProtected, rel.Status.ProtectedGeneration)
	}
}

func TestSuspendedUnprotectedReleaseKeepsPrintProtectedAcrossSpecEditAfterTagMove(t *testing.T) {
	unprotectedPkg := fmt.Sprintf(reconciledPackage, "replicaCount: 1")
	testbed := newReleaseTestbed(t, unprotectedPkg, "", "")
	changeRelease(t, testbed, func(r *kv1alpha1.Release) { r.Generation = 1 })
	settle(t, testbed)

	settled := demoRelease(t, testbed)
	origRev := settled.Status.ProtectedRevision
	if settled.Status.Protected || settled.Status.PrintProtected != "-" || origRev == "" {
		t.Fatalf("unexpected settled unprotected status: %+v", settled.Status)
	}

	// Advance floating OCI tag BEFORE suspending, then suspend (generation 2) and edit description (generation 3).
	newRev := "0.1.0@sha256:" + strings.Repeat("e", 64)
	ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
	oci := &sourcev1.OCIRepository{}
	if err := testbed.client.Get(context.Background(), ociKey, oci); err != nil {
		t.Fatal(err)
	}
	oci.Status.Artifact.Revision = newRev
	oci.Status.Artifact.URL = "http://127.0.0.1:1/unserved.tgz"
	if err := testbed.client.Update(context.Background(), oci); err != nil {
		t.Fatal(err)
	}

	for _, desc := range []string{"suspended after tag move", "edited while suspended"} {
		changeRelease(t, testbed, func(r *kv1alpha1.Release) {
			r.Spec.Suspended = true
			r.Spec.Description = desc
			r.Generation++
		})
		gen := demoRelease(t, testbed).Generation
		if got := testbed.reconcile(t); got.err != nil {
			t.Fatalf("%s: reconcile failed: %v", desc, got.err)
		}
		rel := demoRelease(t, testbed)
		if rel.Status.Phase != kv1alpha1.ReleasePhaseSuspended ||
			rel.Status.Protected || rel.Status.PrintProtected != "-" ||
			rel.Status.ProtectedGeneration != gen || rel.Status.ProtectedRevision != origRev {
			t.Fatalf("%s: unprotected suspended Release lost '-': phase=%q prot=%t print=%q protGen=%d (want %d) protRev=%q",
				desc, rel.Status.Phase, rel.Status.Protected, rel.Status.PrintProtected, rel.Status.ProtectedGeneration, gen, rel.Status.ProtectedRevision)
		}
	}
}
