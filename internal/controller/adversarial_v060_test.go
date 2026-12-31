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
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// switchingConfigStore swaps to next after the first Current() snapshot read,
// catching any code path that loads multiple snapshots during a single decision.
type switchingConfigStore struct {
	configstore.ConfigStore
	next  configstore.ConfigStore
	loads atomic.Int32
}

func (s *switchingConfigStore) Current() configstore.Configuration {
	n := s.loads.Add(1)
	if n == 1 {
		return s.ConfigStore.Current()
	}
	return s.next.Current()
}

func (s *switchingConfigStore) GetPackageRedirectForTransport(oldURL string, insecure bool) (*kv1alpha1.PackageRedirectSpec, string) {
	return s.Current().GetPackageRedirectForTransport(oldURL, insecure)
}

func (s *switchingConfigStore) IsPackageSourceAllowedForTransport(repo string, insecure bool) bool {
	return s.Current().IsPackageSourceAllowedForTransport(repo, insecure)
}

func mustConfigStoreFromSpec(t *testing.T, spec kv1alpha1.ConfigSpec) configstore.ConfigStore {
	t.Helper()
	st := configstore.New()
	if err := st.AddConfigs(&kv1alpha1.ConfigList{Items: []kv1alpha1.Config{{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
		Spec:       spec,
	}}}, "kubocd"); err != nil {
		t.Fatalf("AddConfigs failed: %v", err)
	}
	return st
}

func TestPopulateAndSanitizeOciRepositoryUseSingleConfigSnapshot(t *testing.T) {
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: types.UID("uid-rel-snap")},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{
				Repository: "quay.io/org/pkg",
				Tag:        "1.0.0",
			},
		},
	}

	// Case 1 (negative torn-read prevention): Config A redirects quay.io/org/ -> mirror-a.internal/org/
	// with mirror-creds while allowing only other-a.internal/, whereas Config B has no redirect and allows
	// mirror-a.internal/org/. Neither Config alone authorizes mirror-a.internal/org/ with mirror-creds.
	cfgA := mustConfigStoreFromSpec(t, kv1alpha1.ConfigSpec{
		PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
			OldPrefix: "quay.io/org/",
			NewPrefix: "mirror-a.internal/org/",
			OciAddOn:  kv1alpha1.OciAddOn{SecretRef: &fluxmeta.LocalObjectReference{Name: "mirror-creds"}},
		}},
		AllowedPackageSources: []string{"other-a.internal/"},
	})
	cfgB := mustConfigStoreFromSpec(t, kv1alpha1.ConfigSpec{
		AllowedPackageSources: []string{"mirror-a.internal/org/"},
	})
	tornAttempt := &switchingConfigStore{ConfigStore: cfgA, next: cfgB}
	out := &sourcev1.OCIRepository{}
	err := PopulateOciRepository(out, rel, "application/tar+gzip", "copy", tornAttempt, OCIRepositoryOptions{
		RestrictPackageSources: true,
	})
	if !errors.Is(err, errPackageSourceNotAllowed) {
		t.Fatalf("expected single-snapshot rejection (errPackageSourceNotAllowed), got %v", err)
	}
	if gotLoads := tornAttempt.loads.Load(); gotLoads != 1 {
		t.Fatalf("PopulateOciRepository called Current() %d times, want 1", gotLoads)
	}

	// Case 2 (positive single-snapshot consistency): Config A permits mirror-a.internal/org/ and redirects
	// to it, while Config B revokes it immediately after the snapshot is taken. PopulateOciRepository
	// completes coherently against Config A without seeing Config B mid-call.
	cfgAllowA := mustConfigStoreFromSpec(t, kv1alpha1.ConfigSpec{
		PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
			OldPrefix: "quay.io/org/",
			NewPrefix: "mirror-a.internal/org/",
			OciAddOn:  kv1alpha1.OciAddOn{SecretRef: &fluxmeta.LocalObjectReference{Name: "mirror-creds"}},
		}},
		AllowedPackageSources: []string{"mirror-a.internal/org/"},
	})
	cfgDenyB := mustConfigStoreFromSpec(t, kv1alpha1.ConfigSpec{
		AllowedPackageSources: []string{"unmatched.internal/"},
	})
	coherent := &switchingConfigStore{ConfigStore: cfgAllowA, next: cfgDenyB}
	outOK := &sourcev1.OCIRepository{}
	if err := PopulateOciRepository(outOK, rel, "application/tar+gzip", "copy", coherent, OCIRepositoryOptions{
		RestrictPackageSources: true,
	}); err != nil {
		t.Fatalf("coherent snapshot PopulateOciRepository failed: %v", err)
	}
	if gotLoads := coherent.loads.Load(); gotLoads != 1 {
		t.Fatalf("PopulateOciRepository called Current() %d times, want 1", gotLoads)
	}

	// Case 3: sanitizeDisallowedOciRepository also loads a single snapshot across redirectAppliesToExisting
	// and evaluateOciSanitization.
	scheme := runtime.NewScheme()
	_ = kv1alpha1.AddToScheme(scheme)
	_ = sourcev1.AddToScheme(scheme)
	isCtrl := true
	existing := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "apps",
			Name:            "demo-oci",
			UID:             types.UID("uid-oci-snap"),
			ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: kv1alpha1.GroupVersion.String(),
				Kind:       "Release",
				Name:       rel.Name,
				UID:        rel.UID,
				Controller: &isCtrl,
			}},
		},
		Spec: sourcev1.OCIRepositorySpec{
			URL:           "oci://mirror-a.internal/org/pkg",
			Reference:     &sourcev1.OCIRepositoryRef{Tag: "1.0.0"},
			CertSecretRef: &fluxmeta.LocalObjectReference{Name: "ca-a"},
		},
	}
	cfgCertA := mustConfigStoreFromSpec(t, kv1alpha1.ConfigSpec{
		PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
			OldPrefix: "quay.io/org/",
			NewPrefix: "mirror-a.internal/org/",
			OciAddOn:  kv1alpha1.OciAddOn{CertSecretRef: &fluxmeta.LocalObjectReference{Name: "ca-a"}},
		}},
		AllowedPackageSources: []string{"mirror-a.internal/org/"},
	})
	sanitizeStore := &switchingConfigStore{ConfigStore: cfgCertA, next: cfgDenyB}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, existing).Build()
	rec := &ReleaseReconciler{
		Client:      cl,
		APIReader:   cl,
		ConfigStore: sanitizeStore,
		OCIRepositoryOptions: OCIRepositoryOptions{
			RestrictPackageSources: true,
		},
	}
	op := &releaseOperation{ctx: context.Background(), logger: logr.Discard(), release: rel}
	if err := rec.sanitizeDisallowedOciRepository(op, existing, nil); err != nil {
		t.Fatalf("sanitizeDisallowedOciRepository failed: %v", err)
	}
	if gotLoads := sanitizeStore.loads.Load(); gotLoads != 1 {
		t.Fatalf("sanitizeDisallowedOciRepository called Current() %d times, want 1", gotLoads)
	}
}

