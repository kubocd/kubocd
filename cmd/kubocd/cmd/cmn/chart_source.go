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
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"kubocd/internal/archiveio"
	"kubocd/internal/misc"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/ignore"
	"sigs.k8s.io/yaml"
)

const (
	helmDependencyTimeout    = 2 * time.Minute
	maxDependencyOutputBytes = 64 << 10
	maxDependencyChartsBytes = 256 << 20
)

type SourceOptions struct {
	AllowInsecureCredentials bool
	AllowExternalLinks       bool
	ArchiveLimits            *archiveio.Limits
}

const ChartSourceHelp = `Git charts may read files and file:// dependencies only within their checkout.
Local charts may read only within source.local.path, which can be absolute.
Internal links and Git sibling dependencies are supported.
Local file://../sibling dependencies are not supported.
Absolute file:// dependencies are refused; use a relative file:// path inside the source root.
--allowExternalLinks restores external reads and accepts absolute file:// dependencies
in the previous source layout; special files are always refused.

GITHUB_TOKEN is sent only to HTTPS Git origins allowed by KCD_GIT_TOKEN_HOSTS.
Unset, empty or whitespace-only KCD_GIT_TOKEN_HOSTS defaults to github.com:443.
A non-blank comma-separated list replaces that default, for example:
  KCD_GIT_TOKEN_HOSTS=github.com,git.example.org:8443
Surrounding whitespace is trimmed, hostnames are case-insensitive, and omitted ports
mean 443. Entries must be ASCII hostnames or IPv4 addresses with an optional port
from 1 to 65535; schemes, paths, userinfo, wildcards, empty entries, trailing dots
and IPv6 literals are refused. Use ASCII punycode for internationalized names.
HTTP(S) Git URLs also require ASCII hosts; use punycode for internationalized names.
The variable is validated for every Git source, including SSH and local clones.
Subdomains and other ports do not match automatically. SSH and local clones never
receive GITHUB_TOKEN. Explicit Git URL credentials require HTTPS and stay within
the initial origin; authenticated cross-origin redirects and all HTTPS-to-HTTP
redirects are refused. URL credentials and secret values are removed from clone
messages and errors. These Git protections have no opt-out.`

func sourceOptions(options []SourceOptions) SourceOptions {
	if len(options) == 0 {
		return SourceOptions{}
	}
	return options[0]
}

func wrapCopyTreeLimit(err error) error {
	if errors.Is(err, misc.ErrCopyTreeEntriesLimit) || errors.Is(err, misc.ErrCopyTreeBytesLimit) {
		return fmt.Errorf("%w: %w", archiveio.ErrLimit, err)
	}
	return err
}

func newCopyTreeTracker(limits *archiveio.Limits) *misc.CopyTreeTracker {
	eff := archiveio.Defaults()
	if limits != nil {
		eff = *limits
	}
	if eff.Disabled {
		return nil
	}
	return &misc.CopyTreeTracker{
		Limits: misc.CopyTreeLimits{
			MaxEntries: eff.Entries,
			MaxBytes:   eff.ContentSize,
		},
	}
}

type chartStager struct {
	source  *misc.ChartSource
	root    *os.Root
	staged  map[string]bool
	tracker *misc.CopyTreeTracker
}

