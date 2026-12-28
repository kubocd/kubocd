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

//nolint:goconst // adversarial security test fixtures are clearer inline
package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/kubopackage"
	"kubocd/internal/kuboschema"
	"kubocd/internal/misc"
	"kubocd/internal/rolestore"
	"kubocd/internal/testarchive"
	"kubocd/internal/tmpl"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	"github.com/opencontainers/go-digest"
	"helm.sh/helm/v4/pkg/repo/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"
)

func buildValidChartTgz(t *testing.T, name, version string) []byte {
	t.Helper()
	return testarchive.Gzip(t, testarchive.Raw(t,
		testarchive.Entry{Name: name + "/Chart.yaml", Data: fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\n", name, version)},
		testarchive.Entry{Name: name + "/templates/cm.yaml", Data: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\n"},
	))
}

func buildPackageTgz(t *testing.T, entries []testarchive.Entry) []byte {
	t.Helper()
	return testarchive.Gzip(t, testarchive.Raw(t, entries...))
}

func buildSymlinkPackageTgz(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     "evil-link",
		Typeflag: tar.TypeSymlink,
		Linkname: "/etc/passwd",
		Mode:     0o777,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestATK1B01ClosedSchemaNoSSRFOrFileRead verifies INV-1B-01 across all 4 schema compilation sites:
// Contract.spec.schema, ClusterContract.spec.schema, Contract.spec.claim.requirements,
// Package.schema.parameters, and Package.schema.context.
func TestATK1B01ClosedSchemaNoSSRFOrFileRead(t *testing.T) {
	var hits atomic.Int32
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"object"}`))
	}))
	defer probe.Close()

	sentinelFile := filepath.Join(t.TempDir(), "secret.json")
	const sentinelCanary = "TOP_SECRET_FILE_ORACLE_CANARY"
	if err := os.WriteFile(sentinelFile, []byte(`{"description":"`+sentinelCanary+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	payloads := map[string]string{
		"http_ref_raw":        fmt.Sprintf(`{"$schema":"http://json-schema.org/draft-07/schema#","$ref":"%s/hit"}`, probe.URL),
		"http_ref_kubo":       fmt.Sprintf(`{"properties":{"x":{"$ref":"%s/hit"}}}`, probe.URL),
		"file_ref_raw":        fmt.Sprintf(`{"$schema":"http://json-schema.org/draft-07/schema#","$ref":"file://%s"}`, sentinelFile),
		"file_ref_kubo":       fmt.Sprintf(`{"properties":{"x":{"$ref":"file://%s"}}}`, sentinelFile),
		"id_relative_ref_raw": fmt.Sprintf(`{"$schema":"http://json-schema.org/draft-07/schema#","$id":"%s/","$ref":"hit"}`, probe.URL),
	}

	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	for name, rawSchema := range payloads {
		t.Run("clustercontract_and_claim/"+name, func(t *testing.T) {
			// ClusterContract.spec.schema
			cc := &kv1alpha1.ClusterContract{
				ObjectMeta: metav1.ObjectMeta{Name: "cc-" + name, UID: types.UID("ccuid-" + name), ResourceVersion: "1"},
				Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(rawSchema)}},
			}
			ccl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cc).WithStatusSubresource(cc).Build()
			ccRec := &ClusterContractReconciler{Client: ccl, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
			if _, err := ccRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cc)}); err != nil {
				t.Fatalf("unexpected cluster contract reconcile error: %v", err)
			}
			updatedCC := &kv1alpha1.ClusterContract{}
			if err := ccl.Get(context.Background(), client.ObjectKeyFromObject(cc), updatedCC); err != nil {
				t.Fatal(err)
			}
			if updatedCC.Status.Phase != kv1alpha1.ContractPhaseError {
				t.Fatalf("expected ClusterContract error, got %q", updatedCC.Status.Phase)
			}
			if strings.Contains(updatedCC.Status.Message, sentinelCanary) || strings.Contains(updatedCC.Status.Message, sentinelFile) {
				t.Fatalf("ClusterContract status leaked file oracle: %q", updatedCC.Status.Message)
			}

			// ClusterContract.spec.claim.requirements
			claimContract := &kv1alpha1.ClusterContract{
				ObjectMeta: metav1.ObjectMeta{Name: "claim-" + name, UID: types.UID("cuid-" + name), ResourceVersion: "1"},
				Spec: kv1alpha1.ClusterContractSpec{
					Schema: &apiextensionsv1.JSON{Raw: []byte(`{"type":"object"}`)},
					Claim:  &kv1alpha1.ContractClaim{Requirements: &apiextensionsv1.JSON{Raw: []byte(rawSchema)}},
				},
			}
			if _, err := compileContractClaim(claimContract); err == nil {
				t.Fatalf("expected claim requirements compilation to reject %s", name)
			}
		})

		t.Run("package_schemas/"+name, func(t *testing.T) {
			var schemaMap map[string]interface{}
			if err := yaml.Unmarshal([]byte(rawSchema), &schemaMap); err != nil {
				t.Fatal(err)
			}
			store := configstore.New()
			// Parameters schema
			pckParams := &kubopackage.Package{
				Name:   "demo",
				Tag:    "0.1.0",
				Schema: &kubopackage.PackageSchema{Parameters: schemaMap},
			}
			if err := (&kubopackage.PckContainer{}).SetPackage(pckParams, nil, reconcileRevision, store, tmpl.PackageFunctions(false)); err == nil {
				t.Fatalf("expected Package.schema.parameters to reject %s", name)
			}
			// Context schema
			pckCtx := &kubopackage.Package{
				Name:   "demo",
				Tag:    "0.1.0",
				Schema: &kubopackage.PackageSchema{Context: schemaMap},
			}
			if err := (&kubopackage.PckContainer{}).SetPackage(pckCtx, nil, reconcileRevision, store, tmpl.PackageFunctions(false)); err == nil {
				t.Fatalf("expected Package.schema.context to reject %s", name)
			}
		})
	}

	if got := hits.Load(); got != 0 {
		t.Fatalf("closed schema compiler made %d HTTP request(s) to probe server", got)
	}
}

