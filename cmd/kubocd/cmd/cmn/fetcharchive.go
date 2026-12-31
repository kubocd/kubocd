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

package cmn

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"kubocd/cmd/kubocd/cmd/helmrepo"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/archiveio"
	"kubocd/internal/global"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"sigs.k8s.io/yaml"
)

type ArchiveInfo struct {
	Name string
	Path string
}

// FetchArchives load all module's archive and
// - return a list of archive (de-duplicated, if two modules use the same chart)
// - return a status with a map of chartInfo by module
func FetchArchives(printPrefix string, pck *kubopackage.Package, assemblyPath, workDir, packageFolder string,
	sourceOpts ...SourceOptions) ([]ArchiveInfo, *kubopackage.Status, error) {
	work, err := misc.OpenRootedDir(workDir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = work.Root.Close() }()
	assembly, err := misc.OpenRootedDir(assemblyPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = assembly.Root.Close() }()
	return FetchArchivesAt(printPrefix, pck, assembly, work, packageFolder, sourceOpts...)
}

type cachedChartSource struct {
	chartName    string
	chartVersion string
}

func chartSourceDedupeKey(module *kubopackage.Module, packageFolder string) (string, error) {
	if module.Type != global.HelmChartType {
		return "", nil
	}
	if module.Source.Local != nil {
		chartPath := module.Source.Local.Path
		if !filepath.IsAbs(chartPath) {
			chartPath = filepath.Join(packageFolder, chartPath)
		}
		absPath, err := filepath.Abs(chartPath)
		if err != nil {
			return "", err
		}
		return "local:" + filepath.Clean(absPath), nil
	}
	if module.Source.Git != nil {
		gitPath := filepath.Clean(module.Source.Git.Path)
		extras := strings.Join(module.Source.Git.ExtraFilePrefixes, "\x00")
		return strings.Join([]string{
			"git-src",
			module.Source.Git.Url,
			module.Source.Git.Branch,
			module.Source.Git.Tag,
			gitPath,
			extras,
		}, "\x1f"), nil
	}
	return "", nil
}

