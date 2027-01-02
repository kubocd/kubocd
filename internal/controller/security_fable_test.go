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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/kubopackage"
	"kubocd/internal/kuboschema"
	"kubocd/internal/rolestore"
	"kubocd/internal/tmpl"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestFableB1B2ReleaseParametersDoSAbortsFast(t *testing.T) {
	limitCases := map[string]string{
		"B1 multi-leaf repeat": func() string {
			m := make(map[string]string, 10)
			for i := range 10 {
				m[fmt.Sprintf("k%d", i)] = `{{ $x := repeat 3000000 "x" }}ok`
			}
			b, _ := json.Marshal(m)
			return string(b)
		}(),
		"B1 cumulative 16MiB alloc cap": func() string {
			m := make(map[string]string, 20)
			for i := range 20 {
				m[fmt.Sprintf("k%d", i)] = `{{ $x := repeat 1000000 "x" }}ok`
			}
			b, _ := json.Marshal(m)
			return string(b)
		}(),
		"B2 range over MaxInt":  `{"p":"{{ range 9223372036854775807 }}{{ end }}"}`,
		"B2 recursive template": `{"p":"{{ define \"r\" }}{{ template \"r\" }}{{ end }}{{ template \"r\" }}"}`,
	}
	// Under Tier 1 ReleaseFunctions(), container mutators and loop generators are removed at parse time.
	removedCases := map[string]string{
		"B1 set+repeat bomb":   `{"p":"{{ $d := dict }}{{ range $i := until 10000 }}{{ $_ := set $d (printf \"%d\" $i) (repeat 4000000 \"x\") }}{{ end }}"}`,
		"B2 nested range spin": `{"p":"{{ range until 10000 }}{{ range until 10000 }}{{ range until 10000 }}{{ end }}{{ end }}{{ end }}"}`,
	}
	model := map[string]interface{}{"Context": map[string]interface{}{"a": "v"}}
	for name, raw := range limitCases {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			_, err := renderParametersObject([]byte(raw), model)
			if err == nil || !errors.Is(err, tmpl.ErrLimit) {
				t.Fatalf("%s: expected tmpl.ErrLimit, got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s: took too long (%s)", name, elapsed)
			}
		})
	}
	for name, raw := range removedCases {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			_, err := renderParametersObject([]byte(raw), model)
			if err == nil || !strings.Contains(err.Error(), "not defined") {
				t.Fatalf("%s: expected parse-time undefined function error, got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s: took too long (%s)", name, elapsed)
			}
		})
	}
}

func TestFableS2FailAndRequiredDoNotLeakContextAndCapStatusMessage(t *testing.T) {
	const secretCanary = "s3cr3t-fable-s2-canary-9876"
	manifest := `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
schema:
  context:
    properties:
      secret:
        type: string
  parameters:
    properties:
      v:
        type: string
modules:
  - name: main
    source:
      local:
        path: ./chart
`
	ctxJSON := fmt.Sprintf(`{"secret":%q}`, secretCanary)
	for name, params := range map[string]string{
		"fail":     `{"v":"{{ fail (toJson .Context) }}"}`,
		"required": `{"v":"{{ required (toJson .Context) .Context.missing }}"}`,
	} {
		t.Run("AllowDebugDumps=false/"+name, func(t *testing.T) {
			tb := newReleaseTestbed(t, manifest, ctxJSON, params)
			tb.reconciler.AllowDebugDumps = false
			rec := tb.reconcile(t)
			if rec.err != nil {
				t.Fatalf("unexpected error: %v", rec.err)
			}
			got := &kv1alpha1.Release{}
			if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != kv1alpha1.ReleasePhaseError {
				t.Fatalf("phase=%q, want ERROR", got.Status.Phase)
			}
			if strings.Contains(got.Status.Message, secretCanary) {
				t.Fatalf("status.message leaked Context canary: %q", got.Status.Message)
			}
			ready := apimeta.FindStatusCondition(got.Status.Conditions, kv1alpha1.ReleaseConditionReady)
			if ready != nil && strings.Contains(ready.Message, secretCanary) {
				t.Fatalf("Ready condition leaked Context canary: %q", ready.Message)
			}
			if strings.Contains(strings.Join(rec.events, "\n"), secretCanary) {
				t.Fatalf("events leaked Context canary: %v", rec.events)
			}
		})
	}

	t.Run("global status message cap enforces 1024 bytes UTF-8 safely", func(t *testing.T) {
		giant := strings.Repeat("é", 2000)
		capped := truncateStatusMessage(giant)
		if len(capped) > maxStatusMessageBytes || !utf8.ValidString(capped) || !strings.HasSuffix(capped, "...") {
			t.Fatalf("invalid truncated status message: len=%d valid=%v", len(capped), utf8.ValidString(capped))
		}
	})

	t.Run("truncated MissingConnections status message deduplicates events across requeues", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\ninputs: |\n")
		for i := range 35 {
			fmt.Fprintf(&sb, "  - contract: db\n    alias: in%02d\n    connectionRef:\n      name: missing-%02d\n", i, i)
		}
		sb.WriteString("modules:\n  - name: main\n    source:\n      local:\n        path: ./chart\n")
		tb := newReleaseTestbed(t, sb.String(), "", "")
		tb.reconciler.ConnectionsGate = true
		rec1 := tb.reconcile(t)
		if rec1.err != nil {
			t.Fatalf("reconcile 1 error: %v", rec1.err)
		}
		if len(rec1.events) == 0 {
			t.Fatal("expected MissingConnections events on first reconcile")
		}
		got := &kv1alpha1.Release{}
		if err := tb.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ReleasePhaseWaitInputConnections || len(got.Status.Message) != maxStatusMessageBytes {
			t.Fatalf("unexpected phase=%q msgLen=%d msg=%q", got.Status.Phase, len(got.Status.Message), got.Status.Message)
		}
		// Second reconcile with unchanged missing inputs must emit ZERO duplicate MissingConnections events.
		rec2 := tb.reconcile(t)
		if rec2.err != nil {
			t.Fatalf("reconcile 2 error: %v", rec2.err)
		}
		for _, ev := range rec2.events {
			if strings.Contains(ev, "MissingConnections") {
				t.Fatalf("duplicate MissingConnections event emitted on unchanged truncated status: %v", rec2.events)
			}
		}
	})
}

type countingListReader struct {
	client.Reader
	listCalls int
}

func (c *countingListReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.listCalls++
	return c.Reader.List(ctx, list, opts...)
}

func TestFableS3DisabledModuleUninstalledAndZeroSteadyStateAPIReaderList(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := fluxv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	// 1. PopulateHelmRelease omits disabled module from enabled dependent's DependsOn.
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: "rel-uid-1"},
		Spec:       kv1alpha1.ReleaseSpec{TargetNamespace: "apps"},
	}
	pck := &kubopackage.PckContainer{
		Package: &kubopackage.Package{Name: "demo", Tag: "0.1.0"},
		Status: &kubopackage.Status{
			ChartByModule: map[string]kubopackage.ChartRef{
				"mod-a": {Name: "chart-a", Version: "1.0.0"},
				"mod-b": {Name: "chart-b", Version: "1.0.0"},
			},
		},
	}
	rendered := &kubopackage.Rendered{
		ModuleRenderedByName: map[string]*kubopackage.ModuleRendered{
			"mod-a": {Enabled: false, TargetNamespace: "apps"},
			"mod-b": {Enabled: true, TargetNamespace: "apps", DependsOn: []string{"mod-a"}},
		},
	}
	hr := &fluxv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo-mod-b"}}
	err := PopulateHelmRelease(
		hr, rel, pck, rendered, "kcd-demo",
		&kubopackage.Module{Name: "mod-b"},
		map[string]string{"mod-a": "demo-mod-a", "mod-b": "demo-mod-b"},
		configstore.New(),
		"",
	)
	if err != nil {
		t.Fatalf("PopulateHelmRelease failed: %v", err)
	}
	if len(hr.Spec.DependsOn) != 0 {
		t.Fatalf("expected disabled mod-a omitted from mod-b dependsOn, got %+v", hr.Spec.DependsOn)
	}

	// 2. deleteOrphanHelmReleases uninstalls disabled mod-a even when enabled mod-b still exists
	// (and even if mod-b had a stale DependsOn edge to mod-a before patching).
	ctrlTrue := true
	owner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       rel.Name,
		UID:        rel.UID,
		Controller: &ctrlTrue,
	}
	hrA := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo-mod-a", UID: "hr-a", OwnerReferences: []metav1.OwnerReference{owner}},
	}
	hrB := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo-mod-b", UID: "hr-b", OwnerReferences: []metav1.OwnerReference{owner}},
		Spec:       fluxv2.HelmReleaseSpec{DependsOn: []fluxv2.DependencyReference{{Name: "demo-mod-a", Namespace: "apps"}}},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, hrA, hrB).Build()
	apiCounter := &countingListReader{Reader: cl}
	rec := &ReleaseReconciler{Client: cl, APIReader: apiCounter, Logger: logr.Discard()}
	op := &releaseOperation{ctx: context.Background(), release: rel, logger: logr.Discard()}

	remaining, rerr := rec.deleteOrphanHelmReleases(op, map[string]struct{}{"demo-mod-b": {}})
	if rerr != nil {
		t.Fatalf("deleteOrphanHelmReleases failed: %v", rerr)
	}
	if len(remaining) != 1 || remaining[0] != "demo-mod-a" {
		t.Fatalf("expected demo-mod-a delete issued (returning remaining=[demo-mod-a]), got %v", remaining)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-mod-a"}, &fluxv2.HelmRelease{}); err == nil {
		t.Fatal("disabled demo-mod-a was wedged instead of being deleted")
	}

	// 3. Steady-state reconcile with no orphans issues ZERO uncached APIReader.List calls
	// even when pckContainer is populated on releaseOperation.
	rel.Status.Phase = kv1alpha1.ReleasePhaseReady
	op.pckContainer = &kubopackage.PckContainer{Revision: "0123456789ab"}
	op.hasEvaluatedRevision = true
	op.steadyReadyRevision = true
	apiCounter.listCalls = 0
	remaining, rerr = rec.deleteOrphanHelmReleases(op, map[string]struct{}{"demo-mod-b": {}})
	if rerr != nil || len(remaining) != 0 {
		t.Fatalf("steady-state deleteOrphanHelmReleases: remaining=%v err=%v", remaining, rerr)
	}
	if apiCounter.listCalls != 0 {
		t.Fatalf("steady-state reconcile issued %d uncached APIReader.List calls, want 0", apiCounter.listCalls)
	}
}

