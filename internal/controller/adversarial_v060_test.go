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
	"kubocd/internal/kuboschema"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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

// blobInputs returns a helper serving READY connections of a contract, by name, and the inputs referencing them.
func blobInputs(t *testing.T, properties map[string]interface{}, values map[string]string) (
	BuildInputModelHelper, func(names ...string) []*kubopackage.InputRendered,
) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	schemaRaw, err := json.Marshal(map[string]interface{}{
		"$schema": "http://json-schema.org/draft-07/schema#", "type": "object", "properties": properties,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The contracts cache is keyed by UID: each test needs its own.
	contract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "blob-v1", Generation: 1, UID: types.UID(t.Name())},
		Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: schemaRaw}},
		Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
	}
	objs := make([]client.Object, 0, len(values)+1)
	objs = append(objs, contract)
	for name, raw := range values {
		objs = append(objs, &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name, Generation: 1},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "blob-v1", Values: &apiextensionsv1.JSON{Raw: []byte(raw)}},
			Status: kv1alpha1.ConnectionStatus{
				Phase:              kv1alpha1.ConnectionPhaseReady,
				ObservedGeneration: 1,
				ContractKind:       kv1alpha1.KindClusterContract,
				ContractGeneration: 1,
				ContractUID:        contract.UID,
			},
		})
	}
	helper := &fakeBuildInputHelper{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()}
	return helper, func(names ...string) []*kubopackage.InputRendered {
		inputs := make([]*kubopackage.InputRendered, len(names))
		for i, name := range names {
			inputs[i] = &kubopackage.InputRendered{Contract: "blob-v1", Alias: name}
			inputs[i].ConnectionRef.Namespace = "apps"
			inputs[i].ConnectionRef.Name = name
		}
		return inputs
	}
}

func TestBuildInputModelBudgetIgnoresOverriddenDefaultsInAnyInputOrder(t *testing.T) {
	helper, inputs := blobInputs(t, map[string]interface{}{
		"blob": map[string]interface{}{
			"type":    []string{"object", "string"},
			"default": map[string]interface{}{"data": strings.Repeat("x", 950<<10)},
		},
	}, map[string]string{"e1": `{}`, "e2": `{}`, "e3": `{}`, "e4": `{}`, "e5": `{}`, "tiny": `{"blob":"tiny"}`})

	first, rerr := BuildInputModel(context.Background(), helper, "apps", inputs("tiny", "e1", "e2", "e3", "e4"))
	if rerr != nil {
		t.Fatalf("overriding connection at input#1: %v", rerr)
	}
	last, rerr := BuildInputModel(context.Background(), helper, "apps", inputs("e1", "e2", "e3", "e4", "tiny"))
	if rerr != nil {
		t.Fatalf("overriding connection at input#5: %v", rerr)
	}
	if len(first.InputModel) != 5 || !reflect.DeepEqual(first.InputModel, last.InputModel) {
		t.Fatal("the input model depends on the order of the inputs")
	}
	if first.materializedBytes != last.materializedBytes || first.materializedNodes != last.materializedNodes {
		t.Fatal("the materialized budget depends on the order of the inputs")
	}
	if _, rerr := BuildInputModel(context.Background(), helper, "apps", inputs("e1", "e2", "e3", "e4", "e5")); rerr == nil ||
		!rerr.IsFatal() || rerr.GetEventReason() != "InputTooLarge" {
		t.Fatalf("expected fatal InputTooLarge on 5 materialized defaults, got %v", rerr)
	}
}

func TestBuildInputModelAcceptsAnOverriddenDefaultLargerThanTheBudget(t *testing.T) {
	// A number takes 2 bytes in the schema and 24 in the budget, so a valid schema can hold a default over the budget.
	helper, inputs := blobInputs(t, map[string]interface{}{
		"blob": map[string]interface{}{
			"type":    []string{"array", "string"},
			"default": []interface{}{strings.Repeat("x", MaxMaterializedInputBytes-100<<10), make([]int, 9000)},
		},
	}, map[string]string{"empty": `{}`, "tiny": `{"blob":"tiny"}`})

	got, rerr := BuildInputModel(context.Background(), helper, "apps", inputs("tiny"))
	if rerr != nil {
		t.Fatalf("overridden default: %v", rerr)
	}
	if !reflect.DeepEqual(got.InputModel["tiny"], map[string]interface{}{"blob": "tiny"}) {
		t.Fatal("got other values than those of the connection")
	}
	if _, rerr := BuildInputModel(context.Background(), helper, "apps", inputs("empty")); rerr == nil ||
		rerr.GetEventReason() != "InputTooLarge" {
		t.Fatalf("expected InputTooLarge on the materialized default, got %v", rerr)
	}
}

