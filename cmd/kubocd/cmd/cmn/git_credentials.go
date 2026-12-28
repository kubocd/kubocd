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
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"kubocd/internal/kubopackage"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

const (
	gitHTTP              = "http"
	gitHTTPS             = "https"
	gitCredentialsTLS    = "Git credentials require HTTPS"
	gitCredentialsOrigin = "Git credentials cannot be sent to a different origin"
	gitDowngrade         = "Git HTTPS-to-HTTP redirect is not allowed"
	gitCloneTimeout      = 5 * time.Minute
	maxGitResponseBytes  = 256 << 20 // 256 MiB
)

// StripURLCredentials removes embedded credentials from rawURL. For ssh:// URLs,
// a non-secret login username (such as git@) is preserved while any password is removed.
func StripURLCredentials(rawURL string) string {
	if rawURL == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err == nil && u.Scheme != "" {
		if u.User != nil {
			if strings.EqualFold(u.Scheme, "ssh") {
				if username := u.User.Username(); username != "" {
					u.User = url.User(username)
				} else {
					u.User = nil
				}
			} else {
				u.User = nil
			}
			return u.String()
		}
		// Detect malformed userinfo containing unencoded '?' or '#' before '@' (e.g. https://token#sec@host/path).
		if u.Path == "" && (strings.Contains(u.RawQuery, "@") || strings.Contains(u.Fragment, "@")) {
			if schemeIdx := strings.Index(rawURL, "://"); schemeIdx >= 0 {
				rest := rawURL[schemeIdx+3:]
				if atIdx := strings.LastIndex(rest, "@"); atIdx >= 0 {
					return rawURL[:schemeIdx+3] + rest[atIdx+1:]
				}
			}
		}
		return rawURL
	}
	// Fallback for malformed URLs carrying scheme://userinfo@host (including unencoded '?', '#', or '/' in userinfo).
	if schemeIdx := strings.Index(rawURL, "://"); schemeIdx >= 0 {
		rest := rawURL[schemeIdx+3:]
		if atIdx := strings.LastIndex(rest, "@"); atIdx >= 0 {
			return rawURL[:schemeIdx+3] + rest[atIdx+1:]
		}
	}
	return rawURL
}

func stripURLCredentialsAndQuery(rawURL string) string {
	stripped := StripURLCredentials(rawURL)
	if u, err := url.Parse(stripped); err == nil && u.Scheme != "" {
		u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
		return u.String()
	}
	if idx := strings.IndexAny(stripped, "?#"); idx >= 0 {
		return stripped[:idx]
	}
	return stripped
}

// SanitizePackageURLCredentials removes embedded URL userinfo, query parameters, and fragments
// from all Git and HelmRepository module sources before persisting package manifests into OCI artifacts.
func SanitizePackageURLCredentials(pck *kubopackage.Package) {
	if pck == nil {
		return
	}
	for _, module := range pck.Modules {
		if module == nil {
			continue
		}
		if module.Source.Git != nil {
			module.Source.Git.Url = stripURLCredentialsAndQuery(module.Source.Git.Url)
		}
		if module.Source.HelmRepository != nil {
			module.Source.HelmRepository.Url = stripURLCredentialsAndQuery(module.Source.HelmRepository.Url)
		}
	}
}

// InstallProtocol mutates an unlocked process-global map. Every CLI go-git clone,
// including native SSH/file clones, must share this lock while reading that map.
var gitCloneMutex sync.Mutex

var gitEscapedByte = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

var gitDiagnosticAuthority = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^/?#\r\n<>]*`)

var gitDiagnosticURL = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"<>]+`)

type gitOrigin struct {
	scheme, host string
	port         int
}
type gitCredentialPolicy struct {
	origin        gitOrigin
	token         string
	authenticated bool
	secrets       []string
}

func asciiGitHostname(host string) bool {
	for i := 0; i < len(host); i++ {
		if host[i] >= 128 {
			return false
		}
	}
	return true
}

func validGitHostname(host string) bool {
	if !asciiGitHostname(host) || len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.ToLower(host), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			letter := c >= 'a' && c <= 'z'
			digit := c >= '0' && c <= '9'
			if !letter && !digit && c != '-' {
				return false
			}
		}
	}
	return true
}

func gitPort(raw string) (int, error) {
	if raw == "" {
		return 0, errors.New("invalid port")
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, errors.New("invalid port")
		}
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		return 0, errors.New("invalid port")
	}
	return port, nil
}

