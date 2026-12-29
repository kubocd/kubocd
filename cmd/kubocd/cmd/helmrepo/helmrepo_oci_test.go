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

//nolint:goconst // Test fixtures and redirect targets read clearer inline.
package helmrepo

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"kubocd/internal/testarchive"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"helm.sh/helm/v4/pkg/registry"
)

type ociRecordedReq struct {
	Method string
	URL    string
	Auth   string
	Proxy  string
	Cookie string
}

type mockOCIRegistryTransport struct {
	mu       sync.Mutex
	requests []ociRecordedReq
	manifest []byte
	blobs    map[string][]byte
	chart    []byte
	index    string
	basic    bool
	realm    string
	redirect func(*http.Request) string
}

func newMockOCIRegistryTransport(t *testing.T, chartURL string) *mockOCIRegistryTransport {
	t.Helper()
	chartBytes := testarchive.Gzip(t, testarchive.Raw(t,
		testarchive.Entry{Name: "demo/Chart.yaml", Data: "apiVersion: v2\nname: demo\nversion: 1.0.0\n"},
	))
	cfgBytes := []byte(`{"apiVersion":"v2","name":"demo","version":"1.0.0"}`)
	blobs := make(map[string][]byte)
	desc := func(mediaType string, data []byte) v1.Descriptor {
		d := digest.FromBytes(data)
		blobs[d.String()] = data
		return v1.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(data))}
	}
	manifest := v1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageManifest,
		Config:    desc(registry.ConfigMediaType, cfgBytes),
		Layers:    []v1.Descriptor{desc(registry.ChartLayerMediaType, chartBytes)},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	index := fmt.Sprintf(`apiVersion: v1
entries:
  demo:
  - apiVersion: v2
    name: demo
    version: 1.0.0
    digest: %x
    urls:
    - %s
`, sha256.Sum256(chartBytes), chartURL)
	return &mockOCIRegistryTransport{
		manifest: manifestBytes,
		blobs:    blobs,
		chart:    chartBytes,
		index:    index,
	}
}

func (m *mockOCIRegistryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	resp := w.Result()
	resp.Request = r
	return resp, nil
}

