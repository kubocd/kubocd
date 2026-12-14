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
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"kubocd/cmd/kubocd/cmd/cmn"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/archiveio"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/testarchive"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"sigs.k8s.io/yaml"
)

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