func FetchArchivesAt(printPrefix string, pck *kubopackage.Package, assembly, work misc.RootedDir,
	packageFolder string, sourceOpts ...SourceOptions) ([]ArchiveInfo, *kubopackage.Status, error) {
	workDir := work.Path()
	chartDigests := make(map[string]string) // targetArchiveName -> canonical content SHA-256
	fetchedBySource := make(map[string]cachedChartSource)
	archives := make([]ArchiveInfo, 0, len(pck.Modules))
	status := &kubopackage.Status{
		ApiVersion:    global.PackageApiVersion,
		ChartByModule: make(map[string]kubopackage.ChartRef),
	}
	for _, module := range pck.Modules {
		if module == nil {
			return nil, nil, fmt.Errorf("package contains a nil module")
		}
		if err := misc.ValidateSafePathSegment(module.Name); err != nil {
			return nil, nil, fmt.Errorf("invalid module name %q: %w", module.Name, err)
		}
		fmt.Printf("%s--- Handling module '%s':\n", printPrefix, module.Name)
		sourceKey, err := chartSourceDedupeKey(module, packageFolder)
		if err != nil {
			return nil, nil, fmt.Errorf("module '%s': could not resolve chart source: %w", module.Name, err)
		}
		if sourceKey != "" {
			if cached, ok := fetchedBySource[sourceKey]; ok {
				status.ChartByModule[module.Name] = kubopackage.ChartRef{
					Name:    cached.chartName,
					Version: cached.chartVersion,
				}
				fmt.Printf("%s    Chart: %s:%s\n", printPrefix, cached.chartName, cached.chartVersion)
				continue
			}
		}
		var archive string
		if module.Type == global.HelmChartType {
			if module.Source.Oci != nil {
				op := &oci.Operation{
					AllowInsecureCredentials: sourceOptions(sourceOpts).AllowInsecureCredentials,
					ArchiveLimits:            sourceOptions(sourceOpts).ArchiveLimits,
					ImageRepo:                module.Source.Oci.Repository,
					ImageTag:                 module.Source.Oci.Tag,
					Insecure:                 module.Source.Oci.Insecure,
					WorkDir:                  workDir,
					Anonymous:                false,
				}
				archive, err = oci.GetContentFromOci(printPrefix+"    ", op, global.HelmChartMediaType)
				if err != nil {
					return nil, nil, fmt.Errorf("module '%s': could not get helm chart archive: %w", module.Name, err)
				}
			} else if module.Source.HelmRepository != nil {
				op := &helmrepo.Operation{
					AllowInsecureCredentials: sourceOptions(sourceOpts).AllowInsecureCredentials,
					WorkDir:                  workDir,
					RepoUrl:                  module.Source.HelmRepository.Url,
					ChartName:                module.Source.HelmRepository.Chart,
					ChartVersion:             module.Source.HelmRepository.Version,
				}
				_, helmClient, err := helmrepo.SetupHelmRepo(op, module.Name)
				if err != nil {
					return nil, nil, fmt.Errorf("module '%s': error on helmRepository settings: %w", module.Name, err)
				}
				_, archive, err = helmrepo.GetChartArchiveFromHelmRepo(printPrefix+"    ", helmClient, module.Name, op)
				if err != nil {
					return nil, nil, fmt.Errorf("module '%s': could not get helm chart archive: %w", module.Name, err)
				}
			} else if module.Source.Git != nil {
				archive, err = getHelmChartArchiveFromGit(printPrefix+"    ", module.Source.Git.Url, module.Source.Git.Branch,
					module.Source.Git.Tag, module.Source.Git.Path, module.Name, workDir,
					module.Source.Git.ExtraFilePrefixes, sourceOpts...)
				if err != nil {
					return nil, nil, fmt.Errorf("module '%s': could not get helm chart archive: %w", module.Name, err)
				}
			} else if module.Source.Local != nil {
				chartPath := module.Source.Local.Path
				if !filepath.IsAbs(chartPath) {
					chartPath = filepath.Join(packageFolder, module.Source.Local.Path)
				}
				archive, err = getHelmCharArchiveFromLocal(printPrefix+"    ", chartPath, module.Name, workDir, sourceOpts...)
				if err != nil {
					return nil, nil, fmt.Errorf("module '%s': could not get helm chart archive: %w", module.Name, err)
				}
			} else {
				return nil, nil, fmt.Errorf("module '%s': no source is set for its chart", module.Name)
			}
		} else {
			return nil, nil, fmt.Errorf("module '%s': the module type '%s' is not supported", module.Name, module.Type)
		}
		sourceName, err := work.Relative(archive)
		if err != nil {
			return nil, nil, err
		}
		chartName, chartVersion, err := extractChartInfoAt(work, sourceName, sourceOptions(sourceOpts).ArchiveLimits)
		if err != nil {
			return nil, nil, err
		}
		if err := validateChartArchiveSegment("name", chartName); err != nil {
			return nil, nil, fmt.Errorf("module '%s': %w", module.Name, err)
		}
		if err := validateChartArchiveSegment("version", chartVersion); err != nil {
			return nil, nil, fmt.Errorf("module '%s': %w", module.Name, err)
		}
		targetArchiveName := fmt.Sprintf("%s-%s.tgz", chartName, chartVersion)
		if len(targetArchiveName) > 255 {
			return nil, nil, fmt.Errorf("module '%s': chart archive filename exceeds 255 bytes", module.Name)
		}
		target, err := assembly.Child(targetArchiveName)
		if err != nil {
			return nil, nil, err
		}
		contentDigest, err := canonicalChartDigestAt(work, sourceName, sourceOptions(sourceOpts).ArchiveLimits)
		if err != nil {
			return nil, nil, fmt.Errorf("module '%s': unable to digest chart archive: %w", module.Name, err)
		}
		targetArchivePath := target.Path()
		if prevDigest, exists := chartDigests[targetArchiveName]; !exists {
			chartDigests[targetArchiveName] = contentDigest
			archives = append(archives, ArchiveInfo{
				Name: targetArchiveName,
				Path: targetArchivePath,
			})
			err = assembly.CopyFrom(targetArchiveName, work, sourceName)
			if err != nil {
				return nil, nil, fmt.Errorf("cannot copy %s to %s: %w", archive, targetArchivePath, err)
			}
		} else if prevDigest != contentDigest {
			return nil, nil, fmt.Errorf(
				"module '%s': chart '%s' conflicts with a different chart archive of the same name and version",
				module.Name, targetArchiveName)
		}
		if sourceKey != "" {
			fetchedBySource[sourceKey] = cachedChartSource{
				chartName:    chartName,
				chartVersion: chartVersion,
			}
		}
		status.ChartByModule[module.Name] = kubopackage.ChartRef{
			Name:    chartName,
			Version: chartVersion,
		}
		fmt.Printf("%s    Chart: %s:%s\n", printPrefix, chartName, chartVersion)
	}
	return archives, status, nil
}

