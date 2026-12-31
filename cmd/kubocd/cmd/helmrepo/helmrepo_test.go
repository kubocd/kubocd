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
	"errors"
	"fmt"
	"io"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/internal/misc"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	helmclient "github.com/mittwald/go-helm-client"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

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
	want8443, _ := url.Parse("https://charts.example.test:8443")
	if creds == nil || !oci.SameOrigin(creds.origin, want8443) ||
		creds.username != "alice" || creds.password != "s3cr3tPass" {
		t.Fatalf("unexpected credentials struct: %+v", creds)
	}

	// 4. Default ports (:443 for https, :80 for http) normalize to identical origins,
	// and Unicode case-folding lookalikes (U+0130 İ -> ASCII i) never match as same-origin.
	want443, _ := url.Parse("https://charts.example.test")
	_, creds443, err := sanitizeHelmRepoURL("https://alice:s3cr3tPass@charts.example.test:443/helm", false)
	if err != nil || creds443 == nil || !oci.SameOrigin(creds443.origin, want443) {
		t.Fatalf("expected :443 to normalize to https://charts.example.test, got %+v (err=%v)", creds443, err)
	}
	want80, _ := url.Parse("http://charts.example.test")
	_, creds80, err := sanitizeHelmRepoURL("http://alice:s3cr3tPass@charts.example.test:80/helm", true)
	if err != nil || creds80 == nil || !oci.SameOrigin(creds80.origin, want80) {
		t.Fatalf("expected :80 to normalize to http://charts.example.test, got %+v (err=%v)", creds80, err)
	}
	_, credsASCII, err := sanitizeHelmRepoURL("https://ci:s3cr3t@gitlab.example.com/helm?private_token=TOK", false)
	if err != nil || credsASCII == nil {
		t.Fatalf("sanitizeHelmRepoURL(gitlab) failed: %v", err)
	}
	lookalike, err := url.Parse("https://g\u0130tlab.example.com/charts/demo-1.0.0.tgz")
	if err != nil {
		t.Fatal(err)
	}
	if oci.SameOrigin(lookalike, credsASCII.origin) || oci.SameOrigin(credsASCII.origin, lookalike) {
		t.Fatalf("Unicode U+0130 lookalike host wrongly matched ASCII origin %v", credsASCII.origin)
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

func TestSanitizeHelmRepoURLQueryFragmentAndMalformedAt(t *testing.T) {
	// 1. Malformed #-in-password userinfo fails closed without leaking credentials.
	if _, _, err := sanitizeHelmRepoURL("https://user:sec#ret@charts.example.com/repo", false); err == nil ||
		strings.Contains(err.Error(), "sec") || strings.Contains(err.Error(), "user") {
		t.Fatalf("expected malformed #-userinfo rejection without secret leak, got %v", err)
	}

	// 2. Query token and fragment are stripped from cleanURL and query is bound strictly to origin.
	clean, creds, err := sanitizeHelmRepoURL("https://charts.example.com/repo?token=SECRET_TOK#frag", false)
	if err != nil {
		t.Fatalf("sanitizeHelmRepoURL failed: %v", err)
	}
	if clean != "https://charts.example.com/repo" ||
		strings.Contains(clean, "SECRET_TOK") || strings.Contains(clean, "frag") {
		t.Fatalf("clean URL leaked query/fragment: %q", clean)
	}
	wantCharts, _ := url.Parse("https://charts.example.com")
	if creds == nil || !oci.SameOrigin(creds.origin, wantCharts) ||
		creds.rawQuery != "token=SECRET_TOK" || creds.hasBasicAuth {
		t.Fatalf("unexpected creds: %+v", creds)
	}

	// 3. boundedHTTPGetter attaches query token ONLY on same-origin requests, never on cross-origin URLs.
	var sameOriginQuery, crossOriginQuery string
	sameSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sameOriginQuery = r.URL.RawQuery
		_, _ = w.Write([]byte("ok"))
	}))
	defer sameSrv.Close()
	crossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossOriginQuery = r.URL.RawQuery
		_, _ = w.Write([]byte("ok"))
	}))
	defer crossSrv.Close()

	cleanSrvURL, srvCreds, err := sanitizeHelmRepoURL(sameSrv.URL+"/repo?token=SECRET_TOK", true)
	if err != nil {
		t.Fatal(err)
	}
	g := &boundedHTTPGetter{timeout: 5 * time.Second, maxBytes: 1024, creds: srvCreds, allowInsecure: true}
	if _, err := g.Get(cleanSrvURL + "/index.yaml"); err != nil {
		t.Fatalf("same-origin fetch failed: %v", err)
	}
	if sameOriginQuery != "token=SECRET_TOK" {
		t.Fatalf("same-origin request query = %q, want token=SECRET_TOK", sameOriginQuery)
	}
	if _, err := g.Get(crossSrv.URL + "/chart-1.0.0.tgz"); err != nil {
		t.Fatalf("cross-origin fetch failed: %v", err)
	}
	if crossOriginQuery != "" {
		t.Fatalf("cross-origin request leaked query token: %q", crossOriginQuery)
	}

	// 4. Cross-origin and multi-hop redirects never leak query tokens via Referer, and redactURL hides double-@ URLs.
	if got := redactURL("https://user:p@ss/w0rd@charts.example.com/repo"); got != "<redacted-url>" {
		t.Fatalf("redactURL leaked double-@ malformed userinfo: %q", got)
	}
	var directReferer, multiHopReferer string
	foreignDirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directReferer = r.Header.Get("Referer")
		_, _ = w.Write([]byte("ok"))
	}))
	defer foreignDirect.Close()
	foreignMulti := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		multiHopReferer = r.Header.Get("Referer")
		_, _ = w.Write([]byte("ok"))
	}))
	defer foreignMulti.Close()
	var redirSrv *httptest.Server
	redirSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repo/direct":
			http.Redirect(w, r, foreignDirect.URL+"/chart.tgz", http.StatusFound)
		case "/repo/hop1":
			http.Redirect(w, r, redirSrv.URL+"/repo/hop2", http.StatusFound)
		case "/repo/hop2":
			http.Redirect(w, r, foreignMulti.URL+"/chart.tgz", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer redirSrv.Close()
	cleanRedir, redirCreds, err := sanitizeHelmRepoURL(redirSrv.URL+"/repo?token=SECRET_REF", true)
	if err != nil {
		t.Fatal(err)
	}
	gRedir := &boundedHTTPGetter{timeout: 5 * time.Second, maxBytes: 1024, creds: redirCreds, allowInsecure: true}
	if _, err := gRedir.Get(cleanRedir + "/direct"); err != nil {
		t.Fatalf("direct redirect fetch failed: %v", err)
	}
	if directReferer != "" {
		t.Fatalf("direct cross-origin redirect leaked Referer: %q", directReferer)
	}
	if _, err := gRedir.Get(cleanRedir + "/hop1"); err != nil {
		t.Fatalf("multi-hop redirect fetch failed: %v", err)
	}
	if multiHopReferer != "" {
		t.Fatalf("multi-hop cross-origin redirect leaked Referer: %q", multiHopReferer)
	}
	ociReq := &http.Request{
		URL:    &url.URL{Scheme: schemeHTTPS, Host: "cdn.example.com", Path: "/blob"},
		Header: http.Header{"Referer": []string{"https://registry.example.com/v2/x?sig=SECRET"}},
	}
	ociVia := []*http.Request{{URL: &url.URL{Scheme: schemeHTTPS, Host: "registry.example.com", Path: "/v2/x"}}}
	if err := newOCIRedirectPolicy()(ociReq, ociVia); err != nil {
		t.Fatalf("newOCIRedirectPolicy failed: %v", err)
	}
	if got := ociReq.Header.Get("Referer"); got != "" {
		t.Fatalf("newOCIRedirectPolicy did not strip Referer: %q", got)
	}
}

