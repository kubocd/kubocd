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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"kubocd/internal/rolestore"
	"reflect"
	"strings"
	"testing"
	"time"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	verifyNonmatchingRedirect = "nonmatching redirect"
	verifyNoRedirect          = "no redirect"
	verifySourceRepository    = "origin.example/packages/demo"
	verifyMirrorRepository    = "mirror.example/cache/demo"
	verifySourceTag           = "1.2.3"
	verifyMirrorTag           = "4.5.6"
	verifyOperation           = "extract"
	verifyRollbackFailure     = "rollback did not restore redirect verification behavior"
	verifyTenantCA            = "tenant-ca"
	verifyTenantProxy         = "tenant-proxy"
	verifyDemoRepo            = "quay.io/kubocd/demo"
	verifyTag010              = "0.1.0"
	verifyApprovedGHCR        = "ghcr.io/approved/"
	verifyHoldFinalizer       = "test.kubocd.io/hold"
)

// verificationOf gives each source distinct verification keys and identities.
func verificationOf(name string) *sourcev1.OCIRepositoryVerification {
	return &sourcev1.OCIRepositoryVerification{
		Provider:          "cosign",
		SecretRef:         &fluxmeta.LocalObjectReference{Name: name + "-keys"},
		MatchOIDCIdentity: []sourcev1.OIDCIdentityMatch{{Issuer: "https://" + name + ".example", Subject: name + "-signer"}},
	}
}

// verificationAddons gives all addons nonzero values distinguishable by source.
func verificationAddons(name string) kv1alpha1.OciAddOn {
	ignore := name + "-ignored"
	return kv1alpha1.OciAddOn{
		Provider: "aws", SecretRef: &fluxmeta.LocalObjectReference{Name: name + "-pull"},
		Verify: verificationOf(name), ServiceAccountName: name + "-account",
		CertSecretRef:  &fluxmeta.LocalObjectReference{Name: name + "-cert"},
		ProxySecretRef: &fluxmeta.LocalObjectReference{Name: name + "-proxy"},
		Ignore:         &ignore, Insecure: true, Suspend: true,
	}
}

// verificationRelease is a Release whose package has distinctive addon values.
func verificationRelease() *kv1alpha1.Release {
	timeout := kv1alpha1.NewDuration(3 * time.Minute)
	return &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: "verify-demo", Namespace: "verify-apps", UID: types.UID("verify-release-uid")},
		Spec: kv1alpha1.ReleaseSpec{Package: kv1alpha1.PackageSourceSpec{
			Repository: verifySourceRepository, Tag: verifySourceTag, OciAddOn: verificationAddons("release"),
			Interval: kv1alpha1.NewDuration(7 * time.Minute), Timeout: &timeout,
		}},
	}
}

// verificationRedirect changes both the repository and the tag of the fixture package.
func verificationRedirect() *kv1alpha1.PackageRedirectSpec {
	return &kv1alpha1.PackageRedirectSpec{
		OldPrefix: verifySourceRepository + ":" + verifySourceTag,
		NewPrefix: verifyMirrorRepository + ":" + verifyMirrorTag,
	}
}

// expectedVerificationSpec describes the complete source spec required by a fixture.
func expectedVerificationSpec(repository, tag string, addon kv1alpha1.OciAddOn, interval metav1.Duration, timeout *metav1.Duration) sourcev1.OCIRepositorySpec {
	return sourcev1.OCIRepositorySpec{
		URL: "oci://" + repository, Reference: &sourcev1.OCIRepositoryRef{Tag: tag},
		Provider: addon.Provider, SecretRef: addon.SecretRef, Verify: addon.Verify,
		ServiceAccountName: addon.ServiceAccountName, CertSecretRef: addon.CertSecretRef, ProxySecretRef: addon.ProxySecretRef,
		Interval: interval, Timeout: timeout, Ignore: addon.Ignore, Insecure: addon.Insecure, Suspend: addon.Suspend,
		LayerSelector: &sourcev1.OCILayerSelector{MediaType: global.PackageContentMediaType, Operation: verifyOperation},
	}
}

// TestPopulateOciRepositoryVerifyPrecedence checks inheritance without changing the other redirect addons.
func TestPopulateOciRepositoryVerifyPrecedence(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		for _, releaseVerify := range []bool{false, true} {
			for _, redirectVerify := range []bool{false, true} {
				for _, variant := range []string{"zero addons", "configured addons", "addons only", verifyNoRedirect, verifyNonmatchingRedirect} {
					t.Run(fmt.Sprintf("%s/release=%t/redirect=%t/rollback=%t", variant, releaseVerify, redirectVerify, rollback), func(t *testing.T) {
						release := verificationRelease()
						if !releaseVerify {
							release.Spec.Package.Verify = nil
						}
						redirect := verificationRedirect()
						if variant == "configured addons" {
							redirect.OciAddOn = verificationAddons("redirect")
							redirect.Provider = "gcp"
							redirect.Interval = kv1alpha1.NewDuration(11 * time.Minute)
							redirect.Timeout = new(kv1alpha1.NewDuration(2 * time.Minute))
						}
						redirect.Verify = nil
						if redirectVerify {
							redirect.Verify = verificationOf("redirect")
						}
						repository, tag := verifyMirrorRepository, verifyMirrorTag
						if variant == "addons only" {
							redirect.NewPrefix = ""
							repository, tag = verifySourceRepository, verifySourceTag
						}
						spec := kv1alpha1.ConfigSpec{PackageRedirects: []*kv1alpha1.PackageRedirectSpec{redirect}}
						matched := variant != verifyNoRedirect && variant != verifyNonmatchingRedirect
						if !matched {
							release.Spec.Package.Insecure = false
						}
						if variant == verifyNoRedirect {
							spec.PackageRedirects = nil
						}
						if variant == verifyNonmatchingRedirect {
							redirect.OldPrefix = "unmatched.example/"
						}
						pkg := release.Spec.Package
						original := expectedVerificationSpec(pkg.Repository, pkg.Tag, pkg.OciAddOn, pkg.Interval.MetaV1(), pkg.Timeout.MetaV1Ptr())
						want := original
						if matched {
							wantInterval := redirect.Interval.MetaV1()
							if wantInterval.Duration <= 0 {
								wantInterval = pkg.Interval.MetaV1()
							}
							want = expectedVerificationSpec(repository, tag, redirect.OciAddOn, wantInterval, redirect.Timeout.MetaV1Ptr())
							if want.Verify == nil && !rollback {
								want.Verify = pkg.Verify
							}
						}
						destination := &sourcev1.OCIRepository{Spec: original}
						err := PopulateOciRepository(destination, release, global.PackageContentMediaType, verifyOperation, storeOf(t, spec),
							OCIRepositoryOptions{AllowRedirectVerifyDrop: rollback})
						if err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(destination.Spec.Verify, want.Verify) {
							message := "matching redirect erased Release verification"
							if rollback {
								message = verifyRollbackFailure
							}
							t.Fatalf("%s: got %#v, want %#v", message, destination.Spec.Verify, want.Verify)
						}
						if !reflect.DeepEqual(destination.Spec, want) {
							t.Fatalf("redirect changed unrelated spec fields: got %#v, want %#v", destination.Spec, want)
						}
					})
				}
			}
		}
	}
}

// verificationTestbed supplies real configuration and an API client that persists source writes.
func verificationTestbed(t *testing.T, release *kv1alpha1.Release, store configstore.ConfigStore, options OCIRepositoryOptions, objects ...client.Object) (*ReleaseReconciler, *releaseOperation) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects = append(objects, release)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&kv1alpha1.Release{}).Build()
	logger := logr.Discard()
	reconciler := &ReleaseReconciler{
		Client: c, EventRecorder: record.NewFakeRecorder(10), Logger: logger,
		ConfigStore: store, RoleStore: rolestore.New(store, logger), OCIRepositoryOptions: options,
	}
	op := &releaseOperation{
		ctx: context.Background(), logger: logger, release: release,
		ociRepositoryName: fmt.Sprintf(OciRepositoryNameFormat, release.Name),
	}
	return reconciler, op
}