func makeTestChartArchive(t *testing.T, name string, payloadSize int) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	chartYAML := fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\n", name, testPkgTag)
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name + "/Chart.yaml",
		Mode:     0o644,
		Size:     int64(len(chartYAML)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(chartYAML)); err != nil {
		t.Fatal(err)
	}
	if payloadSize > 0 {
		data := bytes.Repeat([]byte("A"), payloadSize)
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name + "/templates/data.txt",
			Mode:     0o644,
			Size:     int64(len(data)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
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

func TestFableS4AtomicPublishIdempotentAndCumulativeChartBudget(t *testing.T) {
	// 1. Re-publishing identical content keeps publishedDir intact without removing it.
	base := t.TempDir()
	stageDir := filepath.Join(base, "stage")
	hrDir := filepath.Join(base, "hr")
	pubDir := filepath.Join(hrDir, "sha256-abc")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tgzBytes := makeTestChartArchive(t, "c1", 64)
	if err := os.WriteFile(filepath.Join(stageDir, "c1-1.0.0.tgz"), tgzBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stageRoot.Close() }()
	indexBytes := []byte("apiVersion: v1\nentries: {}\n")
	if rerr := publishChartsAtomically(stageRoot, hrDir, pubDir, []string{"c1-1.0.0.tgz"}, indexBytes); rerr != nil {
		t.Fatalf("first publish failed: %v", rerr)
	}
	info1, err := os.Stat(pubDir)
	if err != nil {
		t.Fatal(err)
	}
	if rerr := publishChartsAtomically(stageRoot, hrDir, pubDir, []string{"c1-1.0.0.tgz"}, indexBytes); rerr != nil {
		t.Fatalf("second idempotent publish failed: %v", rerr)
	}
	info2, err := os.Stat(pubDir)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info1, info2) {
		t.Fatal("idempotent republish replaced existing valid publishedDir unnecessarily")
	}

	// 2. Cumulative chart archive budget rejects multiple charts that individually fit
	// under 1x ContentSize but cumulatively exceed the 4x multi-chart inspection budget.
	stage2 := filepath.Join(base, "stage2")
	if err := os.MkdirAll(stage2, 0o700); err != nil {
		t.Fatal(err)
	}
	files := make([]string, 0, 5)
	refs := make(map[string]kubopackage.ChartRef, 5)
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("chart%d", i)
		b := makeTestChartArchive(t, name, 2048)
		tgzName := name + "-1.0.0.tgz"
		if err := os.WriteFile(filepath.Join(stage2, tgzName), b, 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, tgzName)
		refs[tgzName] = kubopackage.ChartRef{Name: name, Version: "1.0.0"}
	}
	stage2Root, err := os.OpenRoot(stage2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage2Root.Close() }()
	rec := &ReleaseReconciler{
		Fetcher: NewPackageFetcher(PackageLimits{
			ArtifactSize: 100 * 1024,
			ContentSize:  2500, // Each chart (~2100 B uncompressed) fits alone; 5 charts (~10500 B) exceed 4x=10000 B.
			ManifestSize: 64 * 1024,
			Entries:      100,
		}, 0, ""),
	}
	op := &releaseOperation{ctx: context.Background(), logger: logr.Discard()}
	_, rerr := rec.buildVerifiedChartIndex(op, stage2Root, files, refs)
	if rerr == nil {
		t.Fatal("expected cumulative chart archive budget to reject 5 charts exceeding 4x ContentSize")
	}
}

func TestFableS7ManyParameterLeavesReuseSinglePreparedModel(t *testing.T) {
	// Large Context (~5,000 nodes) rendered across 512 templated leaves must finish quickly
	// via single PrepareModel instead of deep-copying 512 times.
	bigCtx := make(map[string]interface{}, 5000)
	for i := range 5000 {
		bigCtx[fmt.Sprintf("k%04d", i)] = fmt.Sprintf("val-%04d", i)
	}
	params := make(map[string]string, 512)
	for i := range 512 {
		params[fmt.Sprintf("p%03d", i)] = fmt.Sprintf("{{ .Context.k%04d }}", i)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "scale"},
		Spec:       kv1alpha1.ReleaseSpec{Parameters: &apiextensionsv1.JSON{Raw: raw}},
	}
	model, err := BuildModel(bigCtx, nil, rel, configstore.New())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := renderParametersObject(raw, model)
	if err != nil {
		t.Fatalf("renderParametersObject failed: %v", err)
	}
	if len(out) != 512 || out["p511"] != "val-0511" {
		t.Fatalf("unexpected rendered output: len=%d p511=%v", len(out), out["p511"])
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("512 leaves over 5000-node Context took too long (%s)", elapsed)
	}
}

func TestFableV2ParamLeafCapAndStatusCaps(t *testing.T) {
	t.Run("parameter leaf template capped at 64 KiB before parse", func(t *testing.T) {
		oversizedTmpl := "{{ if true }}" + strings.Repeat("a", maxParamLeafTemplateBytes) + "{{ end }}"
		rawTmpl, err := json.Marshal(map[string]string{"v": oversizedTmpl})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := renderParametersObject(rawTmpl, map[string]interface{}{}); err == nil || !errors.Is(err, tmpl.ErrLimit) {
			t.Fatalf("expected ErrLimit for >64 KiB templated leaf, got %v", err)
		}
		// Plain non-templated string > 64 KiB remains allowed up to 4 MiB.
		largeLiteral := strings.Repeat("b", maxParamLeafTemplateBytes+1024)
		rawLit, err := json.Marshal(map[string]string{"v": largeLiteral})
		if err != nil {
			t.Fatal(err)
		}
		out, err := renderParametersObject(rawLit, map[string]interface{}{})
		if err != nil || out["v"] != largeLiteral {
			t.Fatalf("expected large literal leaf to succeed, err=%v", err)
		}
	})

	t.Run("status usage and printDescription capped UTF-8 safely at 64 KiB", func(t *testing.T) {
		giantDesc := strings.Repeat("é", 50000)
		cappedDesc := truncateUTF8(giantDesc, maxStatusDescriptionBytes)
		if len(cappedDesc) > maxStatusDescriptionBytes || !utf8.ValidString(cappedDesc) || !strings.HasSuffix(cappedDesc, "...") {
			t.Fatalf("invalid capped description: len=%d valid=%v", len(cappedDesc), utf8.ValidString(cappedDesc))
		}
		usage := map[string]string{
			"a": strings.Repeat("x", 40000),
			"b": strings.Repeat("é", 30000),
		}
		capped := capUsageMap(usage, maxStatusUsageTotalBytes)
		total := 0
		for k, v := range capped {
			if !utf8.ValidString(v) {
				t.Fatalf("invalid UTF-8 in capped usage[%q]", k)
			}
			total += len(k) + len(v)
		}
		if total > maxStatusUsageTotalBytes {
			t.Fatalf("capped usage total=%d exceeds %d", total, maxStatusUsageTotalBytes)
		}
	})
}