func TestMultiAtMalformedHelmRepoURLs(t *testing.T) {
	const (
		wantRedacted = "<redacted-url>"
		chartVer     = "1.0.0"
	)
	gMulti := &boundedHTTPGetter{
		timeout:  5 * time.Second,
		maxBytes: 1024,
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			dnsErr := errors.New("dial tcp: lookup " + req.URL.Hostname() + ": no such host")
			return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: dnsErr}
		}),
	}
	for _, bad := range []string{
		"https://ci:p@secret#99@charts.example.com/repo",
		"https://ci:p@secret?99@charts.example.com/repo",
		"https://ci:p@ss/w0rd@charts.example.com/repo",
		"https://user:p@ss.word/w@charts.example.invalid/index.yaml",
		"https://user:pass@charts.example.invalid/packages/app@1.0.0/demo.tgz",
		"https://user:123/sec@charts.example.invalid/index.yaml",
		"https://token#sec@charts.example.invalid/index.yaml",
		"https://charts.example.invalid?token=a@b",
	} {
		if got := redactURL(bad); got != wantRedacted {
			t.Errorf("redactURL(%q) = %q, want %s", bad, got, wantRedacted)
		}
		if clean, _, err := sanitizeHelmRepoURL(bad, true); err == nil {
			t.Errorf("sanitizeHelmRepoURL(%q) succeeded with %q, want error", bad, clean)
		}
		_, err := gMulti.Get(bad)
		if err == nil ||
			strings.Contains(err.Error(), "secret") ||
			strings.Contains(err.Error(), "sec") ||
			strings.Contains(err.Error(), "user") ||
			strings.Contains(err.Error(), "w0rd") ||
			strings.Contains(err.Error(), "ss.word") {
			t.Errorf("boundedHTTPGetter.Get(%q) = %v, want sanitized rejection", bad, err)
		}
	}

	// Malformed dotted-user URL with unencoded '/' in password must never echo password in redactURL.
	if got := redactURL("https://john.doe:8443/Passw0rd@charts.example.com/index.yaml"); got != wantRedacted {
		t.Errorf("redactURL(dotted-user malformed) = %q, want %s", got, wantRedacted)
	}

	// Legitimate credential-free URLs with '@' in the path are allowed for sanitize and fetch
	// while redactURL remains fail-closed on '@' in diagnostic output.
	for _, safe := range []string{
		"https://charts.example.invalid/packages/app@1.0.0/demo.tgz",
		"https://charts.example.invalid:8443/packages/app@1.0.0/demo.tgz",
		"http://127.0.0.1:8080/packages/app@1.0.0/demo.tgz",
		"http://[::1]:8080/packages/app@1.0.0/demo.tgz",
	} {
		if got := redactURL(safe); got != wantRedacted {
			t.Errorf("redactURL(%q) = %q, want %s", safe, got, wantRedacted)
		}
		clean, creds, err := sanitizeHelmRepoURL(safe, true)
		if err != nil || clean != safe || creds != nil {
			t.Errorf("sanitizeHelmRepoURL(%q) = (%q, %+v, %v), want (%q, nil, nil)", safe, clean, creds, err, safe)
		}
	}

	// dumpChartAt rejects leading '.' or '-' chart names/versions consistently with ValidateSafePathSegment.
	root, err := misc.OpenRootedDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Root.Close() }()
	for _, bad := range []Operation{
		{Output: root.Path(), ChartName: ".hidden", ChartVersion: chartVer},
		{Output: root.Path(), ChartName: "-demo", ChartVersion: chartVer},
		{Output: root.Path(), ChartName: "demo", ChartVersion: ".1"},
		{Output: root.Path(), ChartName: "demo", ChartVersion: "-1"},
	} {
		opCopy := bad
		if err := dumpChartAt(root, "missing.tgz", &opCopy); err == nil || !strings.Contains(err.Error(), "trusted parent") {
			t.Errorf("dumpChartAt(%+v) = %v, want trusted parent segment error", bad, err)
		}
	}

	// Live fetch of a credential-free chart URL containing '@' in its path succeeds.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/packages/app@1.0.0/demo.tgz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("chart-bytes"))
	}))
	defer srv.Close()
	gLive := &boundedHTTPGetter{timeout: 5 * time.Second, maxBytes: 1024}
	buf, err := gLive.Get(srv.URL + "/packages/app@1.0.0/demo.tgz")
	if err != nil || buf.String() != "chart-bytes" {
		t.Fatalf("boundedHTTPGetter.Get(@ in path) = (%q, %v), want chart-bytes", buf, err)
	}

	// Short dotless internal DNS service names (e.g. https://charts/packages/app@1.0.0/demo.tgz)
	// are allowed for credential-free chart downloads while redactURL stays conservative.
	gShortHost := &boundedHTTPGetter{
		timeout:  5 * time.Second,
		maxBytes: 1024,
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/packages/app@1.0.0/demo.tgz" {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Status:     "404 Not Found",
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader("short-host-chart")),
			}, nil
		}),
	}
	for _, shortURL := range []string{
		"https://charts/packages/app@1.0.0/demo.tgz",
		"https://charts:8443/packages/app@1.0.0/demo.tgz",
		"http://charts/packages/app@1.0.0/demo.tgz",
	} {
		if got := redactURL(shortURL); got != wantRedacted {
			t.Errorf("redactURL(%q) = %q, want %s", shortURL, got, wantRedacted)
		}
		gotBuf, err := gShortHost.Get(shortURL)
		if err != nil || gotBuf.String() != "short-host-chart" {
			t.Errorf("boundedHTTPGetter.Get(%q) = (%v, %v), want short-host-chart", shortURL, gotBuf, err)
		}
	}
}