func TestParseValueMatchesMergeMapsWithoutSharingTheDefaults(t *testing.T) {
	const defaultsRaw = `{"s":"text","n":1,"z":null,"list":[1,{"a":"b"},[]],"m":{"a":"1","deep":{"x":true,"y":[1,2]}},"e":{}}`
	decode := func(raw string) map[string]interface{} {
		out := make(map[string]interface{})
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, overrides := range []string{
		`{}`,
		`{"m":{}}`,
		`{"m":{"deep":{"x":false,"new":{"k":"v"}}},"e":{"k":1}}`,
		`{"m":"scalar","list":["short"],"s":{"now":"map"}}`,
		`{"m":null,"s":null,"list":null,"extra":{"a":[{}]}}`,
	} {
		defaults := decode(defaultsRaw)
		want := misc.MergeMaps(clonePlainMap(defaults), decode(overrides))
		wantBytes, wantNodes, _ := measurePlainValueBounds(want, math.MaxInt, math.MaxInt)
		conn := &kv1alpha1.Connection{Spec: kv1alpha1.ConnectionSpec{Values: &apiextensionsv1.JSON{Raw: []byte(overrides)}}}

		collector := &BuildInputModelResult{}
		got, rerr := parseValue(0, conn, connectionEligibilityEntry{defaultValues: defaults}, collector)
		if rerr != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("overrides %s: got %v (%v), want %v", overrides, got, rerr, want)
		}
		if collector.materializedBytes != wantBytes || collector.materializedNodes != wantNodes {
			t.Fatalf("overrides %s: charged %d bytes / %d nodes, want %d / %d", overrides,
				collector.materializedBytes, collector.materializedNodes, wantBytes, wantNodes)
		}
		var mutate func(v interface{})
		mutate = func(v interface{}) {
			switch x := v.(type) {
			case map[string]interface{}:
				for _, item := range x {
					mutate(item)
				}
				x["mutated"] = true
			case []interface{}:
				for i, item := range x {
					mutate(item)
					x[i] = "mutated"
				}
			}
		}
		mutate(got)
		if !reflect.DeepEqual(defaults, decode(defaultsRaw)) {
			t.Fatalf("overrides %s: the result shares the defaults of the contract", overrides)
		}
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

	// 4. Transient failure writing served-revision.txt preserves .served-revision.reserve so no other Release steals it.
	transientRoot := t.TempDir()
	metaTransient := filepath.Join(transientRoot, "meta", "apps", "rel-transient")
	hrTransient := filepath.Join(transientRoot, "hr", "apps", "rel-transient")
	recTransient := &ReleaseReconciler{
		ServerRoot:              transientRoot,
		Fetcher:                 NewPackageFetcher(DefaultPackageLimits, 0, t.TempDir()),
		MaxServerPublishedBytes: 5 + 5 + int64(len(rev))*2,
	}
	if perr := recTransient.persistPackageMetadata(stageRoot, metaTransient, rev); perr != nil {
		t.Fatalf("persistPackageMetadata transient setup failed: %v", perr)
	}
	obstructPath := filepath.Join(metaTransient, servedRevisionFileName)
	if err := os.Mkdir(obstructPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if merr := recTransient.markServedRevisionAndPrune(hrTransient, metaTransient, rev, strings.Repeat("b", 64)); merr == nil {
		t.Fatal("expected markServedRevisionAndPrune to fail while served-revision.txt is obstructed")
	}
	_ = os.Remove(obstructPath)
	if _, statErr := os.Stat(filepath.Join(metaTransient, servedRevisionReserveFileName)); statErr != nil {
		t.Fatalf("expected .served-revision.reserve to survive failed writeFileAtomic, got %v", statErr)
	}
	if merr := recTransient.markServedRevisionAndPrune(hrTransient, metaTransient, rev, strings.Repeat("b", 64)); merr != nil {
		t.Fatalf("expected retry of markServedRevisionAndPrune to succeed with intact reservation: %v", merr)
	}
}

func TestWave2InputBudgetsAndContractObservedGeneration(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := fluxv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	// 1. measurePlainValueBounds counts 1 node per map value so a 30,000-field Connection passes even with allowMultiple.
	bigValues := make(map[string]interface{}, 30000)
	for i := range 30000 {
		bigValues[fmt.Sprintf("k%d", i)] = "v"
	}
	bigRaw, err := json.Marshal(bigValues)
	if err != nil {
		t.Fatal(err)
	}
	ccSimple := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "wide-v1", Generation: 1, UID: types.UID("uid-wide")},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object"}`)},
		},
		Status: kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
	}
	wideConn := &kv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "wide-c", Generation: 1},
		Spec:       kv1alpha1.ConnectionSpec{Contract: "wide-v1", Values: &apiextensionsv1.JSON{Raw: bigRaw}},
		Status: kv1alpha1.ConnectionStatus{
			Phase:              kv1alpha1.ConnectionPhaseReady,
			ObservedGeneration: 1,
			ContractKind:       kv1alpha1.KindClusterContract,
			ContractGeneration: 1,
			ContractUID:        ccSimple.UID,
		},
	}
	clWide := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ccSimple, wideConn).Build()
	const widePkgYAML = `
apiVersion: v1alpha1
name: wide
tag: 0.1.0
inputs: |
  - alias: wide
    contract: wide-v1
    allowMultiple: true
modules:
  - name: m
    source:
      oci:
        repository: quay.io/org/chart
        tag: 1.0.0
`
	widePck := &kubopackage.Package{}
	if err := misc.YamlDecode(widePkgYAML, widePck); err != nil {
		t.Fatal(err)
	}
	if err := widePck.Groom(nil, tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}
	wideInputs, err := widePck.RenderInputs(map[string]interface{}{}, "apps")
	if err != nil {
		t.Fatal(err)
	}
	resWide, rerr := BuildInputModel(context.Background(), &fakeBuildInputHelper{Client: clWide}, "apps", wideInputs)
	if rerr != nil || resWide.InputModel["wide"] == nil || resWide.InputListModel["wide"] == nil {
		t.Fatalf("expected 30,000-field Connection with allowMultiple to pass, got err=%v", rerr)
	}

	// 2. checkEligible charges contract defaultBytes against MaxConnectionEvalBytes across 256 empty Connections.
	heavyProps := make(map[string]interface{}, 200)
	for i := range 200 {
		heavyProps[fmt.Sprintf("p%03d", i)] = map[string]interface{}{
			"type":    "string",
			"default": strings.Repeat("d", 5000),
		}
	}
	heavySchema, err := json.Marshal(map[string]interface{}{
		"$schema":    "http://json-schema.org/draft-07/schema#",
		"type":       "object",
		"properties": heavyProps,
		"required":   []string{"missingField"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ccHeavy := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "heavy-eval", Generation: 1, UID: types.UID("uid-heavy-eval")},
		Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: heavySchema}},
		Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
	}
	objs := make([]client.Object, 0, 257)
	objs = append(objs, ccHeavy)
	evalInputs := make([]*kubopackage.InputRendered, 256)
	for i := range 256 {
		name := fmt.Sprintf("he-%03d", i)
		objs = append(objs, &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name, Generation: 1},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "heavy-eval", Values: &apiextensionsv1.JSON{Raw: []byte(`{}`)}},
			Status: kv1alpha1.ConnectionStatus{
				Phase:              kv1alpha1.ConnectionPhaseReady,
				ObservedGeneration: 1,
				ContractKind:       kv1alpha1.KindClusterContract,
				ContractGeneration: 1,
				ContractUID:        ccHeavy.UID,
			},
		})
		ci := &kubopackage.InputRendered{Contract: "heavy-eval", Alias: fmt.Sprintf("a%03d", i), Optional: true}
		ci.ConnectionRef.Namespace = "apps"
		ci.ConnectionRef.Name = name
		evalInputs[i] = ci
	}
	clHeavy := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	if _, rerr := BuildInputModel(context.Background(), &fakeBuildInputHelper{Client: clHeavy}, "apps", evalInputs); rerr == nil ||
		rerr.GetEventReason() != "InputTooLarge" {
		t.Fatalf("expected InputTooLarge on 256x1MiB contract default evaluation bomb, got %v", rerr)
	}

	// 3. GenerateRefInputs caps array expansion at MaxWatchedInputConnections before allocating thousands of entries.
	hugeArr := make([]interface{}, 5000)
	for i := range hugeArr {
		hugeArr[i] = "c1"
	}
	decls := []kuboschema.ConnectionDecl{{Path: []string{"items", "[]"}, Contract: "wide-v1"}}
	if _, _, gerr := GenerateRefInputs(nil, decls, nil, map[string]interface{}{"items": hugeArr}, "apps", nil); gerr == nil ||
		!strings.Contains(gerr.Error(), "exceed the maximum") {
		t.Fatalf("expected GenerateRefInputs cap error on 5000-element array, got %v", gerr)
	}

	// 4. ClusterContract ObservedGeneration lag or broken Gen-2 Claim CEL blocks ConnectionReconciler and BuildInputModel.
	ccGen2Broken := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-gen2", Generation: 2, UID: types.UID("uid-gen2"), ResourceVersion: "2"},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{"properties":{"host":{"type":"string"}}}`)},
			Claim: &kv1alpha1.ContractClaim{
				Requirements: &apiextensionsv1.JSON{Raw: []byte(`{"properties":{"v":{"type":"string"}}}`)},
				Checks:       map[string]string{"v": "connection.v === broken("},
			},
		},
		Status: kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
	}
	connGen2 := &kv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "pg-c", Generation: 1, UID: types.UID("uid-pg-c")},
		Spec:       kv1alpha1.ConnectionSpec{Contract: "pg-gen2", Values: &apiextensionsv1.JSON{Raw: []byte(`{"host":"pg"}`)}},
	}
	clGen2 := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ccGen2Broken, connGen2).
		WithStatusSubresource(ccGen2Broken, connGen2).
		Build()
	connRec := &ConnectionReconciler{Client: clGen2, EventRecorder: record.NewFakeRecorder(8), Logger: logr.Discard()}
	if _, err := connRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "pg-c"}}); err == nil {
		t.Fatal("expected ConnectionReconciler to refuse unobserved Gen-2 ClusterContract")
	}
	gotConnGen2 := &kv1alpha1.Connection{}
	if err := clGen2.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "pg-c"}, gotConnGen2); err != nil {
		t.Fatal(err)
	}
	if gotConnGen2.Status.Phase == kv1alpha1.ConnectionPhaseReady {
		t.Fatalf("Connection wrongly became READY against unobserved/invalid Gen-2 ClusterContract: %+v", gotConnGen2.Status)
	}
}