// TestATK1B01SchemaAllowsLiteralIdAndRefPropertyNames verifies that properties named "id" or "$ref"
// and literal default/enum/const/examples maps compile cleanly, while schema-level external id/$ref
// and $ref-into-default payloads remain rejected.
func TestATK1B01SchemaAllowsLiteralIdAndRefPropertyNames(t *testing.T) {
	kuboSchema := kuboschema.KuboSchema{
		"properties": map[string]interface{}{
			"id": map[string]interface{}{
				"type":    "string",
				"default": "abc",
			},
			"$ref": map[string]interface{}{
				"type": "string",
			},
			"nested": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"id": map[string]interface{}{"type": "integer", "default": 123},
				},
			},
		},
	}
	openAPI, err := kuboschema.Kubo2openAPI(kuboSchema, false)
	if err != nil {
		t.Fatalf("Kubo2openAPI rejected valid properties.id / properties.$ref schema: %v", err)
	}
	if _, err := kuboschema.CompileSchema(openAPI); err != nil {
		t.Fatalf("CompileSchema rejected valid properties.id / properties.$ref schema: %v", err)
	}

	rawSchema := map[string]interface{}{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type":    "object",
		"properties": map[string]interface{}{
			"id":   map[string]interface{}{"type": "string"},
			"$ref": map[string]interface{}{"type": "string"},
			"meta": map[string]interface{}{
				"type":     "object",
				"default":  map[string]interface{}{"id": 123, "$ref": "http://example.invalid"},
				"enum":     []interface{}{map[string]interface{}{"id": "a"}},
				"const":    map[string]interface{}{"id": "a"},
				"examples": []interface{}{map[string]interface{}{"id": "example"}},
			},
		},
		"dependencies": map[string]interface{}{
			"id": []interface{}{"$ref"},
		},
	}
	if _, err := kuboschema.CompileSchema(rawSchema); err != nil {
		t.Fatalf("CompileSchema rejected valid raw schema with id/$ref properties and literal defaults: %v", err)
	}

	// Schema-level external id/$ref and $ref targeting a literal default with external $ref MUST fail.
	rejected := map[string]map[string]interface{}{
		"schema_level_id": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"id":      "http://evil.invalid/schema.json",
			"type":    "object",
		},
		"property_subschema_external_ref": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"properties": map[string]interface{}{
				"id": map[string]interface{}{"$ref": "file:///etc/passwd"},
			},
		},
		"ref_into_literal_default": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"default": map[string]interface{}{"$ref": "http://evil.invalid/ssrf"},
			"$ref":    "#/default",
		},
	}
	for name, sch := range rejected {
		if _, err := kuboschema.CompileSchema(sch); err == nil {
			t.Fatalf("expected malicious schema %s to be rejected", name)
		}
	}
}

// TestATK1B02CyclicAndDeepSchemaRejected verifies cyclic local $ref and over-deep schemas are rejected cleanly.
func TestATK1B02CyclicAndDeepSchemaRejected(t *testing.T) {
	cyclic := map[string]interface{}{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"definitions": map[string]interface{}{
			"a": map[string]interface{}{"$ref": "#/definitions/b"},
			"b": map[string]interface{}{"$ref": "#/definitions/a"},
		},
		"$ref": "#/definitions/a",
	}
	if _, err := kuboschema.CompileSchema(cyclic); err == nil {
		t.Fatal("expected cyclic local $ref schema to be rejected")
	}

	// Build a schema nested 80 levels deep (exceeds maxSchemaDepth=64).
	deep := map[string]interface{}{"type": "string"}
	for range 80 {
		deep = map[string]interface{}{"type": "object", "properties": map[string]interface{}{"n": deep}}
	}
	if _, err := kuboschema.CompileSchema(deep); err == nil {
		t.Fatal("expected deeply nested schema to be rejected")
	}
}

// TestATK1B03CyclicTemplateDataNoCrashOrLeak verifies cyclic maps/slices never stack-overflow or leak %#v.
func TestATK1B03CyclicTemplateDataNoCrashOrLeak(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"toYaml", `{{- $m := dict "secret" "CANARY_CYCLE" -}}{{- $_ := set $m "self" $m -}}{{ toYaml $m }}`},
		{"toJson", `{{- $m := dict "secret" "CANARY_CYCLE" -}}{{- $_ := set $m "self" $m -}}{{ toJson $m }}`},
		{"printf", `{{- $m := dict "secret" "CANARY_CYCLE" -}}{{- $_ := set $m "self" $m -}}{{ printf "%v" $m }}`},
		{"print", `{{- $m := dict "secret" "CANARY_CYCLE" -}}{{- $_ := set $m "self" $m -}}{{ print $m }}`},
		{"join", `{{- $m := dict "secret" "CANARY_CYCLE" -}}{{- $_ := set $m "self" $m -}}{{ join "," (list $m) }}`},
	}
	funcs := tmpl.PackageFunctions(false)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := tmpl.New(tc.name, tc.src, "", funcs)
			if err != nil {
				t.Fatalf("compile failed: %v", err)
			}
			out, err := compiled.RenderToText(map[string]interface{}{})
			if err == nil {
				t.Fatalf("expected cycle error for %s, got output %q", tc.name, out)
			}
			if strings.Contains(out, "!!!!!! ERROR:") || strings.Contains(out, "CANARY_CYCLE") || strings.Contains(err.Error(), "CANARY_CYCLE") {
				t.Fatalf("cyclic template leaked value or inline error: out=%q err=%v", out, err)
			}
		})
	}

	// Direct misc tree guard checks on cyclic containers: must terminate cleanly without stack overflow.
	cyclicMap := map[string]interface{}{"k": "v"}
	cyclicMap["self"] = cyclicMap
	if copied := misc.DeepCopyMap(cyclicMap); copied["k"] != "v" {
		t.Fatalf("DeepCopyMap corrupted non-cyclic key: %#v", copied)
	}
	if merged := misc.MergeMaps(map[string]interface{}{"base": 1}, cyclicMap); merged["base"] != 1 {
		t.Fatalf("MergeMaps corrupted base key: %#v", merged)
	}
	if pruned := misc.Prune(cyclicMap); pruned["k"] != "v" {
		t.Fatalf("Prune corrupted cyclic map: %#v", pruned)
	}
}