func TestHelmRepoHTTPQueryTokenRequiresAllowInsecureCredentials(t *testing.T) {
	const (
		httpRepoQueryURL = "http://charts.example.invalid/repo?token=SECRET_Q"
		httpIndexURL     = "http://charts.example.invalid/repo/index.yaml"
	)
	// 1. sanitizeHelmRepoURL rejects plain HTTP URLs carrying query tokens unless allowInsecure is true.
	_, _, err := sanitizeHelmRepoURL(httpRepoQueryURL, false)
	if !errors.Is(err, errInsecureHelmRepoCredentials) || strings.Contains(err.Error(), "SECRET_Q") {
		t.Fatalf("expected errInsecureHelmRepoCredentials without leak on HTTP query token, got %v", err)
	}
	clean, creds, err := sanitizeHelmRepoURL(httpRepoQueryURL, true)
	if err != nil || clean != "http://charts.example.invalid/repo" ||
		creds == nil || creds.rawQuery != "token=SECRET_Q" {
		t.Fatalf("expected HTTP query token to succeed with allowInsecure=true, got (%q, %+v, %v)", clean, creds, err)
	}

	// 2. boundedHTTPGetter.Get rejects plain HTTP query parameters (both direct and origin-injected)
	// before hitting the transport when allowInsecure is false.
	transportCalls := 0
	noNet := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		transportCalls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader("ok")),
		}, nil
	})
	gStrict := &boundedHTTPGetter{timeout: time.Second, maxBytes: 1024, transport: noNet}
	if _, err := gStrict.Get(httpIndexURL + "?token=SECRET_Q"); !errors.Is(err, errInsecureHelmRepoCredentials) {
		t.Fatalf("expected direct HTTP query refusal without allowInsecure, got %v", err)
	}
	gInjectedStrict := &boundedHTTPGetter{
		timeout:       time.Second,
		maxBytes:      1024,
		creds:         creds,
		allowInsecure: false,
		transport:     noNet,
	}
	if _, err := gInjectedStrict.Get(httpIndexURL); !errors.Is(err, errInsecureHelmRepoCredentials) {
		t.Fatalf("expected injected HTTP query refusal without allowInsecure, got %v", err)
	}
	if transportCalls != 0 {
		t.Fatalf("HTTP query token request reached transport %d times without allowInsecure", transportCalls)
	}

	// 3. With allowInsecure=true, HTTP query token succeeds end-to-end.
	gAllowed := &boundedHTTPGetter{
		timeout:       time.Second,
		maxBytes:      1024,
		creds:         creds,
		allowInsecure: true,
		transport:     noNet,
	}
	buf, err := gAllowed.Get(httpIndexURL)
	if err != nil || buf.String() != "ok" || transportCalls != 1 {
		t.Fatalf("expected HTTP query token with allowInsecure=true, got (%v, %v, calls=%d)",
			buf, err, transportCalls)
	}
}

