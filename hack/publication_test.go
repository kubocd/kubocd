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

//nolint:goconst // test table literals read clearer inline
package hack

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// gitRepos is a bare repository, origin, and a clone of it, with git
// configured by the test only.
type gitRepos struct {
	t      *testing.T
	env    []string
	origin string
	clone  string
}

// testEnv is the environment of the process without the variables of git, and
// with the variables given, which replace those of the same name.
func testEnv(variables ...string) []string {
	given := make(map[string]bool, len(variables))
	for _, variable := range variables {
		name, _, _ := strings.Cut(variable, "=")
		given[name] = true
	}
	env := make([]string, 0, len(os.Environ())+len(variables))
	for _, variable := range os.Environ() {
		if name, _, _ := strings.Cut(variable, "="); !given[name] && !strings.HasPrefix(name, "GIT_") {
			env = append(env, variable)
		}
	}
	return append(env, variables...)
}

func needs(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
}

func newGitRepos(t *testing.T) *gitRepos {
	t.Helper()
	needs(t, "git", "bash")
	dir := t.TempDir()
	config := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(config, []byte("[user]\n\tname = test\n\temail = test@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repos := &gitRepos{t: t, env: testEnv("GIT_CONFIG_GLOBAL="+config, "GIT_CONFIG_NOSYSTEM=1"),
		origin: filepath.Join(dir, "origin.git"), clone: filepath.Join(dir, "clone")}
	repos.git(dir, "init", "-q", "--bare", repos.origin)
	repos.git(dir, "clone", "-q", repos.origin, repos.clone)
	repos.commit()
	return repos
}

func (r *gitRepos) git(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *gitRepos) commit() string {
	r.t.Helper()
	r.git(r.clone, "commit", "-q", "--allow-empty", "-m", "change")
	return r.git(r.clone, "rev-parse", "HEAD")
}

// originTag returns the commit that the tag of origin points to, or "".
func (r *gitRepos) originTag(tag string) string {
	r.t.Helper()
	cmd := exec.Command("git", "rev-parse", "--verify", "-q", "refs/tags/"+tag+"^{commit}")
	cmd.Dir = r.origin
	cmd.Env = r.env
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

func run(t *testing.T, dir string, env []string, script string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	path, err := filepath.Abs(script)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{path}, args...)...)
	cmd.Dir = dir
	cmd.Env = env
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

func (r *gitRepos) releaseTag(version string) (stdout string, stderr string, err error) {
	r.t.Helper()
	return run(r.t, r.clone, r.env, "release-tag.sh", version)
}

const (
	finalOutput    = "snapshot=false\n"
	snapshotOutput = "snapshot=true\n"
)

func TestAFinalTagIsCreatedOnceAndNeverMoved(t *testing.T) {
	for _, annotated := range []bool{false, true} {
		repos := newGitRepos(t)
		first := repos.git(repos.clone, "rev-parse", "HEAD")
		if annotated {
			repos.git(repos.clone, "tag", "-a", "-m", "v1.2.3", "v1.2.3")
			repos.git(repos.clone, "push", "-q", "origin", "refs/tags/v1.2.3")
		} else if stdout, stderr, err := repos.releaseTag("v1.2.3"); err != nil || stdout != finalOutput {
			t.Fatalf("first publication: got error %v, output %q and %s, want snapshot=false", err, stdout, stderr)
		}
		if got := repos.originTag("v1.2.3"); got != first {
			t.Fatalf("got the tag of origin on %q, want the published commit %s", got, first)
		}
		if stdout, stderr, err := repos.releaseTag("v1.2.3"); err != nil || stdout != finalOutput {
			t.Fatalf("annotated %t, same commit: got error %v, output %q and %s, want snapshot=false", annotated, err, stdout,
				stderr)
		}
		repos.commit()
		_, stderr, err := repos.releaseTag("v1.2.3")
		if err == nil || !strings.Contains(stderr, "The tag v1.2.3 is on "+first) {
			t.Fatalf("annotated %t, next commit: got error %v and %s, want a refusal", annotated, err, stderr)
		}
		if got := repos.originTag("v1.2.3"); got != first {
			t.Fatalf("annotated %t, next commit: the tag of origin moved to %q, want %s", annotated, got, first)
		}
	}
}

func TestASnapshotTagFollowsThePublishedCommit(t *testing.T) {
	repos := newGitRepos(t)
	commit := repos.git(repos.clone, "rev-parse", "HEAD")
	for range 2 {
		if stdout, stderr, err := repos.releaseTag("v1.2.3-snapshot"); err != nil || stdout != snapshotOutput {
			t.Fatalf("got error %v, output %q and %s, want snapshot=true", err, stdout, stderr)
		}
		if got := repos.originTag("v1.2.3-snapshot"); got != commit {
			t.Fatalf("got the tag of origin on %q, want the published commit %s", got, commit)
		}
		commit = repos.commit()
	}
}

func TestAFinalTagCreatedMeanwhileIsKept(t *testing.T) {
	repos := newGitRepos(t)
	first := repos.git(repos.clone, "rev-parse", "HEAD")
	other := repos.commit()
	repos.git(repos.clone, "push", "-q", "origin", "HEAD:refs/heads/other")
	repos.git(repos.clone, "checkout", "-q", first)
	hook := "#!/usr/bin/env bash\n[ \"$1\" = committed ] || exit 0\nwhile read -r _ _ ref; do\n" +
		"  if [ \"$ref\" = refs/tags/v1.2.3 ]; then git --git-dir=\"$TEST_ORIGIN\" tag v1.2.3 \"$TEST_OTHER\"; fi\ndone\n"
	repos.env = append(repos.env, "TEST_ORIGIN="+repos.origin, "TEST_OTHER="+other)
	hookFile := filepath.Join(repos.clone, ".git", "hooks", "reference-transaction")
	if err := os.WriteFile(hookFile, []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := repos.releaseTag("v1.2.3"); err == nil {
		t.Fatalf("got no error and %s, want the push refused", stderr)
	}
	if got := repos.originTag("v1.2.3"); got != other {
		t.Fatalf("got the tag of origin on %q, want it kept on %s", got, other)
	}
}

func TestTheVersionsOfSemVerAreAccepted(t *testing.T) {
	for version, want := range map[string]string{"v1.2.3-rc.1": snapshotOutput, "v1.2.3-0": snapshotOutput,
		"v1.2.3-x-y.7": snapshotOutput, "v10.20.30": finalOutput} {
		repos := newGitRepos(t)
		if stdout, stderr, err := repos.releaseTag(version); err != nil || stdout != want {
			t.Errorf("%s: got error %v, output %q and %s, want %q", version, err, stdout, stderr, want)
		}
	}
}

func TestATagNameThatIsNotAVersionIsRefused(t *testing.T) {
	repos := newGitRepos(t)
	for _, version := range []string{"1.2.3", "v1.2", "latest", "v1.2.3-", "v1.2.3.4", "v01.2.3", "v1.02.3", "v1.2.03",
		"v1.2.3-01", "v1.2.3-rc..1", "v1.2.3+build.1"} {
		if _, stderr, err := repos.releaseTag(version); err == nil || !strings.Contains(stderr, "is not a version") {
			t.Errorf("%q: got error %v and %s, want a refusal", version, err, stderr)
		}
	}
	if tags := repos.git(repos.origin, "tag", "-l"); tags != "" {
		t.Fatalf("got the tags %q in origin, want none", tags)
	}
}

const fakeGh = `#!/usr/bin/env bash
printf '%s\n' "$@" > "$FAKE_GH_ARGS"
if [ -n "${FAKE_GH_FAIL:-}" ]; then echo "HTTP 401: Bad credentials" >&2; exit 1; fi
printf '%s' "$FAKE_GH_ANSWER"
`

func TestAManualPublicationNeedsTheCIOfAPushToMain(t *testing.T) {
	needs(t, "bash")
	_, job := buildArtifactWorkflow(t)
	inlineScript := filepath.Join(t.TempDir(), "precheckout-ci.sh")
	if err := os.WriteFile(inlineScript, []byte("#!/usr/bin/env bash\n"+job.Steps[0].Run), 0o700); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeGh), 0o700); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	wantArgs := []string{"run", "list", "--repo", "kubocd/kubocd", "--workflow", "ci.yml", "--commit", "0123abcd",
		"--event", "push", "--branch", "main", "--status", "success", "--json", "databaseId", "--jq", "length"}
	for _, c := range []struct {
		name      string
		ref       string
		env       []string
		passes    bool
		expectRun bool
	}{
		{"one successful run on main", "refs/heads/main", []string{"FAKE_GH_ANSWER=1"}, true, true},
		{"two successful runs on tag", "refs/tags/v0.6.0", []string{"FAKE_GH_ANSWER=2"}, true, true},
		{"disallowed feature branch ref", "refs/heads/feature", []string{"FAKE_GH_ANSWER=1"}, false, false},
		{"no successful run", "refs/heads/main", []string{"FAKE_GH_ANSWER=0"}, false, true},
		{"an empty answer", "refs/heads/main", []string{"FAKE_GH_ANSWER="}, false, true},
		{"an answer that is not a count", "refs/heads/main", []string{"FAKE_GH_ANSWER=[]"}, false, true},
		{"a failed gh", "refs/heads/main", []string{"FAKE_GH_ANSWER=1", "FAKE_GH_FAIL=1"}, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_ = os.Remove(argsFile)
			env := testEnv(append(c.env,
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_REPOSITORY=kubocd/kubocd",
				"GITHUB_REF="+c.ref,
				"GITHUB_SHA=0123abcd",
				"FAKE_GH_ARGS="+argsFile,
			)...)
			_, stderr, err := run(t, t.TempDir(), env, inlineScript)
			if c.passes && err != nil || !c.passes && err == nil {
				t.Fatalf("got error %v and %s, want it to pass: %t", err, stderr, c.passes)
			}
			if !c.expectRun {
				if _, statErr := os.Stat(argsFile); !os.IsNotExist(statErr) {
					t.Fatal("disallowed ref must abort before calling gh")
				}
				return
			}
			args, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"); !slices.Equal(got, wantArgs) {
				t.Fatalf("got gh %q, want gh %q", got, wantArgs)
			}
		})
	}
}