func TestFableSF2PublishedBudget(t *testing.T) {
	serverRoot := t.TempDir()
	stageDir := filepath.Join(serverRoot, "stage")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tgz := makeTestChartArchive(t, "app", 2048)
	if err := os.WriteFile(filepath.Join(stageDir, "app-1.0.0.tgz"), tgz, 0o600); err != nil {
		t.Fatal(err)
	}
	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stageRoot.Close() }()
	indexBytes := []byte("apiVersion: v1\nentries: {}\n")
	onePkgSize := int64(len(tgz) + len(indexBytes))

	rec := &ReleaseReconciler{
		ServerRoot:              serverRoot,
		MaxServerPublishedBytes: 2*onePkgSize + 256, // Fits active + incoming digest, rejects 3rd.
	}
	rel1HR := filepath.Join(serverRoot, "hr", "apps", "rel1")
	rel1Meta := filepath.Join(serverRoot, "meta", "apps", "rel1")
	const rev1Digest = "11111111111111111111111111111111"
	const rev2Digest = "22222222222222222222222222222222"
	const rev3Digest = "33333333333333333333333333333333"
	rel1Pub := filepath.Join(rel1HR, rev1Digest)
	if rerr := rec.checkPublishedStorageBudget(stageRoot, rel1Pub, []string{"app-1.0.0.tgz"}, indexBytes, 64); rerr != nil {
		t.Fatalf("rel1 budget check failed unexpectedly: %v", rerr)
	}
	if rerr := publishChartsAtomically(stageRoot, rel1HR, rel1Pub, []string{"app-1.0.0.tgz"}, indexBytes); rerr != nil {
		t.Fatalf("rel1 publish failed: %v", rerr)
	}
	// Idempotent re-check of identical published digest skips duplicate chart copy and succeeds.
	if rerr := rec.checkPublishedStorageBudget(stageRoot, rel1Pub, []string{"app-1.0.0.tgz"}, indexBytes, 64); rerr != nil {
		t.Fatalf("idempotent rel1 check failed: %v", rerr)
	}

	// D4 fail-safe: live rev1 protected by HelmRepository marks nothing reclaimable.
	if reclaim := collectUnprotectedPublishedDirs(rel1HR, rev2Digest, rev1Digest); len(reclaim) != 0 {
		t.Fatalf("D4 fail-safe violated: live HelmRepository digest marked %v reclaimable", reclaim)
	}

	// Mark rev1 as actively served via markServedRevisionAndPrune (simulating HelmRepository Ready on rev1).
	if rerr := rec.markServedRevisionAndPrune(rel1HR, rel1Meta, "0.1.0@sha256:"+rev1Digest, rev1Digest); rerr != nil {
		t.Fatalf("markServedRevisionAndPrune failed: %v", rerr)
	}

	// Publish rev2 alongside served rev1 (total = 2 * onePkgSize <= limit) and update revision.txt to rev2,
	// simulating an in-progress upgrade where HelmRepository has NOT switched to rev2 yet.
	rel1Pub2 := filepath.Join(rel1HR, rev2Digest)
	if rerr := rec.checkPublishedStorageBudget(stageRoot, rel1Pub2, []string{"app-1.0.0.tgz"}, indexBytes, 64); rerr != nil {
		t.Fatalf("rel1 upgrade check failed: %v", rerr)
	}
	if rerr := publishChartsAtomically(stageRoot, rel1HR, rel1Pub2, []string{"app-1.0.0.tgz"}, indexBytes); rerr != nil {
		t.Fatalf("rel1 rev2 publish failed: %v", rerr)
	}
	if err := os.WriteFile(filepath.Join(rel1Meta, "revision.txt"), []byte("0.2.0@sha256:"+rev2Digest), 0o600); err != nil {
		t.Fatal(err)
	}

	// Multi-step upgrade: rev3 arrives before rev2 HelmRepository is Ready while rev1 stays protected.
	reclaimForRev3 := collectUnprotectedPublishedDirs(rel1HR, rev3Digest, rev1Digest)
	if len(reclaimForRev3) != 1 || reclaimForRev3[0] != rel1Pub2 {
		t.Fatalf("expected only unserved rev2 to be reclaimable, got %v", reclaimForRev3)
	}
	rel1Pub3 := filepath.Join(rel1HR, rev3Digest)
	// Checking rev3 against reclaimable rev2 succeeds while keeping served rev1 intact.
	if rerr := rec.checkPublishedStorageBudget(
		stageRoot, rel1Pub3, []string{"app-1.0.0.tgz"}, indexBytes, 128, reclaimForRev3...,
	); rerr != nil {
		t.Fatalf("rel1 rev3 budget check accounting for reclaimable rev2 failed: %v", rerr)
	}
	if _, err := os.Stat(rel1Pub); err != nil {
		t.Fatalf("served rev1 must remain intact before rev3 switches: %v", err)
	}

	// Failed served-marker write must return a retryable error and preserve older digest dirs.
	blockedMeta := filepath.Join(serverRoot, "meta", "apps", "blocked-file")
	if err := os.WriteFile(blockedMeta, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rerr := rec.markServedRevisionAndPrune(rel1HR, blockedMeta, "0.2.0@sha256:"+rev2Digest, rev2Digest); rerr == nil || rerr.IsFatal() {
		t.Fatalf("expected retryable LocalFS error when served marker cannot be written, got %v", rerr)
	}
	if _, err := os.Stat(rel1Pub); err != nil {
		t.Fatalf("failed served-marker write must not prune rev1: %v", err)
	}

	// Server/meta bytes of other Releases count toward MaxServerPublishedBytes, and a failed budget check deletes nothing.
	otherMeta := filepath.Join(serverRoot, "meta", "apps", "other")
	if err := os.MkdirAll(otherMeta, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherMeta, "original.yaml"), make([]byte, onePkgSize), 0o600); err != nil {
		t.Fatal(err)
	}
	if rerr := rec.checkPublishedStorageBudget(
		stageRoot, rel1Pub3, []string{"app-1.0.0.tgz"}, indexBytes, 128, reclaimForRev3...,
	); rerr == nil || rerr.GetEventReason() != "ChartStorageLimit" || rerr.IsFatal() {
		t.Fatalf("expected recoverable ChartStorageLimit with hr+meta accounting, got %v", rerr)
	}
	if _, err := os.Stat(rel1Pub); err != nil {
		t.Fatalf("failed ChartStorageLimit check must not delete served rev1: %v", err)
	}
	if _, err := os.Stat(rel1Pub2); err != nil {
		t.Fatalf("failed ChartStorageLimit check must not delete rev2: %v", err)
	}
}

