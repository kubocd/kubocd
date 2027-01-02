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

//nolint:goconst // Keep table inputs and expected diagnostics together.
package cmn

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
)

func TestGitMalformedURLDiagnosticsAreRedacted(t *testing.T) {
	for _, secret := range []string{"sec<ret", "sec>ret"} {
		t.Run(secret, func(t *testing.T) {
			installGitRecorder(t, http.NotFoundHandler())
			target := "ssh://alice:" + secret + "@git.test/repo"
			previous := gitclient.Protocols["ssh"]
			t.Cleanup(func() { gitclient.InstallProtocol("ssh", previous) })
			gitclient.InstallProtocol("ssh", &gitAuthRecorder{err: errors.New("native failure: " + target)})
			out, err := gitCaptureClone(t, target, SourceOptions{})
			if err == nil {
				t.Fatal("expected malformed clone to fail")
			}
			assertGitRedacted(t, out, err, []string{secret, "alice:"})
			if !strings.Contains(out, "Git clone failed") || !strings.Contains(err.Error(), "Git clone failed") {
				t.Errorf("malformed URL did not suppress the diagnostic: stdout=%q error=%v", out, err)
			}
		})
	}
}

func TestGitUnicodeOriginsAreRefused(t *testing.T) {
	for _, token := range []string{"", gitTestToken} {
		for _, scheme := range []string{"http", "https"} {
			t.Run(fmt.Sprintf("initial/%s/token=%t", scheme, token != ""), func(t *testing.T) {
				recorder := installGitRecorder(t, http.NotFoundHandler())
				t.Setenv("GITHUB_TOKEN", token)
				t.Setenv("KCD_GIT_TOKEN_HOSTS", "git.test")
				err := credentialClone(t, scheme+"://gİt.test/repo.git")
				if err == nil || !strings.Contains(err.Error(), "invalid Git URL") {
					t.Errorf("non-ASCII URL not refused: %v", err)
				}
				if len(recorder.snapshot()) != 0 {
					t.Error("non-ASCII initial URL reached transport")
				}
			})
		}
		t.Run(fmt.Sprintf("redirect/token=%t", token != ""), func(t *testing.T) {
			recorder := installGitRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host == "git.test" {
					http.Redirect(w, r, "https://gİt.test/repo.git/info/refs", http.StatusFound)
					return
				}
				http.NotFound(w, r)
			}))
			t.Setenv("GITHUB_TOKEN", token)
			t.Setenv("KCD_GIT_TOKEN_HOSTS", "git.test")
			err := credentialClone(t, "https://git.test/repo.git")
			if err == nil || !strings.Contains(err.Error(), "invalid Git URL") {
				t.Errorf("non-ASCII redirect not refused: %v", err)
			}
			if len(recorder.snapshot()) != 1 {
				t.Errorf("non-ASCII redirect reached transport: %+v", recorder.snapshot())
			}
		})
	}
	t.Run("allowlist", func(t *testing.T) {
		recorder := installGitRecorder(t, http.NotFoundHandler())
		t.Setenv("KCD_GIT_TOKEN_HOSTS", "gİt.test")
		err := credentialClone(t, "https://git.test/repo.git")
		if err == nil || !strings.Contains(err.Error(), "invalid KCD_GIT_TOKEN_HOSTS") {
			t.Errorf("non-ASCII list accepted: %v", err)
		}
		if len(recorder.snapshot()) != 0 {
			t.Error("invalid list reached transport")
		}
	})
	t.Run("punycode", func(t *testing.T) {
		recorder := installGitRecorder(t, http.NotFoundHandler())
		t.Setenv("KCD_GIT_TOKEN_HOSTS", "xn--git-9dc.test")
		_ = credentialClone(t, "https://xn--git-9dc.test/repo.git")
		records := recorder.snapshot()
		if len(records) != 1 || records[0].auth != gitTestBasic("git", gitTestToken) {
			t.Errorf("punycode scope broken: %+v", records)
		}
	})
}

func TestGitQuotedSecretsAreRedacted(t *testing.T) {
	secret := `pa"ss\word<end>`
	jsonSecret, err := json.Marshal(secret)
	if err != nil {
		t.Fatal(err)
	}
	quoted := strconv.Quote(secret)
	for _, body := range []string{`{"error":` + string(jsonSecret) + `}`, "password = " + quoted} {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			t.Run(fmt.Sprintf("status=%d/body=%s", status, body), func(t *testing.T) {
				installGitRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, body, status)
				}))
				t.Setenv("GITHUB_TOKEN", "")
				out, err := gitCaptureClone(t, "https://"+url.UserPassword("u", secret).String()+"@git.test/repo.git",
					SourceOptions{})
				if err == nil {
					t.Fatal("expected authentication failure")
				}
				secrets := []string{secret, quoted, quoted[1 : len(quoted)-1], string(jsonSecret),
					string(jsonSecret[1 : len(jsonSecret)-1])}
				assertGitRedacted(t, out, err, secrets)
				for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(cause) {
					assertGitRedacted(t, "", cause, secrets)
				}
			})
		}
	}
}