// fetchedVerificationSource reads the persisted source instead of relying on an in-memory patch target.
func fetchedVerificationSource(t *testing.T, r *ReleaseReconciler, op *releaseOperation) *sourcev1.OCIRepository {
	t.Helper()
	source := &sourcev1.OCIRepository{}
	if err := r.Get(op.ctx, types.NamespacedName{Name: op.ociRepositoryName, Namespace: op.release.Namespace}, source); err != nil {
		t.Fatal(err)
	}
	return source
}

// TestCreateOciRepositoryPreservesReleaseVerify checks default inheritance and rollback on creation.
func TestCreateOciRepositoryPreservesReleaseVerify(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			release := verificationRelease()
			store := storeOf(t, kv1alpha1.ConfigSpec{PackageRedirects: []*kv1alpha1.PackageRedirectSpec{verificationRedirect()}})
			r, op := verificationTestbed(t, release, store, OCIRepositoryOptions{AllowRedirectVerifyDrop: rollback})
			if err := r.createOciRepository(op, global.PackageContentMediaType, verifyOperation); err != nil {
				t.Fatal(err)
			}
			got := fetchedVerificationSource(t, r, op)
			want := release.Spec.Package.Verify
			message := "created OCIRepository lost Release verification"
			if rollback {
				want, message = nil, verifyRollbackFailure
			}
			if !reflect.DeepEqual(got.Spec.Verify, want) {
				t.Fatalf("%s: got %#v, want %#v", message, got.Spec.Verify, want)
			}
			if !metav1.IsControlledBy(got, release) {
				t.Fatal("created OCIRepository has no Release controller owner reference")
			}
		})
	}
}

// TestPatchOciRepositoryPreservesReleaseVerify checks inheritance, replacement and clearing in persisted updates.
func TestPatchOciRepositoryPreservesReleaseVerify(t *testing.T) {
	cases := []struct {
		name                         string
		old, release, redirect, want *sourcev1.OCIRepositoryVerification
		rollback                     bool
	}{
		{name: "inherit", release: verificationOf("release"), want: verificationOf("release")},
		{name: "replace stale", old: verificationOf("stale"), release: verificationOf("release"), redirect: verificationOf("redirect"), want: verificationOf("redirect")},
		{name: "clear stale", old: verificationOf("stale")},
		{name: "rollback", old: verificationOf("release"), release: verificationOf("release"), rollback: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := verificationRelease()
			release.Spec.Package.Verify = tc.release
			redirect := verificationRedirect()
			redirect.Verify = tc.redirect
			store := storeOf(t, kv1alpha1.ConfigSpec{PackageRedirects: []*kv1alpha1.PackageRedirectSpec{redirect}})
			r, op := verificationTestbed(t, release, store, OCIRepositoryOptions{AllowRedirectVerifyDrop: tc.rollback})
			existing := &sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{Name: op.ociRepositoryName, Namespace: release.Namespace, UID: types.UID("verify-source-uid")},
				Spec:       sourcev1.OCIRepositorySpec{URL: "oci://" + verifyMirrorRepository, Verify: tc.old},
			}
			if err := ctrl.SetControllerReference(release, existing, r.Scheme()); err != nil {
				t.Fatal(err)
			}
			if err := r.Create(op.ctx, existing); err != nil {
				t.Fatal(err)
			}
			target := fetchedVerificationSource(t, r, op)
			if _, err := r.patchOciRepository(op, target, global.PackageContentMediaType, verifyOperation); err != nil {
				t.Fatal(err)
			}
			got := fetchedVerificationSource(t, r, op)
			message := "patched OCIRepository lost Release verification"
			if tc.rollback {
				message = verifyRollbackFailure
			}
			if !reflect.DeepEqual(got.Spec.Verify, tc.want) {
				t.Fatalf("%s: got %#v, want %#v", message, got.Spec.Verify, tc.want)
			}
		})
	}
}

const (
	sourceMetadataKey         = "kept"
	insecurePolicyMessage     = "Release.spec.package.insecure is not allowed without a matching packageRedirect"
	insecurePolicyReason      = "ReleaseInsecureSource"
	insecureRepairMessage     = "could not disable insecure transport on associated OCIRepository"
	sourceCreateFailureReason = "OCIRepositoryCreateFailed"
	sourcePatchFailureReason  = "OCIRepositoryPatchFailed"
	sourceCreatePath          = "create"
	sourceUpdatePath          = "update"
	sourceSecurePath          = "already secure"
	sourceMatchingRedirect    = "matching redirect"
	sourceAddonsRedirect      = "addons-only redirect"
	sourceAPICanary           = "api-response-canary"
)

// TestPopulateOciRepositoryInsecurePolicy checks that only unredirected Release transport is refused.
func TestPopulateOciRepositoryInsecurePolicy(t *testing.T) {
	for _, variant := range []string{verifyNoRedirect, verifyNonmatchingRedirect, sourceMatchingRedirect, sourceAddonsRedirect} {
		for _, releaseInsecure := range []bool{false, true} {
			for _, redirectInsecure := range []bool{false, true} {
				for _, rollback := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/release=%t/redirect=%t/rollback=%t", variant, releaseInsecure, redirectInsecure, rollback), func(t *testing.T) {
						release := verificationRelease()
						release.Spec.Package.Insecure = releaseInsecure
						redirect := verificationRedirect()
						redirect.Insecure = redirectInsecure
						spec := kv1alpha1.ConfigSpec{PackageRedirects: []*kv1alpha1.PackageRedirectSpec{redirect}}
						matched := variant == sourceMatchingRedirect || variant == sourceAddonsRedirect
						switch variant {
						case verifyNoRedirect:
							spec.PackageRedirects = nil
							release.Spec.Package.Verify = nil
						case verifyNonmatchingRedirect:
							redirect.OldPrefix = "unmatched.example/"
						case sourceAddonsRedirect:
							redirect.NewPrefix = ""
						}
						pkg := release.Spec.Package
						destination := &sourcev1.OCIRepository{Spec: expectedVerificationSpec(verifyMirrorRepository, verifyMirrorTag, verificationAddons("untouched"), pkg.Interval.MetaV1(), pkg.Timeout.MetaV1Ptr())}
						before := destination.DeepCopy()
						err := PopulateOciRepository(destination, release, global.PackageContentMediaType, verifyOperation, storeOf(t, spec),
							OCIRepositoryOptions{AllowReleaseInsecureSource: rollback})
						if !matched && releaseInsecure && !rollback {
							if err == nil {
								t.Fatal("unredirected insecure Release was accepted")
							}
							if err.Error() != insecurePolicyMessage {
								t.Fatalf("got %v, want %s", err, insecurePolicyMessage)
							}
							if !reflect.DeepEqual(destination, before) {
								t.Fatal("refused population changed the destination")
							}
							return
						}
						if err != nil {
							if matched {
								t.Fatalf("matching redirect must replace Release insecure: %v", err)
							}
							t.Fatalf("rollback refused direct insecure source: %v", err)
						}
						want := releaseInsecure
						if matched {
							want = redirectInsecure
						}
						if destination.Spec.Insecure != want {
							t.Fatalf("insecure = %t, want %t", destination.Spec.Insecure, want)
						}
					})
				}
			}
		}
	}
}

// insecureSourceTestbed records source writes, API failures and reconciliation logs.
type insecureSourceTestbed struct {
	r                       *ReleaseReconciler
	op                      *releaseOperation
	original                *sourcev1.OCIRepository
	creates                 int
	patches                 [][]byte
	createError, patchError error
	logs                    []string
}