func TestCodexPublishedReclamationProtectsLiveHelmRepositoryOnMarkerFailure(t *testing.T) {
	serverRoot := t.TempDir()
	relHR := filepath.Join(serverRoot, "hr", "apps", "demo")
	relMeta := filepath.Join(serverRoot, "meta", "apps", "demo")
	const (
		digestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digestB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		digestC = "cccccccccccccccccccccccccccccccc"
		digestX = "dddddddddddddddddddddddddddddddd"
	)
	for _, d := range []string{digestA, digestB, digestC, digestX} {
		if err := os.MkdirAll(filepath.Join(relHR, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(relMeta, 0o700); err != nil {
		t.Fatal(err)
	}
	// Scenario: A was committed to served-revision.txt, HelmRepository switched to B,
	// writing B to served-revision.txt failed, and C arrives before retry succeeds.
	if err := os.WriteFile(filepath.Join(relMeta, servedRevisionFileName), []byte("0.1.0@sha256:"+digestA), 0o600); err != nil {
		t.Fatal(err)
	}

	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: "uid-rel-abc"},
	}
	makeHR := func(rev, repoURL string) *sourcev1.HelmRepository {
		hr := &sourcev1.HelmRepository{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "apps",
				Name:        "kcd-demo",
				Annotations: map[string]string{packageRevisionAnnotation: rev},
			},
			Spec: sourcev1.HelmRepositorySpec{URL: repoURL},
		}
		if err := ctrl.SetControllerReference(rel, hr, scheme); err != nil {
			t.Fatal(err)
		}
		return hr
	}
	staleHR := makeHR("0.1.0@sha256:"+digestA, "http://kubocd.kubocd.svc:8080/hr/apps/demo/"+digestA)
	liveHR := makeHR("0.2.0@sha256:"+digestB, "http://kubocd.kubocd.svc:8080/hr/apps/demo/"+digestB)

	// Stale cache (Client sees A) vs fresh APIReader (sees live B): B and incoming C stay protected,
	// while stale A (from outdated served-revision.txt) and unserved X are both reclaimed so A -> B -> C
	// transitions cannot deadlock on ChartStorageLimit.
	staleClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, staleHR).Build()
	freshReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, liveHR).Build()
	rec := &ReleaseReconciler{Client: staleClient, APIReader: freshReader, ServerRoot: serverRoot}
	op := &releaseOperation{ctx: context.Background(), release: rel, helmRepositoryName: liveHR.Name}

	liveDigests, canReclaim := rec.liveHelmRepositoryDigests(op)
	if !canReclaim || len(liveDigests) != 1 || liveDigests[0] != digestB {
		t.Fatalf("liveHelmRepositoryDigests() = (%v, %v), want ([%s], true)", liveDigests, canReclaim, digestB)
	}
	reclaim := collectUnprotectedPublishedDirs(relHR, digestC, liveDigests...)
	if len(reclaim) != 2 {
		t.Fatalf("collectUnprotectedPublishedDirs() = %v, want 2 dirs (stale A and unserved X)", reclaim)
	}
	for _, staleDir := range reclaim {
		if err := os.RemoveAll(staleDir); err != nil {
			t.Fatal(err)
		}
	}
	for _, kept := range []string{digestB, digestC} {
		if _, err := os.Stat(filepath.Join(relHR, kept)); err != nil {
			t.Fatalf("expected protected digest %s to remain on disk: %v", kept, err)
		}
	}
	for _, removed := range []string{digestA, digestX} {
		if _, err := os.Stat(filepath.Join(relHR, removed)); !os.IsNotExist(err) {
			t.Fatalf("expected superseded/unserved digest %s to be reclaimed, stat err=%v", removed, err)
		}
	}

	// Partial parse failures (malformed URL or invalid annotation) must fail safe (canReclaim=false).
	badURLHR := makeHR("0.2.0@sha256:"+digestB, "http://kubocd.kubocd.svc:8080/hr/apps/demo/not-a-digest")
	badURLClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, badURLHR).Build()
	if _, ok := (&ReleaseReconciler{APIReader: badURLClient}).liveHelmRepositoryDigests(op); ok {
		t.Fatal("expected partial parse failure (valid annotation, malformed URL) to fail safe (canReclaim=false)")
	}
	badAnnHR := makeHR("invalid-revision", "http://kubocd.kubocd.svc:8080/hr/apps/demo/"+digestB)
	badAnnClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, badAnnHR).Build()
	if _, ok := (&ReleaseReconciler{APIReader: badAnnClient}).liveHelmRepositoryDigests(op); ok {
		t.Fatal("expected partial parse failure (invalid annotation, valid URL) to fail safe (canReclaim=false)")
	}

	// Non-NotFound Get error on HelmRepository must fail safe (canReclaim=false).
	errReader := interceptor.NewClient(freshReader, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return errors.New("apiserver temporary unavailable")
		},
	})
	recErr := &ReleaseReconciler{Client: staleClient, APIReader: errReader, ServerRoot: serverRoot}
	if _, ok := recErr.liveHelmRepositoryDigests(op); ok {
		t.Fatal("expected liveHelmRepositoryDigests to fail safe (canReclaim=false) on transient Get error")
	}
}