func TestWave2OrphanHelmReleaseSyncPruneAndErrorWatches(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := fluxv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	// 5. deleteOrphanHelmReleases queries APIReader when Release is not in steady READY, pinning and deleting live orphans.
	isCtrl := true
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: types.UID("uid-demo"), Generation: 2},
		Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseWaitHelmRepo, ObservedGeneration: 1},
	}
	ownerRef := []metav1.OwnerReference{{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       rel.Name,
		UID:        rel.UID,
		Controller: &isCtrl,
	}}
	hrKeep := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo-keep", UID: types.UID("uid-keep"), ResourceVersion: "1", OwnerReferences: ownerRef},
		Spec: fluxv2.HelmReleaseSpec{
			ServiceAccountName: "tenant-sa",
			Chart: &fluxv2.HelmChartTemplate{
				Spec: fluxv2.HelmChartTemplateSpec{
					Chart: "c", Version: "1.0.0",
					SourceRef: fluxv2.CrossNamespaceObjectReference{Kind: sourcev1.HelmRepositoryKind, Name: "kcd-demo"},
				},
			},
		},
	}
	hrOrphan := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo-orphan", UID: types.UID("uid-orphan"), ResourceVersion: "1", OwnerReferences: ownerRef},
		Spec: fluxv2.HelmReleaseSpec{
			Chart: &fluxv2.HelmChartTemplate{
				Spec: fluxv2.HelmChartTemplateSpec{
					Chart: "c", Version: "1.0.0",
					SourceRef: fluxv2.CrossNamespaceObjectReference{Kind: sourcev1.HelmRepositoryKind, Name: "kcd-demo"},
				},
			},
		},
	}
	liveCl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, hrKeep, hrOrphan).Build()
	staleCl := interceptor.NewClient(liveCl, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if hrList, ok := list.(*fluxv2.HelmReleaseList); ok {
				hrList.Items = []fluxv2.HelmRelease{*hrKeep.DeepCopy()}
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	recOrphan := &ReleaseReconciler{
		Client:               staleCl,
		APIReader:            liveCl,
		Logger:               logr.Discard(),
		OCIRepositoryOptions: OCIRepositoryOptions{ExecutionIdentity: "tenant-sa"},
	}
	opOrphan := &releaseOperation{ctx: context.Background(), logger: logr.Discard(), release: rel, helmRepositoryName: "kcd-demo"}
	if _, oerr := recOrphan.deleteOrphanHelmReleases(opOrphan, map[string]struct{}{"demo-keep": {}}); oerr != nil {
		t.Fatalf("deleteOrphanHelmReleases failed: %v", oerr)
	}
	if err := liveCl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-orphan"}, &fluxv2.HelmRelease{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected live orphan HelmRelease absent from cache to be deleted via APIReader, got err=%v", err)
	}

	// 6. pruneOrphanedPublishedDirs reclaims unserved digest directories on active Releases.
	pruneRoot := t.TempDir()
	servedHex := strings.Repeat("1", 64)
	deadHex := strings.Repeat("2", 64)
	for _, h := range []string{servedHex, deadHex} {
		d := filepath.Join(pruneRoot, "hr", "apps", "demo", h)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "index.yaml"), []byte("apiVersion: v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	metaDemo := filepath.Join(pruneRoot, "meta", "apps", "demo")
	if err := os.MkdirAll(metaDemo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metaDemo, "revision.txt"), []byte("1.0.0@sha256:"+servedHex), 0o600); err != nil {
		t.Fatal(err)
	}
	recPrune := &ReleaseReconciler{
		Client:     liveCl,
		APIReader:  liveCl,
		ServerRoot: pruneRoot,
		Logger:     logr.Discard(),
	}
	if !recPrune.pruneOrphanedPublishedDirs() {
		t.Fatal("expected pruneOrphanedPublishedDirs to report removed=true")
	}
	if _, err := os.Stat(filepath.Join(pruneRoot, "hr", "apps", "demo", deadHex)); !os.IsNotExist(err) {
		t.Fatalf("expected unserved digest dir %s to be reclaimed on live Release, err=%v", deadHex[:12], err)
	}
	if _, err := os.Stat(filepath.Join(pruneRoot, "hr", "apps", "demo", servedHex)); err != nil {
		t.Fatalf("expected served digest dir %s to be preserved, err=%v", servedHex[:12], err)
	}

	// 7. Fatal InputTooLarge persists Status.WatchedInputConnections so shrinking oversized Connections wakes the Release.
	const bigInputsPkg = `
apiVersion: v1alpha1
name: app
tag: 0.1.0
inputs: |
  - contract: pg-big
    alias: db1
    connectionRef:
      name: c1
  - contract: pg-big
    alias: db2
    connectionRef:
      name: c2
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`
	bed := newReleaseTestbed(t, bigInputsPkg, `{}`, "", withConnectionsGate)
	ccBig := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-big", Generation: 1, UID: types.UID("uid-pg-big")},
		Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(`{"properties":{"blob":{"type":"string"}}}`)}},
		Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
	}
	if err := bed.client.Create(context.Background(), ccBig); err != nil {
		t.Fatal(err)
	}
	payload25 := []byte(`{"blob":"` + strings.Repeat("x", (2<<20)+(512<<10)) + `"}`)
	for _, cname := range []string{"c1", "c2"} {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: cname, Generation: 1},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "pg-big", Values: &apiextensionsv1.JSON{Raw: payload25}},
		}
		if err := bed.client.Create(context.Background(), conn); err != nil {
			t.Fatal(err)
		}
		conn.Status = kv1alpha1.ConnectionStatus{
			Phase:              kv1alpha1.ConnectionPhaseReady,
			ObservedGeneration: 1,
			ContractKind:       kv1alpha1.KindClusterContract,
			ContractGeneration: 1,
			ContractUID:        ccBig.UID,
		}
		if err := bed.client.Status().Update(context.Background(), conn); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bed.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}}); err != nil {
		t.Fatalf("unexpected non-fatal reconcile error: %v", err)
	}
	gotDemo := &kv1alpha1.Release{}
	if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, gotDemo); err != nil {
		t.Fatal(err)
	}
	if gotDemo.Status.Phase != kv1alpha1.ReleasePhaseError || len(gotDemo.Status.WatchedInputConnections) < 2 {
		t.Fatalf("expected ERROR Release to retain WatchedInputConnections, got phase=%s watched=%+v",
			gotDemo.Status.Phase, gotDemo.Status.WatchedInputConnections)
	}
}