func stageChart(base, chartDir, stageDir string, skipGit bool, limits *archiveio.Limits) (string, error) {
	var err error
	base, err = filepath.Abs(base)
	if err != nil {
		return "", err
	}
	source, err := misc.OpenChartSource(base, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = source.Close() }()
	source.SkipGit = skipGit
	if err := os.MkdirAll(stageDir, 0700); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(stageDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	stager := &chartStager{
		source:  source,
		root:    root,
		staged:  map[string]bool{},
		tracker: newCopyTreeTracker(limits),
	}
	if err := stager.stage(chartDir); err != nil {
		return "", wrapCopyTreeLimit(err)
	}
	for dir := range stager.staged {
		if err := validateLocalDependencies(root, dir); err != nil {
			return "", err
		}
	}
	return filepath.Join(stageDir, chartDir), nil
}

func (s *chartStager) stage(dir string) error {
	if s.staged[dir] {
		return nil
	}
	copied := false
	for existing := range s.staged {
		rel, err := filepath.Rel(existing, dir)
		if err == nil && filepath.IsLocal(rel) {
			copied = true
			break
		}
	}
	if !copied {
		if err := s.source.CopyTreeWithTracker(dir, s.root, dir, false, s.tracker); err != nil {
			return err
		}
	}
	s.staged[dir] = true
	return walkDependencyFiles(s.root, dir, func(name string, data dependencyManifest) error {
		return eachDependency(data, func(repository, depName string) error {
			local, ok := localDependency(filepath.Dir(name), repository, depName)
			if !ok {
				return nil
			}
			if err := checkLocalDependency(s.source, local, repository); err != nil {
				return err
			}
			return s.stage(local)
		})
	})
}

func localDependency(dir, repository, name string) (string, bool) {
	if repository == "" {
		return filepath.Join(dir, "charts", name), true
	}
	if !strings.HasPrefix(repository, "file://") {
		return "", false
	}
	local := strings.TrimPrefix(repository, "file://")
	if filepath.IsAbs(local) {
		return local, true
	}
	return filepath.Join(dir, local), true
}

func checkLocalDependency(source *misc.ChartSource, local, display string) error {
	if filepath.IsAbs(local) {
		return fmt.Errorf("absolute local chart dependency %q is not allowed; "+
			"use a relative file:// path inside the source root", display)
	}
	if !filepath.IsLocal(local) {
		return fmt.Errorf("local chart dependency %q is outside its trusted root", display)
	}
	_, info, err := source.Resolve(local)
	if err != nil {
		return fmt.Errorf("local chart dependency %q: %w", display, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("local chart dependency %q is not a directory", display)
	}
	return nil
}

type dependencyManifest struct {
	Dependencies []*chart.Dependency `json:"dependencies"`
}

func eachDependency(data dependencyManifest, visit func(string, string) error) error {
	for _, dep := range data.Dependencies {
		if dep == nil {
			return fmt.Errorf("chart dependency must be an object")
		}
		if err := dep.Validate(); err != nil {
			return err
		}
		if err := visit(dep.Repository, dep.Name); err != nil {
			return err
		}
	}
	return nil
}

func walkDependencyFiles(root *os.Root, dir string, visit func(string, dependencyManifest) error) error {
	for _, file := range []string{"Chart.yaml", "requirements.yaml", "Chart.lock", "requirements.lock"} {
		name := filepath.Join(dir, file)
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("chart source path %q is not a regular file or directory", name)
		}
		content, err := root.ReadFile(name)
		if err != nil {
			return err
		}
		if err := misc.CheckYAMLKeys(content); err != nil {
			return fmt.Errorf("read chart dependencies %q: %w", name, err)
		}
		var data dependencyManifest
		if err := yaml.Unmarshal(content, &data); err != nil {
			return fmt.Errorf("read chart dependencies %q: %w", name, err)
		}
		if err := visit(name, data); err != nil {
			return err
		}
	}
	charts, err := root.Open(filepath.Join(dir, "charts"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := charts.ReadDir(-1)
	if err = errors.Join(err, charts.Close()); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.IndexAny(entry.Name(), "_.") != 0 {
			if err := walkDependencyFiles(root, filepath.Join(dir, "charts", entry.Name()), visit); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateLocalDependencies(root *os.Root, dirs ...string) error {
	source, err := misc.OpenChartSource(root.Name(), false)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	if len(dirs) == 0 {
		dirs = []string{"."}
	}
	for _, dir := range dirs {
		if err := walkDependencyFiles(root, dir, func(name string, data dependencyManifest) error {
			return eachDependency(data, func(repository, depName string) error {
				local, ok := localDependency(filepath.Dir(name), repository, depName)
				if !ok {
					return nil
				}
				return checkLocalDependency(source, local, repository)
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

func validateGeneratedTree(root *os.Root, chartDir string) error {
	return fs.WalkDir(root.FS(), filepath.ToSlash(chartDir), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Type().IsRegular() {
			return nil
		}
		return fmt.Errorf("generated chart path %q is not a regular file or directory", name)
	})
}

// IsolatedHelmEnv creates an ephemeral 0700 Helm/Docker home seeded with a
// dummy registry auth map (disabling native OS keychain fallback) and returns
// a clean allowlisted environment slice for Helm subprocesses.
func IsolatedHelmEnv(prefix string, includeNetworkEnv bool) ([]string, func(), error) {
	helmHome, err := os.MkdirTemp("", prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("create isolated helm home: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(helmHome) }
	if err := os.Chmod(helmHome, 0o700); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("restrict isolated helm home permissions: %w", err)
	}
	for _, sub := range []string{"config", "cache", "data", "plugins", "repo-cache", ".docker"} {
		if err := os.MkdirAll(filepath.Join(helmHome, sub), 0o700); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("create isolated helm subdir %s: %w", sub, err)
		}
	}
	// Seed explicit non-empty auths maps so ORAS IsAuthConfigured() is true and
	// DetectDefaultNativeStore never falls back to host OS keychains.
	const isolatedRegistryAuthConfig = `{"auths":{"invalid.invalid":{}}}`
	for _, cfgPath := range []string{
		filepath.Join(helmHome, "config", "registry.json"),
		filepath.Join(helmHome, ".docker", "config.json"),
	} {
		if err := os.WriteFile(cfgPath, []byte(isolatedRegistryAuthConfig), 0o600); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("write isolated registry config %s: %w", filepath.Base(cfgPath), err)
		}
	}
	env := []string{
		"HOME=" + helmHome,
		"DOCKER_CONFIG=" + filepath.Join(helmHome, ".docker"),
		"HELM_CONFIG_HOME=" + filepath.Join(helmHome, "config"),
		"HELM_CACHE_HOME=" + filepath.Join(helmHome, "cache"),
		"HELM_DATA_HOME=" + filepath.Join(helmHome, "data"),
		"HELM_PLUGINS=" + filepath.Join(helmHome, "plugins"),
		"HELM_REGISTRY_CONFIG=" + filepath.Join(helmHome, "config", "registry.json"),
		"HELM_REPOSITORY_CONFIG=" + filepath.Join(helmHome, "config", "repositories.yaml"),
		"HELM_REPOSITORY_CACHE=" + filepath.Join(helmHome, "repo-cache"),
	}
	allowedEnvKeys := []string{"PATH", "TMPDIR", "TEMP", "TMP"}
	if includeNetworkEnv {
		allowedEnvKeys = append(allowedEnvKeys,
			"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
			"http_proxy", "https_proxy", "no_proxy",
			"SSL_CERT_FILE", "SSL_CERT_DIR",
		)
	}
	for _, key := range allowedEnvKeys {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	return env, cleanup, nil
}

func updateChartDependencies(chartDir string) error {
	env, cleanup, err := IsolatedHelmEnv("kubocd-helm-dep-*", true)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), helmDependencyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "helm", "dependency", "update", "--", chartDir)
	cmd.Env = env
	outBuf := &cappedOutputWriter{limit: maxDependencyOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	if err := cmd.Run(); err != nil {
		if detail := redactDependencyOutput(outBuf.buf.String()); detail != "" {
			return fmt.Errorf("failed to build chart dependencies: %w: %s", err, detail)
		}
		return fmt.Errorf("failed to build chart dependencies: %w", err)
	}
	if err := checkDependencyChartsSize(filepath.Join(chartDir, "charts"), maxDependencyChartsBytes); err != nil {
		return err
	}
	return nil
}

const maxDependencyErrorDetailBytes = 4096

var (
	dependencyAuthHeaderPattern  = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[^\s"'(),;]+`)
	dependencySecretParamPattern = regexp.MustCompile(
		`(?i)\b([a-z0-9._-]*(?:token|password|passwd|secret|apikey|api_key|signature)[a-z0-9._-]*)=([^\s"'&;,)]+)`,
	)
)

func redactDependencyOutput(raw string) string {
	redacted := gitDiagnosticURL.ReplaceAllStringFunc(raw, redactDependencyURL)
	redacted = dependencyAuthHeaderPattern.ReplaceAllString(redacted, "$1 <redacted>")
	redacted = dependencySecretParamPattern.ReplaceAllString(redacted, "$1=<redacted>")
	redacted = strings.TrimSpace(redacted)
	if len(redacted) > maxDependencyErrorDetailBytes {
		redacted = redacted[:maxDependencyErrorDetailBytes] + "... [truncated]"
	}
	return redacted
}

func redactDependencyURL(match string) string {
	trimmed := strings.TrimRight(match, "'\"()]}.,;:")
	suffix := match[len(trimmed):]
	hadSecretUserinfo := false
	if rawU, rerr := url.Parse(trimmed); rerr == nil && rawU.User != nil {
		_, hasPass := rawU.User.Password()
		hadSecretUserinfo = hasPass || !strings.EqualFold(rawU.Scheme, "ssh")
	}
	clean := StripURLCredentials(trimmed)
	u, err := url.Parse(clean)
	if err == nil && u.Scheme != "" {
		if !strings.EqualFold(u.Scheme, "ssh") {
			u.User = nil
		}
		if hadSecretUserinfo {
			uCopy := *u
			uCopy.User = nil
			if strings.Contains(uCopy.String(), "@") {
				return "<redacted-url>" + suffix
			}
		}
		u.RawQuery = ""
		u.ForceQuery = false
		u.Fragment = ""
		u.RawFragment = ""
		return u.String() + suffix
	}
	if cut := strings.IndexAny(clean, "?#"); cut >= 0 {
		clean = clean[:cut]
	}
	if schemeIdx := strings.Index(clean, "://"); schemeIdx >= 0 {
		rest := clean[schemeIdx+3:]
		if atIdx := strings.LastIndex(rest, "@"); atIdx >= 0 {
			clean = clean[:schemeIdx+3] + rest[atIdx+1:]
		}
	}
	return clean + suffix
}

type cappedOutputWriter struct {
	buf   bytes.Buffer
	limit int
}

func (w *cappedOutputWriter) Write(p []byte) (int, error) {
	if rem := w.limit - w.buf.Len(); rem > 0 {
		if len(p) > rem {
			_, _ = w.buf.Write(p[:rem])
		} else {
			_, _ = w.buf.Write(p)
		}
	}
	return len(p), nil
}

func checkDependencyChartsSize(chartsDir string, maxBytes int64) error {
	var total int64
	err := filepath.WalkDir(chartsDir, func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Size() > maxBytes-total {
			return fmt.Errorf("downloaded chart dependencies exceed %d bytes", maxBytes)
		}
		total += info.Size()
		return nil
	})
	return err
}

func checkLegacyChart(chartDir, scratch string, visited map[string]bool, tracker *misc.CopyTreeTracker) error {
	abs, err := filepath.Abs(chartDir)
	if err != nil {
		return err
	}
	if visited[abs] {
		return nil
	}
	visited[abs] = true
	source, err := misc.OpenChartSource(abs, true)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	source.SkipGit = true
	checkDir, err := os.MkdirTemp(scratch, "check-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(checkDir) }()
	root, err := os.OpenRoot(checkDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := source.CopyTreeWithTracker(".", root, ".", false, tracker); err != nil {
		return wrapCopyTreeLimit(err)
	}
	return walkDependencyFiles(root, ".", func(name string, data dependencyManifest) error {
		return eachDependency(data, func(repository, depName string) error {
			local, ok := localDependency(filepath.Join(abs, filepath.Dir(name)), repository, depName)
			if !ok {
				return nil
			}
			return checkLegacyChart(local, scratch, visited, tracker)
		})
	})
}

func archiveChart(chartDir string, destination misc.RootedDir, archive, module string,
	prefixes []string, gitChart, allowExternal bool, limits *archiveio.Limits) (err error) {
	source, err := misc.OpenChartSource(chartDir, allowExternal)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	source.SkipGit = true
	if !allowExternal {
		if err := validateGeneratedTree(source.Root, "."); err != nil {
			return err
		}
	}
	out, err := destination.Create(archive)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	defer func() { err = errors.Join(err, tw.Close(), gz.Close(), out.Close()) }()
	start, _, err := source.Resolve(".")
	if err != nil {
		return err
	}
	rules := ignore.Empty()
	if _, statErr := source.Root.Lstat(filepath.Join(start, ignore.HelmIgnore)); statErr == nil {
		ignoreFile, openErr := source.OpenRegular(ignore.HelmIgnore)
		if openErr != nil {
			return fmt.Errorf("open %s: %w", ignore.HelmIgnore, openErr)
		}
		parsed, parseErr := ignore.Parse(ignoreFile)
		_ = ignoreFile.Close()
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", ignore.HelmIgnore, parseErr)
		}
		rules = parsed
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", ignore.HelmIgnore, statErr)
	}
	rules.AddDefaults()
	tracker := newCopyTreeTracker(limits)
	return fs.WalkDir(source.Root.FS(), filepath.ToSlash(start),
		func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(start, filepath.FromSlash(name))
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == "." {
				return nil
			}
			if hasGitPathSegment(relSlash) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if rules.Ignore(relSlash, info) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			if gitChart && !isChartItem("/"+relSlash, prefixes) {
				return nil
			}
			if tracker != nil {
				tracker.Entries++
				if tracker.Limits.MaxEntries > 0 && tracker.Entries > tracker.Limits.MaxEntries {
					return fmt.Errorf("%w: chart archive entries exceed %d", archiveio.ErrLimit, tracker.Limits.MaxEntries)
				}
			}
			return addChartFile(tw, source, rel, path.Join(module, relSlash), tracker)
		})
}

func hasGitPathSegment(relSlash string) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

func addChartFile(
	tw *tar.Writer, source *misc.ChartSource, name, archiveName string, tracker *misc.CopyTreeTracker,
) (err error) {
	f, err := source.OpenRegular(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if tracker != nil && tracker.Limits.MaxBytes > 0 {
		if info.Size() > tracker.Limits.MaxBytes-tracker.Bytes {
			return fmt.Errorf("%w: chart archive content exceeds %d bytes", archiveio.ErrLimit, tracker.Limits.MaxBytes)
		}
		tracker.Bytes += info.Size()
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = archiveName
	header.ModTime = time.Time{}
	header.AccessTime = time.Time{}
	header.ChangeTime = time.Time{}
	header.Uid = 0
	header.Gid = 0
	header.Uname = ""
	header.Gname = ""
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err = io.Copy(tw, io.LimitReader(f, info.Size()))
	return err
}