const fakeBuildxScript = `#!/usr/bin/env bash
set -euo pipefail
sub="$1"
printf 'buildx:%s\n' "$sub" >> "${FAKE_CALLS_LOG}"
case "$sub" in
    create|rm)
        exit 0
        ;;
    build)
        meta=""
        while [[ $# -gt 0 ]]; do
            if [[ "$1" == "--metadata-file" ]]; then
                meta="$2"
                shift 2
            else
                shift
            fi
        done
        printf '{"containerimage.digest":"%s"}\n' "${FAKE_BUILT_DIGEST}" > "$meta"
        exit 0
        ;;
esac
`

const fakeHelmScript = `#!/usr/bin/env bash
set -euo pipefail
sub="$1"
printf 'helm:%s\n' "$sub" >> "${FAKE_CALLS_LOG}"
case "$sub" in
    package)
        ver="$(awk '/^version:/ {print $2}' "$4/Chart.yaml")"
        mkdir -p "$3"
        : > "$3/$4-${ver}.tgz"
        ;;
    push)
        printf 'Pushed: %s\nDigest: %s\n' "$3" "${FAKE_BUILT_DIGEST}"
        ;;
esac
`

func TestMakefileBuildAndChartTargetsRecordDigests(t *testing.T) {
	needs(t, "bash", "make")
	makefilePath, err := filepath.Abs(filepath.Join("..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	fakeBuildx := filepath.Join(bin, "fake-buildx")
	if err := os.WriteFile(fakeBuildx, []byte(fakeBuildxScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "helm"), []byte(fakeHelmScript), 0o700); err != nil {
		t.Fatal(err)
	}
	builtDigest := "sha256:" + strings.Repeat("b", 64)

	for _, tc := range []struct {
		name      string
		target    string
		digestRel string
		wantCalls []string
	}{
		{
			name:      "docker-buildx_records_built_digest",
			target:    "docker-buildx",
			digestRel: "tmp/image.digest",
			wantCalls: []string{"buildx:create", "buildx:build", "buildx:rm"},
		},
		{
			name:      "chart-ctrl_records_pushed_digest",
			target:    "chart-ctrl",
			digestRel: "tmp/chart-ctrl.digest",
			wantCalls: []string{"helm:package", "helm:push"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			if err := os.MkdirAll(filepath.Join(work, "helm", "kubocd-ctrl"), 0o755); err != nil {
				t.Fatal(err)
			}
			callsLog := filepath.Join(work, "calls.log")
			cmd := exec.Command("make", "-f", makefilePath, tc.target,
				"REGISTRY=registry.test/kubocd", "BUILDX="+fakeBuildx)
			cmd.Dir = work
			cmd.Env = testEnv(
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_CALLS_LOG="+callsLog,
				"FAKE_BUILT_DIGEST="+builtDigest,
			)
			out, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("make %s failed: %v\n%s", tc.target, runErr, out)
			}
			rawCalls, err := os.ReadFile(callsLog)
			if err != nil {
				t.Fatalf("read calls log: %v\noutput:\n%s", err, out)
			}
			if gotCalls := strings.Fields(string(rawCalls)); !slices.Equal(gotCalls, tc.wantCalls) {
				t.Fatalf("calls = %v, want %v\noutput:\n%s", gotCalls, tc.wantCalls, out)
			}
			gotDigest, err := os.ReadFile(filepath.Join(work, tc.digestRel))
			if err != nil || strings.TrimSpace(string(gotDigest)) != builtDigest {
				t.Fatalf("digest = %q (err=%v), want %q", gotDigest, err, builtDigest)
			}
		})
	}
}

const fakeReleaseGhScript = `#!/usr/bin/env bash
set -euo pipefail
printf 'gh:%s\n' "$*" >> "${FAKE_RELEASE_LOG}"
if [[ "$1" == "release" && "$2" == "view" ]]; then
    case "${FAKE_RELEASE_STATE}" in
        absent)
            echo "release not found" >&2
            exit 1
            ;;
        draft)
            echo "true"
            exit 0
            ;;
        published)
            echo "false"
            exit 0
            ;;
        auth_error)
            echo "HTTP 401: Bad credentials (release not found)" >&2
            exit 1
            ;;
        server_error)
            echo "HTTP 502: Bad Gateway" >&2
            exit 1
            ;;
    esac
fi
`

func TestPrepareCLIReleaseScriptHandlesAbsentDraftPublishedAndErrors(t *testing.T) {
	needs(t, "bash")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeReleaseGhScript), 0o700); err != nil {
		t.Fatal(err)
	}
	scriptPath, err := filepath.Abs("prepare-cli-release.sh")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		snapshot  string
		state     string
		wantOut   string
		wantCalls []string
		wantErr   bool
	}{
		{
			name:      "absent_allows_fresh_release",
			snapshot:  "false",
			state:     "absent",
			wantOut:   "release_published=false\n",
			wantCalls: []string{"gh:release view v0.6.0 --json isDraft --jq .isDraft"},
		},
		{
			name:     "incomplete_draft_deletes_leftover",
			snapshot: "false",
			state:    "draft",
			wantOut:  "release_published=false\n",
			wantCalls: []string{
				"gh:release view v0.6.0 --json isDraft --jq .isDraft",
				"gh:release delete v0.6.0 --yes",
			},
		},
		{
			name:      "published_marks_terminal_noop",
			snapshot:  "false",
			state:     "published",
			wantOut:   "release_published=true\n",
			wantCalls: []string{"gh:release view v0.6.0 --json isDraft --jq .isDraft"},
		},
		{
			name:     "snapshot_skips_view",
			snapshot: "true",
			state:    "published",
			wantOut:  "release_published=false\n",
		},
		{
			name:      "auth_error_aborts_fail_closed",
			snapshot:  "false",
			state:     "auth_error",
			wantCalls: []string{"gh:release view v0.6.0 --json isDraft --jq .isDraft"},
			wantErr:   true,
		},
		{
			name:      "server_error_aborts_fail_closed",
			snapshot:  "false",
			state:     "server_error",
			wantCalls: []string{"gh:release view v0.6.0 --json isDraft --jq .isDraft"},
			wantErr:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			logFile := filepath.Join(work, "release.log")
			env := testEnv(
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_RELEASE_LOG="+logFile,
				"FAKE_RELEASE_STATE="+tc.state,
			)
			stdout, stderr, runErr := run(t, work, env, scriptPath, "v0.6.0", tc.snapshot)
			if tc.wantErr {
				if runErr == nil {
					t.Fatalf("expected error on %s, got stdout=%q stderr=%q", tc.state, stdout, stderr)
				}
			} else if runErr != nil || stdout != tc.wantOut {
				t.Fatalf("got err=%v stdout=%q stderr=%q, want stdout=%q", runErr, stdout, stderr, tc.wantOut)
			}
			if len(tc.wantCalls) == 0 {
				if _, statErr := os.Stat(logFile); !os.IsNotExist(statErr) {
					t.Fatal("snapshot mode must not invoke gh release view")
				}
				return
			}
			rawCalls, err := os.ReadFile(logFile)
			if err != nil {
				t.Fatal(err)
			}
			gotCalls := strings.Split(strings.TrimSuffix(string(rawCalls), "\n"), "\n")
			if !slices.Equal(gotCalls, tc.wantCalls) {
				t.Fatalf("calls = %q, want %q", gotCalls, tc.wantCalls)
			}
		})
	}
}