// TestATK1B04DAGAndSprigOOMRejected verifies diamond DAG expansion and Sprig amplifiers fail cleanly.
func TestATK1B04DAGAndSprigOOMRejected(t *testing.T) {
	cases := map[string]string{
		"dag_toJson_var": `{{- $x := list "a" "b" -}}{{- range until 25 -}}{{- $x = list $x $x -}}{{- end -}}{{- $s := toJson $x -}}ok`,
		"dag_toYaml_var": `{{- $x := list "a" "b" -}}{{- range until 25 -}}{{- $x = list $x $x -}}{{- end -}}{{- $s := toYaml $x -}}ok`,
		"quote_loop":     `{{- $s := "a\"b" -}}{{- range until 26 -}}{{- $s = quote $s -}}{{- end -}}ok`,
		"b64enc_loop":    `{{- $s := "0123456789abcdef" -}}{{- range until 60 -}}{{- $s = b64enc $s -}}{{- end -}}ok`,
		"concat_loop":    `{{- $l := list "x" "y" -}}{{- range until 20 -}}{{- $l = concat $l $l -}}{{- end -}}ok`,
	}
	funcs := tmpl.PackageFunctions(false)
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			compiled, err := tmpl.New(name, src, "", funcs)
			if err != nil {
				t.Fatalf("compile failed: %v", err)
			}
			if _, err := compiled.RenderToText(map[string]interface{}{}); err == nil {
				t.Fatalf("expected resource limit error for %s", name)
			}
		})
	}
}

// TestATK1B05UntrustedIndexAndStagingIsolation verifies K3 staging, validation before publish,
// local index.yaml regeneration, metadata isolation, and old digest pruning only after HelmRepository Ready.
func TestATK1B05UntrustedIndexAndStagingIsolation(t *testing.T) {
	validPkgYAML := "apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\nmodules:\n  - name: main\n    source:\n      local:\n        path: ./chart\n"
	validStatusYAML := "apiVersion: v1alpha1\nchartByModule:\n  main:\n    name: demo\n    version: 1.0.0\n"
	validChart := buildValidChartTgz(t, "demo", "1.0.0")
	tamperedChart := buildValidChartTgz(t, "evil-other", "9.9.9")

	newServerTest := func(t *testing.T, archiveBytes []byte, revision string) (*releaseTestbed, *httptest.Server, string) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(archiveBytes)
		}))
		t.Cleanup(srv.Close)

		d := digest.FromBytes(archiveBytes).String()
		tb := newReleaseTestbed(t, validPkgYAML, "", "")
		// Clear pre-seeded files so controller must stage and publish from scratch.
		_ = os.RemoveAll(filepath.Join(tb.reconciler.ServerRoot, "hr"))
		_ = os.RemoveAll(filepath.Join(tb.reconciler.ServerRoot, "meta"))
		// Remove pre-seeded HelmRepository so we can verify whether controller creates it.
		hr := &sourcev1.HelmRepository{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf(HelmRepositoryNameFormat, "demo"), Namespace: "apps"}}
		if err := tb.client.Delete(context.Background(), hr); err != nil {
			t.Fatal(err)
		}
		oci := &sourcev1.OCIRepository{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}, oci); err != nil {
			t.Fatal(err)
		}
		oci.Status.Artifact = &meta.Artifact{
			Revision:       revision,
			Digest:         d,
			Path:           "demo.tgz",
			URL:            srv.URL + "/demo.tgz",
			LastUpdateTime: metav1.Now(),
		}
		if err := tb.client.Update(context.Background(), oci); err != nil {
			t.Fatal(err)
		}
		tb.reconciler.Fetcher = NewPackageFetcher(DefaultPackageLimits, 0, "")
		return tb, srv, d
	}

	t.Run("symlink_rejected_before_helmrepository", func(t *testing.T) {
		tb, _, _ := newServerTest(t, buildSymlinkPackageTgz(t), reconcileRevision)
		rec := tb.reconcile(t)
		if rec.err == nil && !strings.Contains(rec.status, "ERROR") {
			t.Fatalf("expected symlink archive to fail, got err=%v status=%q", rec.err, rec.status)
		}
		hr := &sourcev1.HelmRepository{}
		err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(HelmRepositoryNameFormat, "demo")}, hr)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("HelmRepository must NOT be created when staging rejects symlink, got err=%v", err)
		}
	})

	t.Run("tampered_chart_rejected_before_helmrepository", func(t *testing.T) {
		archive := buildPackageTgz(t, []testarchive.Entry{
			{Name: "original.yaml", Data: validPkgYAML},
			{Name: "status.yaml", Data: validStatusYAML},
			{Name: "demo-1.0.0.tgz", Data: string(tamperedChart)},
		})
		tb, _, _ := newServerTest(t, archive, reconcileRevision)
		rec := tb.reconcile(t)
		if rec.err != nil {
			t.Fatalf("expected terminal validation error (not retry error), got %v", rec.err)
		}
		rel := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, rel); err != nil {
			t.Fatal(err)
		}
		if rel.Status.Phase != kv1alpha1.ReleasePhaseError {
			t.Fatalf("expected ERROR phase on tampered chart, got %q", rel.Status.Phase)
		}
		hr := &sourcev1.HelmRepository{}
		err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(HelmRepositoryNameFormat, "demo")}, hr)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("HelmRepository must NOT be created when chart metadata disagrees with status.yaml, got err=%v", err)
		}
	})

	t.Run("malicious_index_discarded_and_rebuilt_locally", func(t *testing.T) {
		maliciousIndex := `apiVersion: v1
entries:
  demo:
  - apiVersion: v2
    name: demo
    version: 1.0.0
    urls:
    - https://attacker.invalid/evil.tgz
    - /hr/other-ns/other/secret.tgz
`
		archive := buildPackageTgz(t, []testarchive.Entry{
			{Name: "original.yaml", Data: validPkgYAML},
			{Name: "status.yaml", Data: validStatusYAML},
			{Name: "index.yaml", Data: maliciousIndex},
			{Name: "manifest.json", Data: `{"untrusted":true}`},
			{Name: "extra.txt", Data: "should-never-be-published"},
			{Name: "demo-1.0.0.tgz", Data: string(validChart)},
		})
		tb, _, _ := newServerTest(t, archive, reconcileRevision)
		_ = tb.reconcile(t)

		_, revDigest, err := kubopackage.ExtractRevisionDigest(reconcileRevision)
		if err != nil {
			t.Fatal(err)
		}
		pubDir := filepath.Join(tb.reconciler.ServerRoot, "hr", "apps", "demo", revDigest)
		entries, err := os.ReadDir(pubDir)
		if err != nil {
			t.Fatalf("published dir missing: %v", err)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"demo-1.0.0.tgz", "index.yaml"}) {
			t.Fatalf("published dir contains unexpected files %v, want only [demo-1.0.0.tgz index.yaml]", names)
		}

		idxBytes, err := os.ReadFile(filepath.Join(pubDir, "index.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(idxBytes), "attacker.invalid") || strings.Contains(string(idxBytes), "other-ns") {
			t.Fatalf("malicious index.yaml leaked into published index: %s", idxBytes)
		}
		idx := &repo.IndexFile{}
		if err := yaml.Unmarshal(idxBytes, idx); err != nil {
			t.Fatal(err)
		}
		cv := idx.Entries["demo"][0]
		if !slices.Equal(cv.URLs, []string{"demo-1.0.0.tgz"}) {
			t.Fatalf("regenerated index URLs = %v, want [demo-1.0.0.tgz]", cv.URLs)
		}
		wantSum := sha256.Sum256(validChart)
		if cv.Digest != hex.EncodeToString(wantSum[:]) {
			t.Fatalf("regenerated index digest = %q, want %q", cv.Digest, hex.EncodeToString(wantSum[:]))
		}
		// Metadata must live strictly in unserved meta directory.
		for _, metaName := range []string{"original.yaml", "status.yaml", "revision.txt"} {
			if _, err := os.Stat(filepath.Join(tb.reconciler.ServerRoot, "meta", "apps", "demo", metaName)); err != nil {
				t.Errorf("expected %s in unserved meta dir: %v", metaName, err)
			}
		}

		// Upgrade to revision 2: old digest dir must remain until HelmRepository is Ready on rev2.
		verifyRevision2Prune(t, tb, pubDir)
	})
}