func TestGitSafeAtSignsRemainReadable(t *testing.T) {
	t.Run("pathAndQuery", func(t *testing.T) {
		installGitRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "fixture failure", 500)
		}))
		target := "https://git.test/team@work/repo.git"
		out, err := gitCaptureClone(t, target, SourceOptions{})
		if !strings.Contains(out, target) {
			t.Errorf("safe URL lost: %s", out)
		}
		if err == nil || !strings.Contains(err.Error(), "team@work") || !strings.Contains(err.Error(), "500") {
			t.Errorf("safe error lost: %v", err)
		}
	})
	t.Run("query", func(t *testing.T) {
		installGitBase(t, gitRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("failure at https://git.test/repo.git?owner=dev@work")
		}))
		_, err := gitCaptureClone(t, "https://git.test/repo.git", SourceOptions{})
		if err == nil || !strings.Contains(err.Error(), "failure at https://git.test/repo.git") {
			t.Errorf("safe host/path lost on query with @: %v", err)
		}
		if strings.Contains(err.Error(), "owner=dev@work") {
			t.Errorf("query string must be stripped from git diagnostics: %v", err)
		}
	})
	t.Run("emailInProse", func(t *testing.T) {
		installGitBase(t, gitRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("failure at https://git.test contact support@example.test")
		}))
		_, err := gitCaptureClone(t, "https://git.test/repo.git", SourceOptions{})
		if err == nil || !strings.Contains(err.Error(), "contact support@example.test") {
			t.Errorf("prose email lost: %v", err)
		}
	})
}