// newInsecureSourceTestbed prepares a Release and, on update paths, an owned source with a ready artifact.
func newInsecureSourceTestbed(t *testing.T, path string, spec kv1alpha1.ConfigSpec, options OCIRepositoryOptions) *insecureSourceTestbed {
	t.Helper()
	release := verificationRelease()
	release.Name = "insecure-name-canary"
	release.Spec.Package.Verify = verificationOf("verification-canary")
	r, op := verificationTestbed(t, release, storeOf(t, spec), options)
	op.request = ctrl.Request{NamespacedName: client.ObjectKeyFromObject(release)}
	b := &insecureSourceTestbed{r: r, op: op}
	op.logger = funcr.NewJSON(func(line string) { b.logs = append(b.logs, line) }, funcr.Options{})
	r.Logger = op.logger
	if path != sourceCreatePath {
		timeout := metav1.Duration{Duration: 9 * time.Minute}
		source := &sourcev1.OCIRepository{
			ObjectMeta: metav1.ObjectMeta{Name: op.ociRepositoryName, Namespace: release.Namespace, UID: types.UID("insecure-source-uid"),
				Generation: 2, Annotations: map[string]string{sourceMetadataKey: "annotation"}, Labels: map[string]string{sourceMetadataKey: "label"}},
			Spec: expectedVerificationSpec(verifyMirrorRepository, "stored-tag", verificationAddons("stored-canary"), metav1.Duration{Duration: 13 * time.Minute}, &timeout),
			Status: sourcev1.OCIRepositoryStatus{
				ObservedGeneration: 2,
				Conditions:         []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 2, Reason: fluxmeta.SucceededReason, LastTransitionTime: metav1.Now()}},
				Artifact:           &fluxmeta.Artifact{URL: "https://artifact-canary.example/package.tgz", Revision: "old-revision"},
			},
		}
		if path == sourceSecurePath {
			source.Spec.Insecure = false
		}
		if err := ctrl.SetControllerReference(release, source, r.Scheme()); err != nil {
			t.Fatal(err)
		}
		if err := r.Create(op.ctx, source); err != nil {
			t.Fatal(err)
		}
		b.original = fetchedVerificationSource(t, r, op).DeepCopy()
	}
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*sourcev1.OCIRepository); ok {
				b.creates++
				if b.createError != nil {
					return b.createError
				}
			}
			return c.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*sourcev1.OCIRepository); ok {
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				b.patches = append(b.patches, data)
				if b.patchError != nil {
					return b.patchError
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	return b
}

// policyRefusal checks the handle boundary without permitting artifact consumption.
func (b *insecureSourceTestbed) policyRefusal(t *testing.T) ReconcileError {
	t.Helper()
	source, wait, err := b.r.handleOciRepository(b.op)
	if err == nil {
		t.Fatal("expected fatal ReleaseInsecureSource refusal, got no error")
	}
	if !err.IsFatal() {
		t.Fatalf("ReleaseInsecureSource refusal is retryable: %v", err)
	}
	if err.Error() != insecurePolicyMessage || err.GetBaseError().Error() != insecurePolicyMessage || err.GetEventReason() != insecurePolicyReason {
		t.Fatalf("got policy error %v with reason %q, want fixed policy diagnostic", err, err.GetEventReason())
	}
	if source != nil || wait != "" {
		t.Fatal("refused source returned an object or wait instead of blocking artifact consumption")
	}
	return err
}

// expectEvent reads exactly one expected event without blocking on an empty recorder.
func (b *insecureSourceTestbed) expectEvent(t *testing.T, want string) {
	t.Helper()
	events := b.r.EventRecorder.(*record.FakeRecorder).Events
	select {
	case got := <-events:
		if got != want {
			t.Fatalf("event = %q, want %q", got, want)
		}
	default:
		t.Fatalf("missing event %q", want)
	}
	select {
	case extra := <-events:
		t.Fatalf("unexpected extra event %q", extra)
	default:
	}
}

// reportPolicyDiagnostic checks persisted status, retry behavior and the fixed event and error diagnostic.
func (b *insecureSourceTestbed) reportPolicyDiagnostic(t *testing.T, policy ReconcileError) {
	t.Helper()
	result, err := b.r.reportError(b.op, policy, false)
	if err != nil || result != (ctrl.Result{}) {
		t.Fatalf("fatal insecure refusal scheduled another reconciliation: %+v, %v", result, err)
	}
	release := &kv1alpha1.Release{}
	if err := b.r.Get(b.op.ctx, client.ObjectKeyFromObject(b.op.release), release); err != nil {
		t.Fatal(err)
	}
	if release.Status.Phase != kv1alpha1.ReleasePhaseError || release.Status.Message != insecurePolicyMessage {
		t.Fatalf("status = %+v, want ERROR and the fixed policy message", release.Status)
	}
	b.expectEvent(t, "Warning "+insecurePolicyReason+" "+insecurePolicyMessage)
	errorLogs := 0
	for _, line := range b.logs {
		fields := map[string]interface{}{}
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatal(err)
		}
		diagnostic, ok := fields["error"].(string)
		if !ok {
			continue
		}
		errorLogs++
		if diagnostic != insecurePolicyMessage {
			t.Fatalf("error diagnostic = %q, want the fixed policy message", diagnostic)
		}
		for _, canary := range []string{b.op.release.Name, b.op.release.Spec.Package.Repository, "verification-canary", "stored-canary"} {
			if strings.Contains(diagnostic, canary) {
				t.Fatalf("error diagnostic contains template data: %s", diagnostic)
			}
		}
	}
	if errorLogs == 0 {
		t.Fatal("no error-bearing policy log was captured")
	}
}

// checkCorrection checks the exact one-field patch and preservation of the stored source.
func (b *insecureSourceTestbed) checkCorrection(t *testing.T, attempts int, secured bool) {
	t.Helper()
	got := fetchedVerificationSource(t, b.r, b.op)
	if secured && got.Spec.Insecure {
		t.Fatal("existing OCIRepository still permits insecure transport")
	}
	want := b.original.DeepCopy()
	if secured {
		want.Spec.Insecure = false
	}
	got.ResourceVersion = want.ResourceVersion
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("transport correction changed other source data: got %#v, want %#v", got, want)
	}
	if len(b.patches) != attempts || b.creates != 0 {
		t.Fatalf("got %d patches and %d creates, want %d corrective patches only", len(b.patches), b.creates, attempts)
	}
	for _, data := range b.patches {
		var patch map[string]interface{}
		if err := json.Unmarshal(data, &patch); err != nil {
			t.Fatal(err)
		}
		// Insecure has omitempty, so MergeFrom clears the field when its value becomes false.
		wantPatch := map[string]interface{}{
			"metadata": map[string]interface{}{"uid": string(b.original.UID), "resourceVersion": b.original.ResourceVersion},
			"spec":     map[string]interface{}{"insecure": nil},
		}
		if !reflect.DeepEqual(patch, wantPatch) {
			t.Fatalf("correction patch = %s, want only the cleared insecure field and the original UID and resource version", data)
		}
	}
}

// TestReleaseInsecureSourceIsFatal checks refusal, secure repair and reporting on both controller paths.
func TestReleaseInsecureSourceIsFatal(t *testing.T) {
	for _, path := range []string{sourceCreatePath, sourceUpdatePath, sourceSecurePath} {
		t.Run(path, func(t *testing.T) {
			b := newInsecureSourceTestbed(t, path, kv1alpha1.ConfigSpec{}, OCIRepositoryOptions{})
			policy := b.policyRefusal(t)
			if path == sourceCreatePath {
				sources := &sourcev1.OCIRepositoryList{}
				if err := b.r.List(b.op.ctx, sources); err != nil {
					t.Fatal(err)
				}
				if len(sources.Items) != 0 || b.creates != 0 || len(b.patches) != 0 {
					t.Fatal("refused creation wrote an OCIRepository")
				}
			} else {
				attempts := 1
				if path == sourceSecurePath {
					attempts = 0
				}
				b.checkCorrection(t, attempts, true)
			}
			b.reportPolicyDiagnostic(t, policy)
		})
	}
}

// TestReleaseInsecureSourceRepairFailure checks retryable correction errors followed by a successful fatal refusal.
func TestReleaseInsecureSourceRepairFailure(t *testing.T) {
	resource := schema.GroupResource{Group: sourcev1.GroupVersion.Group, Resource: "ocirepositories"}
	for name, failure := range map[string]error{
		"forbidden": apierrors.NewForbidden(resource, "api-name-canary", errors.New(sourceAPICanary)),
		"conflict":  apierrors.NewConflict(resource, "api-name-canary", errors.New(sourceAPICanary)),
	} {
		t.Run(name, func(t *testing.T) {
			b := newInsecureSourceTestbed(t, sourceUpdatePath, kv1alpha1.ConfigSpec{}, OCIRepositoryOptions{})
			b.patchError = failure
			source, wait, err := b.r.handleOciRepository(b.op)
			if err == nil || err.IsFatal() || err.GetEventReason() != sourcePatchFailureReason || err.Error() != insecureRepairMessage {
				t.Fatalf("failed transport correction must remain retryable: %v", err)
			}
			if source != nil || wait != "" {
				t.Fatal("failed correction returned a source artifact or wait")
			}
			b.checkCorrection(t, 1, false)
			result, retry := b.r.reportError(b.op, err, false)
			if retry == nil || result != (ctrl.Result{}) {
				t.Fatalf("failed correction did not request retry: %+v, %v", result, retry)
			}
			b.expectEvent(t, "Warning "+sourcePatchFailureReason+" "+insecureRepairMessage)
			b.patchError = nil
			policy := b.policyRefusal(t)
			b.checkCorrection(t, 2, true)
			b.reportPolicyDiagnostic(t, policy)
		})
	}
}

