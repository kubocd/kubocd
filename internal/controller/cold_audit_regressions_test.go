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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"kubocd/internal/kubopackage"
	"kubocd/internal/rolestore"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type fakeBuildInputHelper struct {
	client.Client
}

func (f *fakeBuildInputHelper) FindOutputConnectionsFromRelease(context.Context, *kv1alpha1.Release) ([]kv1alpha1.Connection, ReconcileError) {
	return nil, nil
}

func (f *fakeBuildInputHelper) FindConnectionsFromContract(ctx context.Context, namespace string, contract string) ([]kv1alpha1.Connection, ReconcileError) {
	list := &kv1alpha1.ConnectionList{}
	if err := f.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, NewReconcileError(err, false, "")
	}
	out := make([]kv1alpha1.Connection, 0, len(list.Items))
	for _, item := range list.Items {
		if item.Spec.Contract == contract {
			out = append(out, item)
		}
	}
	return out, nil
}

func TestBuildInputModelMergesClusterContractDefaultsAndBoundsEvalBytes(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	contractUID := types.UID("uid-db-contract-1")
	contract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "db-contract",
			Generation: 1,
			UID:        contractUID,
		},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{
				"$schema": "http://json-schema.org/schema#",
				"type": "object",
				"properties": {
					"host": {"type": "string", "default": "localhost"},
					"port": {"type": "integer", "default": 5432},
					"tls": {"type": "boolean", "default": true},
					"nested": {
						"type": "object",
						"properties": {
							"mode": {"type": "string", "default": "strict"}
						}
					}
				}
			}`)},
		},
		Status: kv1alpha1.ClusterContractStatus{
			Phase: kv1alpha1.ContractPhaseReady,
		},
	}

	readyConn := func(name string, raw []byte) *kv1alpha1.Connection {
		c := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "apps",
				Name:            name,
				Generation:      1,
				ResourceVersion: "1",
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract: "db-contract",
			},
			Status: kv1alpha1.ConnectionStatus{
				Phase:              kv1alpha1.ConnectionPhaseReady,
				ObservedGeneration: 1,
				ContractKind:       kv1alpha1.KindClusterContract,
				ContractGeneration: 1,
				ContractUID:        contractUID,
			},
		}
		if raw != nil {
			c.Spec.Values = &apiextensionsv1.JSON{Raw: raw}
		}
		return c
	}

	connPartial := readyConn("db-partial", []byte(`{"host":"db.internal"}`))
	connEmpty := readyConn("db-empty", nil)
	connOverride := readyConn("db-override", []byte(`{"tls":false}`))

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(contract, connPartial, connEmpty, connOverride).Build()
	helper := &fakeBuildInputHelper{Client: cl}

	newConnRefInput := func(alias, name string) *kubopackage.InputRendered {
		in := &kubopackage.InputRendered{Contract: "db-contract", Alias: alias}
		in.ConnectionRef.Namespace = "apps"
		in.ConnectionRef.Name = name
		return in
	}
	inputs := []*kubopackage.InputRendered{
		newConnRefInput("partial", "db-partial"),
		newConnRefInput("empty", "db-empty"),
		newConnRefInput("override", "db-override"),
	}
	res, rerr := BuildInputModel(context.Background(), helper, "apps", inputs)
	if rerr != nil {
		t.Fatalf("BuildInputModel failed: %v", rerr)
	}
	partialMap := res.InputModel["partial"].(map[string]interface{})
	if partialMap["host"] != "db.internal" || partialMap["tls"] != true || partialMap["port"] != float64(5432) {
		t.Fatalf("partial input missing merged defaults: %#v", partialMap)
	}
	nestedMap := partialMap["nested"].(map[string]interface{})
	if nestedMap["mode"] != "strict" {
		t.Fatalf("partial input missing nested default: %#v", nestedMap)
	}
	// Mutating returned InputModel must not corrupt cached contract defaults.
	nestedMap["mode"] = "mutated"

	emptyMap := res.InputModel["empty"].(map[string]interface{})
	if emptyMap["host"] != "localhost" || emptyMap["tls"] != true || emptyMap["port"] != float64(5432) {
		t.Fatalf("empty input missing merged defaults: %#v", emptyMap)
	}
	if emptyMap["nested"].(map[string]interface{})["mode"] != "strict" {
		t.Fatalf("cached contract default was mutated across inputs: %#v", emptyMap["nested"])
	}

	overrideMap := res.InputModel["override"].(map[string]interface{})
	if overrideMap["tls"] != false || overrideMap["port"] != float64(5432) {
		t.Fatalf("override input did not preserve explicit override + defaults: %#v", overrideMap)
	}

	// Cumulative candidate evaluation byte budget prevents unbounded validation across many large Ready Connections
	// even when none are elected (so parseValue never runs).
	badBlobPayload := []byte(fmt.Sprintf(`{"host":123,"pad":%q}`, strings.Repeat("x", 1<<20)))
	bigObjs := make([]client.Object, 0, 21)
	bigObjs = append(bigObjs, contract)
	bigInputs := make([]*kubopackage.InputRendered, 0, 20)
	for i := range 20 {
		name := fmt.Sprintf("big-%02d", i)
		bigObjs = append(bigObjs, readyConn(name, badBlobPayload))
		in := newConnRefInput(fmt.Sprintf("alias%02d", i), name)
		in.Optional = true
		bigInputs = append(bigInputs, in)
	}
	bigCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bigObjs...).Build()
	bigHelper := &fakeBuildInputHelper{Client: bigCl}
	_, rerr = BuildInputModel(context.Background(), bigHelper, "apps", bigInputs)
	if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "InputTooLarge" ||
		!strings.Contains(rerr.Error(), "evaluation budget") {
		t.Fatalf("expected fatal InputTooLarge on candidate eval byte budget, got %v", rerr)
	}
}

func TestTruncateFluxReleaseNameAndHelmReleaseSpec(t *testing.T) {
	short := "my-release-app"
	if got := TruncateFluxReleaseName(short); got != short {
		t.Fatalf("TruncateFluxReleaseName(%q) = %q, want unchanged", short, got)
	}
	exact53 := strings.Repeat("a", 53)
	if got := TruncateFluxReleaseName(exact53); got != exact53 {
		t.Fatalf("TruncateFluxReleaseName(53) = %q, want unchanged", got)
	}
	for _, longName := range []string{
		strings.Repeat("r", 45) + "-" + strings.Repeat("m", 30),
		strings.Repeat("a", 39) + "." + strings.Repeat("b", 20),
		strings.Repeat("a", 39) + "-" + strings.Repeat("b", 20),
		strings.Repeat(".", 40) + "tail-overflow-suffix",
	} {
		got := TruncateFluxReleaseName(longName)
		if len(got) > 53 {
			t.Fatalf("TruncateFluxReleaseName(%q) = %q (len %d > 53)", longName, got, len(got))
		}
		if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
			t.Fatalf("TruncateFluxReleaseName(%q) = %q invalid DNS-1123 subdomain: %v", longName, got, errs)
		}
		if strings.Contains(got, ".-") {
			t.Fatalf("TruncateFluxReleaseName(%q) = %q contains invalid '.-' sequence", longName, got)
		}
	}

	// Verify PopulateHelmRelease stamps spec.releaseName <= 53 chars when <release>-<module> exceeds 53 chars.
	longRelName := strings.Repeat("platform-release", 3) // 48 chars
	modName := "observability-module"                    // 20 chars -> 69 chars total
	hrName := BuildHelmReleaseName(longRelName, modName)
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: longRelName, Namespace: "apps"},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{
				Repository: "quay.io/org/pkg",
				Tag:        "1.0.0",
				Interval:   kv1alpha1.Duration{Duration: time.Minute},
			},
		},
	}
	pck := &kubopackage.PckContainer{
		Status: &kubopackage.Status{
			ChartByModule: map[string]kubopackage.ChartRef{
				modName: {Name: "demo", Version: "1.0.0"},
			},
		},
	}
	rendered := &kubopackage.Rendered{
		ModuleRenderedByName: map[string]*kubopackage.ModuleRendered{
			modName: {
				Enabled:         true,
				TargetNamespace: "apps",
				Timeout:         metav1.Duration{Duration: time.Minute},
				Interval:        metav1.Duration{Duration: time.Minute},
			},
		},
	}
	hr := &fluxv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: hrName, Namespace: "apps"}}
	if err := PopulateHelmRelease(hr, rel, pck, rendered, "hr-source", &kubopackage.Module{Name: modName}, map[string]string{modName: hrName}, configstore.New(), ""); err != nil {
		t.Fatalf("PopulateHelmRelease failed: %v", err)
	}
	if len(hr.Spec.ReleaseName) > 53 || hr.Spec.ReleaseName != TruncateFluxReleaseName(hrName) {
		t.Fatalf("HelmRelease.Spec.ReleaseName = %q (len %d), want %q", hr.Spec.ReleaseName, len(hr.Spec.ReleaseName), TruncateFluxReleaseName(hrName))
	}
}

func TestRedirectedReleaseUpgradeDoesNotStripOrSuspendOCIRepository(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := fluxv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "apps",
			Name:       "demo",
			UID:        types.UID("uid-rel-upgrade"),
			Generation: 2,
			Finalizers: []string{global.FinalizerName},
		},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{
				Repository: "quay.io/org/pkg",
				Tag:        "2.0.0", // Routine tag upgrade from 1.0.0 -> 2.0.0
				Interval:   kv1alpha1.Duration{Duration: time.Minute},
			},
		},
	}
	ociName := fmt.Sprintf(OciRepositoryNameFormat, rel.Name)
	ociRepo := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "apps",
			Name:            ociName,
			UID:             types.UID("uid-oci-upgrade"),
			ResourceVersion: "10",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: kv1alpha1.GroupVersion.String(),
				Kind:       "Release",
				Name:       rel.Name,
				UID:        rel.UID,
				Controller: func() *bool { b := true; return &b }(),
			}},
		},
		Spec: sourcev1.OCIRepositorySpec{
			URL:           "oci://mirror.local:5000/org/pkg",
			Reference:     &sourcev1.OCIRepositoryRef{Tag: "1.0.0"},
			Insecure:      true,
			Provider:      "aws",
			CertSecretRef: &fluxmeta.LocalObjectReference{Name: "mirror-ca"},
			Suspend:       false,
		},
	}

	store := configstore.New()
	if err := store.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "platform"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"mirror.local:5000/org/"},
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
					OldPrefix: "quay.io/org/",
					NewPrefix: "mirror.local:5000/org/",
					OciAddOn: kv1alpha1.OciAddOn{
						Insecure:      true,
						Provider:      "aws",
						CertSecretRef: &fluxmeta.LocalObjectReference{Name: "mirror-ca"},
					},
				}},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var ociPatches []sourcev1.OCIRepositorySpec
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rel, ociRepo).
		WithStatusSubresource(rel, ociRepo).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := c.Patch(ctx, obj, patch, opts...); err != nil {
					return err
				}
				if repo, ok := obj.(*sourcev1.OCIRepository); ok {
					mu.Lock()
					ociPatches = append(ociPatches, *repo.Spec.DeepCopy())
					mu.Unlock()
				}
				return nil
			},
		}).
		Build()

	rec := &ReleaseReconciler{
		Client:        cl,
		APIReader:     cl,
		ConfigStore:   store,
		RoleStore:     rolestore.New(store, logr.Discard()),
		EventRecorder: record.NewFakeRecorder(16),
		Logger:        logr.Discard(),
		OCIRepositoryOptions: OCIRepositoryOptions{
			RestrictPackageSources:     true,
			ExecutionIdentity:          "tenant-sa",
			AllowReleaseInsecureSource: false,
		},
	}

	_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}})
	if err != nil {
		t.Fatalf("Reconcile failed on routine redirected tag upgrade: %v", err)
	}
	mu.Lock()
	patches := append([]sourcev1.OCIRepositorySpec(nil), ociPatches...)
	mu.Unlock()
	if len(patches) != 1 {
		t.Fatalf("expected exactly 1 atomic OCIRepository patch, got %d: %+v", len(patches), patches)
	}
	p := patches[0]
	if p.Reference == nil || p.Reference.Tag != "2.0.0" || !p.Insecure || p.Provider != "aws" ||
		p.CertSecretRef == nil || p.CertSecretRef.Name != "mirror-ca" || p.Suspend {
		t.Fatalf("redirected upgrade corrupted or suspended OCIRepository: %+v", p)
	}

	// Negative check: when validateReleaseSpecInputs fails early while redirect was revoked,
	// syncOwnedOciRepositoryPolicy still sanitizes and suspends the disallowed OCIRepository.
	relBad := rel.DeepCopy()
	relBad.Spec.Package.Interval = kv1alpha1.Duration{Duration: -time.Second}
	emptyStore := configstore.New()
	clBad := fake.NewClientBuilder().WithScheme(scheme).WithObjects(relBad, ociRepo.DeepCopy()).WithStatusSubresource(relBad, ociRepo.DeepCopy()).Build()
	recBad := &ReleaseReconciler{
		Client:               clBad,
		APIReader:            clBad,
		ConfigStore:          emptyStore,
		RoleStore:            rolestore.New(emptyStore, logr.Discard()),
		EventRecorder:        record.NewFakeRecorder(16),
		Logger:               logr.Discard(),
		OCIRepositoryOptions: rec.OCIRepositoryOptions,
	}
	if _, err := recBad.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}}); err != nil {
		t.Fatalf("expected fatal status report without controller error on invalid spec, got %v", err)
	}
	afterBad := &sourcev1.OCIRepository{}
	if err := clBad.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: ociName}, afterBad); err != nil {
		t.Fatal(err)
	}
	if afterBad.Spec.Insecure || afterBad.Spec.CertSecretRef != nil || !afterBad.Spec.Suspend {
		t.Fatalf("early validation exit left disallowed OCIRepository unsanitized: %+v", afterBad.Spec)
	}
}

func TestBuildVerifiedChartIndexMultiChartHeadroomAnd255ByteFilename(t *testing.T) {
	// 255-byte filename cap catches 128-char name + 128-char version (> 255 bytes).
	longSeg := strings.Repeat("a", 128)
	_, rerr := collectExpectedCharts(
		[]*kubopackage.Module{{Name: "m1"}},
		&kubopackage.Status{ChartByModule: map[string]kubopackage.ChartRef{"m1": {Name: longSeg, Version: longSeg}}},
	)
	if rerr == nil || !strings.Contains(rerr.Error(), "255 bytes") {
		t.Fatalf("expected 255-byte filename rejection, got %v", rerr)
	}

	makeChart := func(name string, extraFiles int) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		chartYAML := []byte(fmt.Sprintf("apiVersion: v2\nname: %s\nversion: 1.0.0\n", name))
		if err := tw.WriteHeader(&tar.Header{Name: name + "/Chart.yaml", Mode: 0o600, Size: int64(len(chartYAML))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(chartYAML); err != nil {
			t.Fatal(err)
		}
		for i := range extraFiles {
			body := []byte("ok\n")
			hdr := &tar.Header{Name: fmt.Sprintf("%s/templates/f%d.yaml", name, i), Mode: 0o600, Size: int64(len(body))}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(body); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	limits := DefaultPackageLimits
	limits.Entries = 10 // 1x per-chart = 10 entries, 4x cumulative = 40 entries
	rec := &ReleaseReconciler{
		Fetcher: NewPackageFetcher(limits, 0, ""),
	}
	op := &releaseOperation{ctx: context.Background(), logger: logr.Discard()}

	// Positive: 2 charts each with 7 entries (total 14 > 1x=10, <= 4x=40) pass!
	stageOK := t.TempDir()
	for _, name := range []string{"c1", "c2"} {
		if err := os.WriteFile(filepath.Join(stageOK, name+"-1.0.0.tgz"), makeChart(name, 6), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rootOK, err := os.OpenRoot(stageOK)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rootOK.Close() }()
	_, rerr = rec.buildVerifiedChartIndex(op, rootOK, []string{"c1-1.0.0.tgz", "c2-1.0.0.tgz"}, map[string]kubopackage.ChartRef{
		"c1-1.0.0.tgz": {Name: "c1", Version: "1.0.0"},
		"c2-1.0.0.tgz": {Name: "c2", Version: "1.0.0"},
	})
	if rerr != nil {
		t.Fatalf("2-chart package within 4x cumulative headroom was rejected: %v", rerr)
	}

	// Negative 1: single chart exceeding 1x per-chart Entries (11 > 10) is still rejected.
	stageOneOver := t.TempDir()
	if err := os.WriteFile(filepath.Join(stageOneOver, "big-1.0.0.tgz"), makeChart("big", 10), 0o600); err != nil {
		t.Fatal(err)
	}
	rootOneOver, err := os.OpenRoot(stageOneOver)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rootOneOver.Close() }()
	if _, rerr := rec.buildVerifiedChartIndex(op, rootOneOver, []string{"big-1.0.0.tgz"}, map[string]kubopackage.ChartRef{
		"big-1.0.0.tgz": {Name: "big", Version: "1.0.0"},
	}); rerr == nil {
		t.Fatal("single chart exceeding 1x per-chart Entries limit unexpectedly succeeded")
	}

	// Negative 2: 6 charts each with 8 entries (48 > 4x=40) exceeds cumulative 4x cap and is rejected.
	stageCumOver := t.TempDir()
	files := make([]string, 0, 6)
	refs := make(map[string]kubopackage.ChartRef, 6)
	for i := range 6 {
		name := fmt.Sprintf("m%d", i)
		tgz := name + "-1.0.0.tgz"
		if err := os.WriteFile(filepath.Join(stageCumOver, tgz), makeChart(name, 7), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, tgz)
		refs[tgz] = kubopackage.ChartRef{Name: name, Version: "1.0.0"}
	}
	rootCumOver, err := os.OpenRoot(stageCumOver)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rootCumOver.Close() }()
	if _, rerr := rec.buildVerifiedChartIndex(op, rootCumOver, files, refs); rerr == nil {
		t.Fatal("6-chart package exceeding 4x cumulative Entries limit unexpectedly succeeded")
	}
}

func TestImplicitPlainHTTPFluxAuthoritiesBlockedAndSanitizedAcrossLifecycle(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := fluxv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	makeRel := func(repo string, suspended bool, deleting bool) *kv1alpha1.Release {
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "apps",
				Name:       "demo",
				UID:        types.UID("uid-implicit-http"),
				Generation: 1,
				Finalizers: []string{global.FinalizerName},
			},
			Spec: kv1alpha1.ReleaseSpec{
				Suspended: suspended,
				Package: kv1alpha1.PackageSourceSpec{
					Repository: repo,
					Tag:        "1.0.0",
					Insecure:   false,
					Interval:   kv1alpha1.Duration{Duration: time.Minute},
				},
			},
		}
		if deleting {
			now := metav1.Now()
			rel.DeletionTimestamp = &now
		}
		return rel
	}

	// 1. Pre-first-Ready / Create: unredirected implicit-HTTP hosts fail closed even with insecure=false.
	for _, evilRepo := range []string{
		"pkg.127.0.0.1.attacker.example/evil/pkg",
		"10.96.0.50:8080/evil/pkg",
		"[2001:db8::1]/evil/pkg",
		"registry.localhost/evil/pkg",
	} {
		err := PopulateOciRepository(
			&sourcev1.OCIRepository{},
			makeRel(evilRepo, false, false),
			global.PackageContentMediaType,
			sourcev1.OCILayerExtract,
			configstore.New(),
			OCIRepositoryOptions{AllowReleaseInsecureSource: false},
		)
		if err == nil {
			t.Fatalf("PopulateOciRepository accepted unredirected implicit-HTTP repo %q", evilRepo)
		}
		// Positive opt-in: --allowReleaseInsecureSource=true permits it explicitly.
		if err := PopulateOciRepository(
			&sourcev1.OCIRepository{},
			makeRel(evilRepo, false, false),
			global.PackageContentMediaType,
			sourcev1.OCILayerExtract,
			configstore.New(),
			OCIRepositoryOptions{AllowReleaseInsecureSource: true},
		); err != nil {
			t.Fatalf("PopulateOciRepository rejected %q under AllowReleaseInsecureSource=true: %v", evilRepo, err)
		}
	}

	// 2. Positive: admin packageRedirect to an internal RFC 1918 registry remains permitted!
	redirStore := configstore.New()
	if err := redirStore.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "platform"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"10.20.30.40:443/corp/"},
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
					OldPrefix: "quay.io/corp/",
					NewPrefix: "10.20.30.40:443/corp/",
					OciAddOn: kv1alpha1.OciAddOn{
						CertSecretRef: &fluxmeta.LocalObjectReference{Name: "corp-ca"},
					},
				}},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}
	var outOCI sourcev1.OCIRepository
	if err := PopulateOciRepository(
		&outOCI,
		makeRel("quay.io/corp/app", false, false),
		global.PackageContentMediaType,
		sourcev1.OCILayerExtract,
		redirStore,
		OCIRepositoryOptions{AllowReleaseInsecureSource: false, RestrictPackageSources: true},
	); err != nil {
		t.Fatalf("admin packageRedirect to 10.20.30.40:443/corp/ was wrongly rejected: %v", err)
	}
	if outOCI.Spec.URL != "oci://10.20.30.40:443/corp/app" {
		t.Fatalf("redirected URL = %q, want oci://10.20.30.40:443/corp/app", outOCI.Spec.URL)
	}

	// Negative allowlist port-downgrade check: 10.20.30.40:443/corp/ must NOT allow portless 10.20.30.40/corp/app.
	if err := PopulateOciRepository(
		&sourcev1.OCIRepository{},
		makeRel("10.20.30.40/corp/app", false, false),
		global.PackageContentMediaType,
		sourcev1.OCILayerExtract,
		redirStore,
		OCIRepositoryOptions{AllowReleaseInsecureSource: true, RestrictPackageSources: true},
	); err == nil {
		t.Fatal("10.20.30.40:443/corp/ allowlist wrongly permitted portless 10.20.30.40/corp/app (:80 fallback)")
	}

	// 3. Hot migration, Suspend, and Delete states: pre-existing OCIRepository with Insecure=false
	// pointing at an implicit-HTTP authority is immediately suspended in etcd!
	ociName := fmt.Sprintf(OciRepositoryNameFormat, "demo")
	for _, state := range []struct {
		name      string
		suspended bool
		deleting  bool
	}{
		{"normal-hot-migration", false, false},
		{"suspended-release", true, false},
		{"deleting-release", false, true},
	} {
		t.Run(state.name, func(t *testing.T) {
			rel := makeRel("pkg.127.0.0.1.attacker.example/evil/pkg", state.suspended, state.deleting)
			isCtrl := true
			existing := &sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       "apps",
					Name:            ociName,
					UID:             types.UID("uid-oci-implicit"),
					ResourceVersion: "5",
					Finalizers:      []string{"finalizers.fluxcd.io"},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: kv1alpha1.GroupVersion.String(),
						Kind:       "Release",
						Name:       rel.Name,
						UID:        rel.UID,
						Controller: &isCtrl,
					}},
				},
				Spec: sourcev1.OCIRepositorySpec{
					URL:       "oci://pkg.127.0.0.1.attacker.example/evil/pkg",
					Reference: &sourcev1.OCIRepositoryRef{Tag: "1.0.0"},
					Insecure:  false,
					Suspend:   false,
				},
			}
			emptyStore := configstore.New()
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rel, existing).
				WithStatusSubresource(rel, existing).
				Build()
			rec := &ReleaseReconciler{
				Client:               cl,
				APIReader:            cl,
				ConfigStore:          emptyStore,
				RoleStore:            rolestore.New(emptyStore, logr.Discard()),
				EventRecorder:        record.NewFakeRecorder(16),
				Logger:               logr.Discard(),
				OCIRepositoryOptions: OCIRepositoryOptions{AllowReleaseInsecureSource: false},
			}
			_, _ = rec.Reconcile(
				context.Background(),
				ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}},
			)
			after := &sourcev1.OCIRepository{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: ociName}, after); err != nil {
				t.Fatal(err)
			}
			if !after.Spec.Suspend {
				t.Fatalf("%s: pre-existing implicit-HTTP OCIRepository was not suspended: %+v", state.name, after.Spec)
			}
		})
	}
}

func TestNonCanonicalIPv6TransportClassInvariants(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := fluxv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ociName := fmt.Sprintf(OciRepositoryNameFormat, "demo")
	makeRel := func(repo string, suspended bool, deleting bool) *kv1alpha1.Release {
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "apps",
				Name:       "demo",
				UID:        types.UID("uid-implicit-http"),
				Generation: 1,
				Finalizers: []string{global.FinalizerName},
			},
			Spec: kv1alpha1.ReleaseSpec{
				Suspended: suspended,
				Package: kv1alpha1.PackageSourceSpec{
					Repository: repo,
					Tag:        "1.0.0",
					Insecure:   false,
					Interval:   kv1alpha1.Duration{Duration: time.Minute},
				},
			},
		}
		if deleting {
			now := metav1.Now()
			rel.DeletionTimestamp = &now
		}
		return rel
	}

	// (a) Pass-through redirect (NewPrefix == "") rewrites non-canonical "[2001:db8:0:0:2::1]" to
	// RFC 5952 "[2001:db8::2:0:0:1]" so Flux never sees "::1" and strict-HTTPS :443 allowlist passes.
	ipv6PassStore := configstore.New()
	if err := ipv6PassStore.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "ipv6-pass"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"[2001:db8::2:0:0:1]:443/corp/"},
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
					OldPrefix: "[2001:db8::2:0:0:1]/corp/",
					NewPrefix: "",
					OciAddOn: kv1alpha1.OciAddOn{
						CertSecretRef: &fluxmeta.LocalObjectReference{Name: "corp-ca"},
					},
				}},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}
	var passOut sourcev1.OCIRepository
	if err := PopulateOciRepository(
		&passOut,
		makeRel("[2001:db8:0:0:2::1]/corp/app", false, false),
		global.PackageContentMediaType,
		sourcev1.OCILayerExtract,
		ipv6PassStore,
		OCIRepositoryOptions{AllowReleaseInsecureSource: false, RestrictPackageSources: true},
	); err != nil {
		t.Fatalf("pass-through IPv6 redirect failed after RFC 5952 normalization: %v", err)
	}
	if passOut.Spec.URL != "oci://[2001:db8::2:0:0:1]/corp/app" {
		t.Fatalf("pass-through IPv6 redirect emitted non-canonical URL %q", passOut.Spec.URL)
	}

	// (b) Pre-existing / drifted OCIRepository in etcd storing raw "oci://[2001:db8:0:0:2::1]/corp/app"
	// (which triggers "::1" plain-HTTP fallback in Flux) must NOT be exempted by a redirect targeting
	// strict-HTTPS "[2001:db8::2:0:0:1]:443/corp/" or permitted by "[2001:db8::2:0:0:1]:443/corp/" during early-exit sanitization.
	ipv6RedirStore := configstore.New()
	if err := ipv6RedirStore.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "ipv6-redir"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"[2001:db8::2:0:0:1]:443/corp/"},
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
					OldPrefix: "quay.io/corp/",
					NewPrefix: "[2001:db8::2:0:0:1]:443/corp/",
					OciAddOn: kv1alpha1.OciAddOn{
						Provider:      "aws",
						CertSecretRef: &fluxmeta.LocalObjectReference{Name: "corp-ca"},
					},
				}},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		rel      *kv1alpha1.Release
		opts     OCIRepositoryOptions
		withCert bool
	}{
		{
			name: "redirected-early-exit-release-with-drifted-raw-ipv6-oci",
			rel: func() *kv1alpha1.Release {
				r := makeRel("quay.io/corp/app", false, false)
				r.Spec.Package.Interval = kv1alpha1.Duration{Duration: -time.Second}
				return r
			}(),
			opts: OCIRepositoryOptions{
				AllowReleaseInsecureSource: false,
				RestrictPackageSources:     true,
				ExecutionIdentity:          "tenant-deployer",
			},
			withCert: true,
		},
		{
			name: "allowlist-only-early-exit-release-with-raw-ipv6-oci",
			rel: func() *kv1alpha1.Release {
				r := makeRel("[2001:db8:0:0:2::1]/corp/app", false, false)
				r.Spec.Package.Interval = kv1alpha1.Duration{Duration: -time.Second}
				return r
			}(),
			opts: OCIRepositoryOptions{
				AllowReleaseInsecureSource: true,
				RestrictPackageSources:     true,
			},
			withCert: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isCtrl := true
			drifted := &sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       "apps",
					Name:            ociName,
					UID:             types.UID("uid-oci-drifted-ipv6"),
					ResourceVersion: "9",
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: kv1alpha1.GroupVersion.String(),
						Kind:       "Release",
						Name:       tc.rel.Name,
						UID:        tc.rel.UID,
						Controller: &isCtrl,
					}},
				},
				Spec: sourcev1.OCIRepositorySpec{
					URL:       "oci://[2001:db8:0:0:2::1]/corp/app",
					Reference: &sourcev1.OCIRepositoryRef{Tag: "1.0.0"},
					Insecure:  false,
					Suspend:   false,
				},
			}
			if tc.withCert {
				drifted.Spec.Provider = "aws"
				drifted.Spec.CertSecretRef = &fluxmeta.LocalObjectReference{Name: "corp-ca"}
			}
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tc.rel, drifted).
				WithStatusSubresource(tc.rel, drifted).
				Build()
			rec := &ReleaseReconciler{
				Client:               cl,
				APIReader:            cl,
				ConfigStore:          ipv6RedirStore,
				RoleStore:            rolestore.New(ipv6RedirStore, logr.Discard()),
				EventRecorder:        record.NewFakeRecorder(16),
				Logger:               logr.Discard(),
				OCIRepositoryOptions: tc.opts,
			}
			_, _ = rec.Reconcile(
				context.Background(),
				ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}},
			)
			after := &sourcev1.OCIRepository{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: ociName}, after); err != nil {
				t.Fatal(err)
			}
			if !after.Spec.Suspend || after.Spec.CertSecretRef != nil {
				t.Fatalf("%s: raw implicit-HTTP IPv6 OCIRepository escaped sanitization: %+v", tc.name, after.Spec)
			}
		})
	}

	// (d) Unanchored catch-all pass-through redirect (OldPrefix == "" && NewPrefix == "", Insecure == false)
	// must NOT let tenants bypass implicit plain-HTTP blocking, whereas expanded strict-HTTPS IPv6 redirect
	// targets (such as "[2001:db8:0:0:0:0:0:1]/mirror/") stay uncompressed without introducing "::1".
	catchAllStore := configstore.New()
	if err := catchAllStore.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "catchall"},
			Spec: kv1alpha1.ConfigSpec{
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{
					{
						OldPrefix: "quay.io/expanded/",
						NewPrefix: "[2001:db8:0:0:0:0:0:1]/mirror/",
					},
					{
						OldPrefix: "[2001:db8:0:0:0:0:0:1]/anchored/",
						NewPrefix: "",
					},
					{
						OldPrefix: "",
						NewPrefix: "",
					},
				},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}
	if err := PopulateOciRepository(
		&sourcev1.OCIRepository{},
		makeRel("[2001:db8::1]/anchored/app", false, false),
		global.PackageContentMediaType,
		sourcev1.OCILayerExtract,
		catchAllStore,
		OCIRepositoryOptions{AllowReleaseInsecureSource: false},
	); err == nil {
		t.Fatal("anchored expanded strict-HTTPS pass-through redirect wrongly accepted tenant ::1 reference")
	}
	var anchoredStrictOut sourcev1.OCIRepository
	if err := PopulateOciRepository(
		&anchoredStrictOut,
		makeRel("[2001:db8:0:0:0:0:0:1]/anchored/app", false, false),
		global.PackageContentMediaType,
		sourcev1.OCILayerExtract,
		catchAllStore,
		OCIRepositoryOptions{AllowReleaseInsecureSource: false},
	); err != nil || anchoredStrictOut.Spec.URL != "oci://[2001:db8:0:0:0:0:0:1]/anchored/app" {
		t.Fatalf("anchored expanded strict-HTTPS pass-through redirect failed on matching strict input: (%q, %v)", anchoredStrictOut.Spec.URL, err)
	}
	if err := PopulateOciRepository(
		&sourcev1.OCIRepository{},
		makeRel("10.96.0.50:8080/evil/pkg", false, false),
		global.PackageContentMediaType,
		sourcev1.OCILayerExtract,
		catchAllStore,
		OCIRepositoryOptions{AllowReleaseInsecureSource: false},
	); err == nil {
		t.Fatal("unanchored empty pass-through redirect wrongly exempted implicit plain-HTTP source")
	}
	var expandedOut sourcev1.OCIRepository
	if err := PopulateOciRepository(
		&expandedOut,
		makeRel("quay.io/expanded/app", false, false),
		global.PackageContentMediaType,
		sourcev1.OCILayerExtract,
		catchAllStore,
		OCIRepositoryOptions{AllowReleaseInsecureSource: false},
	); err != nil {
		t.Fatalf("expanded strict-HTTPS IPv6 redirect target failed: %v", err)
	}
	if expandedOut.Spec.URL != "oci://[2001:db8:0:0:0:0:0:1]/mirror/app" {
		t.Fatalf("expanded strict-HTTPS IPv6 redirect target introduced ::1: got %q", expandedOut.Spec.URL)
	}

	// (c) On normal or Suspended reconciles that reach handleOciRepository, a drifted raw IPv6 URL in
	// etcd is atomically rewritten in place to canonical RFC 5952 form without "::1".
	suspRel := makeRel("quay.io/corp/app", true, false)
	isCtrl := true
	driftedSusp := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "apps",
			Name:            ociName,
			UID:             types.UID("uid-oci-drifted-susp"),
			ResourceVersion: "9",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: kv1alpha1.GroupVersion.String(),
				Kind:       "Release",
				Name:       suspRel.Name,
				UID:        suspRel.UID,
				Controller: &isCtrl,
			}},
		},
		Spec: sourcev1.OCIRepositorySpec{
			URL:       "oci://[2001:db8:0:0:2::1]/corp/app",
			Reference: &sourcev1.OCIRepositoryRef{Tag: "1.0.0"},
		},
	}
	clSusp := fake.NewClientBuilder().WithScheme(scheme).WithObjects(suspRel, driftedSusp).WithStatusSubresource(suspRel, driftedSusp).Build()
	recSusp := &ReleaseReconciler{
		Client:        clSusp,
		APIReader:     clSusp,
		ConfigStore:   ipv6RedirStore,
		RoleStore:     rolestore.New(ipv6RedirStore, logr.Discard()),
		EventRecorder: record.NewFakeRecorder(16),
		Logger:        logr.Discard(),
		OCIRepositoryOptions: OCIRepositoryOptions{
			AllowReleaseInsecureSource: false,
			RestrictPackageSources:     true,
		},
	}
	_, _ = recSusp.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}})
	afterSusp := &sourcev1.OCIRepository{}
	if err := clSusp.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: ociName}, afterSusp); err != nil {
		t.Fatal(err)
	}
	if afterSusp.Spec.URL != "oci://[2001:db8::2:0:0:1]:443/corp/app" || strings.Contains(afterSusp.Spec.URL, "::1") {
		t.Fatalf("handleOciRepository did not rewrite drifted IPv6 URL to canonical RFC 5952: %q", afterSusp.Spec.URL)
	}
}