func TestGitShortHostSSHAtInPathAndHTTPQueryTokenGates(t *testing.T) {
	const sshShortHostAtPath = "ssh://git@gitlab/org/repo@v1.git"
	if got := StripURLCredentials(sshShortHostAtPath); got != sshShortHostAtPath {
		t.Fatalf("StripURLCredentials(%q) = %q, want preserved", sshShortHostAtPath, got)
	}
	if _, err := newGitCredentialPolicy(sshShortHostAtPath); err != nil {
		t.Fatalf("newGitCredentialPolicy(%q) failed: %v", sshShortHostAtPath, err)
	}

	// Plain-HTTP Git URL with query token is rejected before hitting the network.
	if _, err := newGitCredentialPolicy("http://git.test/org/repo.git?token=SECRET_Q_TOKEN"); err == nil ||
		!strings.Contains(err.Error(), gitCredentialsTLS) {
		t.Fatalf("expected gitCredentialsTLS on plain-HTTP Git query token, got %v", err)
	}

	// HTTPS Git URL with query token marks policy authenticated, blocks cross-origin redirects,
	// and scrubs query secret values even when echoed outside the URL in diagnostics.
	httpsPolicy, err := newGitCredentialPolicy("https://git.test/org/repo.git?token=SECRET_Q_TOKEN")
	if err != nil || !httpsPolicy.authenticated {
		t.Fatalf("expected authenticated HTTPS query-token policy, got (%+v, %v)", httpsPolicy, err)
	}
	reqCross, err := http.NewRequest(http.MethodGet, "https://evil.test/org/repo.git/info/refs", nil)
	if err != nil {
		t.Fatal(err)
	}
	reqOrigin, err := http.NewRequest(http.MethodGet, "https://git.test/org/repo.git/info/refs", nil)
	if err != nil {
		t.Fatal(err)
	}
	if rerr := httpsPolicy.checkRedirect(reqCross, []*http.Request{reqOrigin}); rerr == nil ||
		!strings.Contains(rerr.Error(), gitCredentialsOrigin) {
		t.Fatalf("expected cross-origin redirect refusal on HTTPS query-token clone, got %v", rerr)
	}
	redacted := httpsPolicy.redact(
		"server rejected token SECRET_Q_TOKEN on https://cdn.test/x?sig=DYN_SIG_999 (DYN_SIG_999)",
	)
	if strings.Contains(redacted, "SECRET_Q_TOKEN") || strings.Contains(redacted, "DYN_SIG_999") {
		t.Fatalf("query secret leaked in redacted diagnostic: %q", redacted)
	}

	// Malformed non-HTTP(S) userinfo (e.g. unencoded '#' in SSH token before '@') is rejected and scrubbed,
	// whereas local file:/// paths containing '@' in directory names remain intact.
	for _, badSSH := range []string{
		"ssh://s3cr3tToken#pass@git.test/repo.git",
		"ssh://tok@en#sec@git.test/repo.git",
		"ssh://tok@en/pass@git.test/repo.git",
		"ssh://tok@en/pass@gitlab/org/repo.git",
		"ssh://tok@en/pass@git.test/repo%25name.git",
		"ssh://tok@en/pass@github.com:org/repo.git",
		"ssh://tok@en/pass@git.test/",
		"ssh://tok@en/pass@git.test:22",
		"ssh://tok@en/pass@10.0.0.1",
		"ssh://git@en/pass@git.test./repo.git",
		"ssh://tok@en/pass@git.test.",
		"ssh://git@en/pass@git.test",
	} {
		if _, err := newGitCredentialPolicy(badSSH); err == nil {
			t.Fatalf("expected malformed SSH userinfo %q to be rejected", badSSH)
		}
		stripped := StripURLCredentials(badSSH)
		if strings.Contains(stripped, "s3cr3tToken") ||
			strings.Contains(stripped, "tok") ||
			strings.Contains(stripped, "pass") ||
			strings.Contains(stripped, "sec") {
			t.Fatalf("StripURLCredentials(%q) leaked malformed secret: %q", badSSH, stripped)
		}
	}
	for _, goodSSH := range []string{
		sshShortHostAtPath,
		"ssh://git@gitlab/team@work/repo.git",
		"ssh://git@gitlab/org/app@v1.0/repo.git",
		"ssh://git@gitlab/org/chart@1.2.3/repo.git",
	} {
		if got := StripURLCredentials(goodSSH); got != goodSSH {
			t.Fatalf("StripURLCredentials(%q) = %q, want preserved", goodSSH, got)
		}
		p, err := newGitCredentialPolicy(goodSSH)
		if err != nil {
			t.Fatalf("newGitCredentialPolicy(%q) failed: %v", goodSSH, err)
		}
		wantRedacted := strings.Replace(goodSSH, "ssh://git@", "ssh://", 1)
		for _, tmplFmt := range []string{
			"Cloning %s",
			"fatal: repository '%s' not found",
			"clone failed (%s)",
			"%s: permission denied",
		} {
			inMsg := fmt.Sprintf(tmplFmt, goodSSH)
			wantMsg := fmt.Sprintf(tmplFmt, wantRedacted)
			if gotRedacted := p.redact(inMsg); gotRedacted != wantMsg {
				t.Fatalf("policy.redact(%q) = %q, want %q", inMsg, gotRedacted, wantMsg)
			}
		}
	}
	const localAtFile = "file:///tmp/repo@v1/demo.git"
	if got := StripURLCredentials(localAtFile); got != localAtFile {
		t.Fatalf("StripURLCredentials(%q) = %q, want preserved", localAtFile, got)
	}

	// PrintCLIError escapes ANSI/OSC/C1/BiDi terminal control sequences on stderr.
	origStderr := os.Stderr
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = wPipe
	PrintCLIError(&urlErrorStub{msg: "bad \x1b]52;c;ZWNobw==\x07 \u202e evil \x9b2J"})
	_ = wPipe.Close()
	os.Stderr = origStderr
	var buf [512]byte
	n, _ := rPipe.Read(buf[:])
	_ = rPipe.Close()
	gotStderr := string(buf[:n])
	if strings.ContainsRune(gotStderr, '\x1b') ||
		strings.ContainsRune(gotStderr, '\u202e') || strings.ContainsRune(gotStderr, '\x9b') {
		t.Fatalf("PrintCLIError leaked raw terminal/BiDi control runes: %q", gotStderr)
	}
}

type urlErrorStub struct{ msg string }

func (e *urlErrorStub) Error() string { return e.msg }

func TestGitSmartHTTPUploadPackPunctuatedDiagnostics(t *testing.T) {
	p, err := newGitCredentialPolicy("https://git.test/charts.git")
	if err != nil {
		t.Fatal(err)
	}
	for _, uploadDiag := range []string{
		"fatal: repository 'https://git.test/charts.git/info/refs?service=git-upload-pack' not found",
		"clone failed (https://git.test/charts.git/info/refs?service=git-upload-pack)",
		"https://git.test/charts.git/info/refs?service=git-upload-pack: 500",
	} {
		if got := p.redact(uploadDiag); got != uploadDiag {
			t.Fatalf("policy.redact(%q) = %q, want preserved Smart HTTP diagnostic", uploadDiag, got)
		}
	}
}