// TestReleaseInsecureSourceOwnershipChange rejects a correction if ownership changes after the read.
func TestReleaseInsecureSourceOwnershipChange(t *testing.T) {
	b := newInsecureSourceTestbed(t, sourceUpdatePath, kv1alpha1.ConfigSpec{}, OCIRepositoryOptions{})
	var want *sourcev1.OCIRepository
	conflicted := false
	b.r.Client = interceptor.NewClient(b.r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*sourcev1.OCIRepository); !ok {
				return c.Patch(ctx, obj, patch, opts...)
			}
			current := &sourcev1.OCIRepository{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
				return err
			}
			current.OwnerReferences[0].UID = types.UID("concurrent-owner-uid")
			current.OwnerReferences[0].Name = "concurrent-owner"
			if err := c.Update(ctx, current); err != nil {
				return err
			}
			want = current.DeepCopy()
			err := c.Patch(ctx, obj, patch, opts...)
			conflicted = apierrors.IsConflict(err)
			return err
		},
	})
	source, wait, err := b.r.handleOciRepository(b.op)
	if !conflicted {
		t.Fatalf("ownership change must conflict before transport correction: %v", err)
	}
	if err == nil || err.IsFatal() || err.GetEventReason() != sourcePatchFailureReason || err.Error() != insecureRepairMessage {
		t.Fatalf("ownership conflict must remain retryable: %v", err)
	}
	if source != nil || wait != "" {
		t.Fatal("ownership conflict returned a source artifact or wait")
	}
	got := fetchedVerificationSource(t, b.r, b.op)
	if !got.Spec.Insecure || !reflect.DeepEqual(got, want) {
		t.Fatalf("correction changed the concurrent owner's source: got %#v, want %#v", got, want)
	}
	if len(b.patches) != 1 || b.creates != 0 {
		t.Fatalf("ownership conflict made %d patches and %d creates, want one refused patch", len(b.patches), b.creates)
	}
	result, retry := b.r.reportError(b.op, err, false)
	if retry == nil || result != (ctrl.Result{}) {
		t.Fatalf("ownership conflict did not request retry: %+v, %v", result, retry)
	}
	b.expectEvent(t, "Warning "+sourcePatchFailureReason+" "+insecureRepairMessage)
}

// TestReleaseInsecureSourceForeignRepository refuses consumption without changing another owner's source.
func TestReleaseInsecureSourceForeignRepository(t *testing.T) {
	for _, ownership := range []string{"unowned", "foreign", "non-controller"} {
		t.Run(ownership, func(t *testing.T) {
			b := newInsecureSourceTestbed(t, sourceUpdatePath, kv1alpha1.ConfigSpec{}, OCIRepositoryOptions{})
			source := fetchedVerificationSource(t, b.r, b.op)
			switch ownership {
			case "unowned":
				source.OwnerReferences = nil
			case "foreign":
				source.OwnerReferences[0].UID = types.UID("foreign-owner-uid")
			default:
				controlled := false
				source.OwnerReferences[0].Controller = &controlled
			}
			if err := b.r.Update(b.op.ctx, source); err != nil {
				t.Fatal(err)
			}
			b.original = fetchedVerificationSource(t, b.r, b.op).DeepCopy()
			got, wait, ownerErr := b.r.handleOciRepository(b.op)
			want := fmt.Sprintf("OCIRepository '%s' exists and is not controlled by this Release", b.op.ociRepositoryName)
			assertSourceOwnerError(t, ownerErr, want, "OCIRepositoryOwner")
			if got != nil || wait != "" {
				t.Fatal("foreign source returned an artifact or wait")
			}
			b.checkCorrection(t, 0, false)
			if ownerErr != nil {
				_, retry := b.r.reportError(b.op, ownerErr, false)
				assertSourceOwnerError(t, retry, want, "OCIRepositoryOwner")
				b.expectEvent(t, "Warning OCIRepositoryOwner "+want)
			}
		})
	}
}

// TestReleaseInsecureSourceRollback checks both opt-outs independently of matching redirect transport.
func TestReleaseInsecureSourceRollback(t *testing.T) {
	for _, path := range []string{sourceCreatePath, sourceUpdatePath} {
		for _, verifyDrop := range []bool{false, true} {
			for _, allowInsecure := range []bool{false, true} {
				for _, route := range []string{verifyNoRedirect, "secure mirror", "insecure mirror"} {
					t.Run(fmt.Sprintf("%s/%s/verifyDrop=%t/allowInsecure=%t", path, route, verifyDrop, allowInsecure), func(t *testing.T) {
						spec := kv1alpha1.ConfigSpec{}
						if route != verifyNoRedirect {
							redirect := verificationRedirect()
							redirect.Insecure = route == "insecure mirror"
							spec.PackageRedirects = []*kv1alpha1.PackageRedirectSpec{redirect}
						}
						b := newInsecureSourceTestbed(t, path, spec, OCIRepositoryOptions{AllowRedirectVerifyDrop: verifyDrop, AllowReleaseInsecureSource: allowInsecure})
						if route == verifyNoRedirect && !allowInsecure {
							policy := b.policyRefusal(t)
							if path == sourceUpdatePath {
								b.checkCorrection(t, 1, true)
							} else if b.creates != 0 || len(b.patches) != 0 {
								t.Fatal("verification rollback allowed a refused source write")
							}
							b.reportPolicyDiagnostic(t, policy)
							return
						}
						_, _, err := b.r.handleOciRepository(b.op)
						if err != nil {
							t.Fatalf("rollback refused direct insecure source: %v", err)
						}
						got := fetchedVerificationSource(t, b.r, b.op)
						pkg := b.op.release.Spec.Package
						want := expectedVerificationSpec(pkg.Repository, pkg.Tag, pkg.OciAddOn, pkg.Interval.MetaV1(), pkg.Timeout.MetaV1Ptr())
						if route != verifyNoRedirect {
							redirect := spec.PackageRedirects[0]
							wantInterval := redirect.Interval.MetaV1()
							if wantInterval.Duration <= 0 {
								wantInterval = pkg.Interval.MetaV1()
							}
							want = expectedVerificationSpec(verifyMirrorRepository, verifyMirrorTag, redirect.OciAddOn, wantInterval, redirect.Timeout.MetaV1Ptr())
							if !verifyDrop {
								want.Verify = pkg.Verify
							}
						}
						if !reflect.DeepEqual(got.Spec, want) {
							t.Fatalf("rollback or redirect changed the wrong settings: got %#v, want %#v", got.Spec, want)
						}
						creates, patches := 1, 0
						if path == sourceUpdatePath {
							creates, patches = 0, 1
						}
						if b.creates != creates || len(b.patches) != patches {
							t.Fatalf("unexpected correction: got %d creates and %d patches", b.creates, len(b.patches))
						}
					})
				}
			}
		}
	}
}

// TestOCIRepositoryAPIFailuresRemainRetryable keeps infrastructure failures separate from policy refusals.
func TestOCIRepositoryAPIFailuresRemainRetryable(t *testing.T) {
	for _, path := range []string{sourceCreatePath, sourceUpdatePath} {
		t.Run(path, func(t *testing.T) {
			b := newInsecureSourceTestbed(t, path, kv1alpha1.ConfigSpec{}, OCIRepositoryOptions{})
			b.op.release.Spec.Package.Insecure = false
			failure := errors.New(sourceAPICanary)
			wantReason := sourceCreateFailureReason
			if path == sourceCreatePath {
				b.createError = failure
			} else {
				b.patchError = failure
				wantReason = sourcePatchFailureReason
			}
			source, _, err := b.r.handleOciRepository(b.op)
			if err == nil || err.IsFatal() || err.GetEventReason() != wantReason {
				t.Fatalf("unrelated API failure became fatal or lost its reason: %v", err)
			}
			if source != nil {
				t.Fatal("API failure returned a source artifact")
			}
			_, retry := b.r.reportError(b.op, err, false)
			if retry == nil {
				t.Fatal("unrelated API failure did not request retry")
			}
		})
	}
}

