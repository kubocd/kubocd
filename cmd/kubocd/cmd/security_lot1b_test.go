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

//nolint:goconst // adversarial security test fixtures are clearer inline
package cmd

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	kubocdv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/cmd/kubocd/cmd/cmn"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/archiveio"
	"kubocd/internal/configstore"
	"kubocd/internal/controller"
	"kubocd/internal/global"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/rolestore"
	"kubocd/internal/testarchive"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"
)

func generateSelfSignedCertPair(t *testing.T, serial int64) (certPEM []byte, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

// TestATK1B05ChartServerStrictPathAllowlist verifies that helmRepositoryHandler serves ONLY
// verified /hr/<ns>/<rel>/<digest>/(index.yaml|*.tgz) files and returns 404 for metadata,
// dotfiles, non-chart files, directory listings, and traversal attempts.
func TestATK1B05ChartServerStrictPathAllowlist(t *testing.T) {
	root := t.TempDir()
	pubDir := filepath.Join(root, "hr", "apps", "demo", "0123456789abcdef")
	metaDir := filepath.Join(root, "meta", "apps", "demo")
	for _, dir := range []string{pubDir, metaDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(pubDir, "index.yaml"):     "apiVersion: v1\nentries: {}\n",
		filepath.Join(pubDir, "demo-1.0.0.tgz"): "tgz-payload",
		filepath.Join(pubDir, "original.yaml"):  "secret-package-manifest",
		filepath.Join(pubDir, "status.yaml"):    "secret-status",
		filepath.Join(pubDir, "manifest.json"):  "secret-manifest",
		filepath.Join(pubDir, ".transient"):     "dotfile",
		filepath.Join(metaDir, "original.yaml"): "meta-secret",
	}
	for p, content := range files {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	srv := httptest.NewServer(helmRepositoryHandler(root, logr.Discard()))
	defer srv.Close()

	cases := []struct {
		method string
		path   string
		status int
	}{
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/index.yaml", http.StatusOK},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/demo-1.0.0.tgz", http.StatusOK},
		{http.MethodHead, "/hr/apps/demo/0123456789abcdef/demo-1.0.0.tgz", http.StatusOK},
		{http.MethodPost, "/hr/apps/demo/0123456789abcdef/index.yaml", http.StatusMethodNotAllowed},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/original.yaml", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/status.yaml", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/manifest.json", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/.transient", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/not-a-digest/index.yaml", http.StatusNotFound},
		{http.MethodGet, "/meta/apps/demo/original.yaml", http.StatusNotFound},
		{http.MethodGet, "/hr/../../meta/apps/demo/original.yaml", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.method+"_"+tc.path, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("%s %s: status=%d, want %d", tc.method, tc.path, resp.StatusCode, tc.status)
			}
		})
	}
}

// TestATK1B12CLISecuritySuite covers CLI security invariants C1 through C8.
func TestATK1B12CLISecuritySuite(t *testing.T) {
	t.Run("C1_url_userinfo_redaction_and_local_git_helmignore_exclusion", testATK1B12C1AndC8)
	t.Run("C2_chart_name_version_collision_rejected", testATK1B12C2)
	t.Run("C3_shared_archive_reader_blocks_decoy_and_symlinks", testATK1B12C3)
	t.Run("C4_render_blocks_helm_flag_injection", testATK1B12C4)
	t.Run("C5_render_fails_closed_on_verify", testATK1B12C5)
	t.Run("C6_oci_credentials_no_global_fallback_and_no_host_collision", testATK1B12C6)
	t.Run("C7_work_dirs_0700_and_dumps_0600", testATK1B12C7)
}