func (m *mockOCIRegistryTransport) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/index.yaml") {
		_, _ = io.WriteString(w, m.index)
		return
	}
	m.mu.Lock()
	m.requests = append(m.requests, ociRecordedReq{
		Method: r.Method,
		URL:    r.URL.String(),
		Auth:   r.Header.Get("Authorization"),
		Proxy:  r.Header.Get("Proxy-Authorization"),
		Cookie: r.Header.Get("Cookie"),
	})
	m.mu.Unlock()

	if m.redirect != nil {
		if target := m.redirect(r); target != "" {
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
	}
	if r.URL.Path == "/token" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"token":"anon-or-issued-token","expires_in":300}`)
		return
	}
	if m.realm != "" && r.Header.Get("Authorization") != "Bearer anon-or-issued-token" {
		w.Header().Set("WWW-Authenticate",
			fmt.Sprintf(`Bearer realm=%q,service="fixture",scope="repository:charts/demo:pull"`, m.realm))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if m.basic {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "alice" || pass != "s3cr3t-docker-pass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	switch {
	case strings.Contains(r.URL.Path, "/manifests/"):
		w.Header().Set("Content-Type", v1.MediaTypeImageManifest)
		w.Header().Set("Content-Length", fmt.Sprint(len(m.manifest)))
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(m.manifest).String())
		if r.Method != http.MethodHead {
			_, _ = w.Write(m.manifest)
		}
	case strings.Contains(r.URL.Path, "/blobs/"):
		d := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		data, ok := m.blobs[d]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Header().Set("Docker-Content-Digest", d)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	default:
		http.NotFound(w, r)
	}
}

func (m *mockOCIRegistryTransport) snapshot() []ociRecordedReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ociRecordedReq(nil), m.requests...)
}

func installDockerCredentials(t *testing.T) {
	t.Helper()
	dockerDir := t.TempDir()
	authVal := base64.StdEncoding.EncodeToString([]byte("alice:s3cr3t-docker-pass"))
	cfg := fmt.Sprintf(`{"auths":{"reg.test":{"auth":%q}}}`, authVal)
	if err := os.WriteFile(filepath.Join(dockerDir, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dockerDir)
	t.Setenv("HELM_REGISTRY_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
}

func TestBoundedOCIGetterRedirectAndCredentialPolicy(t *testing.T) {
	t.Run("https to http redirect refused even with allowInsecureCredentials enabled", func(t *testing.T) {
		m := newMockOCIRegistryTransport(t, "oci://reg.test/charts/demo:1.0.0")
		m.redirect = func(r *http.Request) string {
			if r.URL.Scheme == schemeHTTPS && strings.Contains(r.URL.Path, "/manifests/") {
				return "http://reg.test" + r.URL.Path
			}
			return ""
		}
		prev := http.DefaultTransport
		http.DefaultTransport = m
		t.Cleanup(func() { http.DefaultTransport = prev })

		installDockerCredentials(t)
		op := &Operation{
			WorkDir:                  t.TempDir(),
			RepoUrl:                  "https://charts.test/repo",
			ChartName:                "demo",
			ChartVersion:             "1.0.0",
			AllowInsecureCredentials: true,
		}
		_, helmClient, err := SetupHelmRepo(op, "oci-downgrade")
		if err != nil {
			t.Fatalf("SetupHelmRepo failed: %v", err)
		}
		_, _, err = GetChartArchiveFromHelmRepo("", helmClient, "oci-downgrade", op)
		if err == nil || !strings.Contains(err.Error(), "OCI HTTPS-to-HTTP redirect is not allowed") {
			t.Fatalf("expected HTTPS-to-HTTP downgrade refusal, got %v", err)
		}
		for _, req := range m.snapshot() {
			if strings.HasPrefix(req.URL, "http://reg.test") {
				t.Fatalf("downgraded HTTP request reached transport: %+v", req)
			}
		}
	})

	t.Run("HTTP bearer token realm refused even when allowInsecureCredentials is true", func(t *testing.T) {
		m := newMockOCIRegistryTransport(t, "oci://reg.test/charts/demo:1.0.0")
		m.realm = "http://evil.test/token"
		prev := http.DefaultTransport
		http.DefaultTransport = m
		t.Cleanup(func() { http.DefaultTransport = prev })

		installDockerCredentials(t)
		op := &Operation{
			WorkDir:                  t.TempDir(),
			RepoUrl:                  "https://charts.test/repo",
			ChartName:                "demo",
			ChartVersion:             "1.0.0",
			AllowInsecureCredentials: true,
		}
		_, helmClient, err := SetupHelmRepo(op, "oci-http-realm")
		if err != nil {
			t.Fatalf("SetupHelmRepo failed: %v", err)
		}
		if _, _, err := GetChartArchiveFromHelmRepo("", helmClient, "oci-http-realm", op); err == nil {
			t.Fatal("expected refusal of HTTP bearer realm even with allowInsecureCredentials=true")
		}
		for _, req := range m.snapshot() {
			if strings.HasPrefix(req.URL, "http://evil.test") {
				t.Fatalf("request reached plain HTTP token endpoint: %+v", req)
			}
		}
	})

	t.Run("oci index pivot never wields ambient docker or helm registry credentials", func(t *testing.T) {
		m := newMockOCIRegistryTransport(t, "oci://reg.test/charts/demo:1.0.0")
		m.basic = true
		prev := http.DefaultTransport
		http.DefaultTransport = m
		t.Cleanup(func() { http.DefaultTransport = prev })

		installDockerCredentials(t)
		helmRegCfg := filepath.Join(t.TempDir(), "registry.json")
		authVal := base64.StdEncoding.EncodeToString([]byte("bob:helm-secret-pass"))
		cfgBytes := []byte(fmt.Sprintf(`{"auths":{"reg.test":{"auth":%q}}}`, authVal))
		if err := os.WriteFile(helmRegCfg, cfgBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HELM_REGISTRY_CONFIG", helmRegCfg)

		op := &Operation{
			WorkDir:      t.TempDir(),
			RepoUrl:      "https://charts.test/repo",
			ChartName:    "demo",
			ChartVersion: "1.0.0",
		}
		_, helmClient, err := SetupHelmRepo(op, "oci-anon-pivot")
		if err != nil {
			t.Fatalf("SetupHelmRepo failed: %v", err)
		}
		if _, _, err := GetChartArchiveFromHelmRepo("", helmClient, "oci-anon-pivot", op); err == nil {
			t.Fatal("expected 401 refusal because oci:// pivot from helmRepository must stay strictly anonymous")
		}
		for _, req := range m.snapshot() {
			if req.Auth != "" {
				t.Fatalf("oci:// pivot leaked ambient Authorization header: %+v", req)
			}
		}

		// Positive: anonymous public oci:// chart in index.yaml still succeeds with zero Authorization sent.
		mPub := newMockOCIRegistryTransport(t, "oci://reg.test/charts/demo:1.0.0")
		http.DefaultTransport = mPub
		opPub := &Operation{
			WorkDir:      t.TempDir(),
			RepoUrl:      "https://charts.test/repo",
			ChartName:    "demo",
			ChartVersion: "1.0.0",
		}
		_, pubClient, err := SetupHelmRepo(opPub, "oci-anon-pub")
		if err != nil {
			t.Fatalf("SetupHelmRepo(pub) failed: %v", err)
		}
		if _, _, err := GetChartArchiveFromHelmRepo("", pubClient, "oci-anon-pub", opPub); err != nil {
			t.Fatalf("public anonymous oci:// pivot failed: %v", err)
		}
		for _, req := range mPub.snapshot() {
			if req.Auth != "" {
				t.Fatalf("public oci:// pivot sent unexpected Authorization header: %+v", req)
			}
		}
	})
}

func TestBoundedOCIGetterRedirectHeaderAndRealmPolicy(t *testing.T) {
	t.Run("redirect strips sensitive headers on origin change and caps hops", func(t *testing.T) {
		cases := []struct {
			name             string
			startURL         string
			hops             []string
			wantErr          string
			wantFinalHeaders bool
		}{
			{
				name:             "cross-host strips sensitive headers",
				startURL:         "https://reg.test/v2/demo/manifests/1.0.0",
				hops:             []string{"https://cdn.other.test/blob"},
				wantFinalHeaders: false,
			},
			{
				name:             "cross-port strips sensitive headers",
				startURL:         "https://reg.test/v2/demo/manifests/1.0.0",
				hops:             []string{"https://reg.test:8443/blob"},
				wantFinalHeaders: false,
			},
			{
				name:             "bounce back via foreign host still strips headers",
				startURL:         "https://reg.test/v2/demo/manifests/1.0.0",
				hops:             []string{"https://cdn.other.test/hop", "https://reg.test/final"},
				wantFinalHeaders: false,
			},
			{
				name:             "same-origin canonical port preserves headers",
				startURL:         "https://reg.test/v2/demo/manifests/1.0.0",
				hops:             []string{"https://REG.TEST:443/v2/demo/blobs/sha256:abc"},
				wantFinalHeaders: true,
			},
			{
				name:     "https to http redirect refused",
				startURL: "https://reg.test/v2/demo/manifests/1.0.0",
				hops:     []string{"http://reg.test/v2/demo/manifests/1.0.0"},
				wantErr:  "OCI HTTPS-to-HTTP redirect is not allowed",
			},
			{
				name:     "foreign redirect with URL userinfo is refused",
				startURL: "https://reg.test/v2/demo/manifests/1.0.0",
				hops:     []string{"https://u:pw@cdn.other.test/blob"},
				wantErr:  "URL userinfo is not allowed",
			},
			{
				name:     "redirect limit capped at 10",
				startURL: "https://reg.test/v2/hop0",
				hops: []string{
					"https://reg.test/v2/hop1",
					"https://reg.test/v2/hop2",
					"https://reg.test/v2/hop3",
					"https://reg.test/v2/hop4",
					"https://reg.test/v2/hop5",
					"https://reg.test/v2/hop6",
					"https://reg.test/v2/hop7",
					"https://reg.test/v2/hop8",
					"https://reg.test/v2/hop9",
					"https://reg.test/v2/hop10",
				},
				wantErr: "OCI redirect limit exceeded",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := newMockOCIRegistryTransport(t, "")
				hopIdx := 0
				m.redirect = func(r *http.Request) string {
					if hopIdx < len(tc.hops) {
						next := tc.hops[hopIdx]
						hopIdx++
						return next
					}
					return ""
				}
				prev := http.DefaultTransport
				http.DefaultTransport = m
				t.Cleanup(func() { http.DefaultTransport = prev })

				client := newBoundedOCIHTTPClient(maxHelmRepoResponseBytes)
				req, err := http.NewRequest(http.MethodGet, tc.startURL, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer top-secret")
				req.Header.Set("Proxy-Authorization", "Basic proxy-secret")
				req.Header.Set("Cookie", "session=cookie-secret")

				resp, err := client.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("got err %v, want substring %q", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				recs := m.snapshot()
				if len(recs) < 2 {
					t.Fatalf("expected redirect chain, got %d request(s)", len(recs))
				}
				last := recs[len(recs)-1]
				hasAny := last.Auth != "" || last.Proxy != "" || last.Cookie != ""
				if tc.wantFinalHeaders {
					if last.Auth == "" || last.Proxy == "" || last.Cookie == "" {
						t.Fatalf("expected same-origin redirect to keep headers, got %+v", last)
					}
				} else if hasAny {
					t.Fatalf("expected Authorization, Proxy-Authorization, and Cookie stripped on %+v", last)
				}
			})
		}
	})
}

func TestLoadChartIndexFiltersNilAndInvalidEntries(t *testing.T) {
	rawIndex := `apiVersion: v1