func TestExecutionIdentityPopulateOciRepositoryProviderPolicy(t *testing.T) {
	const (
		execID            = "kubocd-deployer"
		tenantPullSA      = "tenant-pull-sa"
		tenantRegCred     = "tenant-regcred"
		providerPolicyMsg = "Release.spec.package.provider must be empty or 'generic' without a matching packageRedirect when executionIdentity is set"
	)

	t.Run("rejects invalid ExecutionIdentity before touching destination", func(t *testing.T) {
		rel := verificationRelease()
		rel.Spec.Package.Insecure = false
		rel.Spec.Package.Provider = sourcev1.GenericOCIProvider
		dest := &sourcev1.OCIRepository{}
		before := dest.DeepCopy()
		err := PopulateOciRepository(dest, rel, global.PackageContentMediaType, verifyOperation, configstore.New(),
			OCIRepositoryOptions{ExecutionIdentity: "INVALID_SA"})
		if err == nil {
			t.Fatal("expected invalid ExecutionIdentity to fail")
		}
		if !reflect.DeepEqual(dest, before) {
			t.Fatal("failed PopulateOciRepository mutated destination")
		}
	})

	t.Run("allows empty and generic provider with serviceAccountName and secretRefs open", func(t *testing.T) {
		for _, provider := range []string{"", sourcev1.GenericOCIProvider} {
			rel := verificationRelease()
			rel.Spec.Package.Insecure = false
			rel.Spec.Package.Provider = provider
			rel.Spec.Package.ServiceAccountName = tenantPullSA
			rel.Spec.Package.SecretRef = &fluxmeta.LocalObjectReference{Name: tenantRegCred}
			rel.Spec.Package.CertSecretRef = &fluxmeta.LocalObjectReference{Name: verifyTenantCA}
			rel.Spec.Package.ProxySecretRef = &fluxmeta.LocalObjectReference{Name: verifyTenantProxy}

			dest := &sourcev1.OCIRepository{}
			err := PopulateOciRepository(dest, rel, global.PackageContentMediaType, verifyOperation, configstore.New(),
				OCIRepositoryOptions{ExecutionIdentity: execID})
			if err != nil {
				t.Fatalf("provider %q rejected unexpectedly: %v", provider, err)
			}
			if dest.Spec.Provider != provider {
				t.Fatalf("provider = %q, want %q", dest.Spec.Provider, provider)
			}
			if dest.Spec.ServiceAccountName != tenantPullSA {
				t.Fatalf("serviceAccountName = %q, want %s", dest.Spec.ServiceAccountName, tenantPullSA)
			}
			if dest.Spec.SecretRef == nil || dest.Spec.SecretRef.Name != tenantRegCred ||
				dest.Spec.CertSecretRef == nil || dest.Spec.CertSecretRef.Name != verifyTenantCA ||
				dest.Spec.ProxySecretRef == nil || dest.Spec.ProxySecretRef.Name != verifyTenantProxy {
				t.Fatalf("expected secret references to remain open under generic/empty provider, got %+v", dest.Spec)
			}
		}
	})

	t.Run("rejects unredirected cloud providers and allows cloud providers only via segment-bounded packageRedirect", func(t *testing.T) {
		for _, cloudProvider := range []string{sourcev1.AmazonOCIProvider, sourcev1.GoogleOCIProvider, sourcev1.AzureOCIProvider} {
			t.Run(cloudProvider, func(t *testing.T) {
				relDirect := verificationRelease()
				relDirect.Spec.Package.Insecure = false
				relDirect.Spec.Package.Repository = "ghcr.io/okdp/pkg"
				relDirect.Spec.Package.Tag = verifySourceTag
				relDirect.Spec.Package.Provider = cloudProvider
				dest := &sourcev1.OCIRepository{Spec: sourcev1.OCIRepositorySpec{URL: "oci://untouched.example/pkg"}}
				before := dest.DeepCopy()
				err := PopulateOciRepository(dest, relDirect, global.PackageContentMediaType, verifyOperation, configstore.New(),
					OCIRepositoryOptions{ExecutionIdentity: execID})
				if !errors.Is(err, errReleaseProviderNotAllowed) || err.Error() != providerPolicyMsg {
					t.Fatalf("direct provider %q: got err=%v, want errReleaseProviderNotAllowed", cloudProvider, err)
				}
				if !reflect.DeepEqual(dest, before) {
					t.Fatal("refused direct cloud provider mutated destination")
				}

				store := storeOf(t, kv1alpha1.ConfigSpec{
					PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
						OldPrefix: "ghcr.io/okdp",
						NewPrefix: "mirror.cloud.internal/okdp",
						OciAddOn: kv1alpha1.OciAddOn{
							Provider: cloudProvider,
						},
						Interval: kv1alpha1.NewDuration(5 * time.Minute),
					}},
				})
				for _, allowedRepo := range []string{"ghcr.io/okdp/pkg", "ghcr.io/okdp"} {
					relAllowed := relDirect.DeepCopy()
					relAllowed.Spec.Package.Repository = allowedRepo
					redirected := &sourcev1.OCIRepository{}
					if err := PopulateOciRepository(redirected, relAllowed, global.PackageContentMediaType, verifyOperation, store,
						OCIRepositoryOptions{ExecutionIdentity: execID}); err != nil {
						t.Fatalf("redirected repo %q with provider %q rejected: %v", allowedRepo, cloudProvider, err)
					}
					if redirected.Spec.Provider != cloudProvider {
						t.Fatalf("redirected provider = %q, want %q", redirected.Spec.Provider, cloudProvider)
					}
				}

				relLookAlike := relDirect.DeepCopy()
				relLookAlike.Spec.Package.Repository = "ghcr.io/okdp-evil/pkg"
				err = PopulateOciRepository(&sourcev1.OCIRepository{}, relLookAlike, global.PackageContentMediaType, verifyOperation, store,
					OCIRepositoryOptions{ExecutionIdentity: execID})
				if !errors.Is(err, errReleaseProviderNotAllowed) {
					t.Fatalf("look-alike repo ghcr.io/okdp-evil/pkg bypassed segment-bounded redirect: err=%v", err)
				}
			})
		}
	})
}

