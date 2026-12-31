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
package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"kubocd/internal/archiveio"
	"kubocd/internal/global"
	"kubocd/internal/misc"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
)

func TestDumpChartContainsOutput(t *testing.T) {
	root, err := misc.OpenRootedDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Root.Close() }()
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "Chart.yaml", Mode: 0600, Size: 0}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	value := digest.FromBytes(data.Bytes())
	name, err := blobName(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(name, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, ".transient"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := root.Root.Symlink(outside, "demo-1"); err != nil {
		t.Fatal(err)
	}
	op := &Operation{WorkDir: root.Path(), Output: root.Path(), Chart: true, ImageRepo: "registry/demo", ImageTag: "1"}
	err = dumpEntry("fixture", global.HelmChartMediaType, value, op)
	callErr := err
	info, err := os.Lstat(filepath.Join(root.Path(), "demo-1"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("output symlink was removed")
	}
	if callErr == nil || !strings.Contains(callErr.Error(), "symlink") {
		t.Fatalf("output symlink was not refused: %v", callErr)
	}
}

func TestOCIBlobReferencesAreValidated(t *testing.T) {
	for _, value := range []digest.Digest{"bad", "sha256:../../victim", "../sha256:abc"} {
		t.Run(string(value), func(t *testing.T) {
			if _, err := blobName(value); err == nil {
				t.Fatal("invalid digest was accepted")
			}
		})
	}
}

func TestDumpChartDigestPinnedTagExtractsSafely(t *testing.T) {
	root, err := misc.OpenRootedDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Root.Close() }()
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	tw := tar.NewWriter(gz)
	chartYAML := []byte("apiVersion: v2\nname: demo\nversion: 1.0.0\n")
	if err := tw.WriteHeader(&tar.Header{Name: "demo/Chart.yaml", Mode: 0o600, Size: int64(len(chartYAML))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(chartYAML); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	value := digest.FromBytes(data.Bytes())
	name, err := blobName(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(name, data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	digestTag := "sha256:" + strings.Repeat("a", 64)
	op := &Operation{
		WorkDir:   root.Path(),
		Output:    outDir,
		Chart:     true,
		ImageRepo: "registry.local/org/demo",
		ImageTag:  digestTag,
	}
	if err := dumpEntry("fixture", global.HelmChartMediaType, value, op); err != nil {
		t.Fatalf("dumpEntry failed for digest-pinned OCI chart ref: %v", err)
	}
	expectedDir := chartOutputDirName("demo", digestTag)
	if _, err := os.Stat(filepath.Join(outDir, expectedDir, "demo", "Chart.yaml")); err != nil {
		t.Fatalf("expected extracted chart under %s: %v", expectedDir, err)
	}
}

func TestDumpChartLongTruncatedAndTransformedTagsDoNotCollide(t *testing.T) {
	// Normal short tags keep their exact readable <repo>-<tag> name.
	if got := chartOutputDirName("podinfo", "6.5.0"); got != "podinfo-6.5.0" {
		t.Fatalf("chartOutputDirName(podinfo, 6.5.0) = %q, want podinfo-6.5.0", got)
	}
	// Transformed tags (':' vs '-') and long tags differing past byte 128 must never collide.
	if a, b := chartOutputDirName("demo", "v1:2"), chartOutputDirName("demo", "v1-2"); a == b {
		t.Fatalf("transformed tag collided with literal hyphen tag: %q", a)
	}
	tagA := strings.Repeat("a", 125) + "1"
	tagB := strings.Repeat("a", 125) + "2"
	dirA := chartOutputDirName("demo", tagA)
	dirB := chartOutputDirName("demo", tagB)
	if dirA == dirB {
		t.Fatalf("long truncated tags collided on %q", dirA)
	}
	for _, dir := range []string{dirA, dirB} {
		if err := misc.ValidateSafePathSegment(dir); err != nil {
			t.Fatalf("chartOutputDirName produced unsafe segment %q (len=%d): %v", dir, len(dir), err)
		}
	}

	// Sequential dumpEntry(--chart) calls into the same output directory preserve both extracted charts.
	root, err := misc.OpenRootedDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Root.Close() }()
	writeChartBlob := func(version string) digest.Digest {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		body := []byte("apiVersion: v2\nname: demo\nversion: " + version + "\n")
		if err := tw.WriteHeader(&tar.Header{Name: "demo/Chart.yaml", Mode: 0o600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		dg := digest.FromBytes(buf.Bytes())
		blobPath, err := blobName(dg)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.MkdirAll(filepath.Dir(blobPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile(blobPath, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return dg
	}

	dgA := writeChartBlob("1.0.1")
	dgB := writeChartBlob("1.0.2")
	outDir := t.TempDir()
	for _, tc := range []struct {
		tag string
		dg  digest.Digest
	}{
		{tagA, dgA},
		{tagB, dgB},
	} {
		if err := dumpEntry("fixture", global.HelmChartMediaType, tc.dg, &Operation{
			WorkDir:   root.Path(),
			Output:    outDir,
			Chart:     true,
			ImageRepo: "registry.local/org/demo",
			ImageTag:  tc.tag,
		}); err != nil {
			t.Fatalf("dumpEntry(%s) failed: %v", tc.tag, err)
		}
	}
	gotA, err := os.ReadFile(filepath.Join(outDir, dirA, "demo", "Chart.yaml"))
	if err != nil || !strings.Contains(string(gotA), "1.0.1") {
		t.Fatalf("first extracted chart was overwritten or lost: %q (%v)", gotA, err)
	}
	gotB, err := os.ReadFile(filepath.Join(outDir, dirB, "demo", "Chart.yaml"))
	if err != nil || !strings.Contains(string(gotB), "1.0.2") {
		t.Fatalf("second extracted chart invalid: %q (%v)", gotB, err)
	}

	// Same tag with two distinct HelmChartMediaType layer digests in one manifest must not overwrite layer 1.
	multiOut := t.TempDir()
	multiOp := &Operation{
		WorkDir:   root.Path(),
		Output:    multiOut,
		Chart:     true,
		ImageRepo: "registry.local/org/multi-demo",
		ImageTag:  "1.0.0",
	}
	if err := dumpEntry("layer1", global.HelmChartMediaType, dgA, multiOp); err != nil {
		t.Fatalf("multi-layer dumpEntry 1 failed: %v", err)
	}
	if err := dumpEntry("layer2", global.HelmChartMediaType, dgB, multiOp); err != nil {
		t.Fatalf("multi-layer dumpEntry 2 failed: %v", err)
	}
	entries, err := os.ReadDir(multiOut)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 distinct extracted directories for multi-layer chart manifest, got %d (%v)", len(entries), err)
	}

	// Path-unsafe OCI tags (.., leading dot/dash, slashes) sanitize into PrepareOutput-safe distinct names.
	safeParent := t.TempDir()
	seen := map[string]bool{}
	for _, trickyTag := range []string{"v1..2", "v1--2", ".hidden", "-dash", "sha256:abcdef"} {
		dName := chartOutputDirName("demo", trickyTag)
		if seen[dName] {
			t.Fatalf("collision on chartOutputDirName(%q) = %q", trickyTag, dName)
		}
		seen[dName] = true
		rd, _, err := misc.PrepareOutput(safeParent, dName)
		if err != nil {
			t.Fatalf("PrepareOutput(%q) for tag %q failed: %v", dName, trickyTag, err)
		}
		_ = rd.Root.Close()
	}
}

func TestDumpEntryRejectsDeepJSONAndDeduplicatesChartLayers(t *testing.T) {
	root, err := misc.OpenRootedDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Root.Close() }()

	// Deeply nested (>64 levels) JSON blob is rejected cleanly by loadJSONAt instead of panicking in YAML encoding,
	// and duplicate HelmChartMediaType layer digests in one manifest are extracted once without error.
	deepJSON := []byte(strings.Repeat(`{"a":`, 80) + "1" + strings.Repeat("}", 80))
	deepDg := digest.FromBytes(deepJSON)
	deepBlobPath, err := blobName(deepDg)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.MkdirAll(filepath.Dir(deepBlobPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(deepBlobPath, deepJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dumpEntry("deep", "application/vnd.oci.image.config.v1+json", deepDg, &Operation{
		WorkDir: root.Path(),
	}); err == nil {
		t.Fatal("expected >64-depth JSON blob to be rejected by loadJSONAt")
	}

	var chartBuf bytes.Buffer
	gz := gzip.NewWriter(&chartBuf)
	tw := tar.NewWriter(gz)
	body := []byte("apiVersion: v2\nname: demo\nversion: 1.0.1\n")
	if err := tw.WriteHeader(&tar.Header{Name: "demo/Chart.yaml", Mode: 0o600, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	dgA := digest.FromBytes(chartBuf.Bytes())
	chartBlobPath, err := blobName(dgA)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.MkdirAll(filepath.Dir(chartBlobPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(chartBlobPath, chartBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	dupOut := t.TempDir()
	dupOp := &Operation{
		WorkDir:   root.Path(),
		Output:    dupOut,
		Chart:     true,
		ImageRepo: "registry.local/org/dup-demo",
		ImageTag:  "1.0.0",
	}
	for i := range 2 {
		if err := dumpEntry("dup", global.HelmChartMediaType, dgA, dupOp); err != nil {
			t.Fatalf("duplicate layer dumpEntry %d failed: %v", i, err)
		}
	}
	dupEntries, err := os.ReadDir(dupOut)
	if err != nil || len(dupEntries) != 1 {
		t.Fatalf("expected duplicate chart layer digest to extract once, got %d dirs (%v)", len(dupEntries), err)
	}

	// Exhausting 4x cumulative chart extraction budget across 5 distinct chart layers returns
	// archiveio.ErrLimit before creating the 5th output directory.
	limOut := t.TempDir()
	smallLim := archiveio.Defaults()
	smallLim.ContentSize = 32
	limOp := &Operation{
		WorkDir:       root.Path(),
		Output:        limOut,
		Chart:         true,
		ImageRepo:     "registry.local/org/cap-demo",
		ImageTag:      "1.0.0",
		ArchiveLimits: &smallLim,
	}
	writeSizedChart := func(idx int) digest.Digest {
		var b bytes.Buffer
		gzw := gzip.NewWriter(&b)
		twr := tar.NewWriter(gzw)
		payload := []byte(fmt.Sprintf("apiVersion: v2\nname: c%d\nversion: 1.0.0\n", idx)[:32])
		if err := twr.WriteHeader(&tar.Header{Name: "demo/Chart.yaml", Mode: 0o600, Size: int64(len(payload))}); err != nil {
			t.Fatal(err)
		}
		if _, err := twr.Write(payload); err != nil {
			t.Fatal(err)
		}
		_ = twr.Close()
		_ = gzw.Close()
		dg := digest.FromBytes(b.Bytes())
		bp, err := blobName(dg)
		if err != nil {
			t.Fatal(err)
		}
		_ = root.MkdirAll(filepath.Dir(bp), 0o755)
		if err := root.WriteFile(bp, b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return dg
	}
	for i := range 4 {
		if err := dumpEntry(fmt.Sprintf("l%d", i), global.HelmChartMediaType, writeSizedChart(i), limOp); err != nil {
			t.Fatalf("layer %d within 4x budget failed: %v", i, err)
		}
	}
	err = dumpEntry("l4", global.HelmChartMediaType, writeSizedChart(4), limOp)
	if !errors.Is(err, archiveio.ErrLimit) {
		t.Fatalf("expected archiveio.ErrLimit on 5th chart layer, got %v", err)
	}
	limDirs, rerr := os.ReadDir(limOut)
	if rerr != nil || len(limDirs) != 4 {
		t.Fatalf("expected 4 extracted dirs (no stray 5th empty dir), got %d (%v)", len(limDirs), rerr)
	}
}

func TestOCICredentialsRejectUnicodeCaseFoldAndEnforceCumulativePullCap(t *testing.T) {
	t.Setenv("KCD_OCI_REGISTRY_EXAMPLE_COM_USER", "alice")
	t.Setenv("KCD_OCI_REGISTRY_EXAMPLE_COM_SECRET", "s3cr3t")
	t.Setenv("KCD_OCI_REGISTRY_EXAMPLE_COM_HOST", "registry.example.com")

	// Unicode Long S (U+017F) and Kelvin Sign (U+212A) must never match ASCII registry credentials.
	for _, spoof := range []string{"regi\u017ftry.example.com", "\u212a8s.io"} {
		if u, s, err := GetCredentials(spoof); err == nil || u != "" || s != "" {
			t.Fatalf("GetCredentials(%q) = (%q, %q, %v), want ASCII rejection", spoof, u, s, err)
		}
	}
	// Mixed-case ASCII continues to match exact bound host.
	u, s, err := GetCredentials("Registry.Example.COM")
	if err != nil || u != "alice" || s != "s3cr3t" {
		t.Fatalf("GetCredentials mixed-case ASCII = (%q, %q, %v), want alice/s3cr3t", u, s, err)
	}

	// Shared cumulative pull budget aborts across multiple blobs.
	var cum atomic.Int64
	cum.Store(10)
	r1 := &limitedOCIReadCloser{body: io.NopCloser(strings.NewReader("123456")), left: 100, cumulativeLeft: &cum}
	if _, rerr := io.ReadAll(r1); rerr != nil {
		t.Fatalf("first blob within cumulative budget failed: %v", rerr)
	}
	r2 := &limitedOCIReadCloser{body: io.NopCloser(strings.NewReader("123456")), left: 100, cumulativeLeft: &cum}
	if _, rerr := io.ReadAll(r2); rerr == nil {
		t.Fatal("expected cumulative OCI pull cap rejection on second blob")
	}
}