func TestWave3OptionalParentClaimAndStaticValidation(t *testing.T) {
	// 1. Optional parent object containing a required claim succeeds when parent is omitted,
	// and fails when parent object is explicitly provided without its required claim child.
	const optClaimPkg = `
apiVersion: v1alpha1
name: app
tag: 0.1.0
schema:
  parameters:
    properties:
      externalAuth:
        type: object
        properties:
          oidc:
            type: claim
            required: true
            contract: oidc-provider
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`
	bed := newReleaseTestbed(t, optClaimPkg, `{}`, "", withConnectionsGate)
	if _, err := bed.reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"},
	}); err != nil {
		t.Fatalf("omitted optional parent containing required claim failed Reconcile: %v", err)
	}
	gotRel := &kv1alpha1.Release{}
	if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, gotRel); err != nil {
		t.Fatal(err)
	}
	if gotRel.Status.Phase == kv1alpha1.ReleasePhaseError {
		t.Fatalf("omitted optional parent should not enter ERROR, got msg=%q", gotRel.Status.Message)
	}
	// Present empty parent object must require the child claim.
	bedPresent := newReleaseTestbed(t, optClaimPkg, `{"externalAuth":{}}`, "", withConnectionsGate)
	if _, err := bedPresent.reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := bedPresent.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, gotRel); err != nil {
		t.Fatal(err)
	}
	if gotRel.Status.Phase != kv1alpha1.ReleasePhaseError {
		t.Fatalf("expected ERROR when externalAuth={} omits required child claim, got phase=%s", gotRel.Status.Phase)
	}

	// 2. ValidateReleaseSpecStatic enforces role syntax and disabled moduleOverrides specPatch bounds offline.
	badRoleRel := &kv1alpha1.Release{
		Spec: kv1alpha1.ReleaseSpec{Roles: []string{""}},
	}
	if rerr := ValidateReleaseSpecStatic(badRoleRel); rerr == nil || rerr.GetEventReason() != "InvalidRoles" {
		t.Fatalf("expected InvalidRoles from ValidateReleaseSpecStatic, got %v", rerr)
	}
	bigPatchRel := &kv1alpha1.Release{
		Spec: kv1alpha1.ReleaseSpec{
			ModuleOverrides: []kv1alpha1.ModuleOverrideSpec{{
				Module:    "disabled-mod",
				SpecPatch: &apiextensionsv1.JSON{Raw: []byte(`{"x":"` + strings.Repeat("a", MaxSpecPatchRawBytes) + `"}`)},
			}},
		},
	}
	if rerr := ValidateReleaseSpecStatic(bigPatchRel); rerr == nil || rerr.GetEventReason() != "InvalidSpecPatch" {
		t.Fatalf("expected InvalidSpecPatch on oversized disabled moduleOverride, got %v", rerr)
	}
}