func TestExecutionIdentityHandleOciRepositorySuspendAndRecovery(t *testing.T) {
	const (
		execID               = "kubocd-deployer"
		providerPolicyReason = "ReleaseProviderNotAllowed"
	)
	rel := verificationRelease()
	rel.Spec.Package.Insecure = false
	rel.Spec.Package.Suspend = false
	rel.Spec.Package.Provider = sourcev1.AmazonOCIProvider
	rel.Spec.Package.ServiceAccountName = "pull-sa"
	rel.Spec.Package.SecretRef = &fluxmeta.LocalObjectReference{Name: "pull-regcred"}

	r, op := verificationTestbed(t, rel, configstore.New(), OCIRepositoryOptions{ExecutionIdentity: execID})

	// 1. Create path refuses cloud provider fatally without creating OCIRepository.
	src, wait, rerr := r.handleOciRepository(op)
	if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != providerPolicyReason || !errors.Is(rerr.GetBaseError(), errReleaseProviderNotAllowed) {
		t.Fatalf("create refusal: got (%v, %q, %v), want fatal %s", src, wait, rerr, providerPolicyReason)
	}
	list := &sourcev1.OCIRepositoryList{}
	if err := r.List(op.ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("refused create wrote %d OCIRepository objects", len(list.Items))
	}

	// 2. Switching Release to generic allows creation with Suspend=false.
	op.release.Spec.Package.Provider = sourcev1.GenericOCIProvider
	_, wait, rerr = r.handleOciRepository(op)
	if rerr != nil || wait != waitOciRepository {
		t.Fatalf("generic create failed: wait=%q err=%v", wait, rerr)
	}
	created := fetchedVerificationSource(t, r, op)
	if created.Spec.Suspend || created.Spec.Provider != sourcev1.GenericOCIProvider {
		t.Fatalf("created OCIRepository unexpected spec: suspend=%t provider=%q", created.Spec.Suspend, created.Spec.Provider)
	}

	// 3. Mutating Release to provider=gcp suspends existing owned OCIRepository and returns fatal ReleaseProviderNotAllowed.
	op.release.Spec.Package.Provider = sourcev1.GoogleOCIProvider
	_, _, rerr = r.handleOciRepository(op)
	if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != providerPolicyReason || !errors.Is(rerr.GetBaseError(), errReleaseProviderNotAllowed) {
		t.Fatalf("patch refusal: got %v, want fatal %s", rerr, providerPolicyReason)
	}
	suspended := fetchedVerificationSource(t, r, op)
	if !suspended.Spec.Suspend {
		t.Fatal("expected existing owned OCIRepository to be suspended when provider changed to gcp")
	}
	if suspended.Spec.Provider != sourcev1.GenericOCIProvider {
		t.Fatalf("expected disallowed provider not to be applied on suspended OCIRepository, got %q", suspended.Spec.Provider)
	}

	// 4. Fixing Release back to generic cleanly unsuspends the existing OCIRepository.
	op.release.Spec.Package.Provider = sourcev1.GenericOCIProvider
	_, wait, rerr = r.handleOciRepository(op)
	if rerr != nil || wait != waitOciRepository {
		t.Fatalf("recovery patch to generic failed: wait=%q err=%v", wait, rerr)
	}
	recovered := fetchedVerificationSource(t, r, op)
	if recovered.Spec.Suspend {
		t.Fatal("expected OCIRepository to unsuspend cleanly once fixed back to generic")
	}
	if recovered.Spec.Provider != sourcev1.GenericOCIProvider {
		t.Fatalf("recovered provider = %q, want generic", recovered.Spec.Provider)
	}

	// 5. Revoking a cloud packageRedirect on a Release that also carries insecure=true still suspends
	// the pre-existing cloud OCIRepository (errReleaseInsecureSource must not short-circuit Suspend).
	redirectStore := storeOf(t, kv1alpha1.ConfigSpec{
		PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
			OldPrefix: verifySourceRepository,
			NewPrefix: verifyMirrorRepository,
			OciAddOn:  kv1alpha1.OciAddOn{Provider: sourcev1.AmazonOCIProvider},
			Interval:  kv1alpha1.NewDuration(5 * time.Minute),
		}},
	})
	r.ConfigStore = redirectStore
	op.release.Spec.Package.Insecure = true
	op.release.Spec.Package.Provider = sourcev1.GenericOCIProvider
	if _, wait, rerr = r.handleOciRepository(op); rerr != nil || wait != waitOciRepository {
		t.Fatalf("redirected cloud create/patch failed: wait=%q err=%v", wait, rerr)
	}
	cloudSrc := fetchedVerificationSource(t, r, op)
	if cloudSrc.Spec.Provider != sourcev1.AmazonOCIProvider || cloudSrc.Spec.Suspend || cloudSrc.Spec.Insecure {
		t.Fatalf("unexpected redirected cloud OCIRepository spec: %+v", cloudSrc.Spec)
	}
	// Revoke the redirect while Release still has insecure=true:
	r.ConfigStore = configstore.New()
	_, _, rerr = r.handleOciRepository(op)
	if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "ReleaseInsecureSource" {
		t.Fatalf("expected fatal ReleaseInsecureSource on redirect revocation, got %v", rerr)
	}
	revokedSrc := fetchedVerificationSource(t, r, op)
	if !revokedSrc.Spec.Suspend {
		t.Fatal("expected existing cloud-provider OCIRepository to be suspended upon redirect revocation even when Release has insecure=true")
	}
}

func TestPopulateOciRepositoryNormalizationAndRedirect(t *testing.T) {
	t.Run("unconditional source and tag validation rejects malformed inputs before redirect", func(t *testing.T) {
		store := storeOf(t, kv1alpha1.ConfigSpec{
			PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
				OldPrefix: "",
				NewPrefix: "mirror.internal/",
			}},
		})
		for _, tc := range []struct {
			name, repo, tag string
		}{
			{"scheme in repo", "oci://" + verifyDemoRepo, verifyTag010},
			{"traversal in repo", "quay.io/kubocd/../evil", verifyTag010},
			{"empty repo", "", verifyTag010},
			{"empty tag", verifyDemoRepo, ""},
			{"newline in tag", verifyDemoRepo, "0.1.0\nbad"},
			{"colon in tag", verifyDemoRepo, "0.1.0:evil"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rel := verificationRelease()
				rel.Spec.Package.Insecure = false
				rel.Spec.Package.Repository = tc.repo
				rel.Spec.Package.Tag = tc.tag
				dest := &sourcev1.OCIRepository{Spec: sourcev1.OCIRepositorySpec{URL: "oci://untouched.example/pkg"}}
				before := dest.DeepCopy()
				if err := PopulateOciRepository(dest, rel, global.PackageContentMediaType, verifyOperation, store, OCIRepositoryOptions{}); err == nil {
					t.Fatalf("expected error for repo=%q tag=%q, got nil", tc.repo, tc.tag)
				}
				if !reflect.DeepEqual(dest, before) {
					t.Fatal("failed PopulateOciRepository mutated destination")
				}
			})
		}
	})

	t.Run("uppercase host normalizes before redirect and redirect digest pin is preserved", func(t *testing.T) {
		const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		store := storeOf(t, kv1alpha1.ConfigSpec{
			AllowedPackageSources: []string{"mirror.internal/kubocd/", "ghcr.io/kubocd/"},
			PackageRedirects: []*kv1alpha1.PackageRedirectSpec{
				{
					OldPrefix: "quay.io/kubocd/demo:1.0.0",
					NewPrefix: "MIRROR.INTERNAL/kubocd/demo@" + digest,
				},
				{
					OldPrefix: "ghcr.io/kubocd/",
					NewPrefix: "",
					OciAddOn:  kv1alpha1.OciAddOn{Verify: verificationOf("platform-cosign")},
				},
			},
		})
		opts := OCIRepositoryOptions{RestrictPackageSources: true}

		relDigest := verificationRelease()
		relDigest.Spec.Package.Insecure = false
		relDigest.Spec.Package.Repository = "QUAY.IO/kubocd/demo"
		relDigest.Spec.Package.Tag = testPkgTag
		relDigest.Spec.Package.Interval = kv1alpha1.NewDuration(5 * time.Minute)
		dest := &sourcev1.OCIRepository{}
		if err := PopulateOciRepository(dest, relDigest, global.PackageContentMediaType, verifyOperation, store, opts); err != nil {
			t.Fatalf("digest redirect failed: %v", err)
		}
		if dest.Spec.URL != "oci://mirror.internal/kubocd/demo" || dest.Spec.Reference == nil || dest.Spec.Reference.Digest != digest || dest.Spec.Reference.Tag != "" {
			t.Fatalf("unexpected digest redirect spec: url=%q ref=%+v", dest.Spec.URL, dest.Spec.Reference)
		}
		if dest.Spec.Interval.Duration != 5*time.Minute {
			t.Fatalf("redirect with zero interval should fall back to Release interval 5m, got %v", dest.Spec.Interval.Duration)
		}

		relAddOn := verificationRelease()
		relAddOn.Spec.Package.Insecure = false
		relAddOn.Spec.Package.Repository = "GHCR.IO/kubocd/MyPkg"
		relAddOn.Spec.Package.Tag = "v1.0-RC1"
		relAddOn.Spec.Package.Interval = kv1alpha1.NewDuration(0)
		dest2 := &sourcev1.OCIRepository{}
		if err := PopulateOciRepository(dest2, relAddOn, global.PackageContentMediaType, verifyOperation, store, opts); err != nil {
			t.Fatalf("addons-only redirect with uppercase host failed: %v", err)
		}
		if dest2.Spec.URL != "oci://ghcr.io/kubocd/MyPkg" || dest2.Spec.Reference.Tag != "v1.0-RC1" {
			t.Fatalf("unexpected addons-only spec: url=%q ref=%+v", dest2.Spec.URL, dest2.Spec.Reference)
		}
		if dest2.Spec.Interval.Duration != MinReconcileInterval {
			t.Fatalf("zero redirect + zero Release interval should clamp to %v, got %v", MinReconcileInterval, dest2.Spec.Interval.Duration)
		}
	})

	t.Run("redirect interval clamps short positive values and honors valid positive values", func(t *testing.T) {
		for _, tc := range []struct {
			redirectInterval time.Duration
			releaseInterval  time.Duration
			want             time.Duration
		}{
			{0, 8 * time.Minute, 8 * time.Minute},
			{0, 1 * time.Millisecond, MinReconcileInterval},
			{1 * time.Millisecond, 8 * time.Minute, MinReconcileInterval},
			{12 * time.Minute, 8 * time.Minute, 12 * time.Minute},
		} {
			store := storeOf(t, kv1alpha1.ConfigSpec{
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
					OldPrefix: verifySourceRepository,
					NewPrefix: verifyMirrorRepository,
					Interval:  kv1alpha1.NewDuration(tc.redirectInterval),
				}},
			})
			rel := verificationRelease()
			rel.Spec.Package.Interval = kv1alpha1.NewDuration(tc.releaseInterval)
			dest := &sourcev1.OCIRepository{}
			if err := PopulateOciRepository(dest, rel, global.PackageContentMediaType, verifyOperation, store, OCIRepositoryOptions{}); err != nil {
				t.Fatalf("PopulateOciRepository failed: %v", err)
			}
			if dest.Spec.Interval.Duration != tc.want {
				t.Fatalf("redirect=%v release=%v: got interval=%v, want %v", tc.redirectInterval, tc.releaseInterval, dest.Spec.Interval.Duration, tc.want)
			}
		}
	})
}