func getHelmChartArchiveFromGit(printPrefix, url, branch, tag, chartPath, moduleName, workDir string,
	extraFilePrefixes []string, sourceOpts ...SourceOptions) (string, error) {
	policy, err := newGitCredentialPolicy(url)
	if err != nil {
		return "", fmt.Errorf("failed to clone repo: %w", err)
	}
	opts := sourceOptions(sourceOpts)
	if chartPath == "" {
		chartPath = "."
	}
	if !opts.AllowExternalLinks && !filepath.IsLocal(chartPath) {
		return "", fmt.Errorf("git chart path %q is not inside the checkout", chartPath)
	}
	// Prepare target archive folder
	work, err := misc.OpenRootedDir(workDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = work.Root.Close() }()
	destination, err := misc.PrepareDir(work, "git-workdir")
	if err != nil {
		return "", err
	}
	loc := destination.Path()
	repoLocation := filepath.Join(loc, "repo")
	stageLocation := filepath.Join(loc, "stage")
	defer func() {
		_ = os.RemoveAll(repoLocation)
		_ = os.RemoveAll(stageLocation)
	}()
	chartLocation := filepath.Join(repoLocation, chartPath)
	archiveName := fmt.Sprintf("%s.tgz", moduleName)
	archiveFile, err := destination.Child(archiveName)
	if err != nil {
		return "", err
	}
	archive := archiveFile.Path()

	fmt.Printf("%sCloning git repository '%s'\n", printPrefix, misc.SanitizePrintableText(policy.redact(url)))
	options := &git.CloneOptions{
		URL:           url,
		Progress:      io.Discard,
		ReferenceName: misc.Ternary(tag == "", plumbing.NewBranchReferenceName(branch), plumbing.NewTagReferenceName(tag)),
		SingleBranch:  true,
		Depth:         1,
	}
	err = cloneGitWithCredentials(repoLocation, options, policy, http.DefaultTransport)
	if err != nil && tag == "" && isHexCommitSHA(branch) {
		_ = os.RemoveAll(repoLocation)
		fallback := &git.CloneOptions{
			URL:      url,
			Progress: io.Discard,
		}
		if cloneErr := cloneGitWithCredentials(repoLocation, fallback, policy, http.DefaultTransport); cloneErr == nil {
			if checkoutErr := checkoutGitCommit(repoLocation, branch); checkoutErr == nil {
				err = nil
			} else {
				err = checkoutErr
			}
		}
	}
	if err != nil {
		return "", fmt.Errorf("failed to clone repo: %w", err)
	}
	// Remove cloned .git metadata immediately so credentials persisted in
	// .git/config cannot be packaged via symlinks, dependencies, or legacy mode.
	if err := os.RemoveAll(filepath.Join(repoLocation, ".git")); err != nil {
		return "", fmt.Errorf("failed to remove cloned .git directory: %w", err)
	}

	if opts.AllowExternalLinks {
		tracker := newCopyTreeTracker(opts.ArchiveLimits)
		if err := checkLegacyChart(chartLocation, loc, map[string]bool{}, tracker); err != nil {
			return "", err
		}
	} else {
		chartLocation, err = stageChart(repoLocation, filepath.Clean(chartPath), stageLocation, true, opts.ArchiveLimits)
		if err != nil {
			return "", err
		}
	}
	if err := requireChartMetadata(chartLocation, opts.AllowExternalLinks); err != nil {
		return "", err
	}
	if err := updateChartDependencies(chartLocation); err != nil {
		return "", err
	}
	archiveAllowExternal := opts.AllowExternalLinks
	if opts.AllowExternalLinks {
		if err := os.MkdirAll(stageLocation, 0o700); err != nil {
			return "", err
		}
		src, err := misc.OpenChartSource(chartLocation, true)
		if err != nil {
			return "", err
		}
		defer func() { _ = src.Close() }()
		src.SkipGit = true
		stageRoot, err := os.OpenRoot(stageLocation)
		if err != nil {
			return "", err
		}
		defer func() { _ = stageRoot.Close() }()
		if err := src.CopyTreeWithTracker(".", stageRoot, ".", false, newCopyTreeTracker(opts.ArchiveLimits)); err != nil {
			return "", wrapCopyTreeLimit(err)
		}
		chartLocation = stageLocation
		archiveAllowExternal = false
	}
	if err := archiveChart(chartLocation, destination, archiveName, moduleName, extraFilePrefixes,
		true, archiveAllowExternal, opts.ArchiveLimits); err != nil {
		return "", err
	}
	return archive, nil
}