func TestPersistPackageMetadataClearsStaleRevisionBeforeOverwrite(t *testing.T) {
	base := t.TempDir()
	stageDir := filepath.Join(base, "stage")
	metaDir := filepath.Join(base, "meta")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(metaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Pre-populate rev1 metadata and revision.txt.
	for name, body := range map[string]string{
		"original.yaml": "name: rev1\n",
		"status.yaml":   "chartByModule: {}\n",
		"revision.txt":  "0.1.0@sha256:11111111111111111111111111111111",
	} {
		if err := os.WriteFile(filepath.Join(metaDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Stage rev2 with original.yaml present but status.yaml missing to trigger mid-write failure.
	if err := os.WriteFile(filepath.Join(stageDir, "original.yaml"), []byte("name: rev2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stageRoot.Close() }()

	rec := &ReleaseReconciler{Fetcher: NewPackageFetcher(DefaultPackageLimits, 0, "")}
	rerr := rec.persistPackageMetadata(stageRoot, metaDir, "0.2.0@sha256:22222222222222222222222222222222")
	if rerr == nil {
		t.Fatal("expected persistPackageMetadata to fail when staged status.yaml is missing")
	}
	if _, statErr := os.Stat(filepath.Join(metaDir, "revision.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("stale revision.txt must be removed before overwriting metadata, got stat err=%v", statErr)
	}
}

func TestPreFirstReadyDigestPruningPreventsQuotaExhaustion(t *testing.T) {
	serverRoot := t.TempDir()
	relHR := filepath.Join(serverRoot, "hr", "apps", "demo")
	relMeta := filepath.Join(serverRoot, "meta", "apps", "demo")
	if err := os.MkdirAll(relHR, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(relMeta, 0o700); err != nil {
		t.Fatal(err)
	}
	// Verify 64-hex SHA-256 digests are pruned before served-revision.txt exists.
	d1 := strings.Repeat("a", 64)
	d2 := strings.Repeat("b", 64)
	d3 := strings.Repeat("c", 64)
	d4 := strings.Repeat("d", 64)
	for _, d := range []string{d1, d2, d3} {
		dir := filepath.Join(relHR, d)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "index.yaml"), []byte("apiVersion: v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(relHR, ".transient"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Before any HelmRepository exists (liveDigests empty), all unserved digest dirs other than incoming d4 are reclaimable.
	reclaimNoHR := collectUnprotectedPublishedDirs(relHR, d4)
	if len(reclaimNoHR) != 3 {
		t.Fatalf("expected all 3 unserved pre-first-Ready digest dirs reclaimable when no HelmRepository exists, got %v", reclaimNoHR)
	}

	// 2. When a live HelmRepository points to d1 before first Ready, d1 stays protected while unserved d2 and d3 are reclaimed.
	reclaimWithLiveHR := collectUnprotectedPublishedDirs(relHR, d4, d1)
	if len(reclaimWithLiveHR) != 2 {
		t.Fatalf("expected 2 unserved digest dirs (d2, d3) reclaimable while keeping live d1 and incoming d4, got %v", reclaimWithLiveHR)
	}
	for _, p := range reclaimWithLiveHR {
		base := filepath.Base(p)
		if base == d1 || base == d4 || base == ".transient" {
			t.Fatalf("protected path %q was unexpectedly marked reclaimable", p)
		}
	}
}

func buildChartTgzWithYAML(t *testing.T, chartName, chartYAML string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	data := []byte(chartYAML)
	hdr := &tar.Header{
		Name:     chartName + "/Chart.yaml",
		Mode:     0o644,
		Size:     int64(len(data)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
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

func TestManifestAliasCacheWeightChartIndexBudgetAndRoleCaps(t *testing.T) {
	// 1. decodeManifest bounds alias-expanded YAML and reports max(raw, decoded) for PackageCache.
	aliasManifest := "apiVersion: v1alpha1\nname: demo\ntag: 1.0.0\nmodules:\n  - name: main\n    source:\n" +
		"      oci: {repository: example.com/c, tag: '1.0.0'}\nextensions:\n  a: &x " + strings.Repeat("v", 2048) + "\n" +
		"  list:\n" + strings.Repeat("    - *x\n", 40)
	var pck kubopackage.Package
	sizes, err := decodeManifest(strings.NewReader(aliasManifest), 1<<20, &pck)
	if err != nil {
		t.Fatalf("valid bounded aliased manifest failed: %v", err)
	}
	if sizes.RawBytes != int64(len(aliasManifest)) {
		t.Fatalf("expected decodeManifest RawBytes=%d, got %d", len(aliasManifest), sizes.RawBytes)
	}
	if sizes.CacheWeight < 80<<10 {
		t.Fatalf("expected decodeManifest CacheWeight to reflect alias-expanded bytes (>=80 KiB), got %d", sizes.CacheWeight)
	}
	if _, err := decodeManifest(strings.NewReader(aliasManifest), 32<<10, &kubopackage.Package{}); !errors.Is(err, errPackageLimit) {
		t.Fatalf("expected alias-expanded manifest > limit to fail with errPackageLimit, got %v", err)
	}
	// SetPackage drops Package.Extensions so unreferenced extension blobs are never cached.
	var cont kubopackage.PckContainer
	st := &kubopackage.Status{ChartByModule: map[string]kubopackage.ChartRef{"main": {Name: "demo", Version: "1.0.0"}}}
	if err := cont.SetPackage(&pck, st, "1.0.0@sha256:"+strings.Repeat("a", 64), configstore.New(), tmpl.PackageFunctions(false)); err != nil {
		t.Fatalf("SetPackage failed: %v", err)
	}
	if cont.Package.Extensions != nil {
		t.Fatalf("expected SetPackage to clear Extensions, got %v", cont.Package.Extensions)
	}
	// collectExpectedCharts rejects extra unused entries in status.ChartByModule.
	extraStatus := &kubopackage.Status{ChartByModule: map[string]kubopackage.ChartRef{
		"main":  {Name: "demo", Version: "1.0.0"},
		"extra": {Name: "ghost", Version: "1.0.0"},
	}}
	if _, rerr := collectExpectedCharts(cont.Package.Modules, extraStatus); rerr == nil {
		t.Fatal("expected unexpected extra chartByModule key to be rejected")
	}

	// 2. buildVerifiedChartIndex enforces cumulative decoded Chart.yaml budget across charts.
	stageDir := t.TempDir()
	limits := DefaultPackageLimits
	limits.ManifestSize = 32 << 10 // 4 * ManifestSize = 128 KiB cumulative chart metadata cap.
	rec := &ReleaseReconciler{Fetcher: NewPackageFetcher(limits, 0, "")}
	chartsByFile := make(map[string]kubopackage.ChartRef, 6)
	sortedFiles := make([]string, 0, 6)
	for i := range 6 {
		name := fmt.Sprintf("c%d", i)
		tgz := name + "-1.0.0.tgz"
		chartYAML := fmt.Sprintf(
			"apiVersion: v2\nname: %s\nversion: 1.0.0\nkeywords:\n  - &a %s\n%s",
			name, strings.Repeat("k", 2048), strings.Repeat("  - *a\n", 14),
		)
		if err := os.WriteFile(filepath.Join(stageDir, tgz), buildChartTgzWithYAML(t, name, chartYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		chartsByFile[tgz] = kubopackage.ChartRef{Name: name, Version: "1.0.0"}
		sortedFiles = append(sortedFiles, tgz)
	}
	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stageRoot.Close() }()
	op := &releaseOperation{ctx: context.Background(), logger: logr.Discard()}
	if _, rerr := rec.buildVerifiedChartIndex(op, stageRoot, sortedFiles, chartsByFile); rerr == nil {
		t.Fatal("expected cumulative aliased Chart.yaml fanout across 6 charts to fail fatally")
	}

	// 3. ReleaseReconciler rejects oversized spec.roles / spec.dependencies up front.
	tooManyRoles := make([]string, 257)
	for i := range tooManyRoles {
		tooManyRoles[i] = fmt.Sprintf("r%03d", i)
	}
	if rerr := rec.validateReleaseSpecInputs(&kv1alpha1.Release{
		Spec: kv1alpha1.ReleaseSpec{Roles: tooManyRoles},
	}); rerr == nil || !rerr.IsFatal() {
		t.Fatalf("expected >256 spec.roles to fail fatally, got %v", rerr)
	}
	if rerr := rec.validateReleaseSpecInputs(&kv1alpha1.Release{
		Spec: kv1alpha1.ReleaseSpec{Dependencies: tooManyRoles},
	}); rerr == nil || !rerr.IsFatal() {
		t.Fatalf("expected >256 spec.dependencies to fail fatally, got %v", rerr)
	}
	if rerr := rec.validateReleaseSpecInputs(&kv1alpha1.Release{
		Spec: kv1alpha1.ReleaseSpec{Roles: []string{"app"}, Dependencies: []string{"db"}},
	}); rerr != nil {
		t.Fatalf("valid roles/dependencies unexpectedly rejected: %v", rerr)
	}
}

func TestFloatingTagRevisionChangeDurablyClearsStaleProtectionBeforeHelmRepo(t *testing.T) {
	sch := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	if err := fluxv2.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}

	rev1 := "1.0.0@sha256:" + strings.Repeat("1", 64)
	rev2 := "1.0.0@sha256:" + strings.Repeat("2", 64)
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "apps",
			Name:       "demo",
			UID:        types.UID("uid-float"),
			Generation: 1,
			Finalizers: []string{"kubocd.kubotal.io/finalizer"},
		},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{
				Repository: "example.com/org/pkg",
				Tag:        "stable",
			},
		},
		Status: kv1alpha1.ReleaseStatus{
			Phase:               kv1alpha1.ReleasePhaseReady,
			ObservedGeneration:  1,
			Protected:           false,
			PrintProtected:      "-",
			ProtectedGeneration: 1,
			ProtectedRevision:   rev1,
		},
	}
	oci := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "apps",
			Name:            fmt.Sprintf(OciRepositoryNameFormat, "demo"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rel, kv1alpha1.GroupVersion.WithKind("Release"))},
		},
		Spec: sourcev1.OCIRepositorySpec{
			URL:       "oci://example.com/org/pkg",
			Reference: &sourcev1.OCIRepositoryRef{Tag: "stable"},
			Interval:  metav1.Duration{Duration: time.Minute},
		},
		Status: sourcev1.OCIRepositoryStatus{
			Conditions: []metav1.Condition{{
				Type:   "Ready",
				Status: metav1.ConditionTrue,
				Reason: "Succeeded",
			}},
			Artifact: &fluxmeta.Artifact{
				URL:      "http://127.0.0.1:1/unreachable.tar.gz",
				Revision: rev2,
			},
		},
	}

	var clearedInEtcdBeforeFetch bool
	c := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(rel, oci).
		WithStatusSubresource(rel, oci).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(
				ctx context.Context, cl client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption,
			) error {
				if rObj, ok := obj.(*kv1alpha1.Release); ok && subResourceName == "status" &&
					rObj.Status.PrintProtected == "" && rObj.Status.ProtectedGeneration == 0 && rObj.Status.ProtectedRevision == "" {
					clearedInEtcdBeforeFetch = true
				}
				return cl.Status().Update(ctx, obj, opts...)
			},
		}).
		Build()

	cs := configstore.New()
	rec := &ReleaseReconciler{
		Client:        c,
		APIReader:     c,
		ConfigStore:   cs,
		RoleStore:     rolestore.New(cs, logr.Discard()),
		EventRecorder: record.NewFakeRecorder(10),
		ServerRoot:    t.TempDir(),
		Fetcher:       NewPackageFetcher(DefaultPackageLimits, 0, ""),
	}
	// Reconcile observes rev2 != ProtectedRevision(rev1), must durably clear
	// stale protection markers in etcd before attempting artifact fetch/staging.
	_, _ = rec.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"},
	})
	if !clearedInEtcdBeforeFetch {
		t.Fatal("expected stale PrintProtected to be durably cleared in etcd on floating-tag revision change")
	}
	var persisted kv1alpha1.Release
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.Status.PrintProtected != "" || persisted.Status.ProtectedGeneration != 0 || persisted.Status.ProtectedRevision != "" {
		t.Fatalf("stale protection survived in etcd: print=%q gen=%d rev=%q",
			persisted.Status.PrintProtected, persisted.Status.ProtectedGeneration, persisted.Status.ProtectedRevision)
	}
}

func TestProvisionersInputsOutputsCapsAndCacheWeightWithoutTemplateHeader(t *testing.T) {
	newSingleModPkg := func(extraYAML string) *kubopackage.Package {
		t.Helper()
		raw := "apiVersion: v1alpha1\nname: demo\ntag: 1.0.0\nmodules:\n  - name: main\n    source:\n" +
			"      oci: {repository: example.com/c, tag: '1.0.0'}\n" + extraYAML
		pck := &kubopackage.Package{}
		if _, err := decodeManifest(strings.NewReader(raw), 1<<20, pck); err != nil {
			t.Fatal(err)
		}
		return pck
	}

	// 1. PckContainer.CacheWeight includes parsedTemplateBytes*2 even when TemplateHeader == "".
	bigVal := strings.Repeat("v", 16<<10)
	pck := newSingleModPkg("")
	pck.Modules[0].Values = map[string]interface{}{"blob": bigVal}
	var cont kubopackage.PckContainer
	st := &kubopackage.Status{ChartByModule: map[string]kubopackage.ChartRef{"main": {Name: "demo", Version: "1.0.0"}}}
	if err := cont.SetPackage(pck, st, "1.0.0@sha256:"+strings.Repeat("b", 64), configstore.New(), tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}
	if w := cont.CacheWeight(100); w < int64(len(bigVal)*2) {
		t.Fatalf("expected CacheWeight without TemplateHeader to include 2x parsedTemplateBytes (>=%d), got %d", len(bigVal)*2, w)
	}

	// 2. Alias-expanded empty-map DAG in original.yaml hits structural node byte cap in decodeManifest.
	emptyDAG := "apiVersion: v1alpha1\nname: demo\ntag: 1.0.0\nmodules:\n  - name: main\n    source:\n" +
		"      oci: {repository: example.com/c, tag: '1.0.0'}\n    values:\n" +
		"      e0: &e0 [{}, {}, {}, {}, {}, {}, {}, {}, {}, {}]\n" +
		"      e1: &e1 [*e0, *e0, *e0, *e0, *e0, *e0, *e0, *e0, *e0, *e0]\n" +
		"      e2: [*e1, *e1, *e1, *e1, *e1, *e1, *e1, *e1, *e1, *e1]\n"
	if _, err := decodeManifest(strings.NewReader(emptyDAG), 32<<10, &kubopackage.Package{}); !errors.Is(err, errPackageLimit) {
		t.Fatalf("expected alias-expanded empty-map DAG > limit to fail with errPackageLimit, got %v", err)
	}

	// 3. Provisioners total-byte cap (>64 KiB) and Outputs/Inputs cardinality caps (>64) fail closed.
	newRel := func() *kv1alpha1.Release {
		return &kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo"}}
	}
	bigProvPkg := newSingleModPkg("")
	bigProvPkg.Provisioners = fmt.Sprintf(
		"- name: p\n  contract: c\n  namespaces: [apps]\n  values:\n    d: %q\n",
		strings.Repeat("a", 70<<10),
	)
	if err := bigProvPkg.Groom(configstore.New(), tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}
	if _, err := bigProvPkg.Render(map[string]interface{}{}, newRel()); err == nil {
		t.Fatal("expected >64 KiB provisioners payload to be rejected")
	}
	manyInputsPkg := newSingleModPkg("")
	manyInputsPkg.Inputs = strings.Repeat("- {contract: c}\n", kubopackage.MaxPackageInputs+1)
	if err := manyInputsPkg.Groom(configstore.New(), tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}
	if _, err := manyInputsPkg.RenderInputs(map[string]interface{}{}, "apps"); err == nil {
		t.Fatal("expected >MaxPackageInputs inputs to be rejected")
	}
	manyOutputsPkg := newSingleModPkg("")
	var outSB strings.Builder
	for i := range kubopackage.MaxPackageOutputs + 1 {
		fmt.Fprintf(&outSB, "- {name: o%d, contract: c}\n", i)
	}
	manyOutputsPkg.Outputs = outSB.String()
	if err := manyOutputsPkg.Groom(configstore.New(), tmpl.PackageFunctions(false)); err != nil {
		t.Fatal(err)
	}
	if _, err := manyOutputsPkg.Render(map[string]interface{}{}, newRel()); err == nil {
		t.Fatal("expected >MaxPackageOutputs outputs to be rejected")
	}

	// 4. BuildInputModel deduplicates WatchedInputConnections across repeated inputs.
	var res BuildInputModelResult
	ref := kv1alpha1.InputConnectionReference{Kind: kv1alpha1.KindConnection, Namespace: "apps", Name: "db"}
	for range 10 {
		if rerr := res.addWatchedInputConnection(0, ref); rerr != nil {
			t.Fatalf("addWatchedInputConnection failed: %v", rerr)
		}
	}
	if len(res.WatchedInputConnections) != 1 {
		t.Fatalf("expected deduplicated WatchedInputConnections len=1, got %d", len(res.WatchedInputConnections))
	}
}

func TestHandleClaimsAndPreviewEnforceCombinedInputLimitBeforeCreatingClaims(t *testing.T) {
	sch := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: types.UID("uid-claims")},
	}
	c := fake.NewClientBuilder().WithScheme(sch).WithObjects(rel).Build()
	rec := &ReleaseReconciler{
		Client:        c,
		APIReader:     c,
		EventRecorder: record.NewFakeRecorder(100),
	}

	buildDeclsAndParams := func(n int) ([]kuboschema.ClaimDecl, map[string]interface{}) {
		decls := make([]kuboschema.ClaimDecl, n)
		params := make(map[string]interface{}, n)
		for i := range n {
			k := fmt.Sprintf("c%03d", i)
			decls[i] = kuboschema.ClaimDecl{Path: []string{k}, Contract: "db"}
			params[k] = map[string]interface{}{"provisioner": "pg"}
		}
		return decls, params
	}

	// Combinatorial overflow: 200 existing inputs + 100 claims (> 256) fails fatally before creating ANY Claim.
	existingInputs := make([]*kubopackage.InputRendered, 200)
	for i := range existingInputs {
		existingInputs[i] = &kubopackage.InputRendered{Alias: fmt.Sprintf("in%03d", i), Contract: "db"}
	}
	decls100, params100 := buildDeclsAndParams(100)
	op := &releaseOperation{
		ctx:          context.Background(),
		logger:       logr.Discard(),
		release:      rel,
		pckContainer: &kubopackage.PckContainer{ParamClaimDecls: decls100},
	}
	_, _, _, rerr := rec.handleClaims(op, params100, existingInputs)
	if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "InputTooLarge" {
		t.Fatalf("expected fatal InputTooLarge on 200 inputs + 100 claims, got %v", rerr)
	}
	var claims kv1alpha1.ClaimList
	if err := c.List(context.Background(), &claims); err != nil {
		t.Fatal(err)
	}
	if len(claims.Items) != 0 {
		t.Fatalf("handleClaims created %d Claim CRs despite exceeding MaxWatchedInputConnections", len(claims.Items))
	}

	// PreviewClaims enforces the exact same combined cap.
	if _, err := PreviewClaims(context.Background(), c, rel, decls100, params100, existingInputs); err == nil {
		t.Fatal("expected PreviewClaims to reject 200 inputs + 100 claims > 256")
	}

	// Positive: exact 256 combined (200 inputs + 56 claims) passes the cap check cleanly.
	decls56, params56 := buildDeclsAndParams(56)
	op.pckContainer.ParamClaimDecls = decls56
	if _, _, msgs, rerr := rec.handleClaims(op, params56, existingInputs); rerr != nil || len(msgs) != 56 {
		t.Fatalf("expected 200 inputs + 56 claims (exact 256) to succeed, got msgs=%d rerr=%v", len(msgs), rerr)
	}
}

