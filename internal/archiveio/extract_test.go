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

package archiveio

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"strings"
	"testing"
)

func TestPAXGlobalHeaderArchiveAccepted(t *testing.T) {
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)

	// Mimic git archive output with a PAX global header carrying commit metadata.
	if err := tw.WriteHeader(&tar.Header{
		Typeflag:   tar.TypeXGlobalHeader,
		Name:       "pax_global_header",
		Format:     tar.FormatPAX,
		PAXRecords: map[string]string{"comment": "0123456789abcdef0123456789abcdef01234567"},
	}); err != nil {
		t.Fatal(err)
	}
	chartYAML := []byte("apiVersion: v2\nname: git-chart\nversion: 1.0.0\n")
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "git-chart/Chart.yaml",
		Mode:     0o644,
		Size:     int64(len(chartYAML)),
	}); err != nil {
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

	ctx := context.Background()

	// 1. ExtractToRoot accepts the archive and extracts Chart.yaml cleanly.
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := ExtractToRoot(ctx, bytes.NewReader(raw.Bytes()), root); err != nil {
		t.Fatalf("ExtractToRoot rejected PAXGlobalHeader archive: %v", err)
	}
	got, err := root.ReadFile("git-chart/Chart.yaml")
	if err != nil || !bytes.Equal(got, chartYAML) {
		t.Fatalf("extracted Chart.yaml mismatch: got %q (%v)", got, err)
	}

	// 2. ExtractExactFile accepts the archive.
	var exact bytes.Buffer
	if err := ExtractExactFile(ctx, bytes.NewReader(raw.Bytes()), "git-chart/Chart.yaml", &exact); err != nil {
		t.Fatalf("ExtractExactFile rejected PAXGlobalHeader archive: %v", err)
	}
	if !bytes.Equal(exact.Bytes(), chartYAML) {
		t.Fatalf("ExtractExactFile mismatch: got %q", exact.String())
	}

	// 3. ExtractChartMetadata accepts the archive.
	md, err := ExtractChartMetadata(ctx, bytes.NewReader(raw.Bytes()))
	if err != nil || !bytes.Equal(md, chartYAML) {
		t.Fatalf("ExtractChartMetadata rejected PAXGlobalHeader archive: got %q (%v)", md, err)
	}
}

func TestExtractChartMetadataEnforcesSingleTopLevelDirectory(t *testing.T) {
	buildArchive := func(t *testing.T, entries []struct {
		name string
		dir  bool
		body string
	}) []byte {
		t.Helper()
		var raw bytes.Buffer
		gz := gzip.NewWriter(&raw)
		tw := tar.NewWriter(gz)
		for _, e := range entries {
			tf := byte(tar.TypeReg)
			mode := int64(0o644)
			size := int64(len(e.body))
			if e.dir {
				tf = tar.TypeDir
				mode = 0o755
				size = 0
			}
			if err := tw.WriteHeader(&tar.Header{Typeflag: tf, Name: e.name, Mode: mode, Size: size}); err != nil {
				t.Fatal(err)
			}
			if !e.dir {
				if _, err := tw.Write([]byte(e.body)); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return raw.Bytes()
	}

	ctx := context.Background()

	// Valid single-root archive with explicit top-level directory entry succeeds.
	valid := buildArchive(t, []struct {
		name string
		dir  bool
		body string
	}{
		{name: "mychart/", dir: true},
		{name: "mychart/Chart.yaml", body: "apiVersion: v2\nname: mychart\nversion: 1.0.0\n"},
		{name: "mychart/templates/cm.yaml", body: "kind: ConfigMap\n"},
	})
	if _, err := ExtractChartMetadata(ctx, bytes.NewReader(valid)); err != nil {
		t.Fatalf("single-root chart rejected: %v", err)
	}

	// Multi-root chart archive (a/Chart.yaml + zzz/templates/hidden.yaml) is rejected.
	multiRoot := buildArchive(t, []struct {
		name string
		dir  bool
		body string
	}{
		{name: "a/Chart.yaml", body: "apiVersion: v2\nname: a\nversion: 1.0.0\n"},
		{name: "zzz/templates/hidden.yaml", body: "kind: ClusterRoleBinding\n"},
	})
	if _, err := ExtractChartMetadata(ctx, bytes.NewReader(multiRoot)); err == nil ||
		!strings.Contains(err.Error(), "multiple top-level directories") {
		t.Fatalf("expected multi-root chart archive to fail, got %v", err)
	}

	// Root-level stray file alongside top-level chart directory is rejected.
	rootFile := buildArchive(t, []struct {
		name string
		dir  bool
		body string
	}{
		{name: "a/Chart.yaml", body: "apiVersion: v2\nname: a\nversion: 1.0.0\n"},
		{name: "Chart.yaml", body: "apiVersion: v2\nname: root\nversion: 1.0.0\n"},
	})
	if _, err := ExtractChartMetadata(ctx, bytes.NewReader(rootFile)); err == nil ||
		!strings.Contains(err.Error(), "top-level chart directory") {
		t.Fatalf("expected root-level file in chart archive to fail, got %v", err)
	}
}
