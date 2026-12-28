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
	"encoding/json"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/kubopackage"
	"kubocd/internal/tmpl"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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

	// 3. Steady-state reconcile with no orphans issues ZERO uncached APIReader.List calls.
	rel.Status.Phase = kv1alpha1.ReleasePhaseReady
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
	// but cumulatively exceed ContentSize.
	stage2 := filepath.Join(base, "stage2")
	if err := os.MkdirAll(stage2, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("chart%d", i)
		b := makeTestChartArchive(t, name, 2048)
		if err := os.WriteFile(filepath.Join(stage2, name+"-1.0.0.tgz"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stage2Root, err := os.OpenRoot(stage2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage2Root.Close() }()
	rec := &ReleaseReconciler{
		Fetcher: NewPackageFetcher(PackageLimits{
			ArtifactSize: 100 * 1024,
			ContentSize:  4500, // Each chart (~2100 B uncompressed) fits alone, while 3 charts exceed 4500 B cumulatively.
			ManifestSize: 64 * 1024,
			Entries:      100,
		}, 0, ""),
	}
	op := &releaseOperation{ctx: context.Background(), logger: logr.Discard()}
	_, rerr := rec.buildVerifiedChartIndex(
		op, stage2Root,
		[]string{"chart1-1.0.0.tgz", "chart2-1.0.0.tgz", "chart3-1.0.0.tgz"},
		map[string]kubopackage.ChartRef{
			"chart1-1.0.0.tgz": {Name: "chart1", Version: "1.0.0"},
			"chart2-1.0.0.tgz": {Name: "chart2", Version: "1.0.0"},
			"chart3-1.0.0.tgz": {Name: "chart3", Version: "1.0.0"},
		},
	)
	if rerr == nil {
		t.Fatal("expected cumulative chart archive budget to reject 3 charts exceeding ContentSize")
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

	// D4 fail-safe: missing served-revision.txt with live rev1 protected by HelmRepository marks nothing reclaimable,
	// and unreadable served-revision.txt (non-ENOENT) also marks nothing reclaimable.
	if reclaim := findReclaimableDirsForStage(rel1HR, rel1Meta, rev2Digest, rev1Digest); len(reclaim) != 0 {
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

	// Multi-step upgrade: rev3 arrives before rev2 HelmRepository is Ready.
	// served-revision.txt still points to rev1, so rev2 (unserved) is reclaimable and rev1 stays protected.
	reclaimForRev3 := findReclaimableDirsForStage(rel1HR, rel1Meta, rev3Digest)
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

	// Stale cache (Client sees A) vs fresh APIReader (sees live B): B must be protected,
	// and A, B, and C must all remain on disk while only unserved X is reclaimed.
	staleClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, staleHR).Build()
	freshReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, liveHR).Build()
	rec := &ReleaseReconciler{Client: staleClient, APIReader: freshReader, ServerRoot: serverRoot}
	op := &releaseOperation{ctx: context.Background(), release: rel, helmRepositoryName: liveHR.Name}

	liveDigests, canReclaim := rec.liveHelmRepositoryDigests(op)
	if !canReclaim || len(liveDigests) != 1 || liveDigests[0] != digestB {
		t.Fatalf("liveHelmRepositoryDigests() = (%v, %v), want ([%s], true)", liveDigests, canReclaim, digestB)
	}
	reclaim := findReclaimableDirsForStage(relHR, relMeta, digestC, liveDigests...)
	wantReclaim := filepath.Join(relHR, digestX)
	if len(reclaim) != 1 || reclaim[0] != wantReclaim {
		t.Fatalf("findReclaimableDirsForStage() = %v, want only unserved [%s] (preserving A, live B, incoming C)",
			reclaim, wantReclaim)
	}
	for _, staleDir := range reclaim {
		if err := os.RemoveAll(staleDir); err != nil {
			t.Fatal(err)
		}
	}
	for _, kept := range []string{digestA, digestB, digestC} {
		if _, err := os.Stat(filepath.Join(relHR, kept)); err != nil {
			t.Fatalf("expected protected digest %s to remain on disk: %v", kept, err)
		}
	}
	if _, err := os.Stat(wantReclaim); !os.IsNotExist(err) {
		t.Fatalf("expected unserved digest %s to be reclaimed, stat err=%v", digestX, err)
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
	reclaimNoHR := findReclaimableDirsForStage(relHR, relMeta, d4)
	if len(reclaimNoHR) != 3 {
		t.Fatalf("expected all 3 unserved pre-first-Ready digest dirs reclaimable when no HelmRepository exists, got %v", reclaimNoHR)
	}

	// 2. When a live HelmRepository points to d1 before first Ready, d1 stays protected while unserved d2 and d3 are reclaimed.
	reclaimWithLiveHR := findReclaimableDirsForStage(relHR, relMeta, d4, d1)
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