func TestRenderParametersCumulativeSourceAndASTBudget(t *testing.T) {
	// Negative: 6 leaves of 50 KiB templated source (> 256 KiB cumulative cap) fail with ErrLimit.
	leaves := make(map[string]interface{}, 6)
	leafBody := "{{.a}}" + strings.Repeat("x", 50*1024)
	for i := range 6 {
		leaves[fmt.Sprintf("k%d", i)] = leafBody
	}
	raw, err := json.Marshal(leaves)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := renderParametersObject(raw, map[string]interface{}{"a": "v"}); !errors.Is(err, tmpl.ErrLimit) {
		t.Fatalf("expected cumulative parameter template source cap ErrLimit, got %v", err)
	}

	// Negative: cumulative AST nodes across many small leaves (> 8192) fail with ErrLimit.
	astLeaves := make(map[string]interface{}, 120)
	// Each leaf has 100 actions (~200+ AST nodes); 120 leaves exceed maxParamTemplateASTNodes (8192).
	manyActions := strings.Repeat("{{.a}}", 100)
	for i := range 120 {
		astLeaves[fmt.Sprintf("a%03d", i)] = manyActions
	}
	rawAST, err := json.Marshal(astLeaves)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := renderParametersObject(rawAST, map[string]interface{}{"a": "x"}); !errors.Is(err, tmpl.ErrLimit) {
		t.Fatalf("expected cumulative parameter template AST node cap ErrLimit, got %v", err)
	}

	// Positive: normal multi-leaf parameters render cleanly within budgets.
	okRaw := []byte(`{"host":"{{.a}}.example.com","plain":"literal"}`)
	out, err := renderParametersObject(okRaw, map[string]interface{}{"a": "app"})
	if err != nil || out["host"] != "app.example.com" || out["plain"] != "literal" {
		t.Fatalf("normal parameters render got %v (%v)", out, err)
	}
}