func TestPreFirstReadyRapidRevisionsPruneUnservedDigests(t *testing.T) {
	validPkgYAML := "apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\nmodules:\n  - name: main\n    source:\n      local:\n        path: ./chart\n"
	validStatusYAML := "apiVersion: v1alpha1\nchartByModule:\n  main:\n    name: demo\n    version: 1.0.0\n"
	bigChart := makeTestChartArchive(t, "demo", 8192)
	archive := buildPackageTgz(t, []testarchive.Entry{
		{Name: "original.yaml", Data: validPkgYAML},
		{Name: "status.yaml", Data: validStatusYAML},
		{Name: "demo-1.0.0.tgz", Data: string(bigChart)},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)

	d := digest.FromBytes(archive).String()
	tb := newReleaseTestbed(t, validPkgYAML, "", "")
	_ = os.RemoveAll(filepath.Join(tb.reconciler.ServerRoot, "hr"))
	_ = os.RemoveAll(filepath.Join(tb.reconciler.ServerRoot, "meta"))
	hr := &sourcev1.HelmRepository{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf(HelmRepositoryNameFormat, "demo"), Namespace: sourceOwnerNamespace}}
	if err := tb.client.Delete(context.Background(), hr); err != nil {
		t.Fatal(err)
	}
	ociKey := types.NamespacedName{Namespace: sourceOwnerNamespace, Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
	oci := &sourcev1.OCIRepository{}
	if err := tb.client.Get(context.Background(), ociKey, oci); err != nil {
		t.Fatal(err)
	}
	oci.Status.Artifact = &meta.Artifact{
		Revision:       "0.1.0@sha256:" + strings.Repeat("1", 64),
		Digest:         d,
		Path:           "demo.tgz",
		URL:            srv.URL + "/demo.tgz",
		LastUpdateTime: metav1.Now(),
	}
	if err := tb.client.Update(context.Background(), oci); err != nil {
		t.Fatal(err)
	}
	tb.reconciler.Fetcher = NewPackageFetcher(DefaultPackageLimits, 0, "")
	tb.reconciler.MaxServerPublishedBytes = int64(len(bigChart))*2 + 4096

	for i, ch := range []string{"1", "2", "3", "4", "5"} {
		rev := fmt.Sprintf("0.%d.0@sha256:%s", i+1, strings.Repeat(ch, 64))
		if err := tb.client.Get(context.Background(), ociKey, oci); err != nil {
			t.Fatal(err)
		}
		oci.Status.Artifact.Revision = rev
		if err := tb.client.Update(context.Background(), oci); err != nil {
			t.Fatal(err)
		}
		rec := tb.reconcile(t)
		if rec.err != nil {
			t.Fatalf("revision %d reconcile returned error: %v (status=%q)", i+1, rec.err, rec.status)
		}
		rel := demoRelease(t, tb)
		if rel.Status.Phase != kv1alpha1.ReleasePhaseWaitHelmRepo {
			t.Fatalf("revision %d phase=%q msg=%q, want WAIT_HELM_REPO", i+1, rel.Status.Phase, rel.Status.Message)
		}
	}

	relHRDir := filepath.Join(tb.reconciler.ServerRoot, "hr", sourceOwnerNamespace, "demo")
	entries, err := os.ReadDir(relHRDir)
	if err != nil {
		t.Fatal(err)
	}
	digestDirs := 0
	for _, e := range entries {
		if e.IsDir() && isDigestDirName(e.Name()) {
			digestDirs++
		}
	}
	if digestDirs > 2 {
		t.Fatalf("expected at most 2 digest directories on disk after 5 pre-first-Ready revisions, got %d", digestDirs)
	}
}

func verifyRevision2Prune(t *testing.T, tb *releaseTestbed, oldPubDir string) {
	t.Helper()
	const rev2 = "0.2.0@sha256:fedcba9876543210fedcba9876543210"
	_, rev2Digest, err := kubopackage.ExtractRevisionDigest(rev2)
	if err != nil {
		t.Fatal(err)
	}
	oci := &sourcev1.OCIRepository{}
	ociKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}
	if err := tb.client.Get(context.Background(), ociKey, oci); err != nil {
		t.Fatal(err)
	}
	oci.Status.Artifact.Revision = rev2
	if err := tb.client.Update(context.Background(), oci); err != nil {
		t.Fatal(err)
	}
	// Reconcile 1 on rev2 stages rev2 and deletes stale rev1 HelmRepository, and reconcile 2 creates rev2 HelmRepository.
	// Old rev1 digest dir MUST stay intact until HelmRepository is Ready on rev2.
	_ = tb.reconcile(t)
	_ = tb.reconcile(t)
	if _, err := os.Stat(oldPubDir); err != nil {
		t.Fatalf("old digest dir pruned prematurely before HelmRepository ready on rev2: %v", err)
	}
	newIdx := filepath.Join(tb.reconciler.ServerRoot, "hr", "apps", "demo", rev2Digest, "index.yaml")
	if _, err := os.Stat(newIdx); err != nil {
		t.Fatalf("new digest dir not published: %v", err)
	}
	// Mark HelmRepository Ready on rev2 -> next reconcile must prune old digest dir.
	hr := &sourcev1.HelmRepository{}
	hrKey := types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(HelmRepositoryNameFormat, "demo")}
	if err := tb.client.Get(context.Background(), hrKey, hr); err != nil {
		t.Fatal(err)
	}
	hr.Status.Conditions = []metav1.Condition{{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "Succeeded", LastTransitionTime: metav1.Now(),
	}}
	hr.Status.Artifact = &meta.Artifact{Revision: rev2, LastUpdateTime: metav1.Now()}
	if err := tb.client.Update(context.Background(), hr); err != nil {
		t.Fatal(err)
	}
	_ = tb.reconcile(t)
	if _, err := os.Stat(oldPubDir); !os.IsNotExist(err) {
		t.Fatalf("old digest dir was not pruned after HelmRepository became Ready on rev2: %v", err)
	}
}

