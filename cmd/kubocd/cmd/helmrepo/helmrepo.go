/*
Copyright 2025 Kubotal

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
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/archiveio"
	"kubocd/internal/misc"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	helmclient "github.com/mittwald/go-helm-client"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/downloader"
	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/registry"
	"helm.sh/helm/v4/pkg/repo/v1"
	"oras.land/oras-go/v2/registry/remote/auth"
	"sigs.k8s.io/yaml"
)

const (
	helmRepoTimeout          = 5 * time.Minute
	maxHelmRepoResponseBytes = 256 << 20 // 256 MiB
	schemeHTTP               = "http"
	schemeHTTPS              = "https"
)

var errInsecureHelmRepoCredentials = errors.New(
	"refusing to send helmRepository credentials over non-HTTPS URL, " +
		"use --allowInsecureCredentials to allow authentication over HTTP",
)

func hasAmbiguousAtOutsideUserinfo(u *url.URL) bool {
	if u == nil {
		return false
	}
	clone := *u
	clone.User = nil
	if !strings.Contains(clone.String(), "@") {
		return false
	}
	// Any '@' outside userinfo when userinfo is also present is ambiguous
	// (e.g. https://user:p@ss.word/w@charts.example.invalid/index.yaml).
	if u.User != nil {
		return true
	}
	// Allow '@' in the path of credential-free URLs whose host is a dotted domain or IP literal;
	// reject '@' in opaque data, host, query, fragment, or empty-path URLs.
	if u.Opaque != "" || u.Path == "" || strings.Contains(u.Host, "@") ||
		strings.Contains(u.RawQuery, "@") ||
		strings.Contains(u.Fragment, "@") || strings.Contains(u.RawFragment, "@") {
		return true
	}
	host := u.Hostname()
	if host == "" {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	return !strings.Contains(host, ".")
}

// hasInvalidAtInDownloadURL checks whether a download URL carries an invalid or
// ambiguous '@' outside userinfo. Credential-free download URLs (u.User == nil)
// may legitimately carry '@' in a non-empty path even on short dotless internal
// DNS service names (for example https://charts/packages/app@1.0.0/demo.tgz).
func hasInvalidAtInDownloadURL(u *url.URL) bool {
	if u == nil {
		return true
	}
	clone := *u
	clone.User = nil
	if !strings.Contains(clone.String(), "@") {
		return false
	}
	if u.User != nil {
		return true
	}
	if u.Opaque != "" || u.Path == "" || u.Hostname() == "" ||
		strings.Contains(u.Host, "@") ||
		strings.Contains(u.RawQuery, "@") ||
		strings.Contains(u.Fragment, "@") || strings.Contains(u.RawFragment, "@") {
		return true
	}
	return false
}

func requireHelmRepoCredentialTLS(u *url.URL, allowInsecure bool) error {
	if u == nil || (u.User == nil && u.RawQuery == "") {
		return nil
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != schemeHTTPS && (!allowInsecure || scheme != schemeHTTP) {
		return errInsecureHelmRepoCredentials
	}
	return nil
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || hasAmbiguousAtOutsideUserinfo(u) {
		return "<redacted-url>"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	out := u.String()
	if strings.Contains(out, "@") {
		return "<redacted-url>"
	}
	return out
}

type helmRepoCredentials struct {
	origin       *url.URL
	hasBasicAuth bool
	username     string
	password     string
	rawQuery     string
}

func sanitizeHelmRepoURL(raw string, allowInsecure bool) (string, *helmRepoCredentials, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" || hasAmbiguousAtOutsideUserinfo(u) {
		return "", nil, errors.New("invalid helmRepository URL")
	}
	u.Fragment, u.RawFragment = "", ""
	if u.User == nil && u.RawQuery == "" {
		u.ForceQuery = false
		return u.String(), nil, nil
	}
	if err := requireHelmRepoCredentialTLS(u, allowInsecure); err != nil {
		return "", nil, err
	}
	originURL := &url.URL{Scheme: u.Scheme, Host: u.Host}
	if !oci.SameOrigin(originURL, originURL) {
		return "", nil, errors.New("invalid helmRepository URL")
	}
	creds := &helmRepoCredentials{
		origin:       originURL,
		hasBasicAuth: u.User != nil,
		rawQuery:     u.RawQuery,
	}
	if u.User != nil {
		creds.username = u.User.Username()
		creds.password, _ = u.User.Password()
	}
	u.User, u.RawQuery, u.ForceQuery = nil, "", false
	return u.String(), creds, nil
}

type boundedHTTPGetter struct {
	timeout       time.Duration
	maxBytes      int64
	creds         *helmRepoCredentials
	allowInsecure bool
	transport     http.RoundTripper
}

func (g *boundedHTTPGetter) Get(href string, _ ...getter.Option) (*bytes.Buffer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), g.timeout)
	defer cancel()
	parsedHref, err := url.Parse(href)
	if err != nil || hasInvalidAtInDownloadURL(parsedHref) {
		return nil, errors.New("failed to prepare request for <redacted-url>")
	}
	if err := requireHelmRepoCredentialTLS(parsedHref, g.allowInsecure); err != nil {
		return nil, err
	}
	sameOrigin := g.creds != nil && oci.SameOrigin(parsedHref, g.creds.origin)
	if sameOrigin && g.creds.rawQuery != "" {
		if parsedHref.RawQuery == "" {
			parsedHref.RawQuery = g.creds.rawQuery
		} else {
			parsedHref.RawQuery = parsedHref.RawQuery + "&" + g.creds.rawQuery
		}
	}
	if err := requireHelmRepoCredentialTLS(parsedHref, g.allowInsecure); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedHref.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare request for %s", redactURL(href))
	}
	sentAuth := parsedHref.User != nil || parsedHref.RawQuery != ""
	if sameOrigin {
		if g.creds.hasBasicAuth {
			req.SetBasicAuth(g.creds.username, g.creds.password)
			sentAuth = true
		}
		if g.creds.rawQuery != "" {
			sentAuth = true
		}
	}
	client := &http.Client{
		Timeout:       g.timeout,
		Transport:     g.transport,
		CheckRedirect: g.redirectPolicy(sentAuth),
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errInsecureHelmRepoCredentials) {
			return nil, errInsecureHelmRepoCredentials
		}
		if hasAmbiguousAtOutsideUserinfo(parsedHref) {
			return nil, errors.New("failed to fetch <redacted-url>")
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, fmt.Errorf("failed to fetch %s: %w", redactURL(href), urlErr.Err)
		}
		return nil, fmt.Errorf("failed to fetch %s: %w", redactURL(href), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch %s: %s", redactURL(href), misc.SanitizePrintableText(resp.Status))
	}
	if resp.ContentLength > g.maxBytes {
		return nil, fmt.Errorf("helm repository response exceeds %d bytes", g.maxBytes)
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(resp.Body, g.maxBytes+1))
	if err != nil {
		return nil, err
	}
	if n > g.maxBytes {
		return nil, fmt.Errorf("helm repository response exceeds %d bytes", g.maxBytes)
	}
	lowerPath := strings.ToLower(parsedHref.Path)
	if strings.HasSuffix(lowerPath, ".yaml") || strings.HasSuffix(lowerPath, ".yml") {
		if err := checkHelmIndexYAML(buf.Bytes()); err != nil {
			return nil, fmt.Errorf("invalid helm repository YAML at %s: %w", redactURL(href), err)
		}
	}
	return &buf, nil
}

// checkHelmIndexYAML enforces bounded YAML structural, alias-expansion, and
// key-collision checks proportional to raw index size before sigs.k8s.io/yaml
// or Helm parses a remote repository index.yaml.
func checkHelmIndexYAML(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	// CheckLargeYAMLKeys charges 64 bytes per YAML AST node plus scalar text,
	// so scale the decoded budget with 64 * (len(data)/4) = len(data)*16 so large
	// alias-free repository index.yaml files pass while YAML alias bombs abort fast.
	maxNodes := min(max(len(data)/4, 50000), 4_000_000)
	maxDecodedBytes := min(max(len(data)*16, 4<<20), maxHelmRepoResponseBytes*4)
	return misc.CheckLargeYAMLKeys(data, maxDecodedBytes, maxNodes)
}

func (g *boundedHTTPGetter) redirectPolicy(sentAuth bool) func(*http.Request, []*http.Request) error {
	return func(next *http.Request, via []*http.Request) error {
		next.Header.Del("Referer")
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		prev := via[len(via)-1].URL
		if err := requireHelmRepoCredentialTLS(next.URL, g.allowInsecure); err != nil {
			return err
		}
		if oci.LeftInitialOrigin(next.URL, via) {
			next.Header.Del("Authorization")
			next.Header.Del("Proxy-Authorization")
			next.Header.Del("Cookie")
			if next.URL.User != nil {
				return errors.New("helmRepository redirect to a different origin with URL userinfo is not allowed")
			}
		}
		if sentAuth && strings.EqualFold(prev.Scheme, schemeHTTPS) &&
			!strings.EqualFold(next.URL.Scheme, schemeHTTPS) && !g.allowInsecure {
			next.Header.Del("Authorization")
			return errors.New("refusing HTTPS to HTTP redirect on authenticated helmRepository request")
		}
		return nil
	}
}

const helmOCIManifestOverheadBytes = 4 << 20 // 4 MiB manifest/config/token allowance per OCI chart pull

type boundedRoundTripper struct {
	base           http.RoundTripper
	maxBytes       int64
	cumulativeLeft *atomic.Int64
}

func (rt *boundedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Scheme, schemeHTTPS) {
		return nil, errors.New("OCI chart pull from Helm index requires HTTPS")
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength > rt.maxBytes ||
		(rt.cumulativeLeft != nil && resp.ContentLength > 0 && resp.ContentLength > rt.cumulativeLeft.Load()) {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("helm OCI response exceeds %d bytes", rt.maxBytes)
	}
	resp.Body = &boundedReadCloser{
		rc:             resp.Body,
		remaining:      rt.maxBytes,
		maxBytes:       rt.maxBytes,
		cumulativeLeft: rt.cumulativeLeft,
	}
	return resp, nil
}

type boundedReadCloser struct {
	rc             io.ReadCloser
	remaining      int64
	maxBytes       int64
	cumulativeLeft *atomic.Int64
}

func (b *boundedReadCloser) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("helm OCI response exceeds %d bytes", b.maxBytes)
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.rc.Read(p)
	b.remaining -= int64(n)
	if n > 0 && b.cumulativeLeft != nil && b.cumulativeLeft.Add(-int64(n)) < 0 {
		return 0, fmt.Errorf("helm OCI response exceeds %d bytes", b.maxBytes)
	}
	return n, err
}

func (b *boundedReadCloser) Close() error {
	return b.rc.Close()
}

type boundedOCIGetter struct {
	inner          getter.Getter
	maxBytes       int64
	cumulativeLeft *atomic.Int64
}

func (g *boundedOCIGetter) Get(href string, options ...getter.Option) (*bytes.Buffer, error) {
	if g.cumulativeLeft != nil {
		g.cumulativeLeft.Store(g.maxBytes + helmOCIManifestOverheadBytes)
	}
	buf, err := g.inner.Get(href, options...)
	if err != nil {
		return nil, err
	}
	if buf != nil && int64(buf.Len()) > g.maxBytes {
		return nil, fmt.Errorf("helm OCI response exceeds %d bytes", g.maxBytes)
	}
	return buf, nil
}

func newOCIRedirectPolicy() func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer")
		if len(via) >= 10 {
			return errors.New("OCI redirect limit exceeded")
		}
		if !strings.EqualFold(req.URL.Scheme, schemeHTTPS) {
			return errors.New("OCI HTTPS-to-HTTP redirect is not allowed")
		}
		if oci.LeftInitialOrigin(req.URL, via) {
			req.Header.Del("Authorization")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("Cookie")
			if req.URL.User != nil {
				return errors.New("OCI redirect with URL userinfo is not allowed")
			}
		}
		return nil
	}
}

func newBoundedOCIHTTPClient(maxBytes int64) *http.Client {
	return newBoundedOCIHTTPClientWithBudget(maxBytes, nil)
}

func newBoundedOCIHTTPClientWithBudget(maxBytes int64, cumulativeLeft *atomic.Int64) *http.Client {
	return &http.Client{
		Timeout: helmRepoTimeout,
		Transport: &boundedRoundTripper{
			base:           http.DefaultTransport,
			maxBytes:       maxBytes,
			cumulativeLeft: cumulativeLeft,
		},
		CheckRedirect: newOCIRedirectPolicy(),
	}
}

func newBoundedOCIGetter(maxBytes int64, options ...getter.Option) (getter.Getter, error) {
	cumulativeLeft := new(atomic.Int64)
	cumulativeLeft.Store(maxBytes + helmOCIManifestOverheadBytes)
	httpClient := newBoundedOCIHTTPClientWithBudget(maxBytes, cumulativeLeft)
	// Force an anonymous ORAS authorizer so an untrusted HTTP(S) Helm repository
	// index.yaml redirecting to oci:// can never wield ambient Docker, Helm, or
	// OS-keychain credentials.
	anonAuth := auth.Client{
		Client: httpClient,
		Cache:  auth.NewCache(),
	}
	regClient, err := registry.NewClient(
		registry.ClientOptHTTPClient(httpClient),
		registry.ClientOptAuthorizer(anonAuth),
		registry.ClientOptRegistryAuthorizer(&anonAuth),
	)
	if err != nil {
		return nil, err
	}
	opts := make([]getter.Option, 0, len(options)+2)
	opts = append(opts, options...)
	opts = append(opts, getter.WithTimeout(helmRepoTimeout), getter.WithRegistryClient(regClient))
	inner, err := getter.NewOCIGetter(opts...)
	if err != nil {
		return nil, err
	}
	return &boundedOCIGetter{inner: inner, maxBytes: maxBytes, cumulativeLeft: cumulativeLeft}, nil
}

func helmRepoProviders(creds *helmRepoCredentials, allowInsecure bool) getter.Providers {
	return getter.Providers{
		{
			Schemes: []string{schemeHTTP, schemeHTTPS},
			New: func(_ ...getter.Option) (getter.Getter, error) {
				return &boundedHTTPGetter{
					timeout:       helmRepoTimeout,
					maxBytes:      maxHelmRepoResponseBytes,
					creds:         creds,
					allowInsecure: allowInsecure,
				}, nil
			},
		},
		{
			Schemes: []string{registry.OCIScheme},
			New: func(options ...getter.Option) (getter.Getter, error) {
				return newBoundedOCIGetter(maxHelmRepoResponseBytes, options...)
			},
		},
	}
}

type Operation struct {
	AllowInsecureCredentials bool
	ArchiveLimits            *archiveio.Limits
	WorkDir                  string
	RepoUrl                  string
	ChartName                string
	ChartVersion             string
	Output                   string
	Chart                    bool
	creds                    *helmRepoCredentials
}

func DumpHelmRepo(op *Operation) error {

	_, helmClient, err := SetupHelmRepo(op, "local")
	if err != nil {
		return err
	}
	work, err := misc.OpenRootedDir(op.WorkDir)
	if err != nil {
		return err
	}
	defer func() { _ = work.Root.Close() }()
	if op.ChartName == "" {
		// List chart in a repo
		file, err := work.ReadFile("helmRepo/.helmcache/local-charts.txt")
		if err != nil {
			return err
		}
		fmt.Printf("\n---------------Chart in repo '%s':\n%s\n",
			redactURL(op.RepoUrl), misc.SanitizePrintableMultiline(string(file)))
	} else if op.ChartVersion == "" {
		// list version for a chart
		indexFileContent, err := work.ReadFile("helmRepo/.helmcache/local-index.yaml")
		if err != nil {
			return err
		}
		index, err := loadChartIndex(indexFileContent, "index.yaml")
		if err != nil {
			return err
		}
		fmt.Printf("\n---------- Versions for '%s':\n", misc.SanitizePrintableText(op.ChartName))
		chartVersions, ok := index.Entries[op.ChartName]
		if !ok {
			return fmt.Errorf("chart %s not found in index", misc.SanitizePrintableText(op.ChartName))
		}
		versions := make([]string, len(chartVersions))
		for idx, v := range chartVersions {
			versions[idx] = v.Version
		}
		sort.Strings(versions)

		for _, v := range versions {
			fmt.Printf("%s\n", misc.SanitizePrintableText(v))
		}
	} else {
		// Dump Chart.yaml and content
		chartInfo, archive, err := GetChartArchiveFromHelmRepo("", helmClient, "local", op)
		if err != nil {
			return err
		}
		name, err := work.Relative(archive)
		if err != nil {
			return err
		}
		return dumpFetchedChartAt(work, name, chartInfo, op)
	}
	return nil

}

// SetupHelmRepo
// WARNING: We can't reuse the same repo name several times in the same execution
// (Maybe some global stuff inside the "github.com/mittwald/go-helm-client" library)
func SetupHelmRepo(op *Operation, repoName string) (loc string, helmClient helmclient.Client, err error) {
	// Prepare landing zone
	work, err := misc.OpenRootedDir(op.WorkDir)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = work.Root.Close() }()
	target, err := misc.PrepareDir(work, "helmRepo")
	if err != nil {
		return "", nil, err
	}
	cache, err := target.Child(".helmcache")
	if err != nil {
		return "", nil, err
	}
	for _, suffix := range []string{"-index.yaml", "-charts.txt"} {
		if _, err := cache.Child(repoName + suffix); err != nil {
			return "", nil, err
		}
	}
	loc = target.Path()
	opt := &helmclient.Options{
		Namespace:        "default", // Don't care, as we do not interact with a cluster
		RepositoryCache:  path.Join(loc, ".helmcache"),
		ContentCache:     path.Join(loc, ".helmcontent"),
		RepositoryConfig: path.Join(loc, ".helmrepo"),
		Debug:            true,
		Linting:          true,
		DebugLog:         func(format string, v ...interface{}) {},
		//RegistryConfig:   path.Join(loc, ".registry-config"),
		//Output:           &outputBuffer, // Not mandatory, leave open for default os.Stdout
	}

	//fmt.Printf("Creating helm client...\n")
	helmClient, err = helmclient.New(opt)
	if err != nil {
		return loc, nil, err
	}
	concrete, ok := helmClient.(*helmclient.HelmClient)
	if !ok {
		return loc, nil, fmt.Errorf("unexpected helm client type %T: cannot install bounded providers", helmClient)
	}
	cleanURL, creds, urlErr := sanitizeHelmRepoURL(op.RepoUrl, op.AllowInsecureCredentials)
	if urlErr != nil {
		return loc, helmClient, urlErr
	}
	op.RepoUrl = cleanURL
	op.creds = creds
	concrete.Providers = helmRepoProviders(creds, op.AllowInsecureCredentials)

	chartRepo := repo.Entry{
		Name: repoName,
		URL:  cleanURL,
	}
	//fmt.Printf("Loading helm chart repository...\n")
	// Add a chart-repository to the client.
	addErr := helmClient.AddOrUpdateChartRepo(chartRepo)
	_ = os.Chmod(opt.RepositoryConfig, 0o600)
	if addErr != nil {
		return loc, helmClient, addErr
	}
	return loc, helmClient, nil
}

// from helm/pkg/repo/index.go
// loadIndex loads an index file and does minimal validity checking.
//
// The source parameter is only used for logging.
// This will fail if API Version is not set (ErrNoAPIVersion) or if the unmarshal fails.
func loadChartIndex(data []byte, source string) (*repo.IndexFile, error) {
	i := &repo.IndexFile{}

	if len(data) == 0 {
		return i, repo.ErrEmptyIndexYaml
	}

	if err := checkHelmIndexYAML(data); err != nil {
		return i, err
	}

	if err := yaml.UnmarshalStrict(data, i); err != nil {
		return i, err
	}

	for name, cvs := range i.Entries {
		filtered := make([]*repo.ChartVersion, 0, len(cvs))
		for _, cv := range cvs {
			if cv == nil {
				slog.Info(fmt.Sprintf("skipping loading invalid entry for chart %q from %s: empty entry", name, source))
				continue
			}
			if cv.Metadata == nil {
				cv.Metadata = &chart.Metadata{}
			}
			if cv.APIVersion == "" {
				cv.APIVersion = chart.APIVersionV1
			}
			if err := cv.Validate(); err != nil {
				slog.Info(fmt.Sprintf("skipping loading invalid entry for chart %q %q from %s: %s", name, cv.Version, source, err))
				continue
			}
			filtered = append(filtered, cv)
		}
		i.Entries[name] = filtered
	}
	i.SortEntries()
	if i.APIVersion == "" {
		return i, repo.ErrNoAPIVersion
	}
	return i, nil
}

func GetChartArchiveFromHelmRepo(
	printPrefix string, helmClient helmclient.Client, repoName string, op *Operation,
) (*chart.Chart, string, error) {
	fmt.Printf("%sFetching chart %s:%s...\n",
		printPrefix, misc.SanitizePrintableText(op.ChartName), misc.SanitizePrintableText(op.ChartVersion))
	settings := helmClient.GetSettings()
	if settings == nil {
		return nil, "", fmt.Errorf("helm client settings are not initialized")
	}
	if err := os.MkdirAll(settings.RepositoryCache, 0o700); err != nil {
		return nil, "", err
	}
	dl := downloader.ChartDownloader{
		Out:              io.Discard,
		Getters:          helmRepoProviders(op.creds, op.AllowInsecureCredentials),
		Options:          []getter.Option{getter.WithTimeout(helmRepoTimeout)},
		RepositoryConfig: settings.RepositoryConfig,
		RepositoryCache:  settings.RepositoryCache,
		ContentCache:     settings.ContentCache,
	}
	ref := fmt.Sprintf("%s/%s", repoName, op.ChartName)
	filename, _, err := dl.DownloadToCache(ref, strings.TrimSpace(op.ChartVersion))
	if err != nil {
		return nil, "", err
	}
	absPath, err := filepath.Abs(filename)
	if err != nil {
		return nil, filename, err
	}
	return nil, absPath, nil
}

func helmChartOutputDirName(chartName, chartVersion string) string {
	rawName := fmt.Sprintf("%s-%s", chartName, chartVersion)
	if len(rawName) <= misc.MaxSafeOutputDirNameLen {
		return rawName
	}
	sum := sha256.Sum256([]byte(chartName + "\x00" + chartVersion))
	suffix := hex.EncodeToString(sum[:8])
	maxPrefixLen := misc.MaxSafeOutputDirNameLen - 1 - len(suffix)
	prefix := strings.TrimRight(rawName[:maxPrefixLen], ".-")
	if prefix == "" {
		prefix = "chart"
	}
	return prefix + "-" + suffix
}

func dumpChartAt(source misc.RootedDir, name string, op *Operation) error {
	if err := misc.ValidateSafePathSegment(op.ChartName); err != nil {
		return fmt.Errorf("invalid chart name: must stay a single segment within its trusted parent: %w", err)
	}
	if err := misc.ValidateSafePathSegment(op.ChartVersion); err != nil {
		return fmt.Errorf("invalid chart version: must stay a single segment within its trusted parent: %w", err)
	}
	target, _, err := misc.PrepareOutput(op.Output, helmChartOutputDirName(op.ChartName, op.ChartVersion))
	if err != nil {
		return err
	}
	defer func() { _ = target.Root.Close() }()
	fmt.Printf("---------------------- Extract chart %s (%s) to ./%s\n\n",
		misc.SanitizePrintableText(op.ChartName), misc.SanitizePrintableText(op.ChartVersion), target.Path())
	return tgz.ExtractAllAt(source, name, target, op.ArchiveLimits)
}

func dumpFetchedChartAt(work misc.RootedDir, name string, _ *chart.Chart, op *Operation) error {
	tarList, err := misc.ListTarGzContentsAt(work, name, op.ArchiveLimits)
	if err != nil {
		return err
	}
	metadata, err := readDumpChartMetadata(work, name, op.ArchiveLimits)
	if err != nil {
		return err
	}
	metaYAML, err := misc.MarshalYAML(metadata)
	if err != nil {
		return err
	}
	fmt.Printf(
		"\nChart: %s:%s\n\n---------------------- Chart.yaml:\n%s\n\n-------------------- content:\n%s\n",
		misc.SanitizePrintableText(metadata.Name),
		misc.SanitizePrintableText(metadata.Version),
		misc.SanitizePrintableMultiline(string(metaYAML)),
		tarList,
	)
	if op.Chart && op.Output != "" {
		if err := dumpChartAt(work, name, op); err != nil {
			return err
		}
	}
	return nil
}

func readDumpChartMetadata(work misc.RootedDir, name string, limits *archiveio.Limits) (*chart.Metadata, error) {
	file, err := work.OpenRegular(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	reader, err := archiveio.New(file, limits)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	var metadata *chart.Metadata
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		// Helm chooses backslashes before removing the first component of a mixed path.
		separator := "/"
		if strings.ContainsRune(header.Name, '\\') {
			separator = "\\"
		}
		_, relative, ok := strings.Cut(header.Name, separator)
		relative = strings.ReplaceAll(relative, separator, "/")
		if !ok || path.Clean(relative) != "Chart.yaml" {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("archive Chart.yaml entry %q is not a regular file", misc.SanitizePrintableText(header.Name))
		}
		var data bytes.Buffer
		if err := reader.CopyMetadata(&data); err != nil {
			return nil, err
		}
		trimmedYAML := bytes.TrimPrefix(data.Bytes(), []byte{0xef, 0xbb, 0xbf})
		if err := misc.CheckYAMLKeys(trimmedYAML); err != nil {
			return nil, fmt.Errorf("invalid Chart.yaml: %w", err)
		}
		if metadata == nil {
			metadata = &chart.Metadata{}
		}
		if err := yaml.Unmarshal(trimmedYAML, metadata); err != nil {
			return nil, err
		}
	}
	if metadata == nil {
		return nil, fmt.Errorf("file 'Chart.yaml' not found in archive")
	}
	return metadata, nil
}