func TestWave3SteadyReadyPruneFailSafeAndWrongContractWatch(t *testing.T) {
	// 1. pruneOrphanedPublishedDirs preserves BOTH hr/<ns>/<rel> and meta/<ns>/<rel> on transient API errors.
	srvRoot := t.TempDir()
	hrPath := filepath.Join(srvRoot, "hr", "apps", "demo", "deadbeef")
	metaPath := filepath.Join(srvRoot, "meta", "apps", "demo")
	if err := os.MkdirAll(hrPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(metaPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metaPath, ".transient"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	errScheme := runtime.NewScheme()
	_ = kv1alpha1.AddToScheme(errScheme)
	transientClient := fake.NewClientBuilder().WithScheme(errScheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return apierrors.NewServiceUnavailable("apiserver temporarily unavailable")
		},
	}).Build()
	rec := &ReleaseReconciler{Client: transientClient, APIReader: transientClient, ServerRoot: srvRoot}
	if rec.pruneOrphanedPublishedDirs() {
		t.Fatal("pruneOrphanedPublishedDirs reported removal during transient API error")
	}
	for _, p := range []string{hrPath, filepath.Join(metaPath, ".transient")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected %s to survive transient API error: %v", p, err)
		}
	}

	// 2. isSteadyReadyRevision avoids uncached HelmRelease APIReader.List on steady READY reconciles
	// and issues APIReader.List when the OCI revision advances.
	var uncachedHRLists atomic.Int32
	listScheme := runtime.NewScheme()
	_ = kv1alpha1.AddToScheme(listScheme)
	_ = fluxv2.AddToScheme(listScheme)
	baseClient := fake.NewClientBuilder().WithScheme(listScheme).Build()
	countingReader := interceptor.NewClient(baseClient, interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*fluxv2.HelmReleaseList); ok {
				uncachedHRLists.Add(1)
			}
			return cl.List(ctx, list, opts...)
		},
	})
	hrRec := &ReleaseReconciler{Client: baseClient, APIReader: countingReader}
	steadyOp := &releaseOperation{
		ctx:                  context.Background(),
		hasEvaluatedRevision: true,
		steadyReadyRevision:  true,
		pckContainer:         &kubopackage.PckContainer{},
		release: &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", Generation: 3},
			Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseReady, ObservedGeneration: 3},
		},
	}
	if _, rerr := hrRec.deleteOrphanHelmReleases(steadyOp, map[string]struct{}{}); rerr != nil {
		t.Fatalf("steady deleteOrphanHelmReleases failed: %v", rerr)
	}
	if got := uncachedHRLists.Load(); got != 0 {
		t.Fatalf("steady READY reconcile issued %d uncached HelmRelease LISTs, want 0", got)
	}
	advancingOp := *steadyOp
	advancingOp.steadyReadyRevision = false
	if _, rerr := hrRec.deleteOrphanHelmReleases(&advancingOp, map[string]struct{}{}); rerr != nil {
		t.Fatalf("advancing deleteOrphanHelmReleases failed: %v", rerr)
	}
	if got := uncachedHRLists.Load(); got != 1 {
		t.Fatalf("revision-advancing reconcile issued %d uncached HelmRelease LISTs, want 1", got)
	}

	// 3. Wrong-contract ConnectionRef still records WatchedInputConnections so fixing the Connection wakes Release.
	const wrongContractPkg = `
apiVersion: v1alpha1
name: app
tag: 0.1.0
schema:
  parameters:
    properties:
      db:
        type: connectionRef
        contract: pg-expected
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`
	bedWrong := newReleaseTestbed(t, wrongContractPkg, `{"db":"conn-wrong"}`, "", withConnectionsGate)
	for _, cname := range []string{"pg-expected", "pg-other"} {
		cc := &kv1alpha1.ClusterContract{
			ObjectMeta: metav1.ObjectMeta{Name: cname, Generation: 1, UID: types.UID("uid-" + cname)},
			Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
		}
		if err := bedWrong.client.Create(context.Background(), cc); err != nil {
			t.Fatal(err)
		}
	}
	wrongConn := &kv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "conn-wrong", Generation: 1},
		Spec:       kv1alpha1.ConnectionSpec{Contract: "pg-other"},
	}
	if err := bedWrong.client.Create(context.Background(), wrongConn); err != nil {
		t.Fatal(err)
	}
	wrongConn.Status = kv1alpha1.ConnectionStatus{
		Phase:              kv1alpha1.ConnectionPhaseReady,
		ObservedGeneration: 1,
		ContractKind:       kv1alpha1.KindClusterContract,
		ContractGeneration: 1,
		ContractUID:        types.UID("uid-pg-other"),
	}
	if err := bedWrong.client.Status().Update(context.Background(), wrongConn); err != nil {
		t.Fatal(err)
	}
	if _, err := bedWrong.reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"},
	}); err == nil {
		t.Fatal("expected contract mismatch error from Reconcile")
	}
	gotRel := &kv1alpha1.Release{}
	if err := bedWrong.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, gotRel); err != nil {
		t.Fatal(err)
	}
	foundWatch := false
	for _, w := range gotRel.Status.WatchedInputConnections {
		if w.Kind == kv1alpha1.KindConnection && w.Namespace == "apps" && w.Name == "conn-wrong" {
			foundWatch = true
		}
	}
	if !foundWatch {
		t.Fatalf("expected WatchedInputConnections to retain wrong-contract Connection, got %+v", gotRel.Status.WatchedInputConnections)
	}

	// 6. Terminating ClusterContract is not considered Ready, and PackageFetcher honors SetStagingDir.
	now := metav1.Now()
	terminatingCC := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "term", Generation: 1, DeletionTimestamp: &now},
		Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
	}
	if isClusterContractReady(terminatingCC) {
		t.Fatal("terminating ClusterContract must not be considered Ready")
	}
	fetcher := NewPackageFetcher(DefaultPackageLimits, 0, "")
	customStage := filepath.Join(srvRoot, "staging")
	fetcher.SetStagingDir(customStage)
	if fetcher.stagingDir != customStage {
		t.Fatalf("fetcher.stagingDir = %q, want %q", fetcher.stagingDir, customStage)
	}

	// 5. Combined Context spec + merged status exceeding MaxContextObjectPayloadBytes fails fatally
	// with ContextTooLarge and clears stale READY status.context so etcd Status().Update fits.
	ctxScheme := runtime.NewScheme()
	_ = kv1alpha1.AddToScheme(ctxScheme)
	bigParent := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "parent-ctx", Generation: 1},
		Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"p":"` + strings.Repeat("p", 700<<10) + `"}`)}},
		Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady, ObservedGeneration: 1},
	}
	bigChild := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "child-ctx", Generation: 1},
		Spec: kv1alpha1.ContextSpec{
			Parents: []kv1alpha1.NamespacedName{{Namespace: "apps", Name: "parent-ctx"}},
			Context: &apiextensionsv1.JSON{Raw: []byte(`{"c":"` + strings.Repeat("c", 650<<10) + `"}`)},
		},
		Status: kv1alpha1.ContextStatus{
			Phase:              kv1alpha1.ContextPhaseReady,
			ObservedGeneration: 1,
			Context:            &apiextensionsv1.JSON{Raw: []byte(`{"old":1}`)},
		},
	}
	ctxCl := fake.NewClientBuilder().WithScheme(ctxScheme).WithObjects(bigParent, bigChild).
		WithStatusSubresource(&kv1alpha1.Context{}).Build()
	ctxRec := &ContextReconciler{Client: ctxCl, EventRecorder: record.NewFakeRecorder(4), Logger: logr.Discard()}
	if _, err := ctxRec.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "apps", Name: "child-ctx"},
	}); err != nil {
		t.Fatalf("expected fatal ContextTooLarge without requeue error, got %v", err)
	}
	gotCtx := &kv1alpha1.Context{}
	if err := ctxCl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "child-ctx"}, gotCtx); err != nil {
		t.Fatal(err)
	}
	if gotCtx.Status.Phase != kv1alpha1.ContextPhaseError || gotCtx.Status.Context != nil {
		t.Fatalf("expected ERROR Context with cleared status.context, got phase=%s ctx=%v",
			gotCtx.Status.Phase, gotCtx.Status.Context)
	}
}

func TestExistingSourceDisallowedRejectsMalformedOCIRepositoryPath(t *testing.T) {
	cs := configstore.New()
	if err := cs.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd-system", Name: "cfg"},
			Spec:       kv1alpha1.ConfigSpec{AllowedPackageSources: []string{"registry.corp/approved/"}},
		}},
	}, "kubocd-system"); err != nil {
		t.Fatal(err)
	}
	opts := OCIRepositoryOptions{RestrictPackageSources: true}
	badExisting := &sourcev1.OCIRepository{
		Spec: sourcev1.OCIRepositorySpec{URL: "oci://registry.corp/approved/%2e%2e/evil"},
	}
	if !isExistingSourceDisallowed(opts, cs, badExisting, false) {
		t.Fatal("expected percent-encoded OCI repository path to be treated as disallowed on existing OCIRepository")
	}
	goodExisting := &sourcev1.OCIRepository{
		Spec: sourcev1.OCIRepositorySpec{URL: "oci://registry.corp/approved/app"},
	}
	if isExistingSourceDisallowed(opts, cs, goodExisting, false) {
		t.Fatal("expected valid allowed OCI repository path to remain permitted")
	}
}

type permutedConnHelper struct {
	client.Client
	conns []kv1alpha1.Connection
}

func (h *permutedConnHelper) FindOutputConnectionsFromRelease(
	_ context.Context, _ *kv1alpha1.Release,
) ([]kv1alpha1.Connection, ReconcileError) {
	return append([]kv1alpha1.Connection(nil), h.conns...), nil
}

func (h *permutedConnHelper) FindConnectionsFromContract(
	_ context.Context, _, _ string,
) ([]kv1alpha1.Connection, ReconcileError) {
	return append([]kv1alpha1.Connection(nil), h.conns...), nil
}

func TestBuildInputModelSortsWatchedConnectionsAndChartIndexHandlesC1ControlRunes(t *testing.T) {
	sch := runtime.NewScheme()
	_ = kv1alpha1.AddToScheme(sch)
	cc := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-v1", UID: "uid-pg", Generation: 1},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{"type":"object","properties":{"host":{"type":"string"}}}`)},
		},
		Status: kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
	}
	isCtrl := true
	provRel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "provider", UID: "uid-prov"},
	}
	mkConn := func(name string) kv1alpha1.Connection {
		return kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "apps",
				Name:       name,
				Generation: 1,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: kv1alpha1.GroupVersion.String(),
					Kind:       "Release",
					Name:       "provider",
					UID:        "uid-prov",
					Controller: &isCtrl,
				}},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract: "pg-v1",
				Values:   &apiextensionsv1.JSON{Raw: []byte(`{"host":"` + name + `"}`)},
			},
			Status: kv1alpha1.ConnectionStatus{
				Phase:              kv1alpha1.ConnectionPhaseReady,
				ObservedGeneration: 1,
				ContractGeneration: 1,
				ContractUID:        "uid-pg",
			},
		}
	}
	baseClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(cc, provRel).Build()
	relInput := &kubopackage.InputRendered{
		Alias:         "dbs",
		Contract:      "pg-v1",
		AllowMultiple: true,
	}
	relInput.ReleaseRef.Name = "provider"
	relInput.ReleaseRef.Namespace = "apps"
	inputs := []*kubopackage.InputRendered{relInput}
	fwd, errA := BuildInputModel(context.Background(), &permutedConnHelper{
		Client: baseClient,
		conns:  []kv1alpha1.Connection{mkConn("c-alpha"), mkConn("c-beta"), mkConn("c-gamma")},
	}, "apps", inputs)
	rev, errB := BuildInputModel(context.Background(), &permutedConnHelper{
		Client: baseClient,
		conns:  []kv1alpha1.Connection{mkConn("c-gamma"), mkConn("c-alpha"), mkConn("c-beta")},
	}, "apps", inputs)
	if errA != nil || errB != nil {
		t.Fatalf("BuildInputModel failed: %v / %v", errA, errB)
	}
	if fmt.Sprintf("%#v", fwd.WatchedInputConnections) != fmt.Sprintf("%#v", rev.WatchedInputConnections) ||
		fmt.Sprintf("%#v", fwd.InputListModel) != fmt.Sprintf("%#v", rev.InputListModel) {
		t.Fatalf("BuildInputModel order depended on cache list order: %+v vs %+v",
			fwd.WatchedInputConnections, rev.WatchedInputConnections)
	}

	// marshalBoundedChartIndex safely escapes C1/DEL runes in Chart.yaml annotations
	// instead of failing yaml.JSONToYAML with retryable LocalFS, and enforces maxBytes.
	idx := newChartIndexFile()
	if err := idx.add(&chartMetadata{
		APIVersion:  "v2",
		Name:        "demo",
		Version:     "1.0.0",
		Annotations: map[string]string{"note": "c1-\u009b-del-\x7f"},
	}, "demo-1.0.0.tgz", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	encodedIdx, err := marshalBoundedChartIndex(idx, 64<<10)
	if err != nil || len(encodedIdx) == 0 {
		t.Fatalf("marshalBoundedChartIndex failed on C1/DEL annotations: %v", err)
	}
	if _, err := marshalBoundedChartIndex(idx, 32); !errors.Is(err, errChartIndexTooLarge) {
		t.Fatalf("expected errChartIndexTooLarge on tight maxBytes, got %v", err)
	}

	// PackageLimits.Validate caps ManifestSize at misc.MaxYAMLDecodedBytes (8 MiB).
	overLim := DefaultPackageLimits
	overLim.ManifestSize = misc.MaxYAMLDecodedBytes + 1
	if err := overLim.Validate(); err == nil {
		t.Fatal("expected PackageLimits.Validate to reject ManifestSize > MaxYAMLDecodedBytes")
	}

	// MarshalYAMLBounded preserves errTooLarge even when compact JSON fits inside maxBytes
	// and only the indented YAML stage exceeds maxBytes.
	sentinelTooLarge := errors.New("custom yaml sentinel")
	nestedYAML := map[string]interface{}{
		"a": map[string]interface{}{
			"b": map[string]interface{}{
				"c": map[string]interface{}{
					"d": map[string]interface{}{"e": "x"},
				},
			},
		},
	}
	if _, err := misc.MarshalYAMLBounded(nestedYAML, 35, sentinelTooLarge); !errors.Is(err, sentinelTooLarge) {
		t.Fatalf("expected sentinelTooLarge when YAML stage overflows 35 bytes (JSON=34, YAML=37), got %v", err)
	}

	// Derived child resource names exceeding DNS-1123 253-char bounds fail fatally with InvalidName
	// rather than looping on retryable apiserver 422 errors.
	longRel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: strings.Repeat("r", 250)},
	}
	if rerr := ValidateReleaseSpecStatic(longRel); rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "InvalidName" {
		t.Fatalf("expected fatal InvalidName for 250-char Release name (kcd-<name> = 254), got %v", rerr)
	}
	rel249 := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: strings.Repeat("r", 249)},
	}
	if rerr := ValidateReleaseSpecStatic(rel249); rerr != nil {
		t.Fatalf("249-char Release name (kcd-<name> = 253) should pass static validation: %v", rerr)
	}
	if err := ValidateReleaseDerivedPackageNames(
		rel249,
		&kubopackage.Package{Modules: []*kubopackage.Module{{Name: "hello"}}},
	); err == nil {
		t.Fatal("expected ValidateReleaseDerivedPackageNames to reject 255-char <release>-<module> HelmRelease name")
	}
	if err := ValidateReleaseDerivedPackageNames(
		&kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo"}},
		&kubopackage.Package{Modules: []*kubopackage.Module{{Name: "app"}, {Name: "app.v1"}, {Name: "noname"}}},
	); err != nil {
		t.Fatalf("valid derived child names failed: %v", err)
	}
	for _, badMod := range []string{"My_App", "app-", "app."} {
		if err := ValidateReleaseDerivedPackageNames(
			&kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo"}},
			&kubopackage.Package{Modules: []*kubopackage.Module{{Name: badMod}}},
		); err == nil {
			t.Fatalf("expected ValidateReleaseDerivedPackageNames to reject non-DNS1123 module %q", badMod)
		}
	}
	if rerr := ValidateReleaseSpecStatic(&kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "../victim"},
	}); rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "InvalidName" {
		t.Fatalf("expected ValidateReleaseSpecStatic to reject path-traversal Release.Name directly, got %v", rerr)
	}
	if rerr := groomContext(&kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "ctx"},
		Spec:       kv1alpha1.ContextSpec{Parents: []kv1alpha1.NamespacedName{{Name: strings.Repeat("p", 300)}}},
	}, logr.Discard()); rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "InvalidParents" {
		t.Fatalf("expected groomContext to reject oversized parent name fatally, got %v", rerr)
	}
	// regexReplaceAll charges ticks for oversized replacement scans so zero-match loops hit deterministic ErrLimit.
	repRenderer := tmpl.NewPackageRenderer()
	repBomb, err := tmpl.New("",
		`{{- $r := repeat 4194304 "a" -}}{{- range until 80 -}}{{- $_ := regexReplaceAll "x" "" $r -}}{{- end -}}`,
		"", tmpl.PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repRenderer.RenderToText(repBomb, nil); !errors.Is(err, tmpl.ErrLimit) {
		t.Fatalf("expected deterministic tmpl.ErrLimit on oversized regexReplaceAll replacement loop, got %v", err)
	}
}

