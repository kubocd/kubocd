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
	"errors"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"testing"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testPkgTag = "1.0.0"

func TestRestrictPackageSourcesPopulateAndSuspendOnPatchDenial(t *testing.T) {
	const testConfigNS = "kubocd"
	store := configstore.New()
	if err := store.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: testConfigNS, Name: "restrict-cfg"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{
					"mirror.internal/approved/",
					"ghcr.io/org",
				},
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
					OldPrefix: "public.example/apps/",
					NewPrefix: "mirror.internal/approved/",
				}},
			},
		}},
	}, testConfigNS); err != nil {
		t.Fatal(err)
	}

	opts := OCIRepositoryOptions{RestrictPackageSources: true}

	// Post-packageRedirect URL matching allowed prefix succeeds.
	relRedirected := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "web"},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{Repository: "public.example/apps/web", Tag: testPkgTag},
		},
	}
	oci := &sourcev1.OCIRepository{}
	if err := PopulateOciRepository(oci, relRedirected, global.PackageContentMediaType, sourcev1.OCILayerExtract, store, opts); err != nil {
		t.Fatalf("redirected allowed repository rejected: %v", err)
	}

	// Exact entry "ghcr.io/org" must NOT match "ghcr.io/org-evil/pkg".
	relEvil := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "evil"},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{Repository: "ghcr.io/org-evil/pkg", Tag: testPkgTag},
		},
	}
	if err := PopulateOciRepository(&sourcev1.OCIRepository{}, relEvil, global.PackageContentMediaType, sourcev1.OCILayerExtract, store, opts); !errors.Is(err, errPackageSourceNotAllowed) {
		t.Fatalf("expected errPackageSourceNotAllowed for ghcr.io/org-evil/pkg, got %v", err)
	}

	// Empty allowlist fails closed when RestrictPackageSources is true.
	emptyStore := configstore.New()
	if err := emptyStore.AddConfigs(&kv1alpha1.ConfigList{}, testConfigNS); err != nil {
		t.Fatal(err)
	}
	if err := PopulateOciRepository(&sourcev1.OCIRepository{}, relRedirected, global.PackageContentMediaType, sourcev1.OCILayerExtract, emptyStore, opts); !errors.Is(err, errPackageSourceNotAllowed) {
		t.Fatalf("expected fail-closed errPackageSourceNotAllowed on empty allowlist, got %v", err)
	}

	// On patch denial, existing owned OCIRepository is immediately suspended so source-controller stops pulling.
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: sourceOwnerRelease, UID: "uid-rel-1"},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{Repository: "untrusted.example/evil/pkg", Tag: testPkgTag},
		},
	}
	existingOCI := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sourceOwnerNamespace,
			Name:      sourceOwnerName,
			UID:       "uid-oci-1",
		},
		Spec: sourcev1.OCIRepositorySpec{
			URL:     "oci://mirror.internal/approved/demo",
			Suspend: false,
		},
	}
	if err := ctrl.SetControllerReference(rel, existingOCI, scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, existingOCI).Build()
	reconciler := &ReleaseReconciler{
		Client:               cl,
		EventRecorder:        record.NewFakeRecorder(10),
		Logger:               logr.Discard(),
		ConfigStore:          store,
		OCIRepositoryOptions: opts,
	}
	op := &releaseOperation{
		ctx:               context.Background(),
		logger:            logr.Discard(),
		release:           rel,
		ociRepositoryName: existingOCI.Name,
	}
	_, _, rerr := reconciler.handleOciRepository(op)
	if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "PackageSourceNotAllowed" {
		t.Fatalf("expected fatal PackageSourceNotAllowed error, got %v", rerr)
	}
	afterOCI := &sourcev1.OCIRepository{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: sourceOwnerNamespace, Name: sourceOwnerName}, afterOCI); err != nil {
		t.Fatal(err)
	}
	if !afterOCI.Spec.Suspend {
		t.Fatal("expected existing owned OCIRepository to be suspended on patch denial")
	}
	if afterOCI.Spec.URL != "oci://mirror.internal/approved/demo" {
		t.Fatalf("expected existing OCIRepository URL to remain unchanged on denial, got %q", afterOCI.Spec.URL)
	}
}