const fakeCosignScript = `#!/usr/bin/env bash
set -euo pipefail
sub="$1"
printf '%s\n' "$*" >> "${FAKE_COSIGN_LOG}"
subject_file() {
    local subj="$1"
    printf '%s/%s.sig' "${FAKE_COSIGN_STATE_DIR}" "$(printf '%s' "$subj" | tr '/:@' '___')"
}
if [[ "$sub" == "public-key" ]]; then
    printf 'DERIVED-PUBKEY\n'
elif [[ "$sub" == "sign" || "$sub" == "attest" ]]; then
    if [[ -n "${FAKE_COSIGN_STATE_DIR:-}" ]]; then
        last_arg="${!#}"
        suffix=""
        [[ "$sub" == "attest" ]] && suffix=".att"
        printf '%s\n' "${EXPECTED_IDENTITY:-keyed}" > "$(subject_file "${last_arg}${suffix}")"
    fi
elif [[ "$sub" == "verify" || "$sub" == "verify-attestation" ]]; then
    if [[ -n "${FAKE_COSIGN_STATE_DIR:-}" ]]; then
        last_arg="${!#}"
        suffix=""
        [[ "$sub" == "verify-attestation" ]] && suffix=".att"
        sf="$(subject_file "${last_arg}${suffix}")"
        if [[ ! -f "$sf" ]]; then
            echo "missing signature for ${last_arg}${suffix}" >&2
            exit 1
        fi
        signer="$(cat "$sf")"
        exact_id=""
        regexp_id=""
        for arg in "$@"; do
            case "$arg" in
                --certificate-identity=*) exact_id="${arg#*=}" ;;
                --certificate-identity-regexp=*) regexp_id="${arg#*=}" ;;
            esac
        done
        if [[ -n "$exact_id" && "$signer" != "$exact_id" ]]; then
            echo "OCI identity mismatch: signed by $signer, expected $exact_id" >&2
            exit 1
        fi
        if [[ -n "$regexp_id" && ! "$signer" =~ $regexp_id ]]; then
            echo "OCI identity regexp mismatch: signed by $signer, regexp $regexp_id" >&2
            exit 1
        fi
    fi
elif [[ "$sub" == "sign-blob" ]]; then
    while [[ $# -gt 0 ]]; do
        if [[ "$1" == "--bundle" ]]; then
            printf '%s\n' "${EXPECTED_IDENTITY:-keyed}" > "$2"
            break
        fi
        shift
    done
elif [[ "$sub" == "verify-blob" ]]; then
    bundle=""
    exact_id=""
    regexp_id=""
    for arg in "$@"; do
        case "$arg" in
            --certificate-identity=*) exact_id="${arg#*=}" ;;
            --certificate-identity-regexp=*) regexp_id="${arg#*=}" ;;
        esac
    done
    while [[ $# -gt 0 ]]; do
        if [[ "$1" == "--bundle" ]]; then
            bundle="$2"
            break
        fi
        shift
    done
    signer="$(cat "$bundle")"
    if [[ -n "$exact_id" && "$signer" != "$exact_id" ]]; then
        echo "identity mismatch: bundle signed by $signer, expected $exact_id" >&2
        exit 1
    fi
    if [[ -n "$regexp_id" && ! "$signer" =~ $regexp_id ]]; then
        echo "identity regexp mismatch: bundle signed by $signer, regexp $regexp_id" >&2
        exit 1
    fi
fi
`