func TestPatchConnectionClearsStaleAllowedNamespacesGrant(t *testing.T) {
	staleConn := &kv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "kcd-demo-db", UID: "conn-uid-1", ResourceVersion: "1"},
		Spec:       kv1alpha1.ConnectionSpec{Contract: "pg", Values: &apiextensionsv1.JSON{Raw: []byte(`{"host":"old"}`)}},
	}
	liveConn := staleConn.DeepCopy()
	liveConn.ResourceVersion = "2"
	liveConn.Spec.AllowedNamespaces = kv1alpha1.AllowedNamespaces{"team-b"}
	connSch := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(connSch); err != nil {
		t.Fatal(err)
	}
	fc := fake.NewClientBuilder().WithScheme(connSch).WithObjects(liveConn).Build()
	rec := &ReleaseReconciler{Client: fc, APIReader: fc}
	if _, err := patchConnection(rec, &releaseOperation{ctx: context.Background()}, staleConn.DeepCopy(), &kubopackage.OutputRendered{
		Name: "db", Contract: "pg", Values: map[string]any{"host": "pg"},
	}, nil); err != nil {
		t.Fatalf("patchConnection failed against concurrent same-UID update: %v", err)
	}
	var afterPatch kv1alpha1.Connection
	if err := fc.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "kcd-demo-db"}, &afterPatch); err != nil {
		t.Fatal(err)
	}
	if len(afterPatch.Spec.AllowedNamespaces) != 0 {
		t.Fatalf("expected patchConnection to emit allowedNamespaces:null and clear stale grant, got %v", afterPatch.Spec.AllowedNamespaces)
	}

	// Also overwrite drifted extra grants when desired allowedNamespaces is non-empty and matches the stale cached copy.
	staleNonEmpty := afterPatch.DeepCopy()
	staleNonEmpty.Spec.AllowedNamespaces = kv1alpha1.AllowedNamespaces{"team-a"}
	afterPatch.Spec.AllowedNamespaces = kv1alpha1.AllowedNamespaces{"team-a", "team-b"}
	if err := fc.Update(context.Background(), &afterPatch); err != nil {
		t.Fatal(err)
	}
	if _, err := patchConnection(rec, &releaseOperation{ctx: context.Background()}, staleNonEmpty, &kubopackage.OutputRendered{
		Name: "db", Contract: "pg", Values: map[string]any{"host": "pg-rotated"},
	}, kv1alpha1.AllowedNamespaces{"team-a"}); err != nil {
		t.Fatalf("patchConnection non-empty grant overwrite failed: %v", err)
	}
	if err := fc.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "kcd-demo-db"}, &afterPatch); err != nil {
		t.Fatal(err)
	}
	if len(afterPatch.Spec.AllowedNamespaces) != 1 || afterPatch.Spec.AllowedNamespaces[0] != "team-a" {
		t.Fatalf("expected patchConnection to overwrite drifted grant back to [team-a], got %v", afterPatch.Spec.AllowedNamespaces)
	}

	// Named-subexpression $-expansion work in regexReplaceAll hits deterministic ErrLimit immediately
	// (including <=32-inst simple regexes and long subexp names), while linear 50k backreferences still succeed.
	for _, bomb := range []string{
		`{{- $p := repeat 149 "(?P<a>)" -}}{{- $r := repeat 2097152 "$z" -}}{{- $_ := regexReplaceAll $p "" $r -}}`,
		`{{- $p := printf "%s%s" (repeat 14 "(?P<a>") (repeat 14 ")") -}}{{- $r := repeat 2097152 "$z" -}}{{- $_ := regexReplaceAll $p "" $r -}}`,
		`{{- $n := repeat 136 "a" -}}{{- $g := printf "(?P<%s>" $n -}}{{- $p := printf "%s%s" (repeat 14 $g) (repeat 14 ")") -}}{{- $tok := printf "$%sb" (repeat 135 "a") -}}{{- $r := repeat 30614 $tok -}}{{- $_ := regexReplaceAll $p "" $r -}}`,
	} {
		subexpRenderer := tmpl.NewPackageRenderer()
		subexpBomb, err := tmpl.New("", bomb, "", tmpl.PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := subexpRenderer.RenderToText(subexpBomb, nil); !errors.Is(err, tmpl.ErrLimit) {
			t.Fatalf("expected deterministic tmpl.ErrLimit on named-subexp $-expansion bomb, got %v", err)
		}
	}
	linearRenderer := tmpl.NewPackageRenderer()
	linearTmpl, err := tmpl.New("", `{{ regexReplaceAll "([a-z])" (repeat 50000 "a") "$1" }}`, "", tmpl.PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := linearRenderer.RenderToText(linearTmpl, nil); err != nil || len(out) != 50000 {
		t.Fatalf("50k linear backreference regexReplaceAll regressed: len=%d err=%v", len(out), err)
	}
}
