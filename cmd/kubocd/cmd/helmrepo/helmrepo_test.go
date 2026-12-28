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

package helmrepo

import (
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/internal/misc"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	helmclient "github.com/mittwald/go-helm-client"
)

func TestDumpChartContainsOutput(t *testing.T) {
	root, err := misc.OpenRootedDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Root.Close() }()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, ".transient"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "sentinel"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root.Path(), "demo-1")); err != nil {
		t.Fatal(err)
	}
	err = dumpChartAt(root, "missing.tgz", &Operation{Output: root.Path(), ChartName: "demo", ChartVersion: "1"})
	callErr := err
	info, err := os.Lstat(filepath.Join(root.Path(), "demo-1"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("output symlink was removed")
	}
	if callErr == nil || !strings.Contains(callErr.Error(), "symlink") {
		t.Fatalf("output symlink was not refused before extraction: %v", callErr)
	}
}

func TestHelmContentCacheStaysInWorkDirectory(t *testing.T) {
	work := t.TempDir()
	// An unsupported scheme stops setup after client creation without opening a socket.
	_, client, err := SetupHelmRepo(&Operation{WorkDir: work, RepoUrl: "unsupported://repository"}, "cache-test")
	if err == nil || !strings.Contains(err.Error(), "could not find protocol handler for: unsupported") {
		t.Fatalf("expected unsupported repository scheme: %v", err)
	}
	concrete, ok := client.(*helmclient.HelmClient)
	if !ok {
		t.Fatalf("client was not constructed: %T", client)
	}
	expected := filepath.Join(work, "helmRepo", ".helmcontent")
	if concrete.Settings.ContentCache != expected {
		t.Fatalf("content cache is outside the prepared work directory: got %q, want %q",
			concrete.Settings.ContentCache, expected)
	}
}

func TestHelmRepoURLCredentialRedactionAndTLSGate(t *testing.T) {
	work := t.TempDir()

	// 1. Plain HTTP with embedded userinfo is refused unless AllowInsecureCredentials is true.
	_, _, err := SetupHelmRepo(&Operation{
		WorkDir: work,
		RepoUrl: "http://alice:s3cr3tPass@charts.example.test/repo",
	}, "plain-http")
	if err == nil || strings.Contains(err.Error(), "s3cr3tPass") ||
		!strings.Contains(err.Error(), "--allowInsecureCredentials") {
		t.Fatalf("expected redacted HTTP credential refusal, got %v", err)
	}

	// 2. Malformed URL containing unencoded password secret never echoes the secret in errors.
	_, _, err = SetupHelmRepo(&Operation{
		WorkDir: work,
		RepoUrl: "https://alice:s3cr3t%ZZPass@charts.example.test/repo",
	}, "malformed")
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("malformed URL leaked secret in error: %v", err)
	}

	// 3. Valid HTTPS URL strips userinfo into origin-bound credentials without leaking into cleanURL.
	clean, creds, err := sanitizeHelmRepoURL("https://alice:s3cr3tPass@Charts.Example.Test:8443/helm", false)
	if err != nil {
		t.Fatalf("sanitizeHelmRepoURL failed: %v", err)
	}
	if clean != "https://Charts.Example.Test:8443/helm" || strings.Contains(clean, "s3cr3tPass") {
		t.Fatalf("clean URL = %q, expected stripped userinfo", clean)
	}
	if creds == nil || creds.origin != "https://charts.example.test:8443" ||
		creds.username != "alice" || creds.password != "s3cr3tPass" {
		t.Fatalf("unexpected credentials struct: %+v", creds)
	}

	// 4. Default ports (:443 for https, :80 for http) normalize to identical origins.
	_, creds443, err := sanitizeHelmRepoURL("https://alice:s3cr3tPass@charts.example.test:443/helm", false)
	if err != nil || creds443 == nil || creds443.origin != "https://charts.example.test" {
		t.Fatalf("expected :443 to normalize to https://charts.example.test, got %+v (err=%v)", creds443, err)
	}
	_, creds80, err := sanitizeHelmRepoURL("http://alice:s3cr3tPass@charts.example.test:80/helm", true)
	if err != nil || creds80 == nil || creds80.origin != "http://charts.example.test" {
		t.Fatalf("expected :80 to normalize to http://charts.example.test, got %+v (err=%v)", creds80, err)
	}
}

func TestRedirectBounceStripsCredentialsAfterLeavingInitialOrigin(t *testing.T) {
	mustURL := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	reqA := &http.Request{URL: mustURL("https://origin-a.example/chart.tgz")}
	reqB := &http.Request{URL: mustURL("https://origin-b.example/bounce")}
	reqBackA := &http.Request{
		URL: mustURL("https://origin-a.example/internal"),
		Header: http.Header{
			"Authorization":       []string{"Basic c2VjcmV0"},
			"Proxy-Authorization": []string{"Basic cHJveHk="},
			"Cookie":              []string{"session=secret"},
		},
	}

	if !oci.LeftInitialOrigin(reqBackA.URL, []*http.Request{reqA, reqB}) {
		t.Fatal("expected A -> B -> A redirect chain to report LeftInitialOrigin=true")
	}
	if !oci.LeftInitialOrigin(reqBackA.URL, []*http.Request{reqA, reqB, reqA}) {
		t.Fatal("expected A -> B -> A -> A redirect chain to report LeftInitialOrigin=true")
	}
	if oci.LeftInitialOrigin(reqBackA.URL, []*http.Request{reqA}) {
		t.Fatal("expected direct A -> A redirect to report LeftInitialOrigin=false")
	}

	policy := newOCIRedirectPolicy()
	if err := policy(reqBackA, []*http.Request{reqA, reqB, reqA}); err != nil {
		t.Fatalf("unexpected redirect policy error: %v", err)
	}
	for _, hdr := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
		if got := reqBackA.Header.Get(hdr); got != "" {
			t.Errorf("header %s survived A -> B -> A -> A bounce: %q", hdr, got)
		}
	}
}
