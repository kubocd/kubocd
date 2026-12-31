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
	gitHTTP                = "http"
	gitHTTPS               = "https"
	gitCredentialsTLS      = "Git credentials require HTTPS"
	gitCredentialsOrigin   = "Git credentials cannot be sent to a different origin"
	gitDowngrade           = "Git HTTPS-to-HTTP redirect is not allowed"
	gitCloneTimeout        = 5 * time.Minute
	maxGitResponseBytes    = 256 << 20 // 256 MiB
	redactedURLPlaceholder = "<redacted-url>"
)

func hasMalformedAuthorityHost(u *url.URL) bool {
	if u == nil || u.Host == "" {
		return false
	}
	return strings.Contains(u.Host, ".") || u.Port() != "" || strings.Contains(u.Hostname(), ":")
}

func stripAtCandidate(
	prefix, rest string, requirePath bool, allow func(atIdx int, reparsed *url.URL) bool,
) (string, bool) {
	for idx := len(rest); idx > 0; {
		atIdx := strings.LastIndex(rest[:idx], "@")
		if atIdx < 0 {
			break
		}
		candidate := prefix + rest[atIdx+1:]
		if reparsed, err := url.Parse(candidate); err == nil && reparsed.Host != "" && reparsed.User == nil &&
			!strings.Contains(reparsed.Path, "@") {
			if (!requirePath || reparsed.Path != "") && allow(atIdx, reparsed) {
				return candidate, true
			}
		}
		idx = atIdx
	}
	return "", false
}

func stripAtFallback(prefix, rest string) string {
	if atIdx := strings.LastIndex(rest, "@"); atIdx >= 0 {
		return prefix + rest[atIdx+1:]
	}
	return prefix + rest
}

func isBenignEmptyPathQueryAt(u *url.URL, rest string, qIdx, atIdx int, reparsed *url.URL) bool {
	if !strings.Contains(u.Hostname(), ".") || u.Port() != "" {
		return false
	}
	queryBeforeAt := rest[qIdx+1 : atIdx]
	return strings.Contains(queryBeforeAt, "=") &&
		!strings.ContainsAny(queryBeforeAt, "@/?#") &&
		reparsed.Path == "" && reparsed.RawQuery == "" && !reparsed.ForceQuery &&
		reparsed.Fragment == "" && reparsed.RawFragment == "" &&
		!hasMalformedAuthorityHost(reparsed)
}

// stripMalformedUserinfo detects scheme://userinfo@host URLs whose userinfo contains
// unencoded '/', '?', '#', or '@' characters that caused url.Parse to succeed while
// leaving credential material outside u.User.
// Real dotted hostnames with a non-empty path are never rewritten.
func stripMalformedUserinfo(rawURL string, u *url.URL, hadUser bool) (string, bool) {
	if u != nil && strings.EqualFold(u.Scheme, "file") {
		return rawURL, false
	}
	schemeIdx := strings.Index(rawURL, "://")
	if schemeIdx < 0 {
		return rawURL, false
	}
	prefix := rawURL[:schemeIdx+3]
	rest := rawURL[schemeIdx+3:]
	if !strings.Contains(rest, "@") {
		return rawURL, false
	}

	// Case 1: empty path with '@' in fragment -> always malformed userinfo (with raw fallback).
	if u.Path == "" && strings.Contains(u.Fragment, "@") {
		if stripped, ok := stripAtCandidate(prefix, rest, false, func(int, *url.URL) bool { return true }); ok {
			return stripped, true
		}
		return stripAtFallback(prefix, rest), true
	}

	// Case 2: empty path with '@' in query -> strip unless strictly benign dotted-host ?k=v@word.
	if u.Path == "" && strings.Contains(u.RawQuery, "@") {
		qIdx := strings.IndexByte(rest, '?')
		if qIdx >= 0 {
			if stripped, ok := stripAtCandidate(prefix, rest, false, func(atIdx int, reparsed *url.URL) bool {
				return atIdx > qIdx && (hadUser || !isBenignEmptyPathQueryAt(u, rest, qIdx, atIdx, reparsed))
			}); ok {
				return stripped, true
			}
			lastAt := strings.LastIndex(rest, "@")
			if lastAt > qIdx {
				candidate := prefix + rest[lastAt+1:]
				reparsed, err := url.Parse(candidate)
				if err == nil && reparsed.Host != "" && reparsed.User == nil &&
					!hadUser && isBenignEmptyPathQueryAt(u, rest, qIdx, lastAt, reparsed) {
					return rawURL, false
				}
				return candidate, true
			}
		}
		return rawURL, false
	}

	// Case 3: non-empty path -> only strip when the parsed hostname is neither a dotted domain
	// nor a valid IP literal (e.g. "user", "token", "SECRET", "ss"). Legitimate dotted hosts
	// and IPv4/IPv6 literals are preserved intact.
	host := u.Hostname()
	if strings.Contains(host, ".") {
		return rawURL, false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return rawURL, false
	}
	if stripped, ok := stripAtCandidate(prefix, rest, true, func(int, *url.URL) bool { return true }); ok {
		return stripped, true
	}
	if stripped, ok := stripAtCandidate(prefix, rest, false, func(int, *url.URL) bool { return true }); ok {
		return stripped, true
	}
	return stripAtFallback(prefix, rest), true
}

