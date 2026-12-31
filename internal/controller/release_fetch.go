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
	"context"
	_ "crypto/sha256" // digest algorithms of source-controller
	_ "crypto/sha512"
	"errors"
	"fmt"
	"io"
	"kubocd/internal/archiveio"
	"kubocd/internal/misc"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fluxcd/pkg/apis/meta"
	"github.com/hashicorp/go-retryablehttp"
	"github.com/opencontainers/go-digest"
	_ "github.com/opencontainers/go-digest/blake3" // digest algorithm of source-controller
)

// PackageLimits bounds what the controller takes in from the package of a
// Release.
type PackageLimits struct {
	// ArtifactSize is the most bytes of the archive that source-controller
	// serves.
	ArtifactSize int64
	// ContentSize is the most bytes that the files of the archive hold.
	ContentSize int64
	// Entries is the most entries of the archive.
	Entries int
	// ManifestSize is the most bytes of original.yaml, and of status.yaml.
	ManifestSize int64
}

// DefaultPackageLimits are the defaults of the flags of the controller.
var DefaultPackageLimits = PackageLimits{ArtifactSize: 20 << 20, ContentSize: 40 << 20, Entries: 1000, ManifestSize: 1 << 20}

// Validate refuses a limit that is not positive, or too large to be counted.
func (l PackageLimits) Validate() error {
	if l.ArtifactSize <= 0 || l.ArtifactSize > math.MaxInt64/2 {
		return fmt.Errorf("the artifact limit must be a positive number of bytes, up to %d", int64(math.MaxInt64/2))
	}
	if l.ContentSize <= 0 || l.ContentSize > math.MaxInt64/2 {
		return fmt.Errorf("the content limit must be a positive number of bytes, up to %d", int64(math.MaxInt64/2))
	}
	if l.Entries <= 0 || l.Entries > maxPackageEntries {
		return fmt.Errorf("the entry limit must be a positive number, up to %d", maxPackageEntries)
	}
	if l.ManifestSize <= 0 || l.ManifestSize > misc.MaxYAMLDecodedBytes {
		return fmt.Errorf("the manifest limit must be a positive number of bytes, up to %d", int64(misc.MaxYAMLDecodedBytes))
	}
	return nil
}

// maxPackageEntries bounds the entry limit, so that the stream limit can be
// counted.
const maxPackageEntries = 1 << 20

// streamLimit is the most bytes of the uncompressed tar stream: the content,
// 4 KiB per entry for its header, a PAX header and their padding, and 1 MiB
// for the end of the archive.
func (l PackageLimits) streamLimit() int64 {
	return l.ContentSize + int64(l.Entries)*(4<<10) + 1<<20
}

// errPackageLimit is matched, with errors.Is, by the refusal of a package
// past a limit. The same artifact is refused the same way.
var errPackageLimit = errors.New("package limit")

type packageLimitError struct {
	msg string
}

func (e *packageLimitError) Error() string {
	return e.msg
}

func (e *packageLimitError) Is(target error) bool {
	return target == errPackageLimit
}

func packageLimitf(format string, args ...interface{}) error {
	return &packageLimitError{msg: fmt.Sprintf(format, args...)}
}

// fetchTimeout bounds a fetch, the retries of its download included.
const fetchTimeout = 5 * time.Minute

// PackageFetcher downloads the package artifacts that source-controller
// serves, checks their digest and extracts them, within its limits.
type PackageFetcher struct {
	limits            PackageLimits
	hostnameOverwrite string
	stagingDir        string
	client            *retryablehttp.Client
	timeout           time.Duration
}

// SetStagingDir directs transient artifact downloads into dir (for example
// <serverRoot>/staging, swept on controller startup) instead of the OS temp dir.
func (f *PackageFetcher) SetStagingDir(dir string) {
	f.stagingDir = dir
}

// NewPackageFetcher returns a fetcher that retries a failed download up to
// retries times, 5 to 30 seconds apart unless a Retry-After header asks for
// another wait, and sends it to hostnameOverwrite when set.
func NewPackageFetcher(limits PackageLimits, retries int, hostnameOverwrite string) *PackageFetcher {
	client := retryablehttp.NewClient()
	client.RetryWaitMin = 5 * time.Second
	client.RetryWaitMax = 30 * time.Second
	client.RetryMax = retries
	client.Logger = nil
	return &PackageFetcher{limits: limits, hostnameOverwrite: hostnameOverwrite, client: client, timeout: fetchTimeout}
}