func TestHelmIndexRejectsYAMLAliasBombAndAllowsValidIndex(t *testing.T) {
	aliasBomb := []byte("apiVersion: v1\n" +
		"a: &a [x, x, x, x, x, x, x, x]\n" +
		"b: &b [*a, *a, *a, *a, *a, *a, *a, *a]\n" +
		"c: &c [*b, *b, *b, *b, *b, *b, *b, *b]\n" +
		"d: &d [*c, *c, *c, *c, *c, *c, *c, *c]\n" +
		"e: &e [*d, *d, *d, *d, *d, *d, *d, *d]\n" +
		"f: &f [*e, *e, *e, *e, *e, *e, *e, *e]\n" +
		"entries: {}\n")
	if _, err := loadChartIndex(aliasBomb, "index.yaml"); !errors.Is(err, misc.ErrYAMLTooManyNodes) {
		t.Fatalf("loadChartIndex(aliasBomb) = %v, want ErrYAMLTooManyNodes", err)
	}

	validIndex := []byte("apiVersion: v1\nentries:\n  demo:\n" +
		"    - name: demo\n      version: 1.0.0\n      urls:\n        - demo-1.0.0.tgz\n")
	idx, err := loadChartIndex(validIndex, "index.yaml")
	if err != nil || len(idx.Entries["demo"]) != 1 {
		t.Fatalf("loadChartIndex(validIndex) = (%+v, %v), want 1 demo entry", idx, err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bomb/index.yaml" {
			_, _ = w.Write(aliasBomb)
			return
		}
		_, _ = w.Write(validIndex)
	}))
	defer srv.Close()

	g := &boundedHTTPGetter{timeout: time.Second, maxBytes: 1 << 20}
	if _, err := g.Get(srv.URL + "/bomb/index.yaml"); !errors.Is(err, misc.ErrYAMLTooManyNodes) {
		t.Fatalf("boundedHTTPGetter.Get(bomb/index.yaml) = %v, want ErrYAMLTooManyNodes", err)
	}
	got, err := g.Get(srv.URL + "/ok/index.yaml")
	if err != nil || got.Len() != len(validIndex) {
		t.Fatalf("boundedHTTPGetter.Get(ok/index.yaml) = (%d, %v), want %d bytes", got.Len(), err, len(validIndex))
	}
}