func TestPopulateOciRepositoryMITMAndTerminatingGuards(t *testing.T) {
	t.Run("MITM guard blocks unredirected certSecretRef and proxySecretRef under RestrictPackageSources and sanitizes existing OCIRepository", func(t *testing.T) {
		store := storeOf(t, kv1alpha1.ConfigSpec{
			AllowedPackageSources: []string{verifyApprovedGHCR},
			PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
				OldPrefix: "public.example/apps/",
				NewPrefix: verifyApprovedGHCR,
				OciAddOn: kv1alpha1.OciAddOn{
					CertSecretRef:  &fluxmeta.LocalObjectReference{Name: "platform-ca"},
					ProxySecretRef: &fluxmeta.LocalObjectReference{Name: "platform-proxy"},
				},
			}},
		})
		opts := OCIRepositoryOptions{RestrictPackageSources: true}

		// Redirected Release uses platform cert/proxy secrets cleanly.
		relRedir := verificationRelease()
		relRedir.Spec.Package.Insecure = false
		relRedir.Spec.Package.Repository = "public.example/apps/demo"
		relRedir.Spec.Package.CertSecretRef = &fluxmeta.LocalObjectReference{Name: "tenant-mitm-ca"}
		relRedir.Spec.Package.ProxySecretRef = &fluxmeta.LocalObjectReference{Name: "tenant-mitm-proxy"}
		destRedir := &sourcev1.OCIRepository{}
		if err := PopulateOciRepository(destRedir, relRedir, global.PackageContentMediaType, verifyOperation, store, opts); err != nil {
			t.Fatalf("redirected cert/proxy should succeed: %v", err)
		}
		if destRedir.Spec.CertSecretRef.Name != "platform-ca" || destRedir.Spec.ProxySecretRef.Name != "platform-proxy" {
			t.Fatalf("redirect did not replace tenant transport refs: %+v", destRedir.Spec)
		}

		// Unredirected Release with certSecretRef or proxySecretRef fails closed and sanitizes existing owned OCIRepository.
		for _, field := range []string{"cert", "proxy"} {
			relDirect := verificationRelease()
			relDirect.Spec.Package.Insecure = false
			relDirect.Spec.Package.Repository = "ghcr.io/approved/demo"
			relDirect.Spec.Package.CertSecretRef = nil
			relDirect.Spec.Package.ProxySecretRef = nil
			if field == "cert" {
				relDirect.Spec.Package.CertSecretRef = &fluxmeta.LocalObjectReference{Name: verifyTenantCA}
			} else {
				relDirect.Spec.Package.ProxySecretRef = &fluxmeta.LocalObjectReference{Name: verifyTenantProxy}
			}
			r, op := verificationTestbed(t, relDirect, store, opts)
			existing := &sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{Name: op.ociRepositoryName, Namespace: relDirect.Namespace, UID: "existing-oci-uid"},
				Spec: sourcev1.OCIRepositorySpec{
					URL:            "oci://" + verifyApprovedGHCR + "demo",
					CertSecretRef:  &fluxmeta.LocalObjectReference{Name: verifyTenantCA},
					ProxySecretRef: &fluxmeta.LocalObjectReference{Name: verifyTenantProxy},
					Suspend:        false,
				},
			}
			if err := ctrl.SetControllerReference(relDirect, existing, r.Scheme()); err != nil {
				t.Fatal(err)
			}
			if err := r.Create(op.ctx, existing); err != nil {
				t.Fatal(err)
			}

			_, _, rerr := r.handleOciRepository(op)
			if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "ReleaseCustomTransportNotAllowed" ||
				!errors.Is(rerr.GetBaseError(), errReleaseCustomTransportNotAllowed) {
				t.Fatalf("%s: expected fatal ReleaseCustomTransportNotAllowed, got %v", field, rerr)
			}
			after := fetchedVerificationSource(t, r, op)
			if !after.Spec.Suspend || after.Spec.CertSecretRef != nil || after.Spec.ProxySecretRef != nil {
				t.Fatalf("%s: expected existing OCIRepository suspended with cert/proxy cleared, got %+v", field, after.Spec)
			}
		}

		// Invalid Release source while existing OCIRepository has disallowed URL and transport still suspends/clears existing.
		relInvalid := verificationRelease()
		relInvalid.Spec.Package.Insecure = false
		relInvalid.Spec.Package.Repository = "oci://invalid/repo"
		r, op := verificationTestbed(t, relInvalid, store, opts)
		existing := &sourcev1.OCIRepository{
			ObjectMeta: metav1.ObjectMeta{Name: op.ociRepositoryName, Namespace: relInvalid.Namespace, UID: "existing-invalid-uid"},
			Spec: sourcev1.OCIRepositorySpec{
				URL:           "oci://evil.example/pkg",
				CertSecretRef: &fluxmeta.LocalObjectReference{Name: verifyTenantCA},
				Insecure:      true,
				Suspend:       false,
			},
		}
		if err := ctrl.SetControllerReference(relInvalid, existing, r.Scheme()); err != nil {
			t.Fatal(err)
		}
		if err := r.Create(op.ctx, existing); err != nil {
			t.Fatal(err)
		}
		if _, _, rerr := r.handleOciRepository(op); rerr == nil {
			t.Fatal("expected invalid Release source to fail")
		}
		after := fetchedVerificationSource(t, r, op)
		if !after.Spec.Suspend || after.Spec.CertSecretRef != nil || after.Spec.Insecure {
			t.Fatalf("expected existing disallowed OCIRepository suspended and sanitized on invalid source, got %+v", after.Spec)
		}
	})

	t.Run("terminating OCIRepository with stale Ready=True is treated as not ready", func(t *testing.T) {
		rel := verificationRelease()
		rel.Spec.Package.Insecure = false
		r, op := verificationTestbed(t, rel, configstore.New(), OCIRepositoryOptions{})
		terminating := &sourcev1.OCIRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:       op.ociRepositoryName,
				Namespace:  rel.Namespace,
				UID:        "term-oci-uid",
				Finalizers: []string{verifyHoldFinalizer},
				Generation: 1,
			},
			Spec: sourcev1.OCIRepositorySpec{URL: "oci://" + verifySourceRepository},
			Status: sourcev1.OCIRepositoryStatus{
				ObservedGeneration: 1,
				Conditions: []metav1.Condition{{
					Type:               fluxmeta.ReadyCondition,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 1,
					Reason:             fluxmeta.SucceededReason,
					LastTransitionTime: metav1.Now(),
				}},
				Artifact: &fluxmeta.Artifact{URL: "http://source/demo.tgz", Revision: reconcileRevision},
			},
		}
		if err := ctrl.SetControllerReference(rel, terminating, r.Scheme()); err != nil {
			t.Fatal(err)
		}
		if err := r.Create(op.ctx, terminating); err != nil {
			t.Fatal(err)
		}
		if err := r.Delete(op.ctx, terminating); err != nil {
			t.Fatal(err)
		}
		got, wait, rerr := r.handleOciRepository(op)
		if rerr != nil || got != nil || wait != waitOciRepository {
			t.Fatalf("terminating OCIRepository: got (%v, %q, %v), want (nil, %q, nil)", got, wait, rerr, waitOciRepository)
		}
	})
}