// Fetch downloads the artifact, checks its digest, and extracts it into
// folder. A refusal on a limit matches errPackageLimit.
func (f *PackageFetcher) Fetch(ctx context.Context, artifact *meta.Artifact, folder string) error {
	if artifact.Size != nil && *artifact.Size > f.limits.ArtifactSize {
		return packageLimitf("the package artifact is %d bytes, more than the limit of %d bytes", *artifact.Size, f.limits.ArtifactSize)
	}
	if f.stagingDir != "" {
		if err := os.MkdirAll(f.stagingDir, 0o700); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp(f.stagingDir, "kubocd-package-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	archive := filepath.Join(tmp, "package.tgz")
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	if err := f.download(ctx, artifact, archive); err != nil {
		return err
	}
	return f.extract(ctx, archive, folder)
}

// download writes the artifact into the file archive, and checks its digest.
// It stops reading one byte past the limit.
func (f *PackageFetcher) download(ctx context.Context, artifact *meta.Artifact, archive string) error {
	expected, err := artifactDigest(artifact.Digest)
	if err != nil {
		return err
	}
	address := artifact.URL
	if f.hostnameOverwrite != "" {
		u, err := url.Parse(address)
		if err != nil {
			return fmt.Errorf("invalid artifact URL: %w", err)
		}
		u.Host = f.hostnameOverwrite
		address = u.String()
	}
	request, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return fmt.Errorf("failed to create the request of the artifact: %w", err)
	}
	response, err := f.client.Do(request)
	if err != nil {
		return fmt.Errorf("failed to download the artifact: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to download the artifact (status: %s)", response.Status)
	}
	file, err := os.OpenFile(archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	verifier := expected.Verifier()
	written, err := io.Copy(io.MultiWriter(file, verifier), io.LimitReader(response.Body, f.limits.ArtifactSize+1))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("failed to download the artifact: %w", err)
	}
	if written > f.limits.ArtifactSize {
		return packageLimitf("the package artifact is more than the limit of %d bytes", f.limits.ArtifactSize)
	}
	if !verifier.Verified() {
		return fmt.Errorf("the digest of the artifact is not '%s'", expected)
	}
	return nil
}

// artifactDigest parses the digest of an artifact, a digest without algorithm
// being sha256.
func artifactDigest(value string) (digest.Digest, error) {
	if value == "" {
		return "", errors.New("the artifact has no digest")
	}
	if !strings.Contains(value, ":") {
		value = "sha256:" + value
	}
	parsed, err := digest.Parse(value)
	if err != nil {
		return "", fmt.Errorf("invalid digest of the artifact: %w", err)
	}
	return parsed, nil
}

// archiveLimits converts PackageLimits to the shared archiveio.Limits enforced by both CLI and controller.
func (f *PackageFetcher) archiveLimits() archiveio.Limits {
	manifestSize := f.limits.ManifestSize
	if manifestSize <= 0 {
		manifestSize = DefaultPackageLimits.ManifestSize
	}
	contentSize := f.limits.ContentSize
	if contentSize <= 0 {
		contentSize = DefaultPackageLimits.ContentSize
	}
	entries := f.limits.Entries
	if entries <= 0 {
		entries = DefaultPackageLimits.Entries
	}
	return archiveio.Limits{
		StreamSize:   f.limits.streamLimit(),
		ContentSize:  contentSize,
		Entries:      int64(entries),
		MetadataSize: manifestSize,
		ListingSize:  archiveio.Defaults().ListingSize,
	}
}

// extract writes the directories and regular files of the gzipped tar archive under
// folder via the shared archiveio.ExtractToRoot reader, rejecting symlinks, hardlinks,
// special files, duplicate file paths, traversal names, trailing garbage, and limit violations.
func (f *PackageFetcher) extract(ctx context.Context, archive string, folder string) error {
	file, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	limits := f.archiveLimits()
	if err := archiveio.ExtractToRoot(ctx, file, root, &limits); err != nil {
		return f.extractionError(ctx, err)
	}
	return nil
}

// extractionError maps shared archiveio errors to context cancellation, errPackageLimit,
// or a package archive error.
func (f *PackageFetcher) extractionError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, archiveio.ErrLimit) {
		return &packageLimitError{msg: err.Error()}
	}
	return fmt.Errorf("the package archive is invalid: %w", err)
}

// ManifestSizes separates a manifest's on-disk byte size from its decoded
// in-memory cache weight (which accounts for YAML alias expansion).
type ManifestSizes struct {
	RawBytes    int64
	CacheWeight int64
}

// LoadFile decodes the YAML file name of folder into target, as
// misc.LoadYaml does, once its size is checked against the manifest limit. It
// returns both the raw on-disk bytes and decoded cache weight.
func (f *PackageFetcher) LoadFile(folder string, name string, target interface{}) (ManifestSizes, error) {
	file, err := os.Open(filepath.Join(folder, name))
	if err != nil {
		return ManifestSizes{}, err
	}
	defer func() { _ = file.Close() }()
	return decodeManifest(file, f.limits.ManifestSize, target)
}

// decodeManifest reads a manifest, one byte past limit at most, enforces limit
// on both raw and alias-expanded YAML bytes, and decodes it into target. It
// returns RawBytes (for on-disk quota accounting) separately from CacheWeight
// (max(rawBytes, decodedBytes) for in-memory PackageCache accounting).
func decodeManifest(manifest io.Reader, limit int64, target interface{}) (ManifestSizes, error) {
	content, err := io.ReadAll(io.LimitReader(manifest, limit+1))
	if err != nil {
		return ManifestSizes{}, err
	}
	if int64(len(content)) > limit {
		return ManifestSizes{}, packageLimitf("the file is more than the limit of %d bytes", limit)
	}
	decodeLimit := 0
	if limit > 0 {
		decodeLimit = int(min(limit, int64(math.MaxInt)))
	}
	stats, err := misc.YamlDecodeWithLimit(string(content), target, decodeLimit)
	if err != nil {
		if errors.Is(err, misc.ErrYAMLTooManyNodes) && limit > 0 {
			return ManifestSizes{}, packageLimitf("the decoded manifest exceeds the limit of %d bytes", limit)
		}
		return ManifestSizes{}, err
	}
	rawBytes := int64(len(content))
	return ManifestSizes{
		RawBytes:    rawBytes,
		CacheWeight: max(rawBytes, int64(stats.DecodedBytes)),
	}, nil
}
