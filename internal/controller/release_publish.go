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

package controller

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/archiveio"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"
	"maps"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Masterminds/semver/v3"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

const (
	servedRevisionFileName = "served-revision.txt"
	chartIndexAPIVersion   = "v1"
	chartAPIVersionV1      = "v1"
	chartAPIVersionV2      = "v2"
	// DefaultMaxServerPublishedBytes caps cumulative published chart and metadata
	// bytes across <serverRoot>/hr and <serverRoot>/meta (plus incoming digest) at
	// 120 MiB inside the default 200Mi works emptyDir, leaving headroom for one
	// serialized 40 MiB transient package staging directory (160 MiB worst case).
	DefaultMaxServerPublishedBytes int64 = 120 << 20
)

var chartDependencyAliasRE = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// chartMaintainer mirrors the Helm Chart.yaml maintainer entry for index generation.
type chartMaintainer struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	URL   string `json:"url,omitempty"`
}

// chartDependency mirrors the Helm Chart.yaml dependency entry for index generation.
type chartDependency struct {
	Name         string   `json:"name"`
	Version      string   `json:"version,omitempty"`
	Repository   string   `json:"repository"`
	Condition    string   `json:"condition,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	Enabled      bool     `json:"enabled,omitempty"`
	ImportValues []any    `json:"import-values,omitempty"`
	Alias        string   `json:"alias,omitempty"`
}

// chartMetadata mirrors the Helm Chart.yaml structure without pulling the full
// Helm SDK (and its WASM and OCI transitive dependencies) into the controller.
type chartMetadata struct {
	Name         string             `json:"name,omitempty"`
	Home         string             `json:"home,omitempty"`
	Sources      []string           `json:"sources,omitempty"`
	Version      string             `json:"version,omitempty"`
	Description  string             `json:"description,omitempty"`
	Keywords     []string           `json:"keywords,omitempty"`
	Maintainers  []*chartMaintainer `json:"maintainers,omitempty"`
	Icon         string             `json:"icon,omitempty"`
	APIVersion   string             `json:"apiVersion,omitempty"`
	Condition    string             `json:"condition,omitempty"`
	Tags         string             `json:"tags,omitempty"`
	AppVersion   string             `json:"appVersion,omitempty"`
	Deprecated   bool               `json:"deprecated,omitempty"`
	Annotations  map[string]string  `json:"annotations,omitempty"`
	KubeVersion  string             `json:"kubeVersion,omitempty"`
	Dependencies []*chartDependency `json:"dependencies,omitempty"`
	Type         string             `json:"type,omitempty"`
}

// chartVersion mirrors a Helm repository index entry without wall-clock timestamps
// so index.yaml bytes remain deterministic across reconciles.
type chartVersion struct {
	*chartMetadata
	URLs   []string `json:"urls"`
	Digest string   `json:"digest,omitempty"`
}

// chartIndexFile mirrors the Helm repository index.yaml wire format.
type chartIndexFile struct {
	APIVersion string                     `json:"apiVersion"`
	Entries    map[string][]*chartVersion `json:"entries"`
}

func newChartIndexFile() *chartIndexFile {
	return &chartIndexFile{
		APIVersion: chartIndexAPIVersion,
		Entries:    make(map[string][]*chartVersion),
	}
}

func sanitizeChartString(str string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, str)
}

func (m *chartMaintainer) validate() error {
	if m == nil {
		return errors.New("maintainers must not contain empty or null entries")
	}
	m.Name = sanitizeChartString(m.Name)
	m.Email = sanitizeChartString(m.Email)
	m.URL = sanitizeChartString(m.URL)
	return nil
}

func (d *chartDependency) validate() error {
	if d == nil {
		return errors.New("dependencies must not contain empty or null entries")
	}
	d.Name = sanitizeChartString(d.Name)
	d.Version = sanitizeChartString(d.Version)
	d.Repository = sanitizeChartString(d.Repository)
	d.Condition = sanitizeChartString(d.Condition)
	for i := range d.Tags {
		d.Tags[i] = sanitizeChartString(d.Tags[i])
	}
	if d.Alias != "" && !chartDependencyAliasRE.MatchString(d.Alias) {
		return fmt.Errorf("dependency %q has disallowed characters in alias", d.Name)
	}
	return nil
}

func (md *chartMetadata) validate() error {
	if md == nil {
		return errors.New("chart metadata is required")
	}
	md.Name = sanitizeChartString(md.Name)
	md.Description = sanitizeChartString(md.Description)
	md.Home = sanitizeChartString(md.Home)
	md.Icon = sanitizeChartString(md.Icon)
	md.Condition = sanitizeChartString(md.Condition)
	md.Tags = sanitizeChartString(md.Tags)
	md.AppVersion = sanitizeChartString(md.AppVersion)
	md.KubeVersion = sanitizeChartString(md.KubeVersion)
	for i := range md.Sources {
		md.Sources[i] = sanitizeChartString(md.Sources[i])
	}
	for i := range md.Keywords {
		md.Keywords[i] = sanitizeChartString(md.Keywords[i])
	}
	if md.APIVersion != chartAPIVersionV1 && md.APIVersion != chartAPIVersionV2 {
		return fmt.Errorf("chart apiVersion must be %q or %q", chartAPIVersionV1, chartAPIVersionV2)
	}
	if md.Name == "" {
		return errors.New("chart name is required")
	}
	if md.Name == "." || md.Name == ".." || md.Name != filepath.Base(md.Name) {
		return fmt.Errorf("chart name %q is invalid", md.Name)
	}
	if md.Version == "" {
		return errors.New("chart version is required")
	}
	if _, err := semver.NewVersion(md.Version); err != nil {
		return fmt.Errorf("chart version %q is invalid", md.Version)
	}
	switch md.Type {
	case "", "application", "library":
	default:
		return errors.New("chart type must be application or library")
	}
	for _, maintainer := range md.Maintainers {
		if err := maintainer.validate(); err != nil {
			return err
		}
	}
	seenDeps := make(map[string]struct{}, len(md.Dependencies))
	for _, dep := range md.Dependencies {
		if err := dep.validate(); err != nil {
			return err
		}
		key := dep.Name
		if dep.Alias != "" {
			key = dep.Alias
		}
		if _, exists := seenDeps[key]; exists {
			return fmt.Errorf("more than one dependency with name or alias %q", key)
		}
		seenDeps[key] = struct{}{}
	}
	return nil
}

func isLocalChartURL(u string) bool {
	return u != "" &&
		!strings.Contains(u, "/") &&
		!strings.Contains(u, `\`) &&
		!strings.Contains(u, ":") &&
		!strings.Contains(u, "..")
}

func (idx *chartIndexFile) add(md *chartMetadata, filename, digest string) error {
	if md != nil && md.APIVersion == "" {
		md.APIVersion = chartAPIVersionV1
	}
	if err := md.validate(); err != nil {
		return err
	}
	if !isLocalChartURL(filename) {
		return fmt.Errorf("chart filename %q must be a local relative filename", filename)
	}
	idx.Entries[md.Name] = append(idx.Entries[md.Name], &chartVersion{
		chartMetadata: md,
		URLs:          []string{filename},
		Digest:        digest,
	})
	return nil
}

func (idx *chartIndexFile) sortEntries() {
	for _, versions := range idx.Entries {
		slices.SortFunc(versions, func(a, b *chartVersion) int {
			va, _ := semver.NewVersion(a.Version)
			vb, _ := semver.NewVersion(b.Version)
			if c := vb.Compare(va); c != 0 {
				return c
			}
			return cmp.Compare(a.URLs[0], b.URLs[0])
		})
	}
}

func validateChartFileSegment(field, value string) error {
	if err := misc.ValidateSafePathSegment(value); err != nil {
		return fmt.Errorf("invalid chart %s: %w", field, err)
	}
	return nil
}

// stageAndPublishPackage fetches an OCI package artifact into a private staging directory,
// validates original.yaml, status.yaml, SetPackage, and every referenced module chart .tgz,
// rebuilds index.yaml locally with strictly local relative chart filenames and controller-computed
// SHA-256 digests, atomically publishes ONLY index.yaml and verified .tgz files into publishedDir,
// and persists original.yaml, status.yaml, and revision.txt into unserved releaseMetaDir.
func (r *ReleaseReconciler) stageAndPublishPackage(
	op *releaseOperation,
	ociArtifact *meta.Artifact,
	revision string,
	releaseHRDir string,
	releaseMetaDir string,
	publishedDir string,
) (*kubopackage.PckContainer, int64, ReconcileError) {
	incomingDigest := filepath.Base(publishedDir)
	var liveDigests []string
	canReclaim := false
	if hasOtherPublishedDirs(releaseHRDir, incomingDigest) {
		liveDigests, canReclaim = r.liveHelmRepositoryDigests(op)
	}

	r.publishMu.Lock()
	defer r.publishMu.Unlock()

	if canReclaim {
		// liveDigests comes from an authoritative live APIReader check on the
		// Release's HelmRepository (NotFound => none; live owned object =>
		// {annDigest, urlDigest}). Reclaim dead unserved directories immediately
		// under publishMu before staging or validating the incoming revision so
		// a subsequent fatal OCIImage error or ChartStorageLimit rejection
		// cannot leave superseded directories pinned on /works.
		for _, staleDir := range collectUnprotectedPublishedDirs(releaseHRDir, incomingDigest, liveDigests...) {
			if err := os.RemoveAll(staleDir); err != nil && !os.IsNotExist(err) {
				return nil, 0, NewReconcileError(
					fmt.Errorf("unable to reclaim unserved chart directory: %w", err), false, "LocalFS")
			}
		}
	}

	stagingRoot := filepath.Join(r.ServerRoot, "staging")
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		return nil, 0, NewReconcileError(fmt.Errorf("unable to create staging directory: %w", err), false, "LocalFS")
	}
	stageDir, err := os.MkdirTemp(stagingRoot, "pkg-*")
	if err != nil {
		return nil, 0, NewReconcileError(fmt.Errorf("unable to create package staging directory: %w", err), false, "LocalFS")
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	op.logger.V(1).Info("Will fetch artifact into staging", "artifact.URL", ociArtifact.URL, "location", stageDir)
	if err := r.Fetcher.Fetch(op.ctx, ociArtifact, stageDir); err != nil {
		return nil, 0, NewReconcileError(fmt.Errorf("unable to fetch artifact: %w", err), errors.Is(err, errPackageLimit), "OCIRepository")
	}

	// Validate package manifests and SetPackage BEFORE publishing anything or updating HelmRepository.
	pck := &kubopackage.Package{}
	originalSizes, err := r.Fetcher.LoadFile(stageDir, "original.yaml", pck)
	if err != nil {
		return nil, 0, NewReconcileError(fmt.Errorf("error while parsing package original.yaml file: %w", err), true, "OCIImage")
	}
	status := &kubopackage.Status{}
	statusSizes, err := r.Fetcher.LoadFile(stageDir, "status.yaml", status)
	if err != nil {
		return nil, 0, NewReconcileError(fmt.Errorf("error while parsing status.yaml file: %w", err), true, "OCIImage")
	}
	pckContainer := &kubopackage.PckContainer{}
	if err := pckContainer.SetPackage(pck, status, revision, r.opConfig(op), tmpl.PackageFunctions(r.AllowDNSLookups)); err != nil {
		return nil, 0, NewReconcileError(fmt.Errorf("error while loading package from image: %w", err), true, "OCIImage")
	}

	chartsByFile, rerr := collectExpectedCharts(pckContainer.Package.Modules, status)
	if rerr != nil {
		return nil, 0, rerr
	}

	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		return nil, 0, NewReconcileError(fmt.Errorf("unable to open staging root: %w", err), false, "LocalFS")
	}
	defer func() { _ = stageRoot.Close() }()

	sortedFiles := slices.Sorted(maps.Keys(chartsByFile))
	indexBytes, rerr := r.buildVerifiedChartIndex(op, stageRoot, sortedFiles, chartsByFile)
	if rerr != nil {
		return nil, 0, rerr
	}

	chartsAlreadyPublished := publishedChartsMatch(publishedDir, sortedFiles, indexBytes)

	// Count both revision.txt and future served-revision.txt along with existing peak replacement bytes.
	// Bill only raw on-disk manifest bytes against ChartStorageLimit; decoded alias weight applies to PackageCache.
	incomingMetaBytes := originalSizes.RawBytes + statusSizes.RawBytes + int64(len(revision))*2
	if rerr := r.checkPublishedStorageBudget(
		stageRoot, publishedDir, sortedFiles, indexBytes, incomingMetaBytes,
	); rerr != nil {
		return nil, 0, rerr
	}

	if !chartsAlreadyPublished {
		if rerr := publishChartsAtomically(stageRoot, releaseHRDir, publishedDir, sortedFiles, indexBytes); rerr != nil {
			return nil, 0, rerr
		}
	}

	if rerr := r.persistPackageMetadata(stageRoot, releaseMetaDir, revision); rerr != nil {
		return nil, 0, rerr
	}

	return pckContainer, originalSizes.CacheWeight + statusSizes.CacheWeight, nil
}

func collectExpectedCharts(
	modules []*kubopackage.Module, status *kubopackage.Status,
) (map[string]kubopackage.ChartRef, ReconcileError) {
	chartsByFile := make(map[string]kubopackage.ChartRef, len(modules))
	for _, module := range modules {
		chartRef, ok := status.ChartByModule[module.Name]
		if !ok {
			return nil, NewReconcileError(
				fmt.Errorf("missing chart entry for module '%s' in status.yaml", module.Name), true, "OCIImage")
		}
		if err := validateChartFileSegment("name", chartRef.Name); err != nil {
			return nil, NewReconcileError(fmt.Errorf("module '%s': %w", module.Name, err), true, "OCIImage")
		}
		if err := validateChartFileSegment("version", chartRef.Version); err != nil {
			return nil, NewReconcileError(fmt.Errorf("module '%s': %w", module.Name, err), true, "OCIImage")
		}
		tgzName := fmt.Sprintf("%s-%s.tgz", chartRef.Name, chartRef.Version)
		if len(tgzName) > 255 {
			return nil, NewReconcileError(
				fmt.Errorf("module '%s': chart archive filename exceeds 255 bytes", module.Name), true, "OCIImage")
		}
		if prev, exists := chartsByFile[tgzName]; exists && prev != chartRef {
			return nil, NewReconcileError(fmt.Errorf("chart archive filename collision on '%s'", tgzName), true, "OCIImage")
		}
		chartsByFile[tgzName] = chartRef
	}
	if len(status.ChartByModule) != len(modules) {
		return nil, NewReconcileError(errors.New("unexpected chart entry in status.yaml"), true, "OCIImage")
	}
	return chartsByFile, nil
}

func scaleArchiveBudget(base int64, mult int64, maxCap int64) int64 {
	if base <= 0 || mult <= 1 {
		return base
	}
	var scaled int64
	if base > math.MaxInt64/mult {
		scaled = math.MaxInt64
	} else {
		scaled = base * mult
	}
	if maxCap > 0 && scaled > maxCap {
		return max(base, maxCap)
	}
	return scaled
}

func (r *ReleaseReconciler) buildVerifiedChartIndex(
	op *releaseOperation,
	stageRoot *os.Root,
	sortedFiles []string,
	chartsByFile map[string]kubopackage.ChartRef,
) ([]byte, ReconcileError) {
	index := newChartIndexFile()
	perChartBase := r.Fetcher.archiveLimits()
	remaining := perChartBase
	if !remaining.Disabled {
		// Match CLI multi-chart extraction headroom (4x cumulative in-memory inspection
		// budget across module charts) while still enforcing the 1x per-chart limit and
		// 1x cumulative on-disk compressed archive limit.
		remaining.StreamSize = scaleArchiveBudget(perChartBase.StreamSize, 4, 0)
		remaining.ContentSize = scaleArchiveBudget(perChartBase.ContentSize, 4, 0)
		remaining.Entries = scaleArchiveBudget(perChartBase.Entries, 4, 1<<20)
	}
	maxMetaBytes := min(scaleArchiveBudget(r.Fetcher.limits.ManifestSize, 4, 0), r.maxServerPublishedBytes())
	if maxMetaBytes <= 0 {
		maxMetaBytes = 4 << 20
	}
	remainingMetaBytes := maxMetaBytes
	var totalArchiveBytes int64
	for _, tgzName := range sortedFiles {
		chartLimits := perChartBase
		if !remaining.Disabled {
			chartLimits.StreamSize = min(perChartBase.StreamSize, remaining.StreamSize)
			chartLimits.ContentSize = min(perChartBase.ContentSize, remaining.ContentSize)
			chartLimits.Entries = min(perChartBase.Entries, remaining.Entries)
		}
		md, digestHex, archiveBytes, stats, rerr := r.verifyStagedChartArchive(
			op, stageRoot, tgzName, chartsByFile[tgzName], &chartLimits, &remainingMetaBytes, totalArchiveBytes,
		)
		if rerr != nil {
			return nil, rerr
		}
		totalArchiveBytes += archiveBytes
		if !remaining.Disabled {
			remaining.StreamSize -= stats.StreamBytes
			remaining.ContentSize -= stats.ContentBytes
			remaining.Entries -= stats.Entries
		}
		if err := index.add(md, tgzName, digestHex); err != nil {
			return nil, NewReconcileError(fmt.Errorf("unable to index chart '%s'", tgzName), true, "OCIImage")
		}
	}
	index.sortEntries()
	maxIndexBytes := min(maxMetaBytes+256<<10, r.maxServerPublishedBytes())
	indexBytes, err := marshalBoundedChartIndex(index, maxIndexBytes)
	if err != nil {
		if errors.Is(err, errChartIndexTooLarge) {
			return nil, NewReconcileError(err, true, "OCIImage")
		}
		return nil, NewReconcileError(fmt.Errorf("unable to encode chart index: %w", err), false, "LocalFS")
	}
	return indexBytes, nil
}

var errChartIndexTooLarge = errors.New("generated chart index exceeds maximum allowed size")

type boundedIndexWriter struct {
	buf   bytes.Buffer
	limit int64
}

func (w *boundedIndexWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.limit-int64(w.buf.Len()) {
		return 0, errChartIndexTooLarge
	}
	return w.buf.Write(p)
}

func marshalBoundedChartIndex(index *chartIndexFile, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 4 << 20
	}
	w := &boundedIndexWriter{limit: maxBytes}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(index); err != nil {
		return nil, err
	}
	out, err := yaml.JSONToYAML(w.buf.Bytes())
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > maxBytes {
		return nil, errChartIndexTooLarge
	}
	return out, nil
}

func (r *ReleaseReconciler) verifyStagedChartArchive(
	op *releaseOperation,
	stageRoot *os.Root,
	tgzName string,
	expected kubopackage.ChartRef,
	chartLimits *archiveio.Limits,
	remainingMetaBytes *int64,
	usedArchiveBytes int64,
) (*chartMetadata, string, int64, archiveio.Stats, ReconcileError) {
	info, err := stageRoot.Lstat(tgzName)
	if err != nil || !info.Mode().IsRegular() {
		return nil, "", 0, archiveio.Stats{}, NewReconcileError(fmt.Errorf("missing chart archive '%s' in package", tgzName), true, "OCIImage")
	}
	if !chartLimits.Disabled {
		if info.Size() > r.Fetcher.limits.ContentSize {
			return nil, "", 0, archiveio.Stats{}, NewReconcileError(fmt.Errorf("chart archive '%s' exceeds size limit", tgzName), true, "OCIImage")
		}
		if info.Size() > r.Fetcher.limits.ContentSize-usedArchiveBytes {
			return nil, "", 0, archiveio.Stats{}, NewReconcileError(errors.New("package chart archives exceed cumulative size limit"), true, "OCIImage")
		}
		if chartLimits.StreamSize <= 0 || chartLimits.ContentSize <= 0 || chartLimits.Entries <= 0 {
			return nil, "", 0, archiveio.Stats{}, NewReconcileError(errors.New("package chart archives exceed cumulative extraction limits"), true, "OCIImage")
		}
		if remainingMetaBytes != nil && *remainingMetaBytes <= 0 {
			return nil, "", 0, archiveio.Stats{}, NewReconcileError(errors.New("package chart metadata exceeds cumulative size limit"), true, "OCIImage")
		}
	}
	f, err := stageRoot.Open(tgzName)
	if err != nil {
		return nil, "", 0, archiveio.Stats{}, NewReconcileError(fmt.Errorf("unable to open chart archive '%s'", tgzName), true, "OCIImage")
	}
	defer func() { _ = f.Close() }()
	hasher := sha256.New()
	if _, copyErr := io.Copy(hasher, io.LimitReader(f, r.Fetcher.limits.ContentSize+1)); copyErr != nil {
		return nil, "", 0, archiveio.Stats{}, NewReconcileError(fmt.Errorf("unable to hash chart archive '%s'", tgzName), true, "OCIImage")
	}
	if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
		return nil, "", 0, archiveio.Stats{}, NewReconcileError(fmt.Errorf("unable to inspect chart archive '%s'", tgzName), true, "OCIImage")
	}
	chartYAML, stats, metaErr := archiveio.ExtractChartMetadataWithStats(op.ctx, f, chartLimits)
	if metaErr != nil {
		return nil, "", 0, stats, NewReconcileError(fmt.Errorf("invalid chart archive '%s': %w", tgzName, metaErr), true, "OCIImage")
	}
	metaLimit := 0
	if !chartLimits.Disabled {
		capBytes := r.Fetcher.limits.ManifestSize
		if remainingMetaBytes != nil && *remainingMetaBytes < capBytes {
			capBytes = *remainingMetaBytes
		}
		if capBytes <= 0 {
			return nil, "", 0, stats, NewReconcileError(errors.New("package chart metadata exceeds cumulative size limit"), true, "OCIImage")
		}
		metaLimit = int(capBytes)
	}
	yamlStats, yamlErr := misc.CheckYAMLKeysWithLimit(chartYAML, metaLimit)
	if yamlErr != nil {
		return nil, "", 0, stats, NewReconcileError(fmt.Errorf("invalid Chart.yaml in '%s'", tgzName), true, "OCIImage")
	}
	if !chartLimits.Disabled && remainingMetaBytes != nil {
		*remainingMetaBytes -= max(int64(len(chartYAML)), int64(yamlStats.DecodedBytes))
	}
	var md chartMetadata
	if yaml.Unmarshal(chartYAML, &md) != nil {
		return nil, "", 0, stats, NewReconcileError(fmt.Errorf("invalid Chart.yaml in '%s'", tgzName), true, "OCIImage")
	}
	if md.Name != expected.Name || md.Version != expected.Version {
		return nil, "", 0, stats, NewReconcileError(
			fmt.Errorf("chart archive '%s' metadata does not match status.yaml", tgzName), true, "OCIImage")
	}
	return &md, hex.EncodeToString(hasher.Sum(nil)), info.Size(), stats, nil
}

func (r *ReleaseReconciler) maxServerPublishedBytes() int64 {
	if r.MaxServerPublishedBytes > 0 {
		return r.MaxServerPublishedBytes
	}
	return DefaultMaxServerPublishedBytes
}

// liveHelmRepositoryDigests reads the Release's live HelmRepository around the
// informer cache (via APIReader when configured) so reclamation never deletes a
// digest that Flux is actively serving even if served-revision.txt failed to
// update on a prior reconcile. Any non-NotFound API error, unowned object, or
// missing/unparseable package-revision annotation or Spec.URL fails safe by
// returning canReclaim=false so nothing is reclaimed.
func (r *ReleaseReconciler) liveHelmRepositoryDigests(op *releaseOperation) ([]string, bool) {
	if op == nil {
		return nil, false
	}
	return r.liveHelmRepositoryDigestsForRelease(op.ctx, op.release, op.helmRepositoryName)
}

func (r *ReleaseReconciler) liveHelmRepositoryDigestsForRelease(
	ctx context.Context, rel *kv1alpha1.Release, hrName string,
) ([]string, bool) {
	reader := r.reader()
	if reader == nil || rel == nil || hrName == "" {
		return nil, false
	}
	hr := &sourcev1.HelmRepository{}
	err := reader.Get(ctx, types.NamespacedName{Name: hrName, Namespace: rel.Namespace}, hr)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, true
		}
		return nil, false
	}
	if !metav1.IsControlledBy(hr, rel) {
		return nil, false
	}
	rev := strings.TrimSpace(hr.GetAnnotations()[packageRevisionAnnotation])
	_, annDigest, err := kubopackage.ExtractRevisionDigest(rev)
	if err != nil || annDigest == "" {
		return nil, false
	}
	urlDigest := extractHelmRepositoryURLDigest(hr.Spec.URL)
	if urlDigest == "" {
		return nil, false
	}
	if urlDigest == annDigest {
		return []string{annDigest}, true
	}
	return []string{annDigest, urlDigest}, true
}

func readDigestFromRevisionFile(filePath string) string {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return ""
	}
	_, digest, err := kubopackage.ExtractRevisionDigest(strings.TrimSpace(string(raw)))
	if err != nil {
		return ""
	}
	return digest
}

// pruneSupersededWhenHelmRepoReady prunes dead older digest directories when the
// companion HelmRepository is already Ready on its current revision (or absent),
// preventing a broken or suspended subsequent OCI tag from pinning 2x /works storage.
func (r *ReleaseReconciler) pruneSupersededWhenHelmRepoReady(op *releaseOperation, releaseHRDir, releaseMetaDir string) {
	if r.ServerRoot == "" || op == nil || op.release == nil || op.helmRepositoryName == "" {
		return
	}
	reader := r.reader()
	if reader == nil {
		return
	}
	hr := &sourcev1.HelmRepository{}
	if err := reader.Get(op.ctx, types.NamespacedName{Name: op.helmRepositoryName, Namespace: op.release.Namespace}, hr); err != nil {
		return
	}
	if !metav1.IsControlledBy(hr, op.release) || !hr.DeletionTimestamp.IsZero() || hr.Status.Artifact == nil {
		return
	}
	if staleReady(hr.Status.Conditions, hr.Status.ObservedGeneration, hr.Generation) {
		return
	}
	ready := false
	for _, c := range hr.Status.Conditions {
		if c.Type == "Ready" && c.Status == metav1.ConditionTrue {
			ready = true
			break
		}
	}
	if !ready {
		return
	}
	rev := strings.TrimSpace(hr.GetAnnotations()[packageRevisionAnnotation])
	_, annDigest, err := kubopackage.ExtractRevisionDigest(rev)
	if err != nil || annDigest == "" || extractHelmRepositoryURLDigest(hr.Spec.URL) != annDigest {
		return
	}
	if hasOtherPublishedDirs(releaseHRDir, annDigest) {
		_ = r.markServedRevisionAndPrune(releaseHRDir, releaseMetaDir, rev, annDigest)
	}
}

func extractHelmRepositoryURLDigest(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	seg := path.Base(strings.TrimSuffix(u.Path, "/"))
	if seg == "" || seg == "." || seg == "/" {
		return ""
	}
	_, digest, err := kubopackage.ExtractRevisionDigest("0@sha256:" + seg)
	if err != nil {
		return ""
	}
	return digest
}

func isDigestDirName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") {
		return false
	}
	_, digest, err := kubopackage.ExtractRevisionDigest("0@sha256:" + name)
	return err == nil && digest == name
}

func hasOtherPublishedDirs(releaseHRDir, incomingDigest string) bool {
	entries, err := os.ReadDir(releaseHRDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == incomingDigest || strings.HasPrefix(name, ".") {
			continue
		}
		if entry.IsDir() {
			return true
		}
	}
	return false
}

// findReclaimableDirsForStage returns unserved digest directories under
// releaseHRDir that can be reclaimed before publishing incomingDigest. When
// served-revision.txt does not exist yet (before the Release reaches its first
// Ready), every unserved hex digest directory other than incomingDigest and any
// digest currently referenced by the live HelmRepository is reclaimable so rapid
// revision changes before first Ready cannot exhaust the global storage budget.
func findReclaimableDirsForStage(
	releaseHRDir, releaseMetaDir, incomingDigest string, extraProtectedDigests ...string,
) []string {
	raw, err := os.ReadFile(filepath.Join(releaseMetaDir, servedRevisionFileName))
	if err == nil {
		_, servedDigest, parseErr := kubopackage.ExtractRevisionDigest(strings.TrimSpace(string(raw)))
		if parseErr != nil || servedDigest == "" {
			return nil
		}
		return collectUnprotectedPublishedDirs(releaseHRDir, incomingDigest, append([]string{servedDigest}, extraProtectedDigests...)...)
	}
	if !os.IsNotExist(err) {
		return nil
	}
	return collectUnprotectedPublishedDirs(releaseHRDir, incomingDigest, extraProtectedDigests...)
}

func collectUnprotectedPublishedDirs(releaseHRDir, incomingDigest string, extraProtectedDigests ...string) []string {
	entries, err := os.ReadDir(releaseHRDir)
	if err != nil {
		return nil
	}
	protected := make(map[string]bool, 1+len(extraProtectedDigests))
	protected[incomingDigest] = true
	for _, d := range extraProtectedDigests {
		if d != "" {
			protected[d] = true
		}
	}
	var reclaimable []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || protected[name] || !isDigestDirName(name) {
			continue
		}
		reclaimable = append(reclaimable, filepath.Join(releaseHRDir, name))
	}
	return reclaimable
}

const servedRevisionReserveFileName = ".served-revision.reserve"

// markServedRevisionAndPrune records revision as the actively served HelmRepository
// digest in meta/<ns>/<rel>/served-revision.txt and prunes older digest directories
// under publishMu so storage accounting and cleanup stay serialized. It skips
// redundant writes on steady-state reconciles, re-verifies ChartStorageLimit under
// publishMu before writing served-revision.txt, and aborts without pruning if writing
// the served marker fails.
func (r *ReleaseReconciler) markServedRevisionAndPrune(
	releaseHRDir, releaseMetaDir, revision, keepDigest string,
) ReconcileError {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	reservePath := filepath.Join(releaseMetaDir, servedRevisionReserveFileName)
	servedPath := filepath.Join(releaseMetaDir, servedRevisionFileName)
	existing, err := os.ReadFile(servedPath)
	if err != nil || strings.TrimSpace(string(existing)) != revision {
		if err := ensureTransientDir(releaseMetaDir); err != nil {
			return NewReconcileError(fmt.Errorf("unable to prepare served revision marker: %w", err), false, "LocalFS")
		}
		reclaimable := collectUnprotectedPublishedDirs(releaseHRDir, keepDigest)
		if rerr := r.checkPublishedStorageBudget(nil, "", nil, nil, int64(len(revision)), reservePath, servedPath); rerr != nil {
			if len(reclaimable) == 0 {
				return rerr
			}
			pruneOldPublishedDirs(releaseHRDir, keepDigest)
			if rerr2 := r.checkPublishedStorageBudget(nil, "", nil, nil, int64(len(revision)), reservePath, servedPath); rerr2 != nil {
				return rerr2
			}
		}
		if err := writeFileAtomic(releaseMetaDir, servedRevisionFileName, []byte(revision)); err != nil {
			return NewReconcileError(fmt.Errorf("unable to store served revision marker: %w", err), false, "LocalFS")
		}
	}
	_ = os.Remove(reservePath)
	pruneOldPublishedDirs(releaseHRDir, keepDigest)
	return nil
}

// checkPublishedStorageBudget verifies that peak concurrent storage across
// <serverRoot>/hr and <serverRoot>/meta plus incoming chart and metadata writes
// stays within maxServerPublishedBytes. Only reclaimable unserved directories
// (deleted before publish) are excluded, while any existing publishedDir and
// releaseMetaDir bytes remain counted so atomic replacement overlap stays bounded.
func (r *ReleaseReconciler) checkPublishedStorageBudget(
	stageRoot *os.Root,
	publishedDir string,
	sortedFiles []string,
	indexBytes []byte,
	incomingMetaBytes int64,
	reclaimableDirs ...string,
) ReconcileError {
	chartsAlreadyPublished := publishedChartsMatch(publishedDir, sortedFiles, indexBytes)
	limit := r.maxServerPublishedBytes()
	var newBytes int64
	if incomingMetaBytes > 0 {
		if incomingMetaBytes > limit {
			return NewReconcileError(
				fmt.Errorf("published chart storage exceeds limit of %d bytes", limit), false, "ChartStorageLimit")
		}
		newBytes += incomingMetaBytes
	}
	if !chartsAlreadyPublished {
		indexSize := int64(len(indexBytes))
		if indexSize > limit-newBytes {
			return NewReconcileError(
				fmt.Errorf("published chart storage exceeds limit of %d bytes", limit), false, "ChartStorageLimit")
		}
		newBytes += indexSize
		for _, tgzName := range sortedFiles {
			info, err := stageRoot.Lstat(tgzName)
			if err != nil {
				return NewReconcileError(fmt.Errorf("unable to stat staged chart archive '%s'", tgzName), false, "LocalFS")
			}
			if info.Size() > limit-newBytes {
				return NewReconcileError(
					fmt.Errorf("published chart storage exceeds limit of %d bytes", limit), false, "ChartStorageLimit")
			}
			newBytes += info.Size()
		}
	}
	hrRoot := filepath.Join(r.ServerRoot, "hr")
	excludes := make(map[string]bool, len(reclaimableDirs))
	for _, dir := range reclaimableDirs {
		excludes[filepath.Clean(dir)] = true
	}
	hrBytes, err := publishedDiskUsageExcluding(hrRoot, excludes)
	if err != nil {
		return NewReconcileError(fmt.Errorf("unable to measure published chart storage: %w", err), false, "LocalFS")
	}
	metaRoot := filepath.Join(r.ServerRoot, "meta")
	metaBytes, err := publishedDiskUsageExcluding(metaRoot, excludes)
	if err != nil {
		return NewReconcileError(fmt.Errorf("unable to measure published metadata storage: %w", err), false, "LocalFS")
	}
	if hrBytes > limit || metaBytes > limit-hrBytes || newBytes > limit-hrBytes-metaBytes {
		if r.pruneOrphanedPublishedDirs() {
			hrBytes, err = publishedDiskUsageExcluding(hrRoot, excludes)
			if err != nil {
				return NewReconcileError(fmt.Errorf("unable to measure published chart storage: %w", err), false, "LocalFS")
			}
			metaBytes, err = publishedDiskUsageExcluding(metaRoot, excludes)
			if err != nil {
				return NewReconcileError(fmt.Errorf("unable to measure published metadata storage: %w", err), false, "LocalFS")
			}
		}
		if hrBytes > limit || metaBytes > limit-hrBytes || newBytes > limit-hrBytes-metaBytes {
			return NewReconcileError(
				fmt.Errorf("published chart storage exceeds limit of %d bytes", limit), false, "ChartStorageLimit")
		}
	}
	return nil
}

func (r *ReleaseReconciler) cleanupReleaseServerDirs(logger logr.Logger, helmRepositoryFolder, metaFolder string) {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	if helmRepositoryFolder != "" {
		if err := misc.SafeRemove(helmRepositoryFolder); err != nil {
			logger.Error(err, "Failed to remove helm repository folder", "folder", helmRepositoryFolder)
		}
	}
	if metaFolder != "" {
		if err := misc.SafeRemove(metaFolder); err != nil {
			logger.Error(err, "Failed to remove package metadata folder", "folder", metaFolder)
		}
	}
}

func (r *ReleaseReconciler) activeServedRevision(op *releaseOperation, metaFolder string) (string, error) {
	// Prefer the UID-controlled HelmRepository annotation when an API reader is available so
	// a finalizer-stripped Delete+Recreate cannot inherit a stale served-revision.txt file.
	reader := r.reader()
	if op != nil && reader != nil && op.helmRepositoryName != "" {
		hr := &sourcev1.HelmRepository{}
		err := reader.Get(op.ctx, types.NamespacedName{Namespace: op.release.Namespace, Name: op.helmRepositoryName}, hr)
		if err != nil {
			if apierrors.IsNotFound(err) || absentKind(err) {
				return "", nil
			}
			return "", err
		}
		if !metav1.IsControlledBy(hr, op.release) {
			return "", nil
		}
		if served := strings.TrimSpace(hr.GetAnnotations()[packageRevisionAnnotation]); served != "" {
			return served, nil
		}
	}
	// Fall back to served-revision.txt for legacy HelmRepositories lacking the revision annotation.
	if metaFolder != "" {
		if data, err := os.ReadFile(filepath.Join(metaFolder, servedRevisionFileName)); err == nil {
			if served := strings.TrimSpace(string(data)); served != "" {
				return served, nil
			}
		}
	}
	return "", nil
}

// pruneOrphanedPublishedDirs sweeps hr/<ns>/<rel> and meta/<ns>/<rel> directories whose Release
// object no longer exists in Kubernetes (for example after finalizer tampering). Caller holds publishMu.
func (r *ReleaseReconciler) pruneOrphanedPublishedDirs() bool {
	reader := r.reader()
	if r.ServerRoot == "" || reader == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	removed := false
	seen := make(map[types.NamespacedName]*kv1alpha1.Release)
	checked := make(map[types.NamespacedName]bool)
	for _, sub := range []string{"hr", "meta"} {
		root := filepath.Join(r.ServerRoot, sub)
		nsEntries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, nsEntry := range nsEntries {
			if !nsEntry.IsDir() {
				continue
			}
			relEntries, err := os.ReadDir(filepath.Join(root, nsEntry.Name()))
			if err != nil {
				continue
			}
			for _, relEntry := range relEntries {
				if !relEntry.IsDir() {
					continue
				}
				key := types.NamespacedName{Namespace: nsEntry.Name(), Name: relEntry.Name()}
				rel, wasChecked := seen[key], checked[key]
				if !wasChecked {
					checked[key] = true
					fetched := &kv1alpha1.Release{}
					if getErr := reader.Get(ctx, key, fetched); getErr == nil {
						rel = fetched
					} else if !apierrors.IsNotFound(getErr) {
						// Fail-safe on transient API read error: keep directory intact.
						continue
					}
					seen[key] = rel
				}
				relPath := filepath.Join(root, key.Namespace, key.Name)
				if rel == nil {
					if err := misc.SafeRemove(relPath); err == nil {
						removed = true
					}
					continue
				}
				if sub == "hr" && r.pruneUnservedDirsForLiveRelease(ctx, rel, relPath) {
					removed = true
				}
			}
		}
	}
	return removed
}

func (r *ReleaseReconciler) pruneUnservedDirsForLiveRelease(ctx context.Context, rel *kv1alpha1.Release, relHRDir string) bool {
	hrName := fmt.Sprintf(HelmRepositoryNameFormat, rel.Name)
	liveDigests, canReclaim := r.liveHelmRepositoryDigestsForRelease(ctx, rel, hrName)
	if !canReclaim {
		return false
	}
	relMetaDir := filepath.Join(r.ServerRoot, "meta", rel.Namespace, rel.Name)
	revDigest := readDigestFromRevisionFile(filepath.Join(relMetaDir, "revision.txt"))
	keepDigest := revDigest
	extra := liveDigests
	if rel.Spec.Suspended {
		if served := readDigestFromRevisionFile(filepath.Join(relMetaDir, servedRevisionFileName)); served != "" {
			extra = append(extra, served)
		}
	}
	if keepDigest == "" {
		if len(extra) == 0 {
			return false
		}
		keepDigest = extra[0]
	}
	removed := false
	for _, staleDir := range collectUnprotectedPublishedDirs(relHRDir, keepDigest, extra...) {
		if err := os.RemoveAll(staleDir); err == nil {
			removed = true
		}
	}
	return removed
}

func publishedDiskUsageExcluding(rootDir string, excludeDirs map[string]bool) (int64, error) {
	var total int64
	err := filepath.WalkDir(rootDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			if excludeDirs[filepath.Clean(p)] {
				return filepath.SkipDir
			}
			return nil
		}
		if excludeDirs[filepath.Clean(p)] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func publishChartsAtomically(
	stageRoot *os.Root, releaseHRDir, publishedDir string, sortedFiles []string, indexBytes []byte,
) ReconcileError {
	if err := ensureTransientDir(releaseHRDir); err != nil {
		return NewReconcileError(fmt.Errorf("unable to prepare helm repository folder: %w", err), false, "LocalFS")
	}
	if publishedChartsMatch(publishedDir, sortedFiles, indexBytes) {
		return nil
	}
	tmpPubDir, err := os.MkdirTemp(releaseHRDir, ".pub-*")
	if err != nil {
		return NewReconcileError(fmt.Errorf("unable to create publish temp folder: %w", err), false, "LocalFS")
	}
	defer func() { _ = os.RemoveAll(tmpPubDir) }()

	pubRoot, err := os.OpenRoot(tmpPubDir)
	if err != nil {
		return NewReconcileError(fmt.Errorf("unable to open publish root: %w", err), false, "LocalFS")
	}
	for _, tgzName := range sortedFiles {
		if err := copyFileBetweenRoots(stageRoot, tgzName, pubRoot, tgzName); err != nil {
			_ = pubRoot.Close()
			return NewReconcileError(fmt.Errorf("unable to publish chart archive '%s': %w", tgzName, err), false, "LocalFS")
		}
	}
	if err := writeFileInRoot(pubRoot, "index.yaml", indexBytes); err != nil {
		_ = pubRoot.Close()
		return NewReconcileError(fmt.Errorf("unable to write chart index: %w", err), false, "LocalFS")
	}
	if err := pubRoot.Close(); err != nil {
		return NewReconcileError(fmt.Errorf("unable to close publish root: %w", err), false, "LocalFS")
	}
	return swapPublishedDir(tmpPubDir, publishedDir)
}

func publishedChartsMatch(publishedDir string, sortedFiles []string, indexBytes []byte) bool {
	pubRoot, err := os.OpenRoot(publishedDir)
	if err != nil {
		return false
	}
	defer func() { _ = pubRoot.Close() }()
	existingIndex, err := readFileFromRoot(pubRoot, "index.yaml", int64(len(indexBytes))+1)
	if err != nil || !bytes.Equal(existingIndex, indexBytes) {
		return false
	}
	for _, tgzName := range sortedFiles {
		info, err := pubRoot.Lstat(tgzName)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func swapPublishedDir(tmpPubDir, publishedDir string) ReconcileError {
	if err := os.Rename(tmpPubDir, publishedDir); err == nil {
		return nil
	}
	if _, statErr := os.Lstat(publishedDir); statErr != nil {
		return NewReconcileError(fmt.Errorf("unable to publish chart folder: %w", statErr), false, "LocalFS")
	}
	backupDir := tmpPubDir + ".old"
	if err := os.Rename(publishedDir, backupDir); err != nil {
		return NewReconcileError(fmt.Errorf("unable to stage existing chart folder replacement: %w", err), false, "LocalFS")
	}
	if err := os.Rename(tmpPubDir, publishedDir); err != nil {
		_ = os.Rename(backupDir, publishedDir)
		return NewReconcileError(fmt.Errorf("unable to publish chart folder: %w", err), false, "LocalFS")
	}
	_ = os.RemoveAll(backupDir)
	return nil
}

func (r *ReleaseReconciler) persistPackageMetadata(
	stageRoot *os.Root, releaseMetaDir, revision string,
) ReconcileError {
	if err := ensureTransientDir(releaseMetaDir); err != nil {
		return NewReconcileError(fmt.Errorf("unable to prepare package metadata folder: %w", err), false, "LocalFS")
	}
	metaRoot, err := os.OpenRoot(releaseMetaDir)
	if err != nil {
		return NewReconcileError(fmt.Errorf("unable to open package metadata folder: %w", err), false, "LocalFS")
	}
	if err := metaRoot.Remove("revision.txt"); err != nil && !os.IsNotExist(err) {
		_ = metaRoot.Close()
		return NewReconcileError(fmt.Errorf("unable to clear stale revision marker: %w", err), false, "LocalFS")
	}
	if err := metaRoot.Close(); err != nil {
		return NewReconcileError(fmt.Errorf("unable to close package metadata folder: %w", err), false, "LocalFS")
	}
	for _, name := range []string{"original.yaml", "status.yaml"} {
		data, err := readFileFromRoot(stageRoot, name, r.Fetcher.limits.ManifestSize)
		if err != nil {
			return NewReconcileError(fmt.Errorf("unable to read staged %s: %w", name, err), false, "LocalFS")
		}
		if err := writeFileAtomic(releaseMetaDir, name, data); err != nil {
			return NewReconcileError(fmt.Errorf("unable to store %s: %w", name, err), false, "LocalFS")
		}
	}
	reserveBytes := len(revision)
	if info, statErr := os.Stat(filepath.Join(releaseMetaDir, servedRevisionFileName)); statErr == nil && info.Mode().IsRegular() {
		if int64(reserveBytes) <= info.Size() {
			reserveBytes = 0
		} else {
			reserveBytes -= int(info.Size())
		}
	}
	if reserveBytes > 0 {
		if err := writeFileAtomic(releaseMetaDir, servedRevisionReserveFileName, make([]byte, reserveBytes)); err != nil {
			return NewReconcileError(fmt.Errorf("unable to reserve served revision storage: %w", err), false, "LocalFS")
		}
	} else {
		_ = os.Remove(filepath.Join(releaseMetaDir, servedRevisionReserveFileName))
	}
	if err := writeFileAtomic(releaseMetaDir, "revision.txt", []byte(revision)); err != nil {
		return NewReconcileError(fmt.Errorf("unable to store revision marker: %w", err), false, "LocalFS")
	}
	return nil
}

// pruneOldPublishedDirs removes previous revision chart directories once HelmRepository
// has reconciled to the current revision digest.
func pruneOldPublishedDirs(releaseHRDir, keepDigest string) {
	entries, err := os.ReadDir(releaseHRDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == keepDigest || name == ".transient" {
			continue
		}
		_ = os.RemoveAll(filepath.Join(releaseHRDir, name))
	}
}

func ensureTransientDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	marker := filepath.Join(dir, ".transient")
	if _, err := os.Lstat(marker); err == nil {
		return nil
	}
	return os.WriteFile(marker, nil, 0o600)
}

func copyFileBetweenRoots(srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string) error {
	in, err := srcRoot.Open(srcName)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := dstRoot.OpenFile(dstName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func writeFileInRoot(root *os.Root, name string, data []byte) error {
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := out.Write(data)
	closeErr := out.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func readFileFromRoot(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, packageLimitf("the file is more than the limit of %d bytes", limit)
	}
	return data, nil
}

func writeFileAtomic(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