func TestSignArtifactsScriptEnforcesPrivateAndPublicVerificationModes(t *testing.T) {
	needs(t, "bash")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "cosign"), []byte(fakeCosignScript), 0o700); err != nil {
		t.Fatal(err)
	}
	imgDigest := "sha256:" + strings.Repeat("1", 64)
	ctrlDigest := "sha256:" + strings.Repeat("2", 64)
	whDigest := "sha256:" + strings.Repeat("3", 64)
	amd64Digest := "sha256:" + strings.Repeat("4", 64)

	setupFiles := func(t *testing.T) (work, sbom, checksums, logFile string) {
		t.Helper()
		work = t.TempDir()
		sbom = filepath.Join(work, "amd64.spdx.json")
		checksums = filepath.Join(work, "checksums.txt")
		logFile = filepath.Join(work, "cosign.log")
		if err := os.WriteFile(sbom, []byte(`{"spdxVersion":"SPDX-2.3"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(checksums, []byte("abc  kubocd\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(work, "sigstate"), 0o700); err != nil {
			t.Fatal(err)
		}
		return work, sbom, checksums, logFile
	}

	baseEnv := func(work, sbom, checksums, logFile string, extra ...string) []string {
		vars := make([]string, 0, 12+len(extra))
		vars = append(vars,
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"FAKE_COSIGN_LOG="+logFile,
			"FAKE_COSIGN_STATE_DIR="+filepath.Join(work, "sigstate"),
			"IMG_REPO=registry.test/kubocd/exec/kubocd",
			"IMG_DIGEST="+imgDigest,
			"CTRL_CHART_REPO=registry.test/kubocd/charts/kubocd-ctrl",
			"CTRL_CHART_DIGEST="+ctrlDigest,
			"WH_CHART_REPO=registry.test/kubocd/charts/kubocd-wh",
			"WH_CHART_DIGEST="+whDigest,
			"ARCH_SBOMS="+amd64Digest+"="+sbom,
			"CHECKSUMS_FILE="+checksums,
			"CHECKSUMS_BUNDLE="+filepath.Join(work, "checksums.txt.sigstore.json"),
			"PUBLIC_KEY_OUT="+filepath.Join(work, "cosign.pub"),
		)
		return testEnv(append(vars, extra...)...)
	}

	t.Run("private_derives_pubkey_and_disables_tlog", func(t *testing.T) {
		work, sbom, checksums, logFile := setupFiles(t)
		_, stderr, err := run(t, ".", baseEnv(work, sbom, checksums, logFile,
			"MODE=private", "COSIGN_PRIVATE_KEY=PEM-KEY", "COSIGN_PUBLIC_KEY="), "sign-artifacts.sh")
		if err != nil {
			t.Fatalf("private signing failed: %v\n%s", err, stderr)
		}
		rawLog, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		logStr := string(rawLog)
		if !strings.Contains(logStr, "public-key --key env://COSIGN_PRIVATE_KEY") ||
			strings.Count(logStr, "--tlog-upload=false") != 6 ||
			strings.Count(logStr, "--insecure-ignore-tlog=true") != 6 {
			t.Fatalf("unexpected private cosign invocations:\n%s", logStr)
		}
	})

	t.Run("private_honors_pinned_public_key", func(t *testing.T) {
		work, sbom, checksums, logFile := setupFiles(t)
		_, stderr, err := run(t, ".", baseEnv(work, sbom, checksums, logFile,
			"MODE=private", "COSIGN_PRIVATE_KEY=PEM-KEY", "COSIGN_PUBLIC_KEY=PINNED-PUBKEY"), "sign-artifacts.sh")
		if err != nil {
			t.Fatalf("private pinned-key signing failed: %v\n%s", err, stderr)
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Contains(string(rawLog), "public-key") {
			t.Fatalf("pinned COSIGN_PUBLIC_KEY must bypass public-key derivation:\n%s", rawLog)
		}
		pubOut, err := os.ReadFile(filepath.Join(work, "cosign.pub"))
		if err != nil || strings.TrimSpace(string(pubOut)) != "PINNED-PUBKEY" {
			t.Fatalf("cosign.pub = %q (err=%v), want PINNED-PUBKEY", pubOut, err)
		}
	})

	t.Run("public_signs_and_verifies_exact_identity_and_fails_without_arch_sboms", func(t *testing.T) {
		work, sbom, checksums, logFile := setupFiles(t)
		if _, _, err := run(t, ".", baseEnv(work, sbom, checksums, logFile,
			"MODE=public", "EXPECTED_IDENTITY="), "sign-artifacts.sh"); err == nil {
			t.Fatal("expected MODE=public without EXPECTED_IDENTITY to fail closed")
		}
		mainID := "https://github.com/kubocd/kubocd/.github/workflows/build-artifacts.yml@refs/heads/main"
		if _, _, err := run(t, ".", baseEnv(work, sbom, checksums, logFile,
			"MODE=public", "ARCH_SBOMS=", "EXPECTED_IDENTITY="+mainID), "sign-artifacts.sh"); err == nil {
			t.Fatal("expected missing ARCH_SBOMS to fail fast")
		}
		if _, statErr := os.Stat(logFile); !os.IsNotExist(statErr) {
			t.Fatal("missing ARCH_SBOMS must fail before invoking cosign")
		}
		if _, stderr, err := run(t, ".", baseEnv(work, sbom, checksums, logFile,
			"MODE=public", "EXPECTED_IDENTITY="+mainID), "sign-artifacts.sh"); err != nil {
			t.Fatalf("public signing failed: %v\n%s", err, stderr)
		}
		rawLog, _ := os.ReadFile(logFile)
		if strings.Count(string(rawLog), "--certificate-identity="+mainID) != 6 {
			t.Fatalf("expected 6 exact OIDC identity checks (3 OCI + 1 arch sig + 1 arch SPDX + 1 blob), got:\n%s", rawLog)
		}
	})
}

type workflowStep struct {
	Name            string            `json:"name"`
	ID              string            `json:"id"`
	If              string            `json:"if"`
	Uses            string            `json:"uses"`
	Run             string            `json:"run"`
	With            map[string]string `json:"with"`
	ContinueOnError interface{}       `json:"continue-on-error"`
}

type workflowJob struct {
	Environment     string            `json:"environment"`
	Permissions     map[string]string `json:"permissions"`
	If              string            `json:"if"`
	ContinueOnError interface{}       `json:"continue-on-error"`
	Steps           []workflowStep    `json:"steps"`
}

func buildArtifactWorkflow(t *testing.T) (map[string]interface{}, workflowJob) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "build-artifacts.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow map[string]interface{}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	triggers, ok := workflow["on"].(map[string]interface{})
	if !ok {
		triggers, _ = workflow["true"].(map[string]interface{})
	}
	var jobs struct {
		Jobs map[string]workflowJob `json:"jobs"`
	}
	if err := yaml.Unmarshal(data, &jobs); err != nil {
		t.Fatal(err)
	}
	job, ok := jobs.Jobs["build-artifact"]
	if !ok || len(jobs.Jobs) != 1 {
		t.Fatalf("got the jobs %v, want build-artifact only", jobs.Jobs)
	}
	return triggers, job
}

func TestTheBuildArtifactWorkflowRunsOnceTheCIOfAPushToMainPassed(t *testing.T) {
	triggers, job := buildArtifactWorkflow(t)
	triggerNames := make([]string, 0, len(triggers))
	for name := range triggers {
		triggerNames = append(triggerNames, name)
	}
	slices.Sort(triggerNames)
	if !slices.Equal(triggerNames, []string{"workflow_dispatch", "workflow_run"}) {
		t.Fatalf("got the triggers %q, want workflow_run and workflow_dispatch only", triggerNames)
	}
	runTrigger, err := yaml.Marshal(triggers["workflow_run"])
	if err != nil {
		t.Fatal(err)
	}
	if want := "branches:\n- main\ntypes:\n- completed\nworkflows:\n- CI\n"; string(runTrigger) != want {
		t.Fatalf("got the trigger workflow_run\n%s\nwant\n%s", runTrigger, want)
	}
	wantIf := "github.event_name == 'workflow_dispatch' || (github.event.workflow_run.conclusion == 'success' && " +
		"github.event.workflow_run.event == 'push' && " +
		"github.event.workflow_run.head_repository.full_name == github.repository)"
	if got := strings.Join(strings.Fields(job.If), " "); got != wantIf {
		t.Errorf("got the condition of the job %q, want %q", got, wantIf)
	}
	if job.Environment != "release" || job.ContinueOnError != nil {
		t.Errorf("got environment=%q continue-on-error=%v, want release and nil", job.Environment, job.ContinueOnError)
	}
	for i, step := range job.Steps {
		if step.ContinueOnError != nil {
			t.Errorf("got continue-on-error %v on the step %d, want none", step.ContinueOnError, i)
		}
	}
}

func TestGoreleaserStagesDraftAndDoesNotReplaceExistingArtifacts(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Before struct {
			Hooks []string `json:"hooks"`
		} `json:"before"`
		Builds []struct {
			Main  string   `json:"main"`
			Flags []string `json:"flags"`
		} `json:"builds"`
		Release struct {
			Draft                    bool `json:"draft"`
			ReplaceExistingArtifacts bool `json:"replace_existing_artifacts"`
		} `json:"release"`
		SBOMs []struct {
			ID        string   `json:"id"`
			Documents []string `json:"documents"`
		} `json:"sboms"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if !config.Release.Draft || config.Release.ReplaceExistingArtifacts {
		t.Fatalf("goreleaser release = %+v, want draft=true and replace_existing_artifacts=false", config.Release)
	}
	for _, hook := range config.Before.Hooks {
		if strings.Contains(hook, "go mod tidy") {
			t.Fatalf(".goreleaser.yaml must not run go mod tidy at publication time: %q", hook)
		}
	}
	if len(config.Builds) != 1 || config.Builds[0].Main != "./cmd/kubocd" ||
		!slices.Contains(config.Builds[0].Flags, "-trimpath") {
		t.Fatalf("expected single CLI build ./cmd/kubocd with -trimpath, got %+v", config.Builds)
	}
	if len(config.SBOMs) != 1 || config.SBOMs[0].ID != "spdx" || len(config.SBOMs[0].Documents) != 1 ||
		!strings.Contains(config.SBOMs[0].Documents[0], "{{ .Os }}") ||
		!strings.Contains(config.SBOMs[0].Documents[0], "{{ .Arch }}") {
		t.Fatalf("expected single non-colliding SPDX SBOM config, got %+v", config.SBOMs)
	}
}

func TestWorkflowsEnforceFailClosedPublicVisibilityAndProvenanceSubjects(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "build-artifacts.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "repository.private") {
		t.Fatal("build-artifacts.yml must use fail-closed repository.visibility == 'public' / != 'public'")
	}
	var top struct {
		Permissions map[string]string `json:"permissions"`
	}
	if err := yaml.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(top.Permissions, map[string]string{"contents": "read"}) {
		t.Fatalf("top-level permissions = %v, want contents: read only", top.Permissions)
	}
	_, job := buildArtifactWorkflow(t)
	for _, perm := range []string{"contents", "packages", "id-token", "attestations"} {
		if job.Permissions[perm] != "write" {
			t.Errorf("build-artifact job missing %s: write permission: %v", perm, job.Permissions)
		}
	}
	const testedCommit = "${{ github.event.workflow_run.head_sha || github.sha }}"
	if job.Steps[0].If != "github.event_name == 'workflow_dispatch'" ||
		!strings.Contains(job.Steps[0].Run, "gh run list") {
		t.Fatalf("first step = %+v, want inline pre-checkout ci.yml verification on workflow_dispatch", job.Steps[0])
	}
	if !strings.HasPrefix(job.Steps[1].Uses, "actions/checkout@") || job.Steps[1].With["ref"] != testedCommit {
		t.Fatalf("second step = %+v, want checkout of tested commit", job.Steps[1])
	}
	headGuardIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool { return s.ID == "head_guard" })
	tagIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool { return s.ID == "tag" })
	stateIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool {
		return s.ID == "release_state" && strings.Contains(s.Run, "bash hack/prepare-cli-release.sh")
	})
	guardIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool { return s.ID == "slsa_guard" })
	dockerIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool {
		return strings.Contains(s.Run, "make docker-buildx")
	})
	chartsIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool {
		return strings.Contains(s.Run, "make charts")
	})
	cliIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool {
		return s.ID == "cli_release" && strings.Contains(s.Run, "make cli-release")
	})
	privIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool {
		return strings.Contains(s.If, "github.event.repository.visibility != 'public'") &&
			strings.Contains(s.Run, "bash hack/sign-artifacts.sh")
	})
	pubIdx := slices.IndexFunc(job.Steps, func(s workflowStep) bool {
		return strings.Contains(s.If, "github.event.repository.visibility == 'public'") &&
			strings.Contains(s.Run, "bash hack/sign-artifacts.sh")
	})
	last := len(job.Steps) - 1
	const wantStaleGuard = "steps.head_guard.outputs.stale_public_snapshot != 'true'"
	const wantPublishedGuard = "steps.release_state.outputs.release_published != 'true'"
	if headGuardIdx < 0 || tagIdx <= headGuardIdx || stateIdx <= tagIdx || guardIdx <= stateIdx ||
		dockerIdx <= guardIdx || chartsIdx <= dockerIdx || cliIdx <= chartsIdx ||
		privIdx <= cliIdx || pubIdx <= cliIdx ||
		job.Steps[last].If != wantStaleGuard+" && "+wantPublishedGuard {
		t.Fatalf("unexpected step wiring: head=%d tag=%d state=%d guard=%d docker=%d charts=%d cli=%d priv=%d pub=%d last=%d",
			headGuardIdx, tagIdx, stateIdx, guardIdx, dockerIdx, chartsIdx, cliIdx, privIdx, pubIdx, last)
	}
	if !strings.Contains(job.Steps[chartsIdx].Run, "REQUIRE_IMAGE_DIGEST=true") {
		t.Errorf("make charts step must enforce REQUIRE_IMAGE_DIGEST=true, got %q", job.Steps[chartsIdx].Run)
	}
	for i := headGuardIdx + 1; i <= last; i++ {
		if !strings.Contains(job.Steps[i].If, wantStaleGuard) {
			t.Errorf("step %d (%q) missing pre-mutation stale snapshot guard in if=%q", i, job.Steps[i].Name, job.Steps[i].If)
		}
	}
	for i := stateIdx + 1; i <= last; i++ {
		if !strings.Contains(job.Steps[i].If, wantPublishedGuard) {
			t.Errorf("step %d (%q) missing terminal published guard in if=%q", i, job.Steps[i].Name, job.Steps[i].If)
		}
	}
	verifyWorkflowProvenanceSteps(t, job)
}