var validChartItems = map[string]bool{
	"/Chart.yaml":         true,
	"/Chart.json":         true,
	"/Chart.yml":          true,
	"/LICENSE":            true,
	"/README.md":          true,
	"/values.yaml":        true,
	"/values.schema.json": true,
	"/Chart.lock":         true,
}

// Test if the file is an effective chart item (cf https://helm.sh/docs/v3/topics/charts)
func isChartItem(fileName string, extraFilePrefixes []string) bool {
	if _, ok := validChartItems[fileName]; ok {
		return true
	}
	if strings.HasPrefix(fileName, "/charts/") ||
		strings.HasPrefix(fileName, "/crds/") ||
		strings.HasPrefix(fileName, "/templates/") {
		return true
	}
	for _, prefix := range extraFilePrefixes {
		if strings.HasPrefix(fileName, prefix) {
			return true
		}
	}
	return false
}

func getHelmCharArchiveFromLocal(printPrefix, chartLocation, moduleName, workDir string,
	sourceOpts ...SourceOptions) (string, error) {
	opts := sourceOptions(sourceOpts)
	fmt.Printf("%sFetching chart from '%s'\n", printPrefix, misc.SanitizePrintableText(chartLocation))
	work, err := misc.OpenRootedDir(workDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = work.Root.Close() }()
	local1, err := misc.PrepareDir(work, "local1-workdir")
	if err != nil {
		return "", err
	}
	loc1 := local1.Path()
	chartCopy := filepath.Join(loc1, "chart")
	if opts.AllowExternalLinks {
		source, err := misc.OpenChartSource(chartLocation, true)
		if err != nil {
			return "", err
		}
		defer func() { _ = source.Close() }()
		source.SkipGit = true
		root, err := os.OpenRoot(loc1)
		if err != nil {
			return "", err
		}
		defer func() { _ = root.Close() }()
		if err := source.CopyTreeWithTracker(".", root, "chart", false, newCopyTreeTracker(opts.ArchiveLimits)); err != nil {
			return "", wrapCopyTreeLimit(err)
		}
		if err := checkLegacyChart(chartCopy, loc1, map[string]bool{}, newCopyTreeTracker(opts.ArchiveLimits)); err != nil {
			return "", err
		}
	} else {
		if _, err := stageChart(chartLocation, ".", chartCopy, true, opts.ArchiveLimits); err != nil {
			return "", err
		}
	}
	if err := requireChartMetadata(chartCopy, opts.AllowExternalLinks); err != nil {
		return "", err
	}
	if err := updateChartDependencies(chartCopy); err != nil {
		return "", err
	}
	destination, err := misc.PrepareDir(work, "local2-workdir")
	if err != nil {
		return "", err
	}
	archiveName := fmt.Sprintf("%s.tgz", moduleName)
	archiveFile, err := destination.Child(archiveName)
	if err != nil {
		return "", err
	}
	archive := archiveFile.Path()
	if err := archiveChart(chartCopy, destination, archiveName, moduleName, nil,
		false, opts.AllowExternalLinks, opts.ArchiveLimits); err != nil {
		return "", err
	}
	return archive, nil
}