func TestTagPinnedPackageRedirectDoesNotExemptOtherTagsOrSemver(t *testing.T) {
	const (
		pinnedTag = "stable"
		caSecret  = "corp-ca"
		pxSecret  = "corp-proxy"
	)
	store := storeOf(t, kv1alpha1.ConfigSpec{
		AllowedPackageSources: []string{"mirror.example/org/pkg"},
		PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
			OldPrefix: "ghcr.io/org/pkg:" + pinnedTag,
			NewPrefix: "mirror.example/org/pkg:" + pinnedTag,
			OciAddOn: kv1alpha1.OciAddOn{
				Insecure:       true,
				Provider:       sourcev1.AmazonOCIProvider,
				CertSecretRef:  &fluxmeta.LocalObjectReference{Name: caSecret},
				ProxySecretRef: &fluxmeta.LocalObjectReference{Name: pxSecret},
			},
			Interval: kv1alpha1.NewDuration(5 * time.Minute),
		}},
	})
	opts := OCIRepositoryOptions{
		ExecutionIdentity:      "kubocd-deployer",
		RestrictPackageSources: true,
	}

	makeRel := func() *kv1alpha1.Release {
		rel := verificationRelease()
		rel.Spec.Package.Repository = "ghcr.io/org/pkg"
		rel.Spec.Package.Tag = pinnedTag
		rel.Spec.Package.Insecure = false
		return rel
	}

	t.Run("existing OCIRepository with different tag or SemVer is not exempted by tag-pinned redirect", func(t *testing.T) {
		for name, ref := range map[string]*sourcev1.OCIRepositoryRef{
			"other tag":        {Tag: "beta"},
			"competing semver": {Tag: pinnedTag, SemVer: ">=1.0.0"},
			"semver filter":    {Tag: pinnedTag, SemverFilter: ".*"},
			"missing ref":      nil,
		} {
			t.Run(name, func(t *testing.T) {
				rel := makeRel()
				r, op := verificationTestbed(t, rel, store, opts)
				existing := &sourcev1.OCIRepository{
					ObjectMeta: metav1.ObjectMeta{Name: op.ociRepositoryName, Namespace: rel.Namespace, UID: "oci-tag-uid"},
					Spec: sourcev1.OCIRepositorySpec{
						URL:            "oci://mirror.example/org/pkg",
						Reference:      ref,
						Insecure:       true,
						Provider:       sourcev1.AmazonOCIProvider,
						CertSecretRef:  &fluxmeta.LocalObjectReference{Name: caSecret},
						ProxySecretRef: &fluxmeta.LocalObjectReference{Name: pxSecret},
					},
				}
				if err := ctrl.SetControllerReference(rel, existing, r.Scheme()); err != nil {
					t.Fatal(err)
				}
				if err := r.Create(op.ctx, existing); err != nil {
					t.Fatal(err)
				}
				if rerr := r.syncOwnedOciRepositoryPolicy(op); rerr != nil {
					t.Fatalf("unexpected error: %v", rerr)
				}
				after := fetchedVerificationSource(t, r, op)
				if !after.Spec.Suspend || after.Spec.Insecure || after.Spec.CertSecretRef != nil || after.Spec.ProxySecretRef != nil {
					t.Fatalf("%s: expected early sanitization to suspend and strip exemptions, got %+v", name, after.Spec)
				}
			})
		}
	})

	t.Run("existing OCIRepository matching exact tag-pinned redirect keeps redirect exemptions", func(t *testing.T) {
		rel := makeRel()
		r, op := verificationTestbed(t, rel, store, opts)
		existing := &sourcev1.OCIRepository{
			ObjectMeta: metav1.ObjectMeta{Name: op.ociRepositoryName, Namespace: rel.Namespace, UID: "oci-match-uid"},
			Spec: sourcev1.OCIRepositorySpec{
				URL:            "oci://mirror.example/org/pkg",
				Reference:      &sourcev1.OCIRepositoryRef{Tag: pinnedTag},
				Insecure:       true,
				Provider:       sourcev1.AmazonOCIProvider,
				CertSecretRef:  &fluxmeta.LocalObjectReference{Name: caSecret},
				ProxySecretRef: &fluxmeta.LocalObjectReference{Name: pxSecret},
			},
		}
		if err := ctrl.SetControllerReference(rel, existing, r.Scheme()); err != nil {
			t.Fatal(err)
		}
		if err := r.Create(op.ctx, existing); err != nil {
			t.Fatal(err)
		}
		if rerr := r.syncOwnedOciRepositoryPolicy(op); rerr != nil {
			t.Fatalf("unexpected error: %v", rerr)
		}
		after := fetchedVerificationSource(t, r, op)
		if after.Spec.Suspend || !after.Spec.Insecure || after.Spec.CertSecretRef == nil || after.Spec.ProxySecretRef == nil {
			t.Fatalf("matching tag-pinned OCIRepository was wrongly stripped: %+v", after.Spec)
		}
	})

	t.Run("host-only repository plus numeric tag is rejected before redirect resolution", func(t *testing.T) {
		rel := makeRel()
		rel.Spec.Package.Repository = "registry.internal"
		rel.Spec.Package.Tag = "5000"
		err := PopulateOciRepository(&sourcev1.OCIRepository{}, rel, global.PackageContentMediaType, verifyOperation, store, opts)
		if err == nil {
			t.Fatal("expected host-only repository + numeric tag to be rejected")
		}
	})

	t.Run("insecure redirect preserves explicit :443 port in emitted URL and does not exempt port-80 existing source", func(t *testing.T) {
		insecureStore := storeOf(t, kv1alpha1.ConfigSpec{
			AllowedPackageSources: []string{"reg.local:443/org/"},
			PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
				OldPrefix: "ghcr.io/org/",
				NewPrefix: "REG.LOCAL:443/org/",
				OciAddOn:  kv1alpha1.OciAddOn{Insecure: true},
				Interval:  kv1alpha1.NewDuration(5 * time.Minute),
			}},
		})
		rel := makeRel()
		dest := &sourcev1.OCIRepository{}
		if err := PopulateOciRepository(dest, rel, global.PackageContentMediaType, verifyOperation, insecureStore, opts); err != nil {
			t.Fatalf("PopulateOciRepository failed: %v", err)
		}
		if dest.Spec.URL != "oci://reg.local:443/org/pkg" || !dest.Spec.Insecure {
			t.Fatalf("expected emitted URL oci://reg.local:443/org/pkg with insecure=true, got url=%q insecure=%v", dest.Spec.URL, dest.Spec.Insecure)
		}

		// Pre-existing insecure OCIRepository without :443 (HTTP port 80) must NOT inherit the :443 redirect exemption.
		r, op := verificationTestbed(t, rel, insecureStore, opts)
		existing := &sourcev1.OCIRepository{
			ObjectMeta: metav1.ObjectMeta{Name: op.ociRepositoryName, Namespace: rel.Namespace, UID: "oci-port80-uid"},
			Spec: sourcev1.OCIRepositorySpec{
				URL:       "oci://reg.local/org/pkg",
				Reference: &sourcev1.OCIRepositoryRef{Tag: pinnedTag},
				Insecure:  true,
			},
		}
		if err := ctrl.SetControllerReference(rel, existing, r.Scheme()); err != nil {
			t.Fatal(err)
		}
		if err := r.Create(op.ctx, existing); err != nil {
			t.Fatal(err)
		}
		if rerr := r.syncOwnedOciRepositoryPolicy(op); rerr != nil {
			t.Fatalf("unexpected error: %v", rerr)
		}
		after := fetchedVerificationSource(t, r, op)
		if after.Spec.Insecure {
			t.Fatalf("port-80 insecure OCIRepository wrongly kept insecure exemption meant for reg.local:443: %+v", after.Spec)
		}
	})
}