func verifyWorkflowProvenanceSteps(t *testing.T, job workflowJob) {
	t.Helper()
	const wantIf = "github.event.repository.visibility == 'public' && " +
		"steps.head_guard.outputs.stale_public_snapshot != 'true' && " +
		"steps.release_state.outputs.release_published != 'true' && steps.slsa_guard.outputs.attest_ok == 'true'"
	var attestSteps []workflowStep
	for _, s := range job.Steps {
		if strings.HasPrefix(s.Uses, "actions/attest-build-provenance@") {
			attestSteps = append(attestSteps, s)
		}
	}
	if len(attestSteps) != 4 || attestSteps[0].With["subject-checksums"] != "dist/checksums.txt" {
		t.Fatalf("expected 4 provenance steps starting with dist/checksums.txt, got %+v", attestSteps)
	}
	for i, s := range attestSteps {
		if gotIf := strings.Join(strings.Fields(s.If), " "); gotIf != wantIf {
			t.Errorf("provenance step %d (%q) if = %q, want %q", i, s.Name, gotIf, wantIf)
		}
	}
	wantOCI := []struct{ name, digest string }{
		{"${{ env.REGISTRY }}/exec/kubocd", "${{ steps.oci_subjects.outputs.image_digest }}"},
		{"${{ env.REGISTRY }}/charts/kubocd-ctrl", "${{ steps.oci_subjects.outputs.ctrl_chart_digest }}"},
		{"${{ env.REGISTRY }}/charts/kubocd-wh", "${{ steps.oci_subjects.outputs.wh_chart_digest }}"},
	}
	for i, want := range wantOCI {
		got := attestSteps[i+1].With
		if got["subject-name"] != want.name || got["subject-digest"] != want.digest ||
			got["push-to-registry"] != "true" || strings.Contains(got["subject-name"], "@") {
			t.Errorf("OCI provenance step %d = %+v, want %q @ %q", i+1, got, want.name, want.digest)
		}
	}
}