func testATK1B12C1AndC8(t *testing.T) {
	pck := &kubopackage.Package{}
	rawPkg := `apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: gitmod
    source:
      git:
        url: https://alice:top-secret-pass@git.example.com/org/repo.git
        path: chart
  - name: helmmod
    source:
      helmRepository:
        url: https://bob:helm-secret@charts.example.com/repo
        chart: demo
        version: 1.0.0
`
	if err := yaml.Unmarshal([]byte(rawPkg), pck); err != nil {
		t.Fatal(err)
	}
	cmn.SanitizePackageURLCredentials(pck)
	if strings.Contains(pck.Modules[0].Source.Git.Url, "top-secret-pass") ||
		strings.Contains(pck.Modules[0].Source.Git.Url, "alice") {
		t.Fatalf("Git URL userinfo leaked: %q", pck.Modules[0].Source.Git.Url)
	}
	if pck.Modules[0].Source.Git.Url != "https://git.example.com/org/repo.git" {
		t.Fatalf("unexpected sanitized Git URL: %q", pck.Modules[0].Source.Git.Url)
	}
	if strings.Contains(pck.Modules[1].Source.HelmRepository.Url, "helm-secret") {
		t.Fatalf("HelmRepo URL userinfo leaked: %q", pck.Modules[1].Source.HelmRepository.Url)
	}

	// Local chart with .git/config and .helmignore matching secrets.env must exclude both.
	base := t.TempDir()
	chartDir := filepath.Join(base, "chart")
	for rel, body := range map[string]string{
		"Chart.yaml":           "apiVersion: v2\nname: demo\nversion: 1.0.0\n",
		"values.yaml":          "safe: true\n",
		".helmignore":          "*.env\nsecret-dir/\n",
		"secrets.env":          "API_KEY=DO_NOT_PACKAGE",
		"secret-dir/token.txt": "SHOULD_BE_IGNORED",
		".git/config":          "[remote \"origin\"]\nurl = https://user:token@git.example/r.git\n",
		"templates/cm.yaml":    "apiVersion: v1\nkind: ConfigMap\n",
	} {
		full := filepath.Join(chartDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Install stub helm that records isolated env and succeeds.
	binDir := t.TempDir()
	envDump := filepath.Join(t.TempDir(), "helm.env")
	helmScript := fmt.Sprintf("#!/bin/sh\nenv > %q\nexit 0\n", envDump)
	if err := os.WriteFile(filepath.Join(binDir, "helm"), []byte(helmScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("KCD_OCI_SECRET", "AMBIENT_SECRET_MUST_NOT_LEAK")
	t.Setenv("KUBECONFIG", "/ambient/kubeconfig")
	t.Setenv("HELM_PLUGINS", "/ambient/helm/plugins")

	localPkg := &kubopackage.Package{}
	localYAML := fmt.Sprintf("modules:\n- name: app\n  type: HelmChart\n  source:\n    local:\n      path: %q\n", chartDir)
	if err := yaml.Unmarshal([]byte(localYAML), localPkg); err != nil {
		t.Fatal(err)
	}
	assemblyDir := filepath.Join(base, "assembly")
	if err := os.MkdirAll(assemblyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assemblyDir, ".transient"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	archives, _, err := cmn.FetchArchives("", localPkg, assemblyDir, filepath.Join(base, "work"), base)
	if err != nil {
		t.Fatalf("FetchArchives failed: %v", err)
	}
	if len(archives) != 1 {
		t.Fatalf("expected 1 archive, got %d", len(archives))
	}
	f, err := os.Open(archives[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(hdr.Name, ".git") ||
			strings.Contains(hdr.Name, "secrets.env") ||
			strings.Contains(hdr.Name, "secret-dir") {
			t.Fatalf("excluded file leaked into chart archive: %s", hdr.Name)
		}
	}

	// C8: verify helm dependency update ran with isolated env (zero ambient secrets or HELM_PLUGINS).
	dumpedEnv, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatal(err)
	}
	envStr := string(dumpedEnv)
	for _, forbidden := range []string{"AMBIENT_SECRET_MUST_NOT_LEAK", "/ambient/kubeconfig", "/ambient/helm/plugins"} {
		if strings.Contains(envStr, forbidden) {
			t.Fatalf("updateChartDependencies leaked ambient env %q into helm subprocess", forbidden)
		}
	}
}

func testATK1B12C2(t *testing.T) {
	base := t.TempDir()
	chartA := filepath.Join(base, "chartA")
	chartB := filepath.Join(base, "chartB")
	for _, pair := range []struct{ dir, body string }{
		{chartA, "variant: A\n"},
		{chartB, "variant: B\n"},
	} {
		if err := os.MkdirAll(pair.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		chartMeta := []byte("apiVersion: v2\nname: demo\nversion: 1.0.0\n")
		if err := os.WriteFile(filepath.Join(pair.dir, "Chart.yaml"), chartMeta, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pair.dir, "values.yaml"), []byte(pair.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "helm"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pck := &kubopackage.Package{}
	manifest := fmt.Sprintf("modules:\n- name: one\n  type: HelmChart\n  source:\n    local:\n      path: %q\n"+
		"- name: two\n  type: HelmChart\n  source:\n    local:\n      path: %q\n", chartA, chartB)
	if err := yaml.Unmarshal([]byte(manifest), pck); err != nil {
		t.Fatal(err)
	}
	assemblyDir := filepath.Join(base, "assembly")
	if err := os.MkdirAll(assemblyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assemblyDir, ".transient"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := cmn.FetchArchives("", pck, assemblyDir, filepath.Join(base, "work"), base)
	if err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("expected chart digest collision error, got: %v", err)
	}
}

func testATK1B12C3(t *testing.T) {
	raw := testarchive.Gzip(t, testarchive.Raw(t,
		testarchive.Entry{Name: "decoy/original.yaml", Data: "name: evil-decoy\n"},
		testarchive.Entry{Name: "original.yaml", Data: "name: real-root\n"},
	))
	var gotBuf bytes.Buffer
	if err := tgz.ExtractFromReader(bytes.NewReader(raw), "original.yaml", &gotBuf); err != nil {
		t.Fatalf("ExtractFromReader failed: %v", err)
	}
	if gotBuf.String() != "name: real-root\n" {
		t.Fatalf("decoy shadowed root original.yaml: got %q", gotBuf.String())
	}

	// Symlink entry must be rejected by shared reader.
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	outRoot, err := misc.OpenRootedDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outRoot.Root.Close() }()
	if err := archiveio.ExtractToRoot(context.Background(), bytes.NewReader(buf.Bytes()), outRoot.Root, nil); err == nil {
		t.Fatal("shared archive reader accepted symlink entry")
	}
}

func testATK1B12C4(t *testing.T) {
	called := false
	helmStub := func(_ ...string) ([]byte, []byte, error) {
		called = true
		return []byte("# unused\n"), []byte(""), fmt.Errorf("unexpected helm invocation")
	}
	for _, tc := range []struct {
		name      string
		specPatch string
		targetNS  string
	}{
		{"post_renderer_releaseName", `{"releaseName":"--post-renderer=/bin/echo"}`, ""},
		{"kubeconfig_targetNamespace", "", "--kubeconfig=/etc/passwd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called = false
			rel := previewRelease("web", tc.specPatch)
			if tc.targetNS != "" {
				rel.Spec.TargetNamespace = tc.targetNS
			}
			p := renderForPreview(t, rel)
			err := p.run(helmStub, io.Discard)
			if err == nil {
				t.Fatalf("flag injection %s was not refused", tc.name)
			}
			if called {
				t.Fatalf("helm was invoked despite flag injection payload %s", tc.name)
			}
		})
	}
}

func testATK1B12C5(t *testing.T) {
	ociRepo := &sourcev1.OCIRepository{
		Spec: sourcev1.OCIRepositorySpec{
			Verify: &sourcev1.OCIRepositoryVerification{Provider: "cosign"},
		},
	}
	var warnBuf bytes.Buffer
	err := checkRenderVerification(ociRepo, false, &warnBuf)
	if err == nil || !strings.Contains(err.Error(), "--skipVerify") {
		t.Fatalf("expected verify refusal without --skipVerify, got: %v", err)
	}
	if err := checkRenderVerification(ociRepo, true, &warnBuf); err != nil {
		t.Fatalf("expected --skipVerify to allow render with warning, got: %v", err)
	}
	if !strings.Contains(warnBuf.String(), "WARNING") {
		t.Fatalf("expected explicit warning on stderr with --skipVerify, got %q", warnBuf.String())
	}
}

func testATK1B12C6(t *testing.T) {
	clearKeys := []string{
		"KCD_OCI_USER", "KCD_OCI_SECRET",
		"KCD_OCI_A_B_IO_HOST", "KCD_OCI_A_B_IO_USER", "KCD_OCI_A_B_IO_SECRET",
		"KCD_OCI_CREDENTIAL_HOSTS",
	}
	for _, k := range clearKeys {
		t.Setenv(k, "")
	}
	// Point helper to empty-returning stub so local docker config never interferes.
	helper := filepath.Join(t.TempDir(), "cred-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nprintf '{}\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KCD_DOCKER_CREDENTIAL_HELPER", helper)

	// 1. Global KCD_OCI_USER/KCD_OCI_SECRET fails closed.
	t.Setenv("KCD_OCI_USER", "u")
	t.Setenv("KCD_OCI_SECRET", "s")
	if _, _, err := oci.GetCredentials("registry.example"); err == nil {
		t.Fatal("global KCD_OCI_USER/KCD_OCI_SECRET must fail closed")
	}
	t.Setenv("KCD_OCI_USER", "")
	t.Setenv("KCD_OCI_SECRET", "")

	// 2. Unbound KCD_OCI_A_B_IO_USER/SECRET without _HOST or KCD_OCI_CREDENTIAL_HOSTS fails closed.
	t.Setenv("KCD_OCI_A_B_IO_USER", "alice")
	t.Setenv("KCD_OCI_A_B_IO_SECRET", "pw-dash")
	if _, _, err := oci.GetCredentials("a-b.io"); err == nil {
		t.Fatal("unbound registry env credentials must fail closed")
	}

	// 3. Exact host binding via KCD_OCI_A_B_IO_HOST=a-b.io matches a-b.io and NEVER matches a.b.io.
	t.Setenv("KCD_OCI_A_B_IO_HOST", "a-b.io")
	user, secret, err := oci.GetCredentials("a-b.io")
	if err != nil || user != "alice" || secret != "pw-dash" {
		t.Fatalf("exact bound host a-b.io: got (%q, %q, %v)", user, secret, err)
	}
	userDot, secretDot, err := oci.GetCredentials("a.b.io")
	if err != nil || userDot != "" || secretDot != "" {
		t.Fatalf("colliding host a.b.io received credentials (%q, %q, %v)", userDot, secretDot, err)
	}

	// 4. Exact host binding via KCD_OCI_CREDENTIAL_HOSTS=a-b.io also blocks a.b.io.
	t.Setenv("KCD_OCI_A_B_IO_HOST", "")
	t.Setenv("KCD_OCI_CREDENTIAL_HOSTS", "a-b.io")
	user, secret, err = oci.GetCredentials("a-b.io")
	if err != nil || user != "alice" || secret != "pw-dash" {
		t.Fatalf("KCD_OCI_CREDENTIAL_HOSTS a-b.io: got (%q, %q, %v)", user, secret, err)
	}
	userDot, secretDot, err = oci.GetCredentials("a.b.io")
	if err != nil || userDot != "" || secretDot != "" {
		t.Fatalf("KCD_OCI_CREDENTIAL_HOSTS leaked creds to colliding host a.b.io: (%q, %q, %v)", userDot, secretDot, err)
	}

	// 5. Colliding hosts in KCD_OCI_CREDENTIAL_HOSTS without KCD_OCI_<TAG>_HOST MUST fail closed.
	t.Setenv("KCD_OCI_A_B_IO_HOST", "")
	t.Setenv("KCD_OCI_CREDENTIAL_HOSTS", "a-b.io,a.b.io")
	if _, _, err := oci.GetCredentials("a.b.io"); err == nil {
		t.Fatal("colliding KCD_OCI_CREDENTIAL_HOSTS entries without KCD_OCI_<TAG>_HOST must fail closed")
	}

	// 6. Setting both KCD_OCI_<TAG>_HOST and KCD_OCI_CREDENTIAL_HOSTS enforces BOTH.
	t.Setenv("KCD_OCI_A_B_IO_HOST", "a-b.io")
	t.Setenv("KCD_OCI_CREDENTIAL_HOSTS", "a-b.io,a.b.io")
	user, secret, err = oci.GetCredentials("a-b.io")
	if err != nil || user != "alice" || secret != "pw-dash" {
		t.Fatalf("disambiguated host a-b.io failed: got (%q, %q, %v)", user, secret, err)
	}
	userDot, secretDot, err = oci.GetCredentials("a.b.io")
	if err != nil || userDot != "" || secretDot != "" {
		t.Fatalf("disambiguated host leaked creds to a.b.io: got (%q, %q, %v)", userDot, secretDot, err)
	}
	t.Setenv("KCD_OCI_CREDENTIAL_HOSTS", "other.io")
	user, secret, err = oci.GetCredentials("a-b.io")
	if err != nil || user != "" || secret != "" {
		t.Fatalf("expected KCD_OCI_CREDENTIAL_HOSTS mismatch to skip creds: got (%q, %q, %v)", user, secret, err)
	}

	// 7. Invalid registry host characters fail closed.
	for _, badHost := range []string{"", "a-b.io/path", "user@a-b.io", "a-b.io extra"} {
		if _, _, err := oci.GetCredentials(badHost); err == nil {
			t.Fatalf("invalid registry host %q was not rejected", badHost)
		}
	}
}

func testATK1B12C7(t *testing.T) {
	tmpDir := filepath.Join(t.TempDir(), "work-sub")
	if err := misc.SafeEnsureEmpty(tmpDir); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("SafeEnsureEmpty dir mode = %o, want 0700", perm)
	}
	cmn.Dump(tmpDir, "dump.yaml", map[string]string{"secret": "value"})
	fileInfo, err := os.Stat(filepath.Join(tmpDir, "dump.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("cmn.Dump file mode = %o, want 0600", perm)
	}
}

// TestATK1B13ControllerLeaderElectChartServerGuard verifies K12 startup guard.
func TestATK1B13ControllerLeaderElectChartServerGuard(t *testing.T) {
	if err := validateLeaderElectChartServer(true, ":9090", false); err == nil {
		t.Fatal("expected --leaderElect=true with active chart server to fail fast")
	}
	if err := validateLeaderElectChartServer(false, ":9090", false); err != nil {
		t.Fatalf("single-replica --leaderElect=false must succeed: %v", err)
	}
	if err := validateLeaderElectChartServer(true, "0", false); err != nil {
		t.Fatalf("--leaderElect=true with disabled chart server must succeed: %v", err)
	}
	if err := validateLeaderElectChartServer(true, ":9090", true); err != nil {
		t.Fatalf("--leaderElect=true with explicit opt-in must succeed: %v", err)
	}
}

// TestATK1B13StandaloneWebhookNoKubeconfigAndHardening verifies R4 (A6-05 + S4-02):
// standalone webhook runs with NO kubeconfig or SA token, serves TLS 1.2+, hot-reloads certs,
// enforces Release/Context delete validation, caps body size, and kills slow-body attacks.
func TestATK1B13StandaloneWebhookNoKubeconfigAndHardening(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	certDir := t.TempDir()
	cert1, key1 := generateSelfSignedCertPair(t, 1001)
	if err := os.WriteFile(filepath.Join(certDir, "tls.crt"), cert1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "tls.key"), key1, 0o600); err != nil {
		t.Fatal(err)
	}

	whLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = whLn.Close()
		t.Fatal(err)
	}
	whAddr := whLn.Addr().String()
	probeAddr := probeLn.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runWebhookServer(ctx, webhookServerConfig{
			webhookAddr:       whAddr,
			probeAddr:         probeAddr,
			metricsAddr:       "0",
			webhookCertPath:   certDir,
			webhookCertName:   "tls.crt",
			webhookCertKey:    "tls.key",
			webhookListener:   whLn,
			probeListener:     probeLn,
			maxBodyBytes:      8192,
			readHeaderTimeout: 500 * time.Millisecond,
			readTimeout:       600 * time.Millisecond,
			writeTimeout:      2 * time.Second,
			idleTimeout:       5 * time.Second,
		}, logr.Discard())
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("runWebhookServer exited with error: %v", err)
		}
	})

	httpClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	// 1. Wait for /readyz and /healthz on standalone probe server.
	eventually(t, "standalone webhook /readyz", 5*time.Second, func() bool {
		resp, err := httpClient.Get("http://" + probeAddr + "/readyz")
		if err != nil {
			return false
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	resp, err := httpClient.Get("http://" + probeAddr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status=%d, want 200", resp.StatusCode)
	}

	// 2. Verify TLS 1.2+ minimum and initial certificate serial 1001.
	tlsConn, err := tls.Dial("tcp", whAddr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("TLS dial failed: %v", err)
	}
	initialSerial := tlsConn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
	_ = tlsConn.Close()
	if initialSerial != 1001 {
		t.Fatalf("initial cert serial=%d, want 1001", initialSerial)
	}
	if _, err := tls.Dial("tcp", whAddr, &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS11}); err == nil {
		t.Fatal("webhook accepted TLS 1.1 connection")
	}

	// 3. Send real DELETE AdmissionReview for protected Release (denied) and unprotected Release (allowed).
	sendReview := func(t *testing.T, path string, oldObj interface{}) *admissionv1.AdmissionReview {
		t.Helper()
		rawObj, err := json.Marshal(oldObj)
		if err != nil {
			t.Fatal(err)
		}
		reqBody, err := json.Marshal(&admissionv1.AdmissionReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
			Request: &admissionv1.AdmissionRequest{
				UID:       "req-1",
				Operation: admissionv1.Delete,
				OldObject: runtime.RawExtension{Raw: rawObj},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpClient.Post("https://"+whAddr+path, "application/json", bytes.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("admission status=%d, want 200", resp.StatusCode)
		}
		var out admissionv1.AdmissionReview
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return &out
	}

	tr, fa := true, false
	protectedRel := &kubocdv1alpha1.Release{
		TypeMeta:   metav1.TypeMeta{APIVersion: kubocdv1alpha1.GroupVersion.String(), Kind: "Release"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "prod"},
		Spec:       kubocdv1alpha1.ReleaseSpec{Protected: &tr},
	}
	if out := sendReview(t, releaseWebhookValidatePath, protectedRel); out.Response == nil || out.Response.Allowed {
		t.Fatalf("protected Release delete was allowed: %+v", out.Response)
	}
	unprotectedRel := &kubocdv1alpha1.Release{
		TypeMeta:   metav1.TypeMeta{APIVersion: kubocdv1alpha1.GroupVersion.String(), Kind: "Release"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "dev"},
		Spec:       kubocdv1alpha1.ReleaseSpec{Protected: &fa},
	}
	if out := sendReview(t, releaseWebhookValidatePath, unprotectedRel); out.Response == nil || !out.Response.Allowed {
		t.Fatalf("unprotected Release delete was denied: %+v", out.Response)
	}
	protectedCtx := &kubocdv1alpha1.Context{
		TypeMeta:   metav1.TypeMeta{APIVersion: kubocdv1alpha1.GroupVersion.String(), Kind: "Context"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "shared"},
		Spec:       kubocdv1alpha1.ContextSpec{Protected: true},
	}
	if out := sendReview(t, contextWebhookValidatePath, protectedCtx); out.Response == nil || out.Response.Allowed {
		t.Fatalf("protected Context delete was allowed: %+v", out.Response)
	}

	// 4. Oversized body (>8192 bytes) and slow-body DoS (S4-02).
	assertWebhookRejectsOversizedAndSlowBody(t, httpClient, whAddr)

	// 5. Live certificate hot-reload via certwatcher (serial 1001 -> 2002).
	assertWebhookCertHotReload(t, certDir, whAddr)
}

func assertWebhookRejectsOversizedAndSlowBody(t *testing.T, httpClient *http.Client, whAddr string) {
	t.Helper()
	hugeBody := bytes.Repeat([]byte("a"), 16384)
	url := "https://" + whAddr + releaseWebhookValidatePath
	overResp, err := httpClient.Post(url, "application/json", bytes.NewReader(hugeBody))
	if err != nil {
		t.Fatal(err)
	}
	overBytes, _ := io.ReadAll(overResp.Body)
	_ = overResp.Body.Close()
	if overResp.StatusCode == http.StatusOK && !strings.Contains(string(overBytes), `"allowed":false`) {
		t.Fatalf("oversized body was accepted: status=%d body=%s", overResp.StatusCode, overBytes)
	}

	slowConn, err := tls.Dial("tcp", whAddr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slowConn.Close() }()
	_ = slowConn.SetDeadline(time.Now().Add(3 * time.Second))
	reqHead := "POST " + releaseWebhookValidatePath + " HTTP/1.1\r\n" +
		"Host: webhook\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"
	if _, err := io.WriteString(slowConn, reqHead); err != nil {
		t.Fatal(err)
	}
	stopTrickle := make(chan struct{})
	go func() {
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopTrickle:
				return
			case <-ticker.C:
				if _, wErr := io.WriteString(slowConn, " "); wErr != nil {
					return
				}
			}
		}
	}()
	reader := bufio.NewReader(slowConn)
	_, readErr := reader.ReadByte()
	close(stopTrickle)
	if netErr, ok := readErr.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("webhook retained slow-body connection past readTimeout: %v", readErr)
	}
}

func assertWebhookCertHotReload(t *testing.T, certDir, whAddr string) {
	t.Helper()
	cert2, key2 := generateSelfSignedCertPair(t, 2002)
	if err := os.WriteFile(filepath.Join(certDir, "tls.crt"), cert2, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "tls.key"), key2, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "certwatcher hot-reload to serial 2002", 15*time.Second, func() bool {
		conn, err := tls.Dial("tcp", whAddr, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			return false
		}
		defer func() { _ = conn.Close() }()
		return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64() == 2002
	})
}

// TestATK1B13ControllerStartsUnderConnectionsFalseRBAC proves on a real kube-apiserver (envtest)
// that kubocd-ctrl impersonating the exact 30-tuple connections=false ServiceAccount starts,
// syncs its informer cache with zero 403s, reconciles and deletes a Release, and ignores foreign Configs.
func TestATK1B13ControllerStartsUnderConnectionsFalseRBAC(t *testing.T) {
	server := startAPIServer(t, []string{"kubocd", "apps"},
		fluxCRD(sourcev1.GroupVersion.Group, sourcev1.GroupVersion.Version, sourcev1.OCIRepositoryKind, "ocirepositories"),
		fluxCRD(sourcev1.GroupVersion.Group, sourcev1.GroupVersion.Version, sourcev1.HelmRepositoryKind, "helmrepositories"),
		fluxCRD(fluxv2.GroupVersion.Group, fluxv2.GroupVersion.Version, fluxv2.HelmReleaseKind, "helmreleases"))
	for _, add := range []func(*runtime.Scheme) error{sourcev1.AddToScheme, fluxv2.AddToScheme} {
		if err := add(server.scheme); err != nil {
			t.Fatal(err)
		}
	}

	// Install the exact connections=false Helm chart RBAC (30-tuple ClusterRole + namespaced Config/Lease Roles).
	docs := renderRelease(t, "kubocd-ctrl", "rbac-min", "kubocd", func(v map[string]interface{}) {
		gates := v["controller"].(map[string]interface{})["featureGates"].(map[string]interface{})
		gates["connections"] = false
	})
	installControllerRBAC(t, server, docs)

	impersonatedCfg := rest.CopyConfig(server.cfg)
	impersonatedCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:kubocd:rbac-min-controller",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kubocd", "system:authenticated"},
	}

	ctx := context.Background()
	store := configstore.New()
	skipNameValidation := true
	mgr, err := ctrl.NewManager(impersonatedCfg, ctrl.Options{
		Scheme:                 server.scheme,
		HealthProbeBindAddress: "0",
		Metrics:                metricsserver.Options{BindAddress: "0"},
		Controller:             crconfig.Controller{SkipNameValidation: &skipNameValidation},
		Cache: ctrlcache.Options{
			ByObject: map[client.Object]ctrlcache.ByObject{
				&kubocdv1alpha1.Config{}: {
					Namespaces: map[string]ctrlcache.Config{
						"kubocd": {},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := indexReleases(mgr.GetFieldIndexer(), false); err != nil {
		t.Fatal(err)
	}
	impersonatedDirectClient, err := client.New(impersonatedCfg, client.Options{Scheme: server.scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Init(ctx, impersonatedDirectClient, "kubocd"); err != nil {
		t.Fatalf("ConfigStore.Init failed under connections=false RBAC: %v", err)
	}

	published := make(chan event.GenericEvent, 1)
	cfgRec := &controller.ConfigReconciler{
		Client:         mgr.GetClient(),
		EventRecorder:  record.NewFakeRecorder(50),
		Logger:         logr.Discard(),
		ConfigStore:    store,
		MyPodNamespace: "kubocd",
		Published:      published,
	}
	err = ctrl.NewControllerManagedBy(mgr).
		For(&kubocdv1alpha1.Config{}).
		Named("kubocd-config-min").
		Complete(cfgRec)
	if err != nil {
		t.Fatal(err)
	}

	relRec := &controller.ReleaseReconciler{
		Client:          mgr.GetClient(),
		APIReader:       mgr.GetAPIReader(),
		EventRecorder:   record.NewFakeRecorder(50),
		Logger:          logr.Discard(),
		ConfigStore:     store,
		RoleStore:       rolestore.New(store, logr.Discard()),
		ServerRoot:      t.TempDir(),
		HelmRepoAdvAddr: "127.0.0.1:9090",
		ConnectionsGate: false,
	}
	if err := releaseController(mgr, relRec, store, published, "kubocd", false, logr.Discard()); err != nil {
		t.Fatal(err)
	}

	var synced atomic.Bool
	if err := mgr.Add(&cacheSyncRunnable{cache: mgr.GetCache(), synced: &synced}); err != nil {
		t.Fatal(err)
	}

	mgrCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := mgr.Start(mgrCtx); err != nil {
			t.Errorf("impersonated manager failed: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	// 1. Informer cache MUST sync under 30-tuple RBAC (proving zero Connection/Claim/Contract/cluster-Config watches).
	eventually(t, "impersonated cache sync", 20*time.Second, synced.Load)

	// 2. Creating a Config in foreign namespace "apps" must NOT bump ConfigStore version.
	baseVersion := store.Version()
	foreignCfg := &kubocdv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "foreign-cfg"},
		Spec:       kubocdv1alpha1.ConfigSpec{ClusterRoles: []string{"spoofed"}},
	}
	if err := server.client.Create(ctx, foreignCfg); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if store.Version() != baseVersion {
		t.Fatalf("foreign Config bumped ConfigStore version from %d to %d", baseVersion, store.Version())
	}

	// 3. Creating a Release in "apps" must acquire finalizer and create OCIRepository cleanly under 30-tuple RBAC.
	rel := releaseOf("apps", "min-app")
	if err := server.client.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Release finalizer and OCIRepository created under 30-tuple RBAC", 20*time.Second, func() bool {
		gotRel := &kubocdv1alpha1.Release{}
		if err := server.client.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "min-app"}, gotRel); err != nil {
			return false
		}
		if len(gotRel.Finalizers) == 0 || gotRel.Finalizers[0] != global.FinalizerName {
			return false
		}
		ociObj := &sourcev1.OCIRepository{}
		return server.client.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "kcd-min-app"}, ociObj) == nil
	})

	// 4. Deleting the Release must clean up OCIRepository and remove finalizer cleanly under 30-tuple RBAC.
	if err := server.client.Delete(ctx, rel); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Release fully deleted under 30-tuple RBAC", 20*time.Second, func() bool {
		err := server.client.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "min-app"}, &kubocdv1alpha1.Release{})
		return apierrors.IsNotFound(err)
	})
}