const defaultGitSSHUser = "git"

func hasASCIILetterTLD(host string) bool {
	host = strings.TrimRight(host, ".")
	dotIdx := strings.LastIndexByte(host, '.')
	if dotIdx <= 0 || dotIdx == len(host)-1 {
		return false
	}
	tld := host[dotIdx+1:]
	for i := 0; i < len(tld); i++ {
		c := tld[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

func isBenignPasswordlessSSH(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "ssh") || u.User == nil {
		return false
	}
	if _, hasPass := u.User.Password(); hasPass {
		return false
	}
	if u.Path == "" || strings.Contains(u.RawQuery, "@") || strings.Contains(u.Fragment, "@") {
		return false
	}
	rawPath := u.EscapedPath()
	if !strings.Contains(rawPath, "@") {
		return true
	}
	host := u.Hostname()
	if strings.Contains(host, ".") {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	isDefaultGitUser := u.User.Username() == defaultGitSSHUser
	for idx := 0; idx < len(rawPath); idx++ {
		if rawPath[idx] != '@' {
			continue
		}
		afterAt := rawPath[idx+1:]
		candHost, _, hasSlash := strings.Cut(afterAt, "/")
		if strings.Contains(candHost, "@") {
			continue
		}
		if candHost == "" {
			if !isDefaultGitUser {
				return false
			}
			continue
		}
		reparsed, err := url.Parse("ssh://" + candHost)
		if err != nil || reparsed.Host == "" || reparsed.User != nil {
			return false
		}
		_, ipErr := netip.ParseAddr(reparsed.Hostname())
		isIP := ipErr == nil
		hasPort := reparsed.Port() != "" || strings.Contains(reparsed.Host, ":")
		candHostname := strings.TrimRight(reparsed.Hostname(), ".")
		isDomain := hasASCIILetterTLD(candHostname)
		if hasSlash {
			if !isDefaultGitUser || hasPort || isIP || isDomain {
				return false
			}
			continue
		}
		isDotGitLeaf := strings.HasSuffix(strings.ToLower(candHostname), ".git")
		if hasPort || isIP || (isDomain && (!isDefaultGitUser || !isDotGitLeaf)) {
			return false
		}
	}
	return true
}

// StripURLCredentials removes embedded credentials from rawURL. For ssh:// URLs,
// a non-secret login username (such as git@) is preserved while any password is removed.
// When secret userinfo is paired with another '@' that cannot be separated unambiguously
// from the host or path, it fails closed to "<redacted-url>".
func StripURLCredentials(rawURL string) string {
	if rawURL == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err == nil && u.Scheme != "" {
		if u.User != nil {
			_, hasPass := u.User.Password()
			isSSH := strings.EqualFold(u.Scheme, "ssh")
			benignPasswordlessSSH := isBenignPasswordlessSSH(u)
			hadSecretUserinfo := !benignPasswordlessSSH
			sshUser := ""
			if isSSH {
				sshUser = u.User.Username()
			}
			u.User = nil
			cleaned := u.String()
			if hadSecretUserinfo {
				if stripped, ok := stripMalformedUserinfo(cleaned, u, true); ok {
					cleaned = stripped
					if !hasPass {
						sshUser = ""
					}
				}
				if strings.Contains(cleaned, "@") {
					return redactedURLPlaceholder
				}
			}
			if sshUser != "" {
				if su, serr := url.Parse(cleaned); serr == nil && su.Scheme != "" && su.Host != "" {
					su.User = url.User(sshUser)
					return su.String()
				}
			}
			return cleaned
		}
		if cleaned, ok := stripMalformedUserinfo(rawURL, u, false); ok {
			if strings.Contains(cleaned, "@") {
				return redactedURLPlaceholder
			}
			return cleaned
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

func hasMalformedGitUserinfo(rawURL string, u *url.URL) bool {
	if u.User != nil {
		if isBenignPasswordlessSSH(u) {
			return false
		}
		uCopy := *u
		uCopy.User = nil
		remaining := uCopy.String()
		_, stillMalformed := stripMalformedUserinfo(remaining, &uCopy, true)
		return stillMalformed || strings.Contains(remaining, "@")
	}
	_, isMalformed := stripMalformedUserinfo(rawURL, u, false)
	return isMalformed
}

func stripURLCredentialsAndQuery(rawURL string) string {
	stripped := StripURLCredentials(rawURL)
	if stripped == redactedURLPlaceholder {
		return stripped
	}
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

var gitDiagnosticScheme = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://`)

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
	var secrets []string
	if password != "" && !trivialGitUsernames[strings.ToLower(password)] {
		secrets = append(secrets, password)
	}
	if username != "" || password != "" {
		secrets = append(secrets, base64.StdEncoding.EncodeToString([]byte(username+":"+password)))
	}
	// Passwordless HTTP(S) URLs (including https://<token>:@host/repo.git) and classic
	// placeholder passwords (https://<token>:x-oauth-basic@host/repo.git) carry the PAT in username.
	if (password == "" || trivialGitUsernames[strings.ToLower(password)]) && !strings.EqualFold(u.Scheme, "ssh") &&
		len(username) >= 4 && !trivialGitUsernames[strings.ToLower(username)] {
		secrets = append(secrets, username)
	}
	return secrets
}

func extractURLQuerySecrets(u *url.URL) []string {
	if u == nil || u.RawQuery == "" {
		return nil
	}
	var secrets []string
	for _, pair := range strings.Split(u.RawQuery, "&") {
		if pair == "" {
			continue
		}
		_, rawVal, hasEq := strings.Cut(pair, "=")
		if !hasEq {
			rawVal = pair
		}
		for _, candidate := range []string{rawVal} {
			if decoded, err := url.QueryUnescape(candidate); err == nil && decoded != candidate {
				if len(decoded) >= 4 && !trivialGitUsernames[strings.ToLower(decoded)] {
					secrets = append(secrets, decoded)
				}
			}
			if len(candidate) >= 4 && !trivialGitUsernames[strings.ToLower(candidate)] {
				secrets = append(secrets, candidate)
			}
		}
	}
	return secrets
}

func newGitCredentialPolicy(rawURL string) (*gitCredentialPolicy, error) {
	hosts, err := gitTokenHosts(os.Getenv("KCD_GIT_TOKEN_HOSTS"))
	if err != nil {
		return nil, err
	}
	token := os.Getenv("GITHUB_TOKEN")
	policy := &gitCredentialPolicy{}
	if token != "" {
		policy.secrets = append(policy.secrets, token)
	}
	u, err := url.Parse(rawURL)
	if err == nil {
		if u.User != nil {
			policy.secrets = append(policy.secrets, extractURLUserSecrets(u)...)
		}
		if u.RawQuery != "" {
			policy.secrets = append(policy.secrets, extractURLQuerySecrets(u)...)
		}
	}
	lowerURL := strings.ToLower(rawURL)
	if !strings.HasPrefix(lowerURL, gitHTTPS+"://") && !strings.HasPrefix(lowerURL, gitHTTP+"://") {
		if err == nil && hasMalformedGitUserinfo(rawURL, u) {
			return nil, errors.New("invalid Git URL")
		}
		return policy, nil
	}
	if err != nil || hasMalformedGitUserinfo(rawURL, u) {
		return nil, errors.New("invalid Git URL")
	}
	origin, err := gitURLOrigin(u)
	if err != nil {
		return nil, err
	}
	policy.origin = origin
	if u.User != nil || u.RawQuery != "" {
		if origin.scheme != gitHTTPS {
			return nil, errors.New(gitCredentialsTLS) //nolint:staticcheck // Git is a proper noun.
		}

		policy.authenticated = true
	}
	if origin.scheme == gitHTTPS && hosts[origin] && token != "" {
		policy.token = token
		policy.authenticated = true
	}
	if token != "" {
		policy.secrets = append(policy.secrets, base64.StdEncoding.EncodeToString([]byte("git:"+token)))
	}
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
	req.Header.Del("Referer")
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

const gitUploadPackQuery = "service=git-upload-pack"

func (p *gitCredentialPolicy) redact(text string) string {
	secrets := append([]string(nil), p.secrets...)
	malformed := false
	var verifiedCleanURLs map[string]bool
	text = gitDiagnosticURL.ReplaceAllStringFunc(text, func(raw string) string {
		if origU, origErr := url.Parse(raw); origErr == nil &&
			origU.RawQuery != "" && origU.RawQuery != gitUploadPackQuery {
			secrets = append(secrets, extractURLQuerySecrets(origU)...)
		}
		raw, suffix := splitDiagnosticURLTrailingPunct(raw)
		u, err := url.Parse(raw)
		if err != nil {
			malformed = true
			return raw + suffix
		}
		if u.User != nil {
			secrets = append(secrets, extractURLUserSecrets(u)...)
		}
		if u.RawQuery != "" && u.RawQuery != gitUploadPackQuery {
			secrets = append(secrets, extractURLQuerySecrets(u)...)
		}
		if hasMalformedGitUserinfo(raw, u) {
			malformed = true
			return raw + suffix
		}
		benignSSH := isBenignPasswordlessSSH(u)
		if u.User != nil {
			u.User = nil
		}
		// Strip query strings and fragments to prevent leaking URL query tokens,
		// preserving only the fixed Git Smart HTTP discovery query when present alone.
		if u.RawQuery != gitUploadPackQuery {
			u.RawQuery = ""
			u.ForceQuery = false
		}
		u.Fragment = ""
		u.RawFragment = ""
		sanitized := u.String()
		if benignSSH {
			if verifiedCleanURLs == nil {
				verifiedCleanURLs = make(map[string]bool, 1)
			}
			verifiedCleanURLs[sanitized] = true
		}
		return sanitized + suffix
	})
	if malformed || unresolvedGitUserinfo(text, verifiedCleanURLs) {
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

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func splitDiagnosticURLTrailingPunct(raw string) (trimmed, suffix string) {
	schemeIdx := strings.Index(raw, "://")
	if schemeIdx < 0 {
		return raw, ""
	}
	afterScheme := raw[schemeIdx+3:]
	slashIdx := strings.IndexByte(afterScheme, '/')
	if slashIdx < 0 {
		return raw, ""
	}
	cand := strings.TrimRight(raw, "'.,;:)")
	if len(cand) < schemeIdx+3+slashIdx+1 {
		return raw, ""
	}
	return cand, raw[len(cand):]
}

func countQuoteDelimiters(s string, closer byte) int {
	if closer != '\'' {
		return strings.Count(s, string(closer))
	}
	count := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '\'' {
			continue
		}
		if i > 0 && i+1 < len(s) && isASCIILetter(s[i-1]) && isASCIILetter(s[i+1]) {
			continue
		}
		count++
	}
	return count
}

func unresolvedGitUserinfo(text string, verifiedCleanURLs map[string]bool) bool {
	for _, match := range gitDiagnosticScheme.FindAllStringIndex(text, -1) {
		opener, closer := byte(0), byte(0)
		if match[0] > 0 {
			switch text[match[0]-1] {
			case '"':
				opener, closer = '"', '"'
			case '\'':
				opener, closer = '\'', '\''
			case '(':
				opener, closer = '(', ')'
			}
		}
		rest := text[match[0]:]
		if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
			rest = rest[:nl]
		}
		scheme, authority, _ := strings.Cut(rest, "://")
		fields := strings.Fields(authority)
		lastCloserIdx := -1
		if closer != 0 {
			for i := len(fields) - 1; i >= 0; i-- {
				if countQuoteDelimiters(fields[i], closer) > 0 {
					lastCloserIdx = i
					break
				}
			}
		}
		suspiciousFirst := false
		if len(fields) > 0 {
			first := fields[0]
			firstTrimmed := strings.TrimRight(first, `"'.,;:)`)
			firstHost, _, _ := strings.Cut(firstTrimmed, "/")
			firstHostOnly, _, hasColon := strings.Cut(firstHost, ":")
			suspiciousFirst = strings.ContainsAny(first, "<>") ||
				(opener == 0 && strings.ContainsAny(first, `")`)) ||
				(closer != 0 && lastCloserIdx < 0) ||
				!strings.Contains(firstHostOnly, ".") ||
				(hasColon && !strings.Contains(firstTrimmed, "/"))
		}
		for index, field := range fields {
			trimmed := strings.TrimRight(field, `"'.,;:)`)
			if hasUnresolvedGitAtField(index, scheme, trimmed, closer, lastCloserIdx, suspiciousFirst, verifiedCleanURLs) {
				return true
			}
			if closer != 0 && !suspiciousFirst && lastCloserIdx >= 0 && index >= lastCloserIdx {
				break
			}
		}
	}
	return false
}

func hasUnresolvedGitAtField(
	index int,
	scheme, trimmed string,
	closer byte,
	lastCloserIdx int,
	suspiciousFirst bool,
	verifiedCleanURLs map[string]bool,
) bool {
	before, after, hasAt := strings.Cut(trimmed, "@")
	if !hasAt {
		return false
	}
	if strings.ContainsAny(before, "<>") {
		return true
	}
	if index == 0 {
		candidate := scheme + "://" + trimmed
		if !strings.Contains(before, "/") {
			return true
		}
		return !verifiedCleanURLs[candidate] && StripURLCredentials(candidate) != candidate
	}
	return strings.Contains(before, ":") ||
		strings.ContainsAny(after, "/:") ||
		(closer != 0 && index <= lastCloserIdx) ||
		suspiciousFirst
}
