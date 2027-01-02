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

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
)

// get returns the status code and the body of a GET of url, after redirects.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	answer, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := io.ReadAll(answer.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer.StatusCode, string(body)
}

func TestTheChartServerServesItsFilesAndListsNoFolder(t *testing.T) {
	const (
		chartNamespaceDirectory = "apps"
		chartReleaseDirectory   = "demo"
		chartDigestDirectory    = "0123456789abcdef0123456789abcdef"
	)
	root := t.TempDir()
	folder := filepath.Join(root, "hr", chartNamespaceDirectory, chartReleaseDirectory, chartDigestDirectory)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	metaFolder := filepath.Join(root, "meta", chartNamespaceDirectory, chartReleaseDirectory)
	if err := os.MkdirAll(metaFolder, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{chartIndexFileName: "apiVersion: v1\nentries: {}\n", "demo-1.0.0.tgz": "the chart archive"}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Non-chart files under hr or meta must never be served.
	for p, content := range map[string]string{
		filepath.Join(folder, "original.yaml"):                  "secret: true\n",
		filepath.Join(folder, ".transient"):                     "",
		filepath.Join(root, "hr", "apps", "demo", ".transient"): "",
		filepath.Join(metaFolder, "original.yaml"):              "secret: true\n",
		filepath.Join(metaFolder, "status.yaml"):                "apiVersion: v1alpha1\n",
		filepath.Join(metaFolder, "revision.txt"):               "0.1.0@sha256:" + chartDigestDirectory,
	} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(helmRepositoryHandler(root, logr.Discard()))
	defer server.Close()
	baseURL := server.URL + "/hr/apps/demo/" + chartDigestDirectory + "/"
	for name, content := range files {
		if code, body := get(t, baseURL+name); code != http.StatusOK || body != content {
			t.Errorf("%s: got %d %q, want 200 %q", name, code, body, content)
		}
	}
	blocked := []string{
		"/", "/hr", "/hr/", "/hr/apps", "/hr/apps/", "/hr/apps/demo", "/hr/apps/demo/",
		"/hr/apps/demo/" + chartDigestDirectory, "/hr/apps/demo/" + chartDigestDirectory + "/",
		"/hr/apps/demo/" + chartDigestDirectory + "/index.html",
		"/hr/apps/demo/" + chartDigestDirectory + "/original.yaml",
		"/hr/apps/demo/" + chartDigestDirectory + "/.transient",
		"/hr/apps/demo/" + chartDigestDirectory + "/missing.yaml",
		"/hr/apps/demo/.transient",
		"/meta/apps/demo/original.yaml",
		"/hr/apps/demo/../" + chartDigestDirectory + "/original.yaml",
	}
	for _, p := range blocked {
		code, body := get(t, server.URL+p)
		if code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", p, code)
		}
		for _, name := range []string{chartNamespaceDirectory, chartReleaseDirectory, chartIndexFileName, "secret: true"} {
			if strings.Contains(body, name) {
				t.Errorf("%s: the answer names %s:\n%s", p, name, body)
			}
		}
	}
}

func TestCleanStaleServerTempDirsSweepsNestedMetaAtomicTempFiles(t *testing.T) {
	serverRoot := t.TempDir()
	stalePaths := []string{
		filepath.Join(serverRoot, "staging", "pkg-123", "original.yaml"),
		filepath.Join(serverRoot, "hr", "apps", "demo", ".pub-999", "index.yaml"),
		filepath.Join(serverRoot, "meta", "apps", "demo", ".tmp-456"),
	}
	for _, p := range stalePaths {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keptPaths := []string{
		filepath.Join(serverRoot, "hr", "apps", "demo", "0123456789abcdef", "index.yaml"),
		filepath.Join(serverRoot, "meta", "apps", "demo", "original.yaml"),
		filepath.Join(serverRoot, "meta", "apps", "demo", "served-revision.txt"),
		filepath.Join(serverRoot, "meta", "apps", "demo", ".served-revision.reserve"),
	}
	for _, p := range keptPaths {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("live"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cleanStaleServerTempDirs(serverRoot); err != nil {
		t.Fatalf("cleanStaleServerTempDirs failed: %v", err)
	}
	for _, p := range stalePaths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("stale path %s survived startup cleanup: err=%v", p, err)
		}
	}
	for _, p := range keptPaths {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("committed path %s was removed by startup cleanup: %v", p, err)
		}
	}
}