func requireChartMetadata(dir string, allowExternal bool) error {
	source, err := misc.OpenChartSource(dir, allowExternal)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	f, err := source.OpenRegular("Chart.yaml")
	if err != nil {
		return fmt.Errorf("missing 'Chart.yaml'. Does not look like a Helm chart: %w", err)
	}
	return f.Close()
}

func extractChartInfoAt(source misc.RootedDir, name string, limits ...*archiveio.Limits) (string, string, error) {
	ba, err := tgz.ExtractChartMetadataAt(source, name, limits...)
	if err != nil {
		return "", "", err
	}
	if err := misc.CheckYAMLKeys(ba); err != nil {
		return "", "", fmt.Errorf("invalid Chart.yaml: %w", err)
	}
	var metadata chart.Metadata
	if err := yaml.Unmarshal(ba, &metadata); err != nil {
		return "", "", err
	}
	return metadata.Name, metadata.Version, nil
}

func validateChartArchiveSegment(field, value string) error {
	if err := misc.ValidateSafePathSegment(value); err != nil {
		return fmt.Errorf("invalid chart %s %q: %w", field, value, err)
	}
	return nil
}

// canonicalChartDigestAt hashes every regular file inside a chart archive keyed by its path
// below the top-level chart directory, sorted lexically, so identical charts produce identical
// digests across modules while any content difference causes a collision error.
func canonicalChartDigestAt(source misc.RootedDir, name string, limits ...*archiveio.Limits) (string, error) {
	f, err := source.OpenRegular(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	reader, err := archiveio.NewWithContext(context.Background(), f, limits...)
	if err != nil {
		return "", err
	}
	defer func() { _ = reader.Close() }()

	type entryDigest struct {
		relPath string
		sum     [32]byte
	}
	var entries []entryDigest
	seen := make(map[string]struct{})
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if !archiveio.IsLocalEntryName(header.Name) {
			return "", fmt.Errorf("archive entry %q is not a relative path inside the target folder", header.Name)
		}
		clean := path.Clean(header.Name)
		if header.Typeflag == tar.TypeDir {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return "", fmt.Errorf("archive contains unsupported entry type %q for %q", header.Typeflag, clean)
		}
		if _, dup := seen[clean]; dup {
			return "", fmt.Errorf("archive contains duplicate entry %q", clean)
		}
		seen[clean] = struct{}{}
		rel := clean
		if _, rest, ok := strings.Cut(clean, "/"); ok {
			rel = rest
		}
		h := sha256.New()
		if _, err := io.Copy(h, reader); err != nil {
			return "", err
		}
		var sum [32]byte
		copy(sum[:], h.Sum(nil))
		entries = append(entries, entryDigest{relPath: rel, sum: sum})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].relPath != entries[j].relPath {
			return entries[i].relPath < entries[j].relPath
		}
		return string(entries[i].sum[:]) < string(entries[j].sum[:])
	})
	total := sha256.New()
	for _, e := range entries {
		_, _ = fmt.Fprintf(total, "%d:%s:", len(e.relPath), e.relPath)
		_, _ = total.Write(e.sum[:])
	}
	return hex.EncodeToString(total.Sum(nil)), nil
}

func isHexCommitSHA(ref string) bool {
	if len(ref) != 40 {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func checkoutGitCommit(repoLocation, sha string) error {
	repo, err := git.PlainOpen(repoLocation)
	if err != nil {
		return err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return err
	}
	return wt.Checkout(&git.CheckoutOptions{Hash: plumbing.NewHash(sha)})
}