func TestBuildInputModelBoundsMaterializedContractDefaultsAmplification(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	// Build a contract whose default object has 600 properties (~1,201 nodes per clone).
	props := make(map[string]interface{}, 600)
	for i := range 600 {
		props[fmt.Sprintf("k%03d", i)] = map[string]interface{}{
			"type":    "string",
			"default": "default-val",
		}
	}
	schemaRaw, err := json.Marshal(map[string]interface{}{
		"properties": map[string]interface{}{
			"cfg": map[string]interface{}{
				"type":       "object",
				"properties": props,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	contract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "heavy-defaults", Generation: 1, UID: types.UID("uid-heavy-1")},
		Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: schemaRaw}},
		Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady},
	}

	objs := make([]client.Object, 0, 257)
	objs = append(objs, contract)
	for i := range 256 {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "apps",
				Name:            fmt.Sprintf("c%03d", i),
				Generation:      1,
				ResourceVersion: "1",
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract: "heavy-defaults",
				Values:   &apiextensionsv1.JSON{Raw: []byte(`{}`)},
			},
			Status: kv1alpha1.ConnectionStatus{
				Phase:              kv1alpha1.ConnectionPhaseReady,
				ObservedGeneration: 1,
				ContractGeneration: 1,
				ContractUID:        contract.UID,
			},
		}
		objs = append(objs, conn)
	}

	// Render 64 allowMultiple contract-discovery inputs via Package.RenderInputs.
	pckYAML := "apiVersion: v1alpha1\nname: amp\ntag: 0.1.0\ninputs: |\n"
	for i := range 64 {
		pckYAML += fmt.Sprintf("  - alias: in%02d\n    contract: heavy-defaults\n    allowMultiple: true\n", i)
	}
	pckYAML += "modules:\n  - name: m\n    source:\n      oci:\n        repository: quay.io/org/chart\n        tag: 1.0.0\n"
	pck := &kubopackage.Package{}
	if err := misc.YamlDecode(pckYAML, pck); err != nil {
		t.Fatal(err)
	}
	if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}
	inputs, err := pck.RenderInputs(map[string]interface{}{}, "apps")
	if err != nil {
		t.Fatal(err)
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	helper := &fakeBuildInputHelper{Client: cl}

	// 1. Negative: 64 allowMultiple x 256 empty `{}` Connections x 600-field contract default
	// must fail fast with InputTooLarge instead of materializing > 16M nodes.
	start := time.Now()
	_, rerr := BuildInputModel(context.Background(), helper, "apps", inputs)
	if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "InputTooLarge" {
		t.Fatalf("expected fatal InputTooLarge on materialized contract default amplification, got %v", rerr)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("materialized default amplification check took too long: %s", elapsed)
	}

	// 2. Positive: 2 Connections under 1 allowMultiple input materialize defaults cleanly in both
	// InputModel and InputListModel AND record the watched KindClusterContract entry (M3).
	clSmall := fake.NewClientBuilder().WithScheme(scheme).WithObjects(contract, objs[1], objs[2]).Build()
	resOK, rerr := BuildInputModel(context.Background(), &fakeBuildInputHelper{Client: clSmall}, "apps", inputs[:1])
	if rerr != nil {
		t.Fatalf("small allowMultiple BuildInputModel failed: %v", rerr)
	}
	listVal, ok := resOK.InputListModel["in00"].([]map[string]interface{})
	if !ok || len(listVal) != 2 {
		t.Fatalf("expected 2 materialized items in InputListModel[in00], got %T (%d)", resOK.InputListModel["in00"], len(listVal))
	}
	hasContractWatch := false
	for _, w := range resOK.WatchedInputConnections {
		if w.Kind == kv1alpha1.KindClusterContract && w.Namespace == "apps" && w.Name == "heavy-defaults" {
			hasContractWatch = true
		}
	}
	if !hasContractWatch {
		t.Fatalf("expected KindClusterContract watch entry in WatchedInputConnections, got %+v", resOK.WatchedInputConnections)
	}
}