func TestHelmRepoRedirectQueryTLSGateOpaqueURLAndLongOutputName(t *testing.T) {
	// 1. Opaque HTTP URL without authority must be rejected cleanly.
	if _, _, err := sanitizeHelmRepoURL("http:opaque-no-authority", true); err == nil {
		t.Fatal("expected opaque http: URL without host to be rejected")
	}

	// 2. HTTP redirect to a plain-HTTP URL carrying a query string must require allowInsecure.
	const testIndexPath = "/repo-index.yaml"
	gStrict := &boundedHTTPGetter{timeout: time.Second, maxBytes: 1024, allowInsecure: false}
	via := []*http.Request{{URL: &url.URL{Scheme: schemeHTTPS, Host: "charts.example.com", Path: testIndexPath}}}
	nextPlainQuery := &http.Request{
		URL:    &url.URL{Scheme: schemeHTTP, Host: "mirror.example.com", Path: "/chart.tgz", RawQuery: "token=LEAK"},
		Header: make(http.Header),
	}
	// Note: HTTPS -> HTTP is already blocked; test HTTP -> HTTP redirect with query token too.
	viaHTTP := []*http.Request{{URL: &url.URL{Scheme: schemeHTTP, Host: "charts.example.com", Path: testIndexPath}}}
	if err := gStrict.redirectPolicy(false)(nextPlainQuery, viaHTTP); !errors.Is(err, errInsecureHelmRepoCredentials) {
		t.Fatalf("expected redirectPolicy to reject HTTP redirect target with query token, got %v", err)
	}
	if err := gStrict.redirectPolicy(true)(nextPlainQuery, via); err == nil {
		t.Fatal("expected HTTPS -> HTTP downgrade redirect to be rejected")
	}
	gAllowed := &boundedHTTPGetter{timeout: time.Second, maxBytes: 1024, allowInsecure: true}
	if err := gAllowed.redirectPolicy(false)(nextPlainQuery, viaHTTP); err != nil {
		t.Fatalf("expected HTTP -> HTTP query redirect with allowInsecure=true to pass, got %v", err)
	}

	// 3. helmChartOutputDirName produces distinct PrepareOutput-valid directory names when name+version > 253 bytes.
	longName := strings.Repeat("a", 128)
	verA := strings.Repeat("1", 127) + "a"
	verB := strings.Repeat("1", 127) + "b"
	dirA := helmChartOutputDirName(longName, verA)
	dirB := helmChartOutputDirName(longName, verB)
	if dirA == dirB || len(dirA) > misc.MaxSafeOutputDirNameLen || len(dirB) > misc.MaxSafeOutputDirNameLen {
		t.Fatalf("expected distinct bounded output names, got %q (%d) and %q (%d)", dirA, len(dirA), dirB, len(dirB))
	}
	outRoot := t.TempDir()
	for _, d := range []string{dirA, dirB} {
		rd, _, err := misc.PrepareOutput(outRoot, d)
		if err != nil {
			t.Fatalf("PrepareOutput(%q) failed: %v", d, err)
		}
		_ = rd.Root.Close()
	}

	// 4. boundedRoundTripper enforces shared cumulativeLeft across multiple responses.
	var cum atomic.Int64
	cum.Store(10)
	rt := &boundedRoundTripper{
		maxBytes:       100,
		cumulativeLeft: &cum,
		base: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("123456")),
			}, nil
		}),
	}
	req1, _ := http.NewRequest(http.MethodGet, "https://registry.example/v2/org/chart/blobs/1", nil)
	resp1, err := rt.RoundTrip(req1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp1.Body); err != nil {
		t.Fatalf("first OCI blob within cumulative budget failed: %v", err)
	}
	_ = resp1.Body.Close()
	resp2, err := rt.RoundTrip(req1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if err == nil {
		t.Fatal("expected cumulative helm OCI pull cap rejection on second blob")
	}
}

func TestLargeRealisticHelmIndexYAMLSucceedsWhileAliasBombStillFails(t *testing.T) {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nentries:\n  demo:\n")
	for i := range 5000 {
		fmt.Fprintf(&b,
			"  - apiVersion: v2\n    appVersion: 1.0.%d\n    created: \"2026-01-01T00:00:00Z\"\n"+
				"    description: Production chart release %d\n    digest: sha256:%064x\n"+
				"    name: demo\n    type: application\n    urls:\n"+
				"    - https://charts.example.com/packages/demo-1.0.%d.tgz\n    version: 1.0.%d\n",
			i, i, i, i, i,
		)
	}
	raw := []byte(b.String())
	if len(raw) < 1500<<10 {
		t.Fatalf("expected >1.5 MiB index fixture, got %d bytes", len(raw))
	}
	idx, err := loadChartIndex(raw, "index.yaml")
	if err != nil {
		t.Fatalf("loadChartIndex rejected valid %.2f MiB Helm index.yaml: %v", float64(len(raw))/(1<<20), err)
	}
	if len(idx.Entries["demo"]) != 5000 {
		t.Fatalf("loaded %d chart versions, want 5000", len(idx.Entries["demo"]))
	}
}