entries:
  demo:
  - null
  - urls:
    - missing-metadata.tgz
  - apiVersion: v2
    name: demo
    version: 1.0.0
    urls:
    - demo-1.0.0.tgz
  - apiVersion: v2
    name: ""
    version: 0.9.0
    urls:
    - bad-0.9.0.tgz
  - apiVersion: v2
    name: demo
    version: 2.0.0
    urls:
    - demo-2.0.0.tgz
  allInvalid:
  - null
  - urls:
    - only-url.tgz
`
	idx, err := loadChartIndex([]byte(rawIndex), "index.yaml")
	if err != nil {
		t.Fatalf("loadChartIndex failed: %v", err)
	}
	demoVersions := idx.Entries["demo"]
	if len(demoVersions) != 2 {
		t.Fatalf("got %d demo versions after filtering, want 2: %+v", len(demoVersions), demoVersions)
	}
	if demoVersions[0].Version != "2.0.0" || demoVersions[1].Version != "1.0.0" {
		t.Fatalf("unexpected sorted versions: [%s, %s]", demoVersions[0].Version, demoVersions[1].Version)
	}
	if got := idx.Entries["allInvalid"]; len(got) != 0 {
		t.Fatalf("expected all invalid entries removed, got %d: %+v", len(got), got)
	}
}
