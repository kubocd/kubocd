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

package cmn

import (
	"archive/tar"
	"compress/gzip"
	"kubocd/internal/misc"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCanonicalChartDigestSkipsPAXGlobalHeader(t *testing.T) {
	dir := t.TempDir()
	tgzPath := filepath.Join(dir, "chart.tgz")
	f, err := os.Create(tgzPath)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	// Emit a PAX global header (as produced by git archive) followed by a normal chart file.
	if err := tw.WriteHeader(&tar.Header{
		Name:     "pax_global_header",
		Typeflag: tar.TypeXGlobalHeader,
		Size:     0,
	}); err != nil {
		t.Fatal(err)
	}
	chartYAML := []byte("apiVersion: v2\nname: demo\nversion: 1.0.0\n")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "demo/Chart.yaml",
		Typeflag: tar.TypeReg,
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
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	root, err := misc.OpenRootedDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Root.Close() }()
	digest, err := canonicalChartDigestAt(root, "chart.tgz")
	if err != nil || digest == "" {
		t.Fatalf("expected PAX global header to be skipped cleanly, got digest=%q err=%v", digest, err)
	}
}

func TestIsChartItemDirectoryBoundaries(t *testing.T) {
	for _, wantTrue := range []string{"/Chart.yaml", "/charts/sub.tgz", "/crds/foo.yaml", "/templates/deploy.yaml"} {
		if !isChartItem(wantTrue, nil) {
			t.Errorf("expected %q to be a chart item", wantTrue)
		}
	}
	rejected := []string{
		"/chartsX/secret.txt", "/crdsX/foo.yaml", "/templatesX/bar.yaml", "/charts", "/.env",
	}
	for _, wantFalse := range rejected {
		if isChartItem(wantFalse, nil) {
			t.Errorf("expected %q NOT to be a chart item", wantFalse)
		}
	}
}

func TestStripURLCredentialsPreservesSSHUsernameAndStripsSecrets(t *testing.T) {
	const cleanHTTPSRepo = "https://github.com/org/repo.git"
	const cleanChartIndex = "https://charts.example.invalid/index.yaml"
	cases := map[string]string{
		"ssh://git@github.com/org/repo.git":                      "ssh://git@github.com/org/repo.git",
		"ssh://git:topsecret@github.com:22/org/repo.git":         "ssh://git@github.com:22/org/repo.git",
		"https://user:secret-token@github.com/org/repo.git":      cleanHTTPSRepo,
		"https://ghp_tokenonly@github.com/org/repo.git":          cleanHTTPSRepo,
		"https://user:sec?ret@charts.example.invalid/index.yaml": cleanChartIndex,
		"https://token#secret@charts.example.invalid/index.yaml": cleanChartIndex,
		"https://user:p/w@charts.example.invalid/index.yaml":     cleanChartIndex,
		cleanHTTPSRepo: cleanHTTPSRepo,
	}
	for in, want := range cases {
		if got := StripURLCredentials(in); got != want {
			t.Errorf("StripURLCredentials(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUpdateChartDependenciesSurfacesRedactedFailureOutput(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo 'Error: failed to fetch https://user:secret-pass@charts.example.invalid/index.yaml' >&2\n" +
		"echo 'GET https://charts.example.invalid/app-1.0.0.tgz?token=ghp_TOPSECRET&X-Amz-Signature=DEADBEEF' >&2\n" +
		"echo 'Malformed: https://user:sec?ret@charts.example.invalid/index.yaml' >&2\n" +
		"echo 'Fragment: https://token#fragsec@charts.example.invalid/index.yaml' >&2\n" +
		"echo '401 Unauthorized (Authorization: Bearer ghp_BEARERSECRET, Basic dXNlcjpwYXNz, password=plainpass)' >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "helm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := updateChartDependencies(t.TempDir())
	if err == nil {
		t.Fatal("expected error from failing helm dependency update")
	}
	msg := err.Error()
	if !strings.Contains(msg, "https://charts.example.invalid/index.yaml") ||
		!strings.Contains(msg, "https://charts.example.invalid/app-1.0.0.tgz") {
		t.Fatalf("expected sanitized helm dependency URLs in error detail, got %v", err)
	}
	for _, secret := range []string{
		"secret-pass", "ghp_TOPSECRET", "DEADBEEF", "sec?ret", "fragsec", "ghp_BEARERSECRET", "dXNlcjpwYXNz", "plainpass",
	} {
		if strings.Contains(msg, secret) {
			t.Fatalf("helm dependency error leaked secret %q: %v", secret, err)
		}
	}
}