func TestBoundClaimRaceWhenConnectionUpdatesValuesBreakingCELRequirement(t *testing.T) {
	contract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-role-v1", Generation: 1, UID: types.UID("uid-pg-role-v1")},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{
				"properties": {
					"host": {"type": "string", "required": true},
					"role": {"type": "string", "enum": ["primary", "replica"], "required": true}
				}
			}`)},
			Claim: &kv1alpha1.ContractClaim{
				Requirements: &apiextensionsv1.JSON{Raw: []byte(`{
					"properties": {
						"role": {"type": "string"}
					}
				}`)},
				Checks: map[string]string{
					"role": "connection.role == claim.role",
				},
			},
		},
		Status: kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady},
	}

	const pkgYAML = `
apiVersion: v1alpha1
name: app
tag: 0.1.0
schema:
  parameters:
    properties:
      db:
        type: claim
        required: true
        contract: pg-role-v1
        requirements:
          role: primary
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
    values: |
      dbHost: {{ .Parameters.db.host }}
      dbRole: {{ .Parameters.db.role }}
`
	bed := newReleaseTestbed(t, pkgYAML, `{"db": {"connection": "ext-pg"}}`, "", withConnectionsGate)
	if err := bed.client.Create(context.Background(), contract); err != nil {
		t.Fatal(err)
	}
	conn := &kv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "ext-pg"},
		Spec: kv1alpha1.ConnectionSpec{
			Contract: "pg-role-v1",
			Values:   &apiextensionsv1.JSON{Raw: []byte(`{"host": "pg.demo", "role": "primary"}`)},
		},
	}
	if err := bed.client.Create(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	conn.Status = kv1alpha1.ConnectionStatus{
		Phase:              kv1alpha1.ConnectionPhaseReady,
		ObservedGeneration: conn.Generation,
		ContractGeneration: contract.Generation,
		ContractUID:        contract.UID,
	}
	if err := bed.client.Status().Update(context.Background(), conn); err != nil {
		t.Fatal(err)
	}

	// First reconcile creates Claim demo-db; mark Claim BOUND as ClaimReconciler would.
	bed.reconcile(t)
	claim := bed.claim(t, "demo-db")
	if claim == nil {
		t.Fatal("expected Claim demo-db to be created")
	}
	claim.Status = kv1alpha1.ClaimStatus{
		Phase:              kv1alpha1.ClaimPhaseBound,
		Connection:         "ext-pg",
		ObservedGeneration: claim.Generation,
	}
	if err := bed.client.Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}

	// Simulate the race window: ext-pg updates to role=replica (still schema-valid and READY at gen 2)
	// BEFORE ClaimReconciler runs, so Claim demo-db still carries status.phase == BOUND.
	liveConn := &kv1alpha1.Connection{}
	if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "ext-pg"}, liveConn); err != nil {
		t.Fatal(err)
	}
	liveConn.Spec.Values = &apiextensionsv1.JSON{Raw: []byte(`{"host": "pg.demo", "role": "replica"}`)}
	if err := bed.client.Update(context.Background(), liveConn); err != nil {
		t.Fatal(err)
	}
	liveConn.Status = kv1alpha1.ConnectionStatus{
		Phase:              kv1alpha1.ConnectionPhaseReady,
		ObservedGeneration: liveConn.Generation,
		ContractGeneration: contract.Generation,
		ContractUID:        contract.UID,
	}
	if err := bed.client.Status().Update(context.Background(), liveConn); err != nil {
		t.Fatal(err)
	}

	// ReleaseReconciler MUST detect the unmet CEL requirement on the consumed values and wait in WAIT_CLAIMS
	// instead of rendering a HelmRelease with role=replica.
	bed.reconcile(t).mustReportEvent(t, "claim 'demo-db': requirement 'role' is not met by connection 'ext-pg'")
	if gotPhase := bed.phase(t); gotPhase != kv1alpha1.ReleasePhaseWaitClaims {
		t.Fatalf("expected WAIT_CLAIMS when bound Connection violates Claim CEL check, got %q", gotPhase)
	}
	hr := &fluxv2.HelmRelease{}
	if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-main"}, hr); err == nil {
		t.Fatalf("HelmRelease must not be created with violating Connection values: %s", hr.Spec.Values.Raw)
	}

	// Once Connection returns to role=primary, Release proceeds and renders HelmRelease cleanly.
	if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "ext-pg"}, liveConn); err != nil {
		t.Fatal(err)
	}
	liveConn.Spec.Values = &apiextensionsv1.JSON{Raw: []byte(`{"host": "pg.demo", "role": "primary"}`)}
	if err := bed.client.Update(context.Background(), liveConn); err != nil {
		t.Fatal(err)
	}
	liveConn.Status = kv1alpha1.ConnectionStatus{
		Phase:              kv1alpha1.ConnectionPhaseReady,
		ObservedGeneration: liveConn.Generation,
		ContractGeneration: contract.Generation,
		ContractUID:        contract.UID,
	}
	if err := bed.client.Status().Update(context.Background(), liveConn); err != nil {
		t.Fatal(err)
	}
	bed.reconcile(t)
	if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-main"}, hr); err != nil {
		t.Fatalf("expected HelmRelease once Connection satisfies Claim CEL requirement, phase=%q: %v", bed.phase(t), err)
	}
	if !strings.Contains(string(hr.Spec.Values.Raw), `"dbRole":"primary"`) {
		t.Fatalf("unexpected rendered HelmRelease values: %s", hr.Spec.Values.Raw)
	}
}

func TestOptionalContractInputRecordsContractWatchEvenWhenNoConnectionExists(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const optPkgYAML = `
apiVersion: v1alpha1
name: opt
tag: 0.1.0
inputs: |
  - alias: optdb
    contract: postgres-v1
    optional: true
  - alias: relout
    contract: redis-v1
    optional: true
    releaseRef:
      name: missing-provider