func TestStageAndPublishReclaimsUnservedDirsBeforeFailure(t *testing.T) {
	sch := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}

	makeTarGz := func(files map[string][]byte) []byte {
		t.Helper()
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for name, content := range files {
			if err := tw.WriteHeader(&tar.Header{
				Name:     name,
				Mode:     0o644,
				Size:     int64(len(content)),
				Typeflag: tar.TypeReg,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(content); err != nil {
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

	d1 := strings.Repeat("1", 64)
	d2 := strings.Repeat("2", 64)
	d3 := strings.Repeat("3", 64)
	rev1 := "1.0.0@sha256:" + d1
	rev3 := "3.0.0@sha256:" + d3

	setupCase := func(t *testing.T, hrReady bool, maxBytes int64, payload []byte) (*ReleaseReconciler, *releaseOperation, *fluxmeta.Artifact, string, string, string, string, string) {
		t.Helper()
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "app",
				Namespace:  "tenant-a",
				UID:        types.UID("uid-rel-reclaim"),
				Generation: 1,
			},
		}
		isCtrl := true
		hr := &sourcev1.HelmRepository{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf(HelmRepositoryNameFormat, rel.Name),
				Namespace: rel.Namespace,
				Annotations: map[string]string{
					packageRevisionAnnotation: rev1,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: kv1alpha1.GroupVersion.String(),
					Kind:       "Release",
					Name:       rel.Name,
					UID:        rel.UID,
					Controller: &isCtrl,
				}},
			},
			Spec: sourcev1.HelmRepositorySpec{
				URL: "http://kubocd:9090/hr/tenant-a/app/" + d1,
			},
		}
		if hrReady {
			hr.Generation = 1
			hr.Status.ObservedGeneration = 1
			hr.Status.Artifact = &fluxmeta.Artifact{Revision: rev1}
			hr.Status.Conditions = []metav1.Condition{{
				Type:               "Ready",
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
			}}
		}
		c := fake.NewClientBuilder().WithScheme(sch).WithObjects(rel, hr).Build()
		serverRoot := t.TempDir()
		releaseHRDir := filepath.Join(serverRoot, "hr", rel.Namespace, rel.Name)
		releaseMetaDir := filepath.Join(serverRoot, "meta", rel.Namespace, rel.Name)
		dir1 := filepath.Join(releaseHRDir, d1)
		dir2 := filepath.Join(releaseHRDir, d2)
		dir3 := filepath.Join(releaseHRDir, d3)
		for _, dir := range []string{dir1, dir2} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir1, "index.yaml"), []byte("live"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir2, "index.yaml"), bytes.Repeat([]byte("x"), 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(payload)
		}))
		t.Cleanup(srv.Close)

		rec := &ReleaseReconciler{
			Client:                  c,
			APIReader:               c,
			ConfigStore:             configstore.New(),
			ServerRoot:              serverRoot,
			MaxServerPublishedBytes: maxBytes,
			Fetcher:                 NewPackageFetcher(DefaultPackageLimits, 0, ""),
		}
		op := &releaseOperation{
			ctx:                context.Background(),
			logger:             logr.Discard(),
			release:            rel,
			helmRepositoryName: hr.Name,
		}
		art := &fluxmeta.Artifact{
			URL:      srv.URL + "/pkg.tar.gz",
			Revision: rev3,
			Digest:   fmt.Sprintf("sha256:%x", sha256.Sum256(payload)),
		}
		return rec, op, art, releaseHRDir, releaseMetaDir, dir1, dir2, dir3
	}

	t.Run("invalid manifest reclaims unserved dead digest", func(t *testing.T) {
		badTar := makeTarGz(map[string][]byte{
			"status.yaml": []byte("chartByModule: {}\n"),
		})
		rec, op, art, releaseHRDir, releaseMetaDir, dir1, dir2, dir3 := setupCase(t, false, 64<<10, badTar)
		_, _, rerr := rec.stageAndPublishPackage(op, art, rev3, releaseHRDir, releaseMetaDir, dir3)
		if rerr == nil || !rerr.IsFatal() || rerr.GetEventReason() != "OCIImage" {
			t.Fatalf("expected fatal OCIImage error for rev3, got %v", rerr)
		}
		if _, err := os.Stat(dir2); !os.IsNotExist(err) {
			t.Fatalf("expected unserved dead digest %s to be reclaimed before rev3 failed, stat err=%v", dir2, err)
		}
		if _, err := os.Stat(filepath.Join(dir1, "index.yaml")); err != nil {
			t.Fatalf("expected live served digest %s to remain intact, err=%v", dir1, err)
		}
	})

	t.Run("storage limit rejection still reclaims unserved dead digest", func(t *testing.T) {
		// Deterministic incompressible payload so demo-1.0.0.tgz exceeds the 4 KiB budget.
		blob := make([]byte, 8<<10)
		var rng uint32 = 0x12345678
		for i := range blob {
			rng = rng*1664525 + 1013904223
			blob[i] = byte(rng >> 24)
		}
		chartTgz := makeTarGz(map[string][]byte{
			"demo/Chart.yaml": []byte("apiVersion: v2\nname: demo\nversion: 1.0.0\n"),
			"demo/blob.bin":   blob,
		})
		validTar := makeTarGz(map[string][]byte{
			"original.yaml":  []byte("apiVersion: v1alpha1\nname: demo\ntag: 3.0.0\nmodules:\n  - name: main\n    source:\n      oci: {repository: example.com/c, tag: '1.0.0'}\n"),
			"status.yaml":    []byte("chartByModule:\n  main:\n    name: demo\n    version: 1.0.0\n"),
			"demo-1.0.0.tgz": chartTgz,
		})
		// Tight limit smaller than rev3 incoming metadata + incompressible chart, forcing ChartStorageLimit
		// while allowing Chart.yaml metadata verification (~448 B) to pass first.
		rec, op, art, releaseHRDir, releaseMetaDir, dir1, dir2, dir3 := setupCase(t, false, 4096, validTar)
		_, _, rerr := rec.stageAndPublishPackage(op, art, rev3, releaseHRDir, releaseMetaDir, dir3)
		if rerr == nil || rerr.GetEventReason() != "ChartStorageLimit" {
			t.Fatalf("expected ChartStorageLimit error for rev3, got %v", rerr)
		}
		if _, err := os.Stat(dir2); !os.IsNotExist(err) {
			t.Fatalf("expected unserved dead digest %s to be reclaimed despite ChartStorageLimit, stat err=%v", dir2, err)
		}
		if _, err := os.Stat(filepath.Join(dir1, "index.yaml")); err != nil {
			t.Fatalf("expected live served digest %s to remain intact, err=%v", dir1, err)
		}
	})

	t.Run("suspended pruneSupersededWhenHelmRepoReady frees dead digest", func(t *testing.T) {
		rec, op, _, releaseHRDir, releaseMetaDir, dir1, dir2, _ := setupCase(t, true, 64<<10, nil)
		rec.pruneSupersededWhenHelmRepoReady(op, releaseHRDir, releaseMetaDir)
		if _, err := os.Stat(dir2); !os.IsNotExist(err) {
			t.Fatalf("expected superseded digest %s to be pruned when HelmRepository is Ready, stat err=%v", dir2, err)
		}
		if _, err := os.Stat(filepath.Join(dir1, "index.yaml")); err != nil {
			t.Fatalf("expected live served digest %s to remain intact, err=%v", dir1, err)
		}
	})
}

func TestRenderTimeoutFatalityPolicy(t *testing.T) {
	pureCPU := fmt.Errorf("wrap: %w", tmpl.ErrRenderTimeout)
	dnsTimeout := fmt.Errorf("wrap: %w", tmpl.ErrDNSTimeout)
	otherErr := errors.New("template evaluation failed")

	recNoDNS := &ReleaseReconciler{AllowDNSLookups: false}
	if !recNoDNS.isRenderInputsErrorFatal(pureCPU) || !recNoDNS.isRenderErrorFatal(pureCPU) {
		t.Fatal("pure CPU ErrRenderTimeout must be fatal when AllowDNSLookups=false")
	}
	if !recNoDNS.isRenderInputsErrorFatal(dnsTimeout) || !recNoDNS.isRenderErrorFatal(dnsTimeout) {
		t.Fatal("ErrDNSTimeout must be fatal when AllowDNSLookups=false")
	}
	if recNoDNS.isRenderErrorFatal(otherErr) {
		t.Fatal("ordinary non-limit render error should remain non-fatal to preserve retry contract")
	}

	recWithDNS := &ReleaseReconciler{AllowDNSLookups: true}
	if !recWithDNS.isRenderInputsErrorFatal(pureCPU) || !recWithDNS.isRenderErrorFatal(pureCPU) {
		t.Fatal("pure CPU ErrRenderTimeout must be fatal even when AllowDNSLookups=true")
	}
	if recWithDNS.isRenderInputsErrorFatal(dnsTimeout) || recWithDNS.isRenderErrorFatal(dnsTimeout) {
		t.Fatal("genuine ErrDNSTimeout must stay retryable when AllowDNSLookups=true")
	}
	if !recWithDNS.isRenderErrorFatal(fmt.Errorf("wrap: %w", tmpl.ErrLimit)) {
		t.Fatal("ErrLimit must remain fatal when AllowDNSLookups=true")
	}
}