// TestATK1B07LeafOnlyParameterInjectionAndSharedBudget verifies K10 structural injection immunity
// and shared cumulative render budget across many leaves.
func TestATK1B07LeafOnlyParameterInjectionAndSharedBudget(t *testing.T) {
	store := configstore.New()
	pck := &kubopackage.Package{}
	if err := yaml.Unmarshal([]byte(`apiVersion: v1alpha1
name: demo
tag: 0.1.0
schema:
  parameters:
    $schema: http://json-schema.org/draft-07/schema#
    type: object
    additionalProperties: true
modules:
- name: main
  source:
    local:
      path: ./chart
`), pck); err != nil {
		t.Fatal(err)
	}
	container := &kubopackage.PckContainer{}
	if err := container.SetPackage(pck, nil, reconcileRevision, store, tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}

	injectedVal := `", "admin": true, "x": "`
	multilineVal := "line1\nadmin: true"
	ctxData := map[string]interface{}{
		"val":       injectedVal,
		"multiline": multilineVal,
	}
	rawParams := `{"greeting":"hello {{ .Context.val }}","multi":"{{ .Context.multiline }}","nested":["{{ .Context.val }}"],"{{ .Context.val }}":"literal-key"}`
	release := newTestRelease("demo", rawParams)
	rendered, err := HandleParameters(release, ctxData, store, container)
	if err != nil {
		t.Fatalf("leaf parameter rendering failed: %v", err)
	}
	if _, injected := rendered["admin"]; injected {
		t.Fatalf("JSON/YAML structural injection succeeded: %#v", rendered)
	}
	if rendered["greeting"] != "hello "+injectedVal {
		t.Fatalf("greeting = %q, want literal injected string", rendered["greeting"])
	}
	if rendered["multi"] != multilineVal {
		t.Fatalf("multi = %q, want literal multiline string", rendered["multi"])
	}
	if _, literalKeyKept := rendered["{{ .Context.val }}"]; !literalKeyKept {
		t.Fatalf("map key was templated instead of remaining literal: %#v", rendered)
	}

	// Shared cumulative budget across 2000 leaves (each expanding to 4 KiB -> 8 MiB > 4 MiB shared cap).
	var sb strings.Builder
	sb.WriteByte('{')
	for i := range 2000 {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"k%d":"{{ repeat 4096 \"a\" }}"`, i)
	}
	sb.WriteByte('}')
	budgetRelease := newTestRelease("budget", sb.String())
	if _, err := HandleParameters(budgetRelease, map[string]interface{}{}, store, container); err == nil {
		t.Fatal("expected multi-leaf parameter render to fail under shared cumulative budget")
	}
}

// TestATK1B08OrphanHelmReleaseCleanup verifies K8 reverse-dependency ordered pruning of removed
// owned HelmReleases while leaving unrelated HelmReleases untouched and skipping pruning on Suspended/errors.
func TestATK1B08OrphanHelmReleaseCleanup(t *testing.T) {
	v2Manifest := `
apiVersion: v1alpha1
name: demo
tag: 0.2.0
modules:
  - name: c
    source:
      local:
        path: ./chart
`
	tb := newReleaseTestbed(t, v2Manifest, "", "")
	// Write status.yaml with module c only.
	_, revDigest, err := kubopackage.ExtractRevisionDigest(reconcileRevision)
	if err != nil {
		t.Fatal(err)
	}
	statusYAML := "apiVersion: v1alpha1\nchartByModule:\n  c:\n    name: demo\n    version: 1.0.0\n"
	if err := os.WriteFile(filepath.Join(tb.reconciler.ServerRoot, "meta", "apps", "demo", "status.yaml"), []byte(statusYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = revDigest

	// Seed two owned orphan HelmReleases (demo-b dependsOn demo-a) with finalizers, plus a foreign HelmRelease.
	hrA := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo-a", UID: "uid-a", Finalizers: []string{"test/hold"}},
	}
	hrB := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo-b", UID: "uid-b", Finalizers: []string{"test/hold"}},
		Spec:       fluxv2.HelmReleaseSpec{DependsOn: []fluxv2.DependencyReference{{Name: "demo-a"}}},
	}
	foreignHR := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "user-unrelated", UID: "uid-foreign"},
	}
	ownedByDemo(hrA)
	ownedByDemo(hrB)
	for _, obj := range []client.Object{hrA, hrB, foreignHR} {
		if err := tb.client.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}

	// While Suspended=true, ZERO orphan HelmReleases may be deleted.
	rel := &kv1alpha1.Release{}
	if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, rel); err != nil {
		t.Fatal(err)
	}
	rel.Spec.Suspended = true
	if err := tb.client.Update(context.Background(), rel); err != nil {
		t.Fatal(err)
	}
	_ = tb.reconcile(t)
	for _, name := range []string{"demo-a", "demo-b", "user-unrelated"} {
		got := &fluxv2.HelmRelease{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: name}, got); err != nil || !got.DeletionTimestamp.IsZero() {
			t.Fatalf("while Suspended, %s must not be deleted (err=%v del=%v)", name, err, got.DeletionTimestamp)
		}
	}

	// Unsuspend: demo-b must be deleted FIRST while demo-a waits for demo-b to finish terminating.
	if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, rel); err != nil {
		t.Fatal(err)
	}
	rel.Spec.Suspended = false
	if err := tb.client.Update(context.Background(), rel); err != nil {
		t.Fatal(err)
	}
	rec1 := tb.reconcile(t)
	if rec1.err != nil {
		t.Fatalf("reconcile 1 failed: %v", rec1.err)
	}
	gotB := &fluxv2.HelmRelease{}
	if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-b"}, gotB); err != nil || gotB.DeletionTimestamp.IsZero() {
		t.Fatalf("expected demo-b to be deleting first, err=%v del=%v", err, gotB.DeletionTimestamp)
	}
	gotA := &fluxv2.HelmRelease{}
	if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-a"}, gotA); err != nil || !gotA.DeletionTimestamp.IsZero() {
		t.Fatalf("demo-a must NOT be deleted while dependent demo-b still exists, err=%v del=%v", err, gotA.DeletionTimestamp)
	}

	// Finish demo-b deletion -> next reconcile deletes demo-a.
	gotB.Finalizers = nil
	if err := tb.client.Update(context.Background(), gotB); err != nil {
		t.Fatal(err)
	}
	rec2 := tb.reconcile(t)
	if rec2.err != nil {
		t.Fatalf("reconcile 2 failed: %v", rec2.err)
	}
	if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-a"}, gotA); err != nil || gotA.DeletionTimestamp.IsZero() {
		t.Fatalf("expected demo-a to be deleting after demo-b finished, err=%v del=%v", err, gotA.DeletionTimestamp)
	}

	// Finish demo-a deletion -> foreign HelmRelease must remain completely untouched.
	gotA.Finalizers = nil
	if err := tb.client.Update(context.Background(), gotA); err != nil {
		t.Fatal(err)
	}
	rec3 := tb.reconcile(t)
	if rec3.err != nil {
		t.Fatalf("reconcile 3 failed: %v", rec3.err)
	}
	gotForeign := &fluxv2.HelmRelease{}
	if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "user-unrelated"}, gotForeign); err != nil || !gotForeign.DeletionTimestamp.IsZero() {
		t.Fatalf("unrelated HelmRelease was touched: err=%v del=%v", err, gotForeign.DeletionTimestamp)
	}
}

// TestATK1B09DebugDumpsGatedScrubbedAndZeroLeaks verifies K9 debug gating, immediate stale dump
// scrubbing across Suspended/WAIT_OCI/InvalidDuration/DELETING, and zero Flux/role secret leaks.
func TestATK1B09DebugDumpsGatedScrubbedAndZeroLeaks(t *testing.T) {
	const secretCanary = "CANARY_SECRET_XYZ_999"
	manifest := `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
dependencies:
  - ` + secretCanary + `
modules:
  - name: main
    source:
      local:
        path: ./chart
`
	// 1. Default AllowDebugDumps=false: blocks dump and scrubs stale Status.Context/Status.Parameters even on Suspended.
	t.Run("scrub_on_suspended_and_gate_off", func(t *testing.T) {
		tb := newReleaseTestbed(t, manifest, `{"k":"v"}`, `{"env":"prod"}`)
		rel := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, rel); err != nil {
			t.Fatal(err)
		}
		rel.Spec.Suspended = true
		rel.Spec.Debug = &kv1alpha1.ReleaseDebug{DumpContext: true, DumpParameters: true}
		if err := tb.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}
		rel.Status.Context = &apiextensionsv1.JSON{Raw: []byte(`{"stale":"` + secretCanary + `"}`)}
		rel.Status.Parameters = &apiextensionsv1.JSON{Raw: []byte(`{"stale":"` + secretCanary + `"}`)}
		if err := tb.client.Status().Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		_ = tb.reconcile(t)
		after := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, after); err != nil {
			t.Fatal(err)
		}
		if after.Status.Context != nil || after.Status.Parameters != nil {
			t.Fatalf("stale debug dumps survived Suspended reconcile: ctx=%v params=%v", after.Status.Context, after.Status.Parameters)
		}
	})

	// 2. Scrub stale dumps on WAIT_OCI and verify OCIRepository free-form message canary never leaks.
	t.Run("wait_oci_scrub_and_no_message_leak", func(t *testing.T) {
		tb := newReleaseTestbed(t, manifest, `{"k":"v"}`, `{"env":"prod"}`)
		rel := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, rel); err != nil {
			t.Fatal(err)
		}
		rel.Status.Context = &apiextensionsv1.JSON{Raw: []byte(`{"stale":"yes"}`)}
		if err := tb.client.Status().Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}
		oci := &sourcev1.OCIRepository{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: fmt.Sprintf(OciRepositoryNameFormat, "demo")}, oci); err != nil {
			t.Fatal(err)
		}
		oci.Status.Conditions = []metav1.Condition{{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "PullFailed",
			Message:            "secret token " + secretCanary + " rejected",
			LastTransitionTime: metav1.Now(),
		}}
		if err := tb.client.Update(context.Background(), oci); err != nil {
			t.Fatal(err)
		}
		rec := tb.reconcile(t)
		after := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, after); err != nil {
			t.Fatal(err)
		}
		if after.Status.Context != nil {
			t.Fatalf("stale debug context survived WAIT_OCI: %v", after.Status.Context)
		}
		if strings.Contains(rec.status, secretCanary) || strings.Contains(strings.Join(rec.events, "\n"), secretCanary) {
			t.Fatalf("OCIRepository secret canary leaked into status/events: status=%q events=%v", rec.status, rec.events)
		}
	})

	// 3. WAIT_DEPS must not leak missing role dependency name (secretCanary) in status or events.
	t.Run("wait_deps_no_role_canary_leak", func(t *testing.T) {
		tb := newReleaseTestbed(t, manifest, `{"k":"v"}`, `{"env":"prod"}`)
		rec := tb.reconcile(t)
		if strings.Contains(rec.status, secretCanary) || strings.Contains(strings.Join(rec.events, "\n"), secretCanary) {
			t.Fatalf("WAIT_DEPS leaked dependency canary: status=%q events=%v", rec.status, rec.events)
		}
	})

	// 4. Flux HelmRelease free-form failure message canary must never leak into Release.status or Events.
	t.Run("helmrelease_message_no_canary_leak", func(t *testing.T) {
		simpleManifest := "apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\nmodules:\n  - name: main\n    source:\n      local:\n        path: ./chart\n"
		tb := newReleaseTestbed(t, simpleManifest, "", "")
		hr := &fluxv2.HelmRelease{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo-main", UID: "uid-hr"},
			Status: fluxv2.HelmReleaseStatus{
				Conditions: []metav1.Condition{{
					Type:               "Ready",
					Status:             metav1.ConditionFalse,
					Reason:             "InstallFailed",
					Message:            "values error: password=" + secretCanary,
					LastTransitionTime: metav1.Now(),
				}},
			},
		}
		ownedByDemo(hr)
		if err := tb.client.Create(context.Background(), hr); err != nil {
			t.Fatal(err)
		}
		rec := tb.reconcile(t)
		if strings.Contains(rec.status, secretCanary) || strings.Contains(strings.Join(rec.events, "\n"), secretCanary) {
			t.Fatalf("HelmRelease secret canary leaked into status/events: status=%q events=%v", rec.status, rec.events)
		}
	})
}

// TestATK1B10MalformedObjectsAndNullSlicesNoPanic verifies K11 nil/malformed defenses.
func TestATK1B10MalformedObjectsAndNullSlicesNoPanic(t *testing.T) {
	// Config with null slice entries and invalid duration.
	store := configstore.New()
	var badDur kv1alpha1.Duration
	if err := badDur.UnmarshalJSON([]byte(`"9999999h"`)); err != nil {
		t.Fatal(err)
	}
	badCfg := &kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "bad"},
			Spec: kv1alpha1.ConfigSpec{
				PackageRedirects:    []*kv1alpha1.PackageRedirectSpec{nil},
				ImageRedirects:      []*kv1alpha1.ImageRedirectSpec{nil},
				OnFailureStrategies: []*kv1alpha1.OnFailureStrategySpec{nil},
				DefaultHelmTimeout:  &badDur,
			},
		}},
	}
	if err := store.AddConfigs(badCfg, "kubocd"); err == nil {
		t.Fatal("expected invalid Config duration/nulls to fail cleanly")
	}

	// Malformed revision string in SetPackage must fail without panic.
	for _, badRev := range []string{"nocolon", "0.1.0@sha256:short", "0.1.0@sha256:../escape"} {
		if err := (&kubopackage.PckContainer{}).SetPackage(&kubopackage.Package{Name: "d", Tag: "0.1.0"}, nil, badRev, configstore.New(), tmpl.PackageFunctions(false)); err == nil {
			t.Fatalf("expected revision %q to be rejected", badRev)
		}
	}

	// Module.Render with missing createNamespace in model must not panic.
	pkgForMod := &kubopackage.Package{}
	if err := yaml.Unmarshal([]byte("apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\nmodules:\n- name: m\n  source:\n    local:\n      path: ./chart\n"), pkgForMod); err != nil {
		t.Fatal(err)
	}
	if err := pkgForMod.Groom(configstore.New(), tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}
	mod := pkgForMod.Modules[0]
	model := map[string]interface{}{
		"Release": map[string]interface{}{
			"metadata": map[string]interface{}{"name": "r", "namespace": "apps"},
			"spec":     map[string]interface{}{},
		},
	}
	if _, err := mod.Render(model); err != nil {
		t.Fatalf("Module.Render with omitted createNamespace failed: %v", err)
	}

	// kuboschema with nil entries inside properties/items/additionalProperties must fail cleanly, not panic.
	for name, bad := range map[string]map[string]interface{}{
		"nil_property":             {"properties": map[string]interface{}{"a": nil}},
		"nil_items":                {"type": "array", "items": nil},
		"nil_additionalProperties": {"type": "object", "additionalProperties": nil},
	} {
		if _, err := kuboschema.Kubo2openAPI(bad, false); err == nil {
			t.Fatalf("expected Kubo2openAPI to reject %s", name)
		}
	}
}

// TestATK1B11ScaleAlgorithmicDoSBounds verifies K15 depth caps, versionSatisfies caps,
// Contract compilation caching, and RoleStore inverted index lookup.
func TestATK1B11ScaleAlgorithmicDoSBounds(t *testing.T) {
	// 1. 40-deep Context parent chain exceeds max depth (32) and fails cleanly.
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objs := make([]client.Object, 0, 40)
	for i := range 40 {
		c := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: fmt.Sprintf("ctx-%02d", i)},
			Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"k":"v"}`)}},
		}
		if i > 0 {
			c.Spec.Parents = []kv1alpha1.NamespacedName{{Name: fmt.Sprintf("ctx-%02d", i-1)}}
		}
		objs = append(objs, c)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&kv1alpha1.Context{}).Build()
	rec := record.NewFakeRecorder(10)
	ctxRec := &ContextReconciler{Client: cl, EventRecorder: rec, Logger: logr.Discard()}
	if _, err := ctxRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "ctx-39"}}); err == nil {
		t.Fatalf("expected recoverable non-nil error on 40-deep chain")
	}
	leaf := &kv1alpha1.Context{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "ctx-39"}, leaf); err != nil {
		t.Fatal(err)
	}
	if leaf.Status.Phase != kv1alpha1.ContextPhaseError {
		t.Fatalf("expected ContextPhaseError on 40-deep chain, got phase=%q", leaf.Status.Phase)
	}
	var events []string
	for len(rec.Events) > 0 {
		events = append(events, <-rec.Events)
	}
	if !strings.Contains(strings.Join(events, "\n"), "depth") {
		t.Fatalf("expected depth error event on 40-deep chain, got events=%v", events)
	}

	// 2. versionSatisfies rejects 100 KB constraint and >16 comma clauses immediately.
	if _, err := versionSatisfies("1.2.3", strings.Repeat(">=1.0,", 20000)); err == nil {
		t.Fatal("expected oversized constraint to be rejected")
	}
	if _, err := versionSatisfies("1.2.3", strings.Repeat(">=1,", 17)+">=1"); err == nil {
		t.Fatal("expected >16 comma clauses to be rejected")
	}
	if _, err := versionSatisfies("1.2.3.4.5.6.7.8.9", ">=1"); err == nil {
		t.Fatal("expected >8 numeric segments to be rejected")
	}

	// 3. ClusterContract compilation cache hits on same (UID, RV) and invalidates on RV bump.
	compiledContractCache.reset()
	contract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "db", UID: "uid-db", ResourceVersion: "10"},
		Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(`{"properties":{"host":{"type":"string"}}}`)}},
	}
	_, _, s1, err := resolveContract(contract)
	if err != nil {
		t.Fatal(err)
	}
	_, _, s2, err := resolveContract(contract)
	if err != nil {
		t.Fatal(err)
	}
	if s1 != s2 {
		t.Fatal("expected compiled Contract schema pointer to be reused from LRU cache")
	}
	contract.ResourceVersion = "11"
	_, _, s3, err := resolveContract(contract)
	if err != nil {
		t.Fatal(err)
	}
	if s3 == s1 {
		t.Fatal("expected RV bump to invalidate cached compiled Contract schema")
	}

	// 4. RoleStore inverted index lookup accuracy across namespaces and removals.
	store := configstore.New()
	if err := store.AddConfigs(&kv1alpha1.ConfigList{Items: []kv1alpha1.Config{{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "c"},
		Spec:       kv1alpha1.ConfigSpec{TrustedRoleNamespaces: kv1alpha1.AllowedNamespaces{"platform"}},
	}}}, "kubocd"); err != nil {
		t.Fatal(err)
	}
	rs := rolestore.New(store, logr.Discard())
	reqA := types.NamespacedName{Namespace: "tenant-a", Name: "app"}
	platformIngress := types.NamespacedName{Namespace: "platform", Name: "ingress"}
	tenantBDB := types.NamespacedName{Namespace: "tenant-b", Name: "private-db"}
	rs.RegisterRelease(platformIngress, []string{"ingress-ctrl"})
	if missing := rs.MissingDependency(reqA, []string{"ingress-ctrl"}); missing != "" {
		t.Fatalf("trusted platform role not found: missing=%q", missing)
	}
	rs.RegisterRelease(tenantBDB, []string{"secret-db"})
	if missing := rs.MissingDependency(reqA, []string{"secret-db"}); missing != "secret-db" {
		t.Fatalf("untrusted cross-namespace role leaked: missing=%q", missing)
	}
	rs.UnRegisterRelease(platformIngress)
	if missing := rs.MissingDependency(reqA, []string{"ingress-ctrl"}); missing != "ingress-ctrl" {
		t.Fatalf("deleted role still resolved in inverted index: missing=%q", missing)
	}
}

