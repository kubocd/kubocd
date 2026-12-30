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
	const (
		cleanHTTPSRepo   = "https://github.com/org/repo.git"
		cleanGitHubHost  = "https://github.com"
		cleanSSHRepo     = "ssh://git@github.com/org/repo.git"
		cleanChartIndex  = "https://charts.example.invalid/index.yaml"
		safeTeamRepo     = "https://gitlab.example.invalid/team@corp.invalid/repo.git"
		safeSSHRepo      = "ssh://git@gitlab.example.invalid/team@corp.invalid/repo.git"
		safeVersionChart = "https://charts.example.invalid/packages/app@1.0.0/demo.tgz"
		safePortChart    = "https://charts.example.invalid:8443/packages/app@1.0.0/demo.tgz"
		badPortRepo      = "https://git.test:bad/repo.git"
		multiAtDottedSSH = "ssh://git:p@ss.word/w@github.com/org/repo.git"
	)
	cases := map[string]string{
		cleanSSHRepo: cleanSSHRepo,
		safeSSHRepo:  safeSSHRepo,
		"ssh://git:topsecret@github.com:22/org/repo.git":                     "ssh://git@github.com:22/org/repo.git",
		"https://user:secret-token@github.com/org/repo.git":                  cleanHTTPSRepo,
		"https://ghp_tokenonly@github.com/org/repo.git":                      cleanHTTPSRepo,
		"https://user:sec?ret@charts.example.invalid/index.yaml":             cleanChartIndex,
		"https://token#secret@charts.example.invalid/index.yaml":             cleanChartIndex,
		"https://user:p/w@charts.example.invalid/index.yaml":                 cleanChartIndex,
		"https://user:123/sec@github.com/org/repo.git":                       cleanHTTPSRepo,
		"https://user:123/sec?ret@charts.example.invalid/index.yaml":         cleanChartIndex,
		"https://user:123/sec#frag@charts.example.invalid/index.yaml":        cleanChartIndex,
		"https://user:p@ss/w@github.com/org/repo.git?email=dev@example.test": redactedURLPlaceholder,
		"https://user:p@ss.word/w@charts.example.invalid/index.yaml":         redactedURLPlaceholder,
		multiAtDottedSSH: redactedURLPlaceholder,
		"https://user:p@SECRET?foo@github.com/org/repo.git":                    cleanHTTPSRepo,
		"ssh://git:p@SECRET/w@github.com/org/repo.git":                         cleanSSHRepo,
		"https://ghp_SECRET?a=b@github.com":                                    cleanGitHubHost,
		"https://ghp_SECRET#a=b@github.com":                                    cleanGitHubHost,
		"https://eyJhbGci.eyJzdWI.sig#sec@github.com":                          cleanGitHubHost,
		"https://user:123/sec?a=b@github.com":                                  cleanGitHubHost,
		"https://user:123/sec=@github.com":                                     cleanGitHubHost,
		"https://user:123/sec@gitea":                                           "https://gitea",
		"https://ghp_SECRET?foo@git.test:bad/repo.git":                         badPortRepo,
		"https://ghp_SECRET#sec@git.test:bad/repo.git":                         badPortRepo,
		"https://user:123/sec@git.test:bad/repo.git":                           badPortRepo,
		"https://user:123/p@SECRET_TOKEN/w@charts.example.com":                 "https://charts.example.com",
		"https://user:123/p@SECRET_TOKEN/w@charts.example.com?repo=stable":     "https://charts.example.com?repo=stable",
		"https://ghp_PART1/p@SECRET_PART2/w@github.com":                        cleanGitHubHost,
		"https://tok#p@SECRET_TOKEN/w@git.test:bad/repo.git":                   badPortRepo,
		"https://user:123/p@SECRET_TOKEN?foo=bar@git.test:bad/repo.git":        redactedURLPlaceholder,
		"https://user:pass@charts.example.invalid/packages/app@1.0.0/demo.tgz": redactedURLPlaceholder,
		safeTeamRepo:     safeTeamRepo,
		safeVersionChart: safeVersionChart,
		safePortChart:    safePortChart,
		"https://git.corp.local:8443/team@work/repo.git": "https://git.corp.local:8443/team@work/repo.git",
		cleanHTTPSRepo: cleanHTTPSRepo,
	}
	for _, preserved := range []string{
		"https://charts.example.invalid?owner=dev@work",
		"https://charts.example.invalid/charts/app@1.0.0.tgz",
		"https://registry.example.invalid/npm/@scope/pkg",
		"https://registry.example.invalid/npm/@scope.v1/pkg",
	} {
		cases[preserved] = preserved
	}
	for in, want := range cases {
		if got := StripURLCredentials(in); got != want {
			t.Errorf("StripURLCredentials(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGitCredentialPolicyRedactHardening(t *testing.T) {
	t.Run("empty GITHUB_TOKEN does not add base64(git:) secret", func(t *testing.T) {
		t.Setenv("GITHUB_TOKEN", "")
		t.Setenv("KCD_GIT_TOKEN_HOSTS", "")
		policy, err := newGitCredentialPolicy("https://github.com/org/repo.git")
		if err != nil {
			t.Fatal(err)
		}
		if len(policy.secrets) != 0 {
			t.Fatalf("expected zero secrets when GITHUB_TOKEN is empty and URL has no userinfo, got %v", policy.secrets)
		}
	})

	t.Run("strips RawQuery and Fragment and rejects malformed userinfo with angle brackets or slash", func(t *testing.T) {
		t.Setenv("GITHUB_TOKEN", "")
		policy, err := newGitCredentialPolicy("https://git.test/repo.git")
		if err != nil {
			t.Fatal(err)
		}
		got := policy.redact("failed fetching https://git.test/repo.git?token=TOPSECRET#fragSecret")
		if got != "failed fetching https://git.test/repo.git" {
			t.Fatalf("redact = %q, want query and fragment stripped", got)
		}
		for _, malformed := range []string{
			"failed https://user:sec<1>@git.test/repo.git",
			"failed https://user:123/sec@git.test/repo.git",
			"failed https://user:123/sec?a=b@github.com",
			"failed https://user:123/sec@git.test:bad/repo.git",
			"failed https://ghp_SECRET?foo@git.test:bad/repo.git",
			"failed https://ghp_SECRET#sec@git.test:bad/repo.git",
			"failed https://ghp_SECRET?foo@git.test/repo%zz",
			"failed https://user:p@SECRET?foo@github.com/org/repo.git",
			"failed https://ghp_SECRET?a=b@github.com",
			"failed https://ghp_SECRET#a=b@github.com",
			"failed https://eyJhbGci.eyJzdWI.sig#sec@github.com",
			`failed https://user:123" a:b@git.test/repo.git`,
			`Get "https://user:123" a:b@git.test/repo.git": failed`,
			`Get "https://user:123/sec\" ret@git.test/repo.git": failed`,
			"failed (https://user:123/sec) ret@git.test/repo.git)",
			"failed https://user:123< sec@git.test/repo.git",
			"failed https://token> secret@git.test/repo.git",
			"failed https://user:1234 secret@git.test/repo.git",
			"failed https://eyJhbGci.eyJzdWI.sig?a=b@git.test:bad/repo.git?email=dev@work",
			"failed https://user:p@ss.word/w@github.com/org/repo.git",
			"failed ssh://git:p@ss.word/w@github.com/org/repo.git",
			`Get "https://alice.smith:123/sec ret@git.test/repo.git": failed`,
			"failed https://alice.smith:123/sec ret@git.test/repo.git",
			"Get 'https://alice.smith:123/sec ret@git.test': failed",
			"Get 'https://alice.smith:123/sec' ret@git.test': failed",
			"Get 'https://alice.smith:123/pa'ss ret@git.test': failed",
			"Get 'https://alice.smith:123/sec' ret@git.test': server doesn't allow",
			"Get 'https://alice.smith:123/a)b' cret@git.test': failed",
			"Get 'https://alice.smith:1/p' q' r's@git.test': failed",
			"Get 'https://alice.smith:1/p' q' s@git.test': failed",
		} {
			if out := policy.redact(malformed); out != "Git clone failed" {
				t.Fatalf("redact(%q) = %q, want fail-closed 'Git clone failed'", malformed, out)
			}
		}
		for _, safe := range []string{
			"failed https://gitlab.example.invalid/team@corp.invalid/repo.git",
			"failed https://charts.example.invalid:8443/packages/app@1.0.0/demo.tgz",
			"failed https://git.corp.local:8443/team@work/repo.git contact ops@example.invalid",
			`Get "https://git.test:8443/repo.git": contact support@example.invalid`,
			"Get 'https://git.test/repo.git': server doesn't allow ops@example.invalid",
			"Get 'https://git.test/repo.git': mailto:ops@example.invalid (doesn't allow)",
			"Get 'https://git.test/a)b': contact ops@example.invalid",
			"failed https://charts.example.invalid",
		} {
			if out := policy.redact(safe); out != safe {
				t.Fatalf("redact(%q) = %q, want preserved safe diagnostic", safe, out)
			}
		}
		const wantSSH = "failed ssh://gitlab.example.invalid/team@corp.invalid/repo.git"
		if out := policy.redact("failed ssh://git@gitlab.example.invalid/team@corp.invalid/repo.git"); out != wantSSH {
			t.Fatalf("redact benign ssh URL with @ in path = %q, want %q", out, wantSSH)
		}
		const multiAtJWT = "https://eyJhbGci.eyJzdWI.sig?a=b@git.test:bad/repo.git?email=dev@work"
		if out := StripURLCredentials(multiAtJWT); strings.Contains(out, "eyJhbGci") {
			t.Fatalf("StripURLCredentials leaked JWT in multi-@ query URL: %q", out)
		}
	})

	t.Run("trivial placeholder password does not redact unrelated diagnostic prose", func(t *testing.T) {
		t.Setenv("GITHUB_TOKEN", "")
		policy, err := newGitCredentialPolicy("https://ghp_secretToken999:x-oauth-basic@github.com/org/repo.git")
		if err != nil {
			t.Fatal(err)
		}
		got := policy.redact("x-oauth-basic auth rejected for ghp_secretToken999")
		if strings.Contains(got, "ghp_secretToken999") {
			t.Fatalf("PAT leaked: %q", got)
		}
		if !strings.Contains(got, "x-oauth-basic") {
			t.Fatalf("trivial placeholder password damaged unrelated prose: %q", got)
		}
	})
}

func TestUpdateChartDependenciesSurfacesRedactedFailureOutput(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo 'Error: failed to fetch https://user:secret-pass@charts.example.invalid/index.yaml' >&2\n" +
		"echo 'GET https://charts.example.invalid/app-1.0.0.tgz?token=ghp_TOPSECRET&X-Amz-Signature=DEADBEEF' >&2\n" +
		"echo 'Malformed: https://user:sec?ret@charts.example.invalid/index.yaml' >&2\n" +
		"echo 'Fragment: https://token#fragsec@charts.example.invalid/index.yaml' >&2\n" +
		"echo 'MultiAtHTTP: https://user:p@ss.word/w@charts.example.invalid/index.yaml' >&2\n" +
		"echo 'MultiAtSSH: ssh://git:p@ss.word/w@charts.example.invalid/index.yaml' >&2\n" +
		"echo 'MultiAtQuery: https://user:p@ss.word/w?foo@charts.example.invalid/index.yaml' >&2\n" +
		"echo 'NormalSSHPass: ssh://git:sshpass99@charts.example.invalid/repo.git' >&2\n" +
		"echo 'SafeVersion: https://charts.example.invalid/charts/app@1.0.0.tgz' >&2\n" +
		"echo 'SafePortAt: https://git.corp.local:8443/team@work/repo.git' >&2\n" +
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
		!strings.Contains(msg, "https://charts.example.invalid/app-1.0.0.tgz") ||
		!strings.Contains(msg, "ssh://git@charts.example.invalid/repo.git") ||
		!strings.Contains(msg, "https://charts.example.invalid/charts/app@1.0.0.tgz") ||
		!strings.Contains(msg, "https://git.corp.local:8443/team@work/repo.git") {
		t.Fatalf("expected sanitized helm dependency URLs in error detail, got %v", err)
	}
	for _, secret := range []string{
		"secret-pass", "ghp_TOPSECRET", "DEADBEEF", "sec?ret", "fragsec",
		"ss.word", "sshpass99", "ghp_BEARERSECRET", "dXNlcjpwYXNz", "plainpass",
	} {
		if strings.Contains(msg, secret) {
			t.Fatalf("helm dependency error leaked secret %q: %v", secret, err)
		}
	}
}

func TestGitPolicyRejectsMalformedUserinfoAndSanitizesDottedMultiAt(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("KCD_GIT_TOKEN_HOSTS", "")

	// 1. newGitCredentialPolicy rejects malformed/multi-@ userinfo upfront (no outbound DNS/HTTP or TLS-gate bypass).
	for _, bad := range []string{
		"https://eyJhbGci.eyJzdWI.sig#sec@github.com",
		"http://eyJhbGci.eyJzdWI.sig#sec@github.com",
		"https://user:123/sec@github.com/org/repo.git",
		"https://user:p@ss.word#sec@github.com/org/repo.git",
		"https://user:p@ss.word?sec@github.com/org/repo.git",
		"https://user:p@ss.word/w@github.com/org/repo.git",
		"ssh://git:p@ss.word/w@github.com/org/repo.git",
	} {
		if _, err := newGitCredentialPolicy(bad); err == nil {
			t.Errorf("newGitCredentialPolicy(%q) succeeded, want rejection", bad)
		}
	}

	// 2. Benign unauthenticated @-in-path/query and passwordless ssh:// URLs remain allowed.
	for _, okURL := range []string{
		"https://git.test/team@work/repo.git",
		"https://charts.example.invalid?owner=dev@work",
		"ssh://git@gitlab.example.invalid/team@corp.invalid/repo.git",
	} {
		if _, err := newGitCredentialPolicy(okURL); err != nil {
			t.Errorf("newGitCredentialPolicy(%q) rejected benign URL: %v", okURL, err)
		}
	}

	// 3. stripURLCredentialsAndQuery (SanitizePackageURLCredentials) fails closed on dotted double-@ passwords.
	for _, leaky := range []string{
		"https://user:p@ss.word/w@github.com/org/repo.git",
		"ssh://git:p@ss.word/w@github.com/org/repo.git",
		"https://user:p@ss.word/w?sec@github.com/org/repo.git",
		"https://user:p@ss.word/w#sec@github.com/org/repo.git",
	} {
		got := stripURLCredentialsAndQuery(leaky)
		if got != "<redacted-url>" || strings.Contains(got, "ss.word") {
			t.Errorf("stripURLCredentialsAndQuery(%q) = %q, want <redacted-url>", leaky, got)
		}
	}
	const safeHTTPS = "https://gitlab.example.invalid/team@corp.invalid/repo.git"
	if got := stripURLCredentialsAndQuery(safeHTTPS); got != safeHTTPS {
		t.Errorf("stripURLCredentialsAndQuery damaged benign URL: %q", got)
	}
	const safeSSH = "ssh://git@gitlab.example.invalid/team@corp.invalid/repo.git"
	if got := stripURLCredentialsAndQuery(safeSSH); got != safeSSH {
		t.Errorf("stripURLCredentialsAndQuery damaged benign SSH URL: %q", got)
	}
}

func TestUpdateChartDependenciesSeedsIsolatedRegistryAndDockerConfigs(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"set -eu\n" +
		"[ -n \"${HELM_REGISTRY_CONFIG:-}\" ] && [ -f \"$HELM_REGISTRY_CONFIG\" ]\n" +
		"[ -n \"${DOCKER_CONFIG:-}\" ] && [ -f \"$DOCKER_CONFIG/config.json\" ]\n" +
		"grep -q '\"invalid.invalid\"' \"$HELM_REGISTRY_CONFIG\"\n" +
		"grep -q '\"invalid.invalid\"' \"$DOCKER_CONFIG/config.json\"\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "helm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := updateChartDependencies(t.TempDir()); err != nil {
		t.Fatalf("updateChartDependencies did not seed isolated registry/docker auth configs: %v", err)
	}
}

func TestUnifiedChartAndPathSegmentValidation(t *testing.T) {
	for _, bad := range []string{".hidden", "-demo", "..", "a..b", "a/b"} {
		if err := validateChartArchiveSegment("name", bad); err == nil {
			t.Errorf("validateChartArchiveSegment(%q) unexpectedly succeeded", bad)
		}
		if err := validateSafePathSegment("chart", bad); err == nil || !strings.Contains(err.Error(), "trusted parent") {
			t.Errorf("validateSafePathSegment(%q) = %v, want error mentioning trusted parent", bad, err)
		}
	}
}