func gitTokenHosts(value string) (map[gitOrigin]bool, error) {
	if strings.TrimSpace(value) == "" {
		value = "github.com"
	}
	hosts := make(map[gitOrigin]bool)
	for index, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		host, rawPort, hasPort := strings.Cut(entry, ":")
		port := 443
		var err error
		if hasPort {
			port, err = gitPort(rawPort)
		}
		if err != nil || !validGitHostname(host) {
			return nil, fmt.Errorf(
				"invalid KCD_GIT_TOKEN_HOSTS entry %d: expected a hostname with an optional port from 1 to 65535 "+
					"(no scheme, path, userinfo, wildcard, or IPv6 literal)",
				index+1,
			)
		}
		hosts[gitOrigin{scheme: gitHTTPS, host: strings.ToLower(host), port: port}] = true
	}
	return hosts, nil
}

func gitURLOrigin(u *url.URL) (gitOrigin, error) {
	invalid := errors.New("invalid Git URL")
	scheme := strings.ToLower(u.Scheme)
	if (scheme != gitHTTPS && scheme != gitHTTP) || u.Opaque != "" || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return gitOrigin{}, invalid
	}
	if !asciiGitHostname(u.Hostname()) {
		return gitOrigin{}, invalid
	}
	host := strings.ToLower(u.Hostname())
	if address, err := netip.ParseAddr(host); err == nil {
		host = address.String()
	} else if !validGitHostname(host) {
		return gitOrigin{}, invalid
	}
	port := 443
	if scheme == gitHTTP {
		port = 80
	}
	if raw := u.Port(); raw != "" {
		var err error
		port, err = gitPort(raw)
		if err != nil {
			return gitOrigin{}, invalid
		}
	}
	return gitOrigin{scheme: scheme, host: host, port: port}, nil
}

var trivialGitUsernames = map[string]bool{
	"anonymous":      true,
	"git":            true,
	"nobody":         true,
	"oauth2":         true,
	"user":           true,
	"x-access-token": true,
	"x-oauth-basic":  true,
}

func extractURLUserSecrets(u *url.URL) []string {
	if u == nil || u.User == nil {
		return nil
	}
	username := u.User.Username()
	password, _ := u.User.Password()
	secrets := []string{
		password,
		base64.StdEncoding.EncodeToString([]byte(username + ":" + password)),
	}
	// Passwordless HTTP(S) URLs (including https://<token>:@host/repo.git) and classic
	// placeholder passwords (https://<token>:x-oauth-basic@host/repo.git) carry the PAT in username.
	if (password == "" || trivialGitUsernames[strings.ToLower(password)]) && !strings.EqualFold(u.Scheme, "ssh") &&
		len(username) >= 4 && !trivialGitUsernames[strings.ToLower(username)] {
		secrets = append(secrets, username)
	}
	return secrets
}

func newGitCredentialPolicy(rawURL string) (*gitCredentialPolicy, error) {
	hosts, err := gitTokenHosts(os.Getenv("KCD_GIT_TOKEN_HOSTS"))
	if err != nil {
		return nil, err
	}
	token := os.Getenv("GITHUB_TOKEN")
	policy := &gitCredentialPolicy{secrets: []string{token}}
	u, err := url.Parse(rawURL)
	if err == nil && u.User != nil {
		policy.secrets = append(policy.secrets, extractURLUserSecrets(u)...)
	}
	lowerURL := strings.ToLower(rawURL)
	if !strings.HasPrefix(lowerURL, gitHTTPS+"://") && !strings.HasPrefix(lowerURL, gitHTTP+"://") {
		return policy, nil
	}
	if err != nil {
		return nil, errors.New("invalid Git URL")
	}
	origin, err := gitURLOrigin(u)
	if err != nil {
		return nil, err
	}
	policy.origin = origin
	if u.User != nil {
		if origin.scheme != gitHTTPS {
			return nil, errors.New(gitCredentialsTLS) //nolint:staticcheck // Git is a proper noun.
		}

		policy.authenticated = true
	}
	if origin.scheme == gitHTTPS && hosts[origin] && token != "" {
		policy.token = token
		policy.authenticated = true
	}
	policy.secrets = append(policy.secrets, base64.StdEncoding.EncodeToString([]byte("git:"+token)))
	return policy, nil
}

type gitCredentialTransport struct {
	policy *gitCredentialPolicy
	base   http.RoundTripper
}

func gitRequestHasCredentials(req *http.Request) bool {
	if req.URL.User != nil {
		return true
	}
	for _, value := range req.Header.Values("Authorization") {
		if value != "" {
			return true
		}
	}
	return false
}

func refuseGitRequest(req *http.Request, message string) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, errors.New(message)
}