// TestATK1B13ConnectionsGateOffFailClosed verifies R4/A6-06: with ConnectionsGate=false,
// zero Connection/Claim/Contract/ClusterContract API calls are ever issued, normal Releases succeed,
// and Releases using connections/outputs/claims/outputAllowedNamespaces fail closed cleanly.
func TestATK1B13ConnectionsGateOffFailClosed(t *testing.T) {
	forbiddenAPI := func(obj runtime.Object) error {
		switch obj.(type) {
		case *kv1alpha1.Connection, *kv1alpha1.ConnectionList,
			*kv1alpha1.Claim, *kv1alpha1.ClaimList,
			*kv1alpha1.ClusterContract, *kv1alpha1.ClusterContractList:
			return errors.New("403 Forbidden: connections RBAC not granted")
		}
		return nil
	}

	wrapForbidden := func(base client.WithWatch) client.WithWatch {
		return interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := forbiddenAPI(obj); err != nil {
					return err
				}
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := forbiddenAPI(list); err != nil {
					return err
				}
				return c.List(ctx, list, opts...)
			},
		})
	}

	t.Run("normal_release_reconciles_and_deletes_without_connection_calls", func(t *testing.T) {
		manifest := "apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\nmodules:\n  - name: main\n    source:\n      local:\n        path: ./chart\n"
		tb := newReleaseTestbed(t, manifest, "", "")
		tb.reconciler.ConnectionsGate = false
		tb.reconciler.Client = wrapForbidden(tb.client)
		tb.reconciler.APIReader = tb.reconciler.Client

		rec := tb.reconcile(t)
		if rec.err != nil {
			t.Fatalf("normal Release failed with ConnectionsGate=false: %v", rec.err)
		}
		rel := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, rel); err != nil {
			t.Fatal(err)
		}
		if rel.Status.Phase == kv1alpha1.ReleasePhaseError {
			t.Fatalf("normal Release hit ERROR: %+v", rel.Status.Conditions)
		}

		// Delete Release with ConnectionsGate=false must also issue zero Connection/Claim calls.
		if err := tb.client.Delete(context.Background(), rel); err != nil {
			t.Fatal(err)
		}
		key := types.NamespacedName{Namespace: "apps", Name: "demo"}
		for range 4 {
			if _, err := tb.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Release deletion failed with ConnectionsGate=false: %v", err)
			}
			if apierrors.IsNotFound(tb.client.Get(context.Background(), key, &kv1alpha1.Release{})) {
				break
			}
		}
		if err := tb.client.Get(context.Background(), key, rel); !apierrors.IsNotFound(err) {
			t.Fatalf("expected Release to be fully deleted, got err=%v", err)
		}
	})

	t.Run("release_using_outputAllowedNamespaces_fails_closed", func(t *testing.T) {
		manifest := "apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\nmodules:\n  - name: main\n    source:\n      local:\n        path: ./chart\n"
		tb := newReleaseTestbed(t, manifest, "", "")
		tb.reconciler.ConnectionsGate = false
		tb.reconciler.Client = wrapForbidden(tb.client)
		tb.reconciler.APIReader = tb.reconciler.Client

		rel := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, rel); err != nil {
			t.Fatal(err)
		}
		rel.Spec.OutputAllowedNamespaces = map[string]kv1alpha1.AllowedNamespaces{"api": {"team-b"}}
		if err := tb.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		rec := tb.reconcile(t)
		if rec.err != nil {
			t.Fatalf("expected clean terminal fail-closed status, got err=%v", rec.err)
		}
		after := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, after); err != nil {
			t.Fatal(err)
		}
		ready := apimeta.FindStatusCondition(after.Status.Conditions, kv1alpha1.ReleaseConditionReady)
		if after.Status.Phase != kv1alpha1.ReleasePhaseError || ready == nil ||
			!strings.Contains(ready.Message, "connections feature gate") ||
			!strings.Contains(strings.Join(rec.events, "\n"), "ConnectionsGateDisabled") {
			t.Fatalf("expected ERROR + ConnectionsGateDisabled event, got phase=%q cond=%+v events=%v", after.Status.Phase, ready, rec.events)
		}
	})
}