func TestScorecardAndCodeQLWorkflowsGateEntireJobsOnPublicOrGHAS(t *testing.T) {
	for _, wf := range []string{"scorecard.yml", "codeql.yml"} {
		wfBytes, err := os.ReadFile(filepath.Join("..", ".github", "workflows", wf))
		if err != nil {
			t.Fatalf("read %s: %v", wf, err)
		}
		if strings.Contains(string(wfBytes), "repository.private") {
			t.Errorf("%s must use repository.visibility == 'public' instead of repository.private", wf)
		}
		var parsed struct {
			Jobs map[string]workflowJob `json:"jobs"`
		}
		if err := yaml.Unmarshal(wfBytes, &parsed); err != nil || len(parsed.Jobs) == 0 {
			t.Fatalf("parse %s: %v", wf, err)
		}
		for name, wfJob := range parsed.Jobs {
			if wfJob.If != "github.event.repository.visibility == 'public' || vars.GHAS_ENABLED == 'true'" {
				t.Errorf("%s job %s if = %q, want visibility == 'public' || GHAS guard", wf, name, wfJob.If)
			}
		}
	}
}

func TestDependabotAndBuildPins(t *testing.T) {
	needs(t, "bash")
	stdout, stderr, err := run(t, ".", os.Environ(), "check-build-pins.sh")
	if err != nil {
		t.Fatalf("check-build-pins.sh failed: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	data, err := os.ReadFile(filepath.Join("..", ".github", "dependabot.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Updates []struct {
			PackageEcosystem string `json:"package-ecosystem"`
			Directory        string `json:"directory"`
		} `json:"updates"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	ecosystems := make(map[string]string, len(config.Updates))
	for _, update := range config.Updates {
		ecosystems[update.PackageEcosystem] = update.Directory
	}
	for _, want := range []string{"gomod", "github-actions", "docker"} {
		if dir, ok := ecosystems[want]; !ok || dir != "/" {
			t.Errorf("dependabot.yml missing ecosystem %q at directory / (got %q, present=%t)", want, dir, ok)
		}
	}
}

func TestChartImageDigestPinningMetadataValidation(t *testing.T) {
	needs(t, "bash", "make")
	makefilePath, err := filepath.Abs(filepath.Join("..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	fakeBuildx := filepath.Join(bin, "fake-buildx")
	if err := os.WriteFile(fakeBuildx, []byte(fakeBuildxScript), 0o700); err != nil {
		t.Fatal(err)
	}
	// Record packaged values.yaml into FAKE_PACKAGED_VALUES so we verify digest injection.
	helmWithValues := `#!/usr/bin/env bash
set -euo pipefail
sub="$1"
printf 'helm:%s\n' "$sub" >> "${FAKE_CALLS_LOG}"
case "$sub" in
    package)
        ver="$(awk '/^version:/ {print $2}' "$4/Chart.yaml")"
        cp "$4/values.yaml" "${FAKE_PACKAGED_VALUES}"
        mkdir -p "$3"
        : > "$3/$4-${ver}.tgz"
        ;;
    push)
        printf 'Pushed: %s\nDigest: %s\n' "$3" "${FAKE_BUILT_DIGEST}"
        ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "helm"), []byte(helmWithValues), 0o700); err != nil {
		t.Fatal(err)
	}
	builtDigest := "sha256:" + strings.Repeat("d", 64)

	setupWork := func(t *testing.T) (string, string, string) {
		t.Helper()
		work := t.TempDir()
		chartDir := filepath.Join(work, "helm", "kubocd-ctrl")
		if err := os.MkdirAll(chartDir, 0o755); err != nil {
			t.Fatal(err)
		}
		valuesYAML := "image:\n  repository:\n  tag:\n  digest: \"\"\n  pullPolicy: IfNotPresent\n"
		if err := os.WriteFile(filepath.Join(chartDir, "values.yaml"), []byte(valuesYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		return work, filepath.Join(work, "calls.log"), filepath.Join(work, "packaged-values.yaml")
	}

	runMake := func(work, callsLog, packagedValues string, extraArgs ...string) (string, error) {
		args := append([]string{"-f", makefilePath}, extraArgs...)
		cmd := exec.Command("make", args...)
		cmd.Dir = work
		cmd.Env = testEnv(
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"FAKE_CALLS_LOG="+callsLog,
			"FAKE_BUILT_DIGEST="+builtDigest,
			"FAKE_PACKAGED_VALUES="+packagedValues,
		)
		out, runErr := cmd.CombinedOutput()
		return string(out), runErr
	}

	t.Run("valid_metadata_pins_image_digest", func(t *testing.T) {
		work, callsLog, packagedValues := setupWork(t)
		if out, err := runMake(work, callsLog, packagedValues,
			"docker-buildx", "REGISTRY=registry.test/kubocd", "BUILDX="+fakeBuildx); err != nil {
			t.Fatalf("docker-buildx failed: %v\n%s", err, out)
		}
		if out, err := runMake(work, callsLog, packagedValues,
			"chart-ctrl", "REGISTRY=registry.test/kubocd", "REQUIRE_IMAGE_DIGEST=true"); err != nil {
			t.Fatalf("chart-ctrl failed: %v\n%s", err, out)
		}
		gotValues, err := os.ReadFile(packagedValues)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(gotValues), `digest: "`+builtDigest+`"`) {
			t.Fatalf("packaged values.yaml missing pinned digest:\n%s", gotValues)
		}
	})

	t.Run("mismatched_registry_metadata_fails_fast", func(t *testing.T) {
		work, callsLog, packagedValues := setupWork(t)
		if out, err := runMake(work, callsLog, packagedValues,
			"docker-buildx", "REGISTRY=registry.test/kubocd", "BUILDX="+fakeBuildx); err != nil {
			t.Fatalf("docker-buildx failed: %v\n%s", err, out)
		}
		if out, err := runMake(work, callsLog, packagedValues, "chart-ctrl", "REGISTRY=other.registry/kubocd"); err == nil {
			t.Fatalf("expected metadata mismatch to fail fast, got success:\n%s", out)
		}
	})

	t.Run("require_image_digest_fails_without_digest_file", func(t *testing.T) {
		work, callsLog, packagedValues := setupWork(t)
		if out, err := runMake(work, callsLog, packagedValues,
			"chart-ctrl", "REGISTRY=registry.test/kubocd", "REQUIRE_IMAGE_DIGEST=true"); err == nil {
			t.Fatalf("expected REQUIRE_IMAGE_DIGEST=true without tmp/image.digest to fail fast:\n%s", out)
		}
	})
}