func (t *gitCredentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, err := gitURLOrigin(req.URL); err != nil {
		return refuseGitRequest(req, err.Error())
	}
	if gitRequestHasCredentials(req) {
		if !strings.EqualFold(req.URL.Scheme, gitHTTPS) {
			return refuseGitRequest(req, gitCredentialsTLS)
		}
		origin, err := gitURLOrigin(req.URL)
		if err != nil || origin != t.policy.origin {
			return refuseGitRequest(req, gitCredentialsOrigin)
		}
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	resp.Body = &limitedReadCloser{
		body: resp.Body,
		left: maxGitResponseBytes,
	}
	return resp, nil
}

type limitedReadCloser struct {
	body io.ReadCloser
	left int64
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	if l.left <= 0 {
		var probe [1]byte
		n, err := l.body.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("git response exceeds %d bytes", maxGitResponseBytes)
		}
		return 0, err
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.body.Read(p)
	l.left -= int64(n)
	return n, err
}

func (l *limitedReadCloser) Close() error {
	return l.body.Close()
}

func (p *gitCredentialPolicy) checkRedirect(req *http.Request, via []*http.Request) error {
	if _, err := gitURLOrigin(req.URL); err != nil {
		return err
	}
	if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, gitHTTPS) &&
		strings.EqualFold(req.URL.Scheme, gitHTTP) {
		return errors.New(gitDowngrade) //nolint:staticcheck // Git is a proper noun.
	}
	if p.authenticated {
		origin, err := gitURLOrigin(req.URL)
		if err != nil || origin != p.origin {
			return errors.New(gitCredentialsOrigin) //nolint:staticcheck // Git is a proper noun.
		}
	}
	if len(via) >= 10 {
		return errors.New("http redirect: too many redirects")
	}
	return nil
}

func cloneGitWithCredentials(
	location string,
	options *git.CloneOptions,
	policy *gitCredentialPolicy,
	base http.RoundTripper,
) error {
	gitCloneMutex.Lock()
	defer gitCloneMutex.Unlock()
	if policy.token != "" {
		options.Auth = &githttp.BasicAuth{Username: "git", Password: policy.token}
	}
	if policy.origin.scheme != "" {
		if base == nil {
			base = http.DefaultTransport
		}
		client := &http.Client{
			Transport:     &gitCredentialTransport{policy: policy, base: base},
			CheckRedirect: policy.checkRedirect,
			Timeout:       gitCloneTimeout,
		}
		previousHTTP, previousHTTPS := gitclient.Protocols[gitHTTP], gitclient.Protocols[gitHTTPS]
		defer func() {
			gitclient.InstallProtocol(gitHTTP, previousHTTP)
			gitclient.InstallProtocol(gitHTTPS, previousHTTPS)
		}()
		transport := githttp.NewClient(client)
		gitclient.InstallProtocol(gitHTTP, transport)
		gitclient.InstallProtocol(gitHTTPS, transport)
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitCloneTimeout)
	defer cancel()
	_, err := git.PlainCloneContext(ctx, location, false, options)
	if err != nil {
		// Do not retain an unsafe library error through Unwrap, including net/url errors.
		return errors.New(policy.redact(err.Error()))
	}
	return nil
}

func (p *gitCredentialPolicy) redact(text string) string {
	secrets := append([]string(nil), p.secrets...)
	malformed := false
	text = gitDiagnosticURL.ReplaceAllStringFunc(text, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			malformed = true
			return raw
		}
		if u.User != nil {
			secrets = append(secrets, extractURLUserSecrets(u)...)
			u.User = nil
		}
		return u.String()
	})
	if malformed || unresolvedGitUserinfo(text) {
		return "Git clone failed"
	}
	variants := make([]string, 0, len(secrets)*3)
	for _, secret := range secrets {
		if secret != "" {
			quoted := strconv.Quote(secret)
			encoded, _ := json.Marshal(secret)
			variants = append(
				variants,
				quoted, quoted[1:len(quoted)-1],
				string(encoded), string(encoded[1:len(encoded)-1]),
				secret,
				url.QueryEscape(secret),
				url.PathEscape(secret),
				url.UserPassword("", secret).String()[1:],
			)
		}
	}
	for _, encoded := range append([]string(nil), variants...) {
		variants = append(variants, gitEscapedByte.ReplaceAllStringFunc(encoded, strings.ToLower))
	}
	sort.Slice(variants, func(i, j int) bool { return len(variants[i]) > len(variants[j]) })
	for _, secret := range variants {
		text = strings.ReplaceAll(text, secret, "[redacted]")
	}
	return text
}

func unresolvedGitUserinfo(text string) bool {
	for _, raw := range gitDiagnosticAuthority.FindAllString(text, -1) {
		_, authority, _ := strings.Cut(raw, "://")
		fields := strings.Fields(authority)
		for index, field := range fields {
			before, _, hasAt := strings.Cut(field, "@")
			// A split user:password@authority may follow whitespace in a malformed URL.
			if hasAt && (index == 0 || strings.Contains(before, ":")) {
				return true
			}
		}
	}
	return false
}
