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