modules:
  - name: m
    source:
      oci:
        repository: quay.io/org/chart
        tag: 1.0.0
`
	pck := &kubopackage.Package{}
	if err := misc.YamlDecode(optPkgYAML, pck); err != nil {
		t.Fatal(err)
	}
	if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}
	inputs, err := pck.RenderInputs(map[string]interface{}{}, "apps")
	if err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	res, rerr := BuildInputModel(context.Background(), &fakeBuildInputHelper{Client: cl}, "apps", inputs)
	if rerr != nil {
		t.Fatalf("BuildInputModel failed on optional empty contract discovery: %v", rerr)
	}
	want := []kv1alpha1.InputConnectionReference{
		{Kind: kv1alpha1.KindClusterContract, Namespace: "apps", Name: "postgres-v1"},
		{Kind: kv1alpha1.KindClusterContract, Namespace: "apps", Name: "redis-v1"},
	}
	if len(res.WatchedInputConnections) != len(want) ||
		res.WatchedInputConnections[0] != want[0] ||
		res.WatchedInputConnections[1] != want[1] {
		t.Fatalf("WatchedInputConnections = %+v, want %+v", res.WatchedInputConnections, want)
	}
}

func TestServedRevisionMarkerRespectsPublishedStorageLimitAndScaleBudgetIsMonotonic(t *testing.T) {
	// 1. L5: scaleArchiveBudget is strictly monotonic non-decreasing across overflow boundaries.
	for _, mult := range []int64{2, 4} {
		for _, maxCap := range []int64{0, 1 << 20} {
			var prev int64
			for _, base := range []int64{1, 1024, 1 << 20, 64 << 20, math.MaxInt64 / 4, math.MaxInt64/4 + 1, math.MaxInt64 / 2, math.MaxInt64/2 + 1, math.MaxInt64} {
				got := scaleArchiveBudget(base, mult, maxCap)
				if got < base {
					t.Fatalf("scaleArchiveBudget(%d, %d, %d) = %d < base", base, mult, maxCap, got)
				}
				if got < prev {
					t.Fatalf("non-monotonic scaleArchiveBudget at base=%d (mult=%d, maxCap=%d): got %d < prev %d", base, mult, maxCap, got, prev)
				}
				prev = got
			}
		}
	}

	// 2. M4: Direct markServedRevisionAndPrune re-verifies ChartStorageLimit under publishMu
	// and refuses to exceed quota when unreserved disk usage is already at limit.
	serverRoot := t.TempDir()
	hrOther := filepath.Join(serverRoot, "hr", "other", "rel", "aaaaaaaaaaaa")
	if err := os.MkdirAll(hrOther, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hrOther, "index.yaml"), make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &ReleaseReconciler{
		ServerRoot:              serverRoot,
		MaxServerPublishedBytes: 210,
	}
	rev := "1.0.0@sha256:" + strings.Repeat("b", 64)
	metaA := filepath.Join(serverRoot, "meta", "apps", "rel-a")
	hrA := filepath.Join(serverRoot, "hr", "apps", "rel-a")
	rerr := rec.markServedRevisionAndPrune(hrA, metaA, rev, strings.Repeat("b", 64))
	if rerr == nil || rerr.GetEventReason() != "ChartStorageLimit" {
		t.Fatalf("expected ChartStorageLimit when writing served-revision.txt past quota, got %v", rerr)
	}
	if _, statErr := os.Stat(filepath.Join(metaA, servedRevisionFileName)); !os.IsNotExist(statErr) {
		t.Fatalf("served-revision.txt must not be written when over ChartStorageLimit, statErr=%v", statErr)
	}

	// 3. M4 reservation: when persistPackageMetadata wrote the physical reservation file, releasing
	// the reservation inside markServedRevisionAndPrune lets served-revision.txt commit cleanly at exact quota.
	stageDir := t.TempDir()
	for _, fn := range []string{"original.yaml", "status.yaml"} {
		if err := os.WriteFile(filepath.Join(stageDir, fn), []byte("a: 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stageRoot.Close() }()
	recWithQuota := &ReleaseReconciler{
		ServerRoot:              serverRoot,
		Fetcher:                 NewPackageFetcher(DefaultPackageLimits, 0, t.TempDir()),
		MaxServerPublishedBytes: 200 + 5 + 5 + int64(len(rev))*2,
	}
	if perr := recWithQuota.persistPackageMetadata(stageRoot, metaA, rev); perr != nil {
		t.Fatalf("persistPackageMetadata failed: %v", perr)
	}
	// Concurrent consumer sees the reserved bytes already accounted in metaRoot and cannot steal them.
	if berr := recWithQuota.checkPublishedStorageBudget(nil, "", nil, nil, 1); berr == nil || berr.GetEventReason() != "ChartStorageLimit" {
		t.Fatalf("expected concurrent 1-byte publication to be blocked by reserved served-revision bytes, got %v", berr)
	}
	// Original Release commits served-revision.txt cleanly within the exact quota.
	if merr := recWithQuota.markServedRevisionAndPrune(hrA, metaA, rev, strings.Repeat("b", 64)); merr != nil {
		t.Fatalf("markServedRevisionAndPrune with valid reservation failed: %v", merr)
	}
	gotServed, err := os.ReadFile(filepath.Join(metaA, servedRevisionFileName))
	if err != nil || string(gotServed) != rev {
		t.Fatalf("served-revision.txt = %q (%v), want %q", gotServed, err, rev)
	}
}