func TestOCIAllowlistRespectsHTTPvsHTTPSDefaultPorts(t *testing.T) {
	store := configstore.New()
	if err := store.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"reg.local:443/org/"},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}

	opts := OCIRepositoryOptions{
		RestrictPackageSources:     true,
		AllowReleaseInsecureSource: true,
	}
	relHTTP := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo"},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{
				Repository: "reg.local/org/pkg",
				Tag:        "1.0.0",
				Insecure:   true,
			},
		},
	}
	if err := PopulateOciRepository(&sourcev1.OCIRepository{}, relHTTP, "application/vnd.oci.image.layer.v1.tar+gzip", "extract", store, opts); !errors.Is(err, errPackageSourceNotAllowed) {
		t.Fatalf("PopulateOciRepository allowed plain-HTTP reg.local/org/pkg under reg.local:443/org/: err=%v", err)
	}

	relHTTPS := relHTTP.DeepCopy()
	relHTTPS.Spec.Package.Insecure = false
	if err := PopulateOciRepository(&sourcev1.OCIRepository{}, relHTTPS, "application/vnd.oci.image.layer.v1.tar+gzip", "extract", store, opts); err != nil {
		t.Fatalf("PopulateOciRepository rejected HTTPS reg.local/org/pkg under reg.local:443/org/: %v", err)
	}

	// Existing OCIRepository over plain HTTP without explicit :443 must be suspended by sanitization.
	existingHTTP := &sourcev1.OCIRepository{
		Spec: sourcev1.OCIRepositorySpec{
			URL:      "oci://reg.local/org/pkg",
			Insecure: true,
		},
	}
	act := evaluateOciSanitization(opts, store, existingHTTP, nil, false, nil)
	if !act.setSuspend {
		t.Fatalf("evaluateOciSanitization failed to suspend plain-HTTP existing OCIRepository under reg.local:443/org/: %+v", act)
	}

	// If allowlist only allows plain HTTP :80 and clearInsecure disables HTTP, sanitization must also suspend.
	storeHTTPOnly := configstore.New()
	if err := storeHTTPOnly.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"reg.local:80/org/"},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}
	actClear := evaluateOciSanitization(OCIRepositoryOptions{RestrictPackageSources: true, AllowReleaseInsecureSource: false},
		storeHTTPOnly, existingHTTP, nil, false, errReleaseInsecureSource)
	if !actClear.clearInsecure || !actClear.setSuspend {
		t.Fatalf("expected clearInsecure + setSuspend when disabling HTTP switches port away from :80 allowlist, got %+v", actClear)
	}

	// Transport-aware packageRedirects: plain-HTTP reg.local:80/org/pkg must not bypass oldPrefix reg.local/org/,
	// and preserve-URL (newPrefix=="") with insecure:true must not fold explicit reg.local:443 into plain HTTP.
	storeRedir := configstore.New()
	if err := storeRedir.AddConfigs(&kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"mirror.internal/org/", "reg.local/org/"},
				PackageRedirects: []*kv1alpha1.PackageRedirectSpec{
					{
						OldPrefix: "reg.local/org/",
						NewPrefix: "mirror.internal/org/",
						OciAddOn: kv1alpha1.OciAddOn{
							Provider:      "aws",
							CertSecretRef: &fluxmeta.LocalObjectReference{Name: "corp-ca"},
							Insecure:      false,
						},
					},
					{
						OldPrefix: "preserve.local/org/",
						NewPrefix: "",
						OciAddOn: kv1alpha1.OciAddOn{
							Insecure: true,
						},
					},
				},
			},
		}},
	}, "kubocd"); err != nil {
		t.Fatal(err)
	}
	relHTTP80 := relHTTP.DeepCopy()
	relHTTP80.Spec.Package.Repository = "reg.local:80/org/pkg"
	var outOCI sourcev1.OCIRepository
	if err := PopulateOciRepository(&outOCI, relHTTP80, "application/vnd.oci.image.layer.v1.tar+gzip", "extract", storeRedir, opts); err != nil {
		t.Fatalf("PopulateOciRepository(reg.local:80 insecure) failed: %v", err)
	}
	if outOCI.Spec.URL != "oci://mirror.internal/org/pkg" || outOCI.Spec.Insecure {
		t.Fatalf("plain-HTTP :80 alias bypassed packageRedirect: got url=%q insecure=%v", outOCI.Spec.URL, outOCI.Spec.Insecure)
	}
	// Preserve-URL redirect with insecure=true matches explicit :443 strict-HTTPS alias (preventing policy bypass)
	// and strips :443 so Flux never sends plain HTTP to :443, while non-default :443 on RFC 1918 hosts stays isolated.
	specPreserve, urlPreserve := storeRedir.GetPackageRedirectForTransport("preserve.local:443/org/pkg:1.0.0", false)
	if specPreserve == nil || urlPreserve != "preserve.local/org/pkg:1.0.0" {
		t.Fatalf("preserve-URL insecure redirect on explicit :443 = (%+v, %q), want match with stripped :443", specPreserve, urlPreserve)
	}
	if spec, _ := storeRedir.GetPackageRedirectForTransport("preserve.local/org/pkg:1.0.0", false); spec == nil {
		t.Fatal("preserve-URL insecure redirect should match portless source")
	}

	// Drifted existing OCIRepository with Insecure=true when active redirect requires Insecure=false must NOT be
	// exempted for redirect-only Provider/CertSecretRef and must clear Insecure even under AllowReleaseInsecureSource=true.
	driftedHTTP := &sourcev1.OCIRepository{
		Spec: sourcev1.OCIRepositorySpec{
			URL:           "oci://mirror.internal/org/pkg",
			Reference:     &sourcev1.OCIRepositoryRef{Tag: "1.0.0"},
			Insecure:      true,
			Provider:      "aws",
			CertSecretRef: &fluxmeta.LocalObjectReference{Name: "corp-ca"},
		},
	}
	matchedRedir, disallowsInsecure := redirectAppliesToExisting(relHTTP80, storeRedir, driftedHTTP)
	if matchedRedir != nil || !disallowsInsecure {
		t.Fatalf("redirectAppliesToExisting across mismatched HTTP/HTTPS = (%+v, %v), want (nil, true)", matchedRedir, disallowsInsecure)
	}
	actDrift := evaluateOciSanitization(OCIRepositoryOptions{
		RestrictPackageSources:     true,
		AllowReleaseInsecureSource: true,
		ExecutionIdentity:          "kubocd-flux",
	}, storeRedir, driftedHTTP, matchedRedir, disallowsInsecure, nil)
	if !actDrift.clearInsecure || !actDrift.clearCert || !actDrift.setSuspend {
		t.Fatalf("drifted HTTP OCIRepository under HTTPS redirect was not sanitized: %+v", actDrift)
	}
}

func TestStageAndPublishBillsRawDiskBytesNotDecodedCacheWeight(t *testing.T) {
	makeTarGz := func(files map[string][]byte) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for name, data := range files {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(data); err != nil {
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
	// Alias-expanded original.yaml: ~3 KiB raw on disk, >= 80 KiB decoded cache weight.
	aliasManifest := "apiVersion: v1alpha1\nname: demo\ntag: 1.0.0\nmodules:\n  - name: main\n    source:\n" +
		"      oci: {repository: example.com/c, tag: '1.0.0'}\nextensions:\n  a: &x " + strings.Repeat("v", 2048) + "\n" +
		"  list:\n" + strings.Repeat("    - *x\n", 40)
	chartTgz := makeTarGz(map[string][]byte{
		"demo/Chart.yaml": []byte("apiVersion: v2\nname: demo\nversion: 1.0.0\n"),
	})
	pkgTar := makeTarGz(map[string][]byte{
		"original.yaml":  []byte(aliasManifest),
		"status.yaml":    []byte("chartByModule:\n  main:\n    name: demo\n    version: 1.0.0\n"),
		"demo-1.0.0.tgz": chartTgz,
	})
	artDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(pkgTar))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(pkgTar)
	}))
	defer srv.Close()

	serverRoot := t.TempDir()
	rev := "1.0.0@sha256:" + strings.Repeat("9", 64)
	releaseHRDir := filepath.Join(serverRoot, "hr", "apps", "demo")
	releaseMetaDir := filepath.Join(serverRoot, "meta", "apps", "demo")
	publishedDir := filepath.Join(releaseHRDir, strings.Repeat("9", 64))

	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := sourcev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: types.UID("uid-disk-vs-mem")},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel).Build()
	rec := &ReleaseReconciler{
		Client:                  cl,
		APIReader:               cl,
		ConfigStore:             configstore.New(),
		Fetcher:                 NewPackageFetcher(DefaultPackageLimits, 0, ""),
		ServerRoot:              serverRoot,
		MaxServerPublishedBytes: 16 << 10, // Far below the ~80 KiB decoded cache weight, well above ~3 KiB raw disk bytes.
	}
	op := &releaseOperation{
		ctx:                context.Background(),
		logger:             logr.Discard(),
		release:            rel,
		helmRepositoryName: "demo",
	}
	art := &fluxmeta.Artifact{URL: srv.URL + "/pkg.tar.gz", Digest: artDigest}
	cont, cacheWeight, rerr := rec.stageAndPublishPackage(op, art, rev, releaseHRDir, releaseMetaDir, publishedDir)
	if rerr != nil {
		t.Fatalf("stageAndPublishPackage wrongly rejected raw-small aliased manifest on disk quota: %v", rerr)
	}
	if cont == nil {
		t.Fatal("expected non-nil PckContainer")
	}
	if cacheWeight < 80<<10 {
		t.Fatalf("expected returned cache weight to retain alias-expanded weight (>=80 KiB), got %d", cacheWeight)
	}

	// Unified chart segment validation rejects both leading '.' and leading '-'.
	for _, bad := range []string{".hidden", "-demo"} {
		if err := validateChartFileSegment("name", bad); err == nil {
			t.Errorf("validateChartFileSegment(%q) unexpectedly succeeded", bad)
		}
	}
}