func TestHeadGuardSkipsStalePublicSnapshotBeforeTagMutation(t *testing.T) {
	needs(t, "bash", "git")
	_, job := buildArtifactWorkflow(t)
	idx := slices.IndexFunc(job.Steps, func(s workflowStep) bool { return s.ID == "head_guard" })
	if idx < 0 {
		t.Fatal("head_guard step not found")
	}
	script := filepath.Join(t.TempDir(), "head-guard.sh")
	if err := os.WriteFile(script, []byte("#!/usr/bin/env bash\n"+job.Steps[idx].Run), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		appVersion string
		sameSHA    bool
		wantOut    string
	}{
		{"stale_snapshot_skips", "v0.6.0-snapshot", false, "stale_public_snapshot=true\n"},
		{"fresh_snapshot_proceeds", "v0.6.0-snapshot", true, "stale_public_snapshot=false\n"},
		{"final_mismatch_defers_to_slsa_guard", "v0.6.0", false, "stale_public_snapshot=false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos := newGitRepos(t)
			head := repos.git(repos.clone, "rev-parse", "HEAD")
			makefile := filepath.Join(repos.clone, "Makefile")
			if err := os.WriteFile(makefile, []byte("APP_VERSION ?= "+tc.appVersion+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ghSHA := head
			if !tc.sameSHA {
				ghSHA = strings.Repeat("9", 40)
			}
			outFile := filepath.Join(t.TempDir(), "github_output")
			env := append(repos.env, "GITHUB_SHA="+ghSHA, "GITHUB_OUTPUT="+outFile)
			if _, stderr, err := run(t, repos.clone, env, script); err != nil {
				t.Fatalf("head_guard script failed: %v\n%s", err, stderr)
			}
			got, err := os.ReadFile(outFile)
			if err != nil || string(got) != tc.wantOut {
				t.Fatalf("GITHUB_OUTPUT = %q (err=%v), want %q", got, err, tc.wantOut)
			}
		})
	}
}
