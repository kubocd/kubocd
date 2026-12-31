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

package oci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/archiveio"
	"kubocd/internal/global"
	"kubocd/internal/misc"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/oci"
	"oras.land/oras-go/v2/registry/remote"
)

const (
	ociPullTimeout             = 5 * time.Minute
	credentialHelperTimeout    = 10 * time.Second
	maxCredentialHelperOutByte = 64 << 10
	maxDumpOCILayers           = 256
	maxOCIJSONDepth            = 64
	maxOCIJSONNodes            = 50000
)

type ociEntryKey struct {
	mediaType string
	digest    digest.Digest
}

type Operation struct {
	AllowInsecureCredentials bool
	ArchiveLimits            *archiveio.Limits
	WorkDir                  string
	ImageRepo                string
	ImageTag                 string
	Insecure                 bool
	Anonymous                bool
	Chart                    bool
	Output                   string
	extractedChartDigests    map[digest.Digest]bool
	cumulativeChartLimits    *archiveio.Limits
	cumulativeListLimits     *archiveio.Limits
}

func DumpOci(op *Operation) error {

	_, err := FetchOciImage("", op)
	if err != nil {
		return err
	}
	work, err := misc.OpenRootedDir(op.WorkDir)
	if err != nil {
		return err
	}
	defer func() { _ = work.Root.Close() }()
	index := &v1.Index{}
	if err = loadJSONAt(work, "oci-image/index.json", op.ArchiveLimits, index); err != nil {
		return fmt.Errorf("fail to decode index.json: %v", err)
	}
	indexYAML, err := misc.MarshalYAML(index)
	if err != nil {
		return fmt.Errorf("fail to format index.json: %w", err)
	}
	fmt.Printf("---------------------- index.json:\n%s\n", misc.SanitizePrintableMultiline(string(indexYAML)))

	seenDigests := make(map[digest.Digest]struct{}, len(index.Manifests))
	seenEntries := make(map[ociEntryKey]struct{})
	totalLayers := 0
	for idx, descriptor := range index.Manifests {
		if _, dup := seenDigests[descriptor.Digest]; dup {
			continue
		}
		if totalLayers >= maxDumpOCILayers {
			return fmt.Errorf("OCI index exceeds maximum of %d descriptors", maxDumpOCILayers)
		}
		totalLayers++
		seenDigests[descriptor.Digest] = struct{}{}
		if err := dumpEntry(fmt.Sprintf("index.descriptor#%d", idx), descriptor.MediaType, descriptor.Digest, op); err != nil {
			return err
		}
		if descriptor.MediaType == "application/vnd.oci.image.manifest.v1+json" ||
			descriptor.MediaType == "application/vnd.docker.distribution.manifest.v2+json" {
			manifest := &v1.Manifest{}
			if err := loadBlobJSON(work, descriptor.Digest, op.ArchiveLimits, manifest); err != nil {
				return fmt.Errorf("fail to decode manifest %q: %w", descriptor.Digest, err)
			}
			if len(manifest.Layers) > maxDumpOCILayers-totalLayers {
				return fmt.Errorf("OCI manifest exceeds maximum of %d layers", maxDumpOCILayers)
			}
			totalLayers += len(manifest.Layers)
			err := dumpEntry(fmt.Sprintf("index.descriptor#%d.config", idx), manifest.Config.MediaType, manifest.Config.Digest, op)
			if err != nil {
				return err
			}
			for idx2, layer := range manifest.Layers {
				key := ociEntryKey{mediaType: layer.MediaType, digest: layer.Digest}
				if _, dup := seenEntries[key]; dup {
					continue
				}
				seenEntries[key] = struct{}{}
				err := dumpEntry(fmt.Sprintf("index.descriptor#%d.layer[%d]", idx, idx2), layer.MediaType, layer.Digest, op)
				if err != nil {
					return err
				}
			}
		}
	}
	return nil

}

func FetchOciImage(printPrefix string, op *Operation) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ociPullTimeout)
	defer cancel()

	// Prepare target archive folder
	work, err := misc.OpenRootedDir(op.WorkDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = work.Root.Close() }()
	target, err := misc.PrepareDir(work, "oci-image")
	if err != nil {
		return "", err
	}
	loc := target.Path()

	// Set up an OCI layout as a destination
	dst, err := oci.New(loc)
	if err != nil {
		return loc, err
	}

	// Connect to the remote repository
	//fmt.Printf("Connect to repo '%s'\n", imageRepo)
	repo, err := remote.NewRepository(op.ImageRepo)
	if err != nil {
		return loc, fmt.Errorf("fail to connect to repo '%s': %s",
			misc.SanitizePrintableText(op.ImageRepo), misc.SanitizePrintableMultiline(err.Error()))
	}
	repo.PlainHTTP = op.Insecure

	repo.Client, err = NewRegistryClient(repo.Reference.Registry, op.Insecure, op.Anonymous,
		CredentialOptions{AllowInsecureCredentials: op.AllowInsecureCredentials})
	if err != nil {
		return loc, err
	}
	if op.Anonymous {
		fmt.Printf("Will connect anonymously as required\n")
	}

	refSep := ":"
	if strings.Contains(op.ImageTag, ":") && !strings.Contains(op.ImageTag, "@") {
		refSep = "@"
	}
	fmt.Printf("%sPulling image '%s%s%s'\n",
		printPrefix, misc.SanitizePrintableText(op.ImageRepo), refSep, misc.SanitizePrintableText(op.ImageTag))
	// Pull the image with bounded descriptor count and cumulative blob bytes.
	var pulledDescriptors atomic.Int64
	var pulledDeclaredBytes atomic.Int64
	copyOpts := oras.DefaultCopyOptions
	copyOpts.PreCopy = func(_ context.Context, desc v1.Descriptor) error {
		if pulledDescriptors.Add(1) > maxDumpOCILayers {
			return fmt.Errorf("OCI artifact exceeds maximum of %d descriptors", maxDumpOCILayers)
		}
		if desc.Size > 0 {
			if total := pulledDeclaredBytes.Add(desc.Size); total > maxOCIPullTotalBytes || total < 0 {
				return fmt.Errorf("OCI artifact exceeds maximum cumulative pull size of %d bytes", maxOCIPullTotalBytes)
			}
		}
		return nil
	}
	_, err = oras.Copy(ctx, repo, op.ImageTag, dst, op.ImageTag, copyOpts)
	if err != nil {
		return loc, fmt.Errorf("fail to pull image '%s%s%s': %s",
			misc.SanitizePrintableText(op.ImageRepo), refSep,
			misc.SanitizePrintableText(op.ImageTag), misc.SanitizePrintableMultiline(err.Error()))
	}
	//fmt.Printf("OCI image downloaded to %s\n", loc)
	//fmt.Printf("---------------------- descriptor:\n%v\n", misc.Map2YamlStr(descriptor))
	return loc, nil
}

func dumpEntry(prefix string, mediaType string, value digest.Digest, op *Operation) error {
	work, err := misc.OpenRootedDir(op.WorkDir)
	if err != nil {
		return err
	}
	defer func() { _ = work.Root.Close() }()
	name, err := blobName(value)
	if err != nil {
		return err
	}
	safeMediaType := misc.SanitizePrintableText(mediaType)
	if strings.HasSuffix(mediaType, "+json") {
		content := make(map[string]interface{})
		if err := loadJSONAt(work, name, op.ArchiveLimits, &content); err != nil {
			return err
		}
		yamlBytes, err := misc.MarshalYAML(content)
		if err != nil {
			return err
		}
		fmt.Printf("-------------------- %s blob:%s... mediaType:'%s'\n%s\n",
			prefix, value[:15], safeMediaType, misc.SanitizePrintableMultiline(string(yamlBytes)))
	} else if strings.HasSuffix(mediaType, "tar+gzip") || strings.HasSuffix(mediaType, "tar.gzip") {
		listLimits, err := op.nextArchiveListLimits()
		if err != nil {
			return err
		}
		contents, listStats, err := misc.ListTarGzContentsAtWithStats(work, name, listLimits)
		if err != nil {
			return err
		}
		op.consumeArchiveListStats(listStats)
		fmt.Printf("-------------------- %s blob:%s... mediaType:'%s'\n%s\n", prefix, value[:15], safeMediaType, contents)
		if op.Chart && op.Output != "" && mediaType == global.HelmChartMediaType {
			if op.extractedChartDigests == nil {
				op.extractedChartDigests = make(map[digest.Digest]bool)
			}
			if op.extractedChartDigests[value] {
				return nil
			}
			tagForDir := op.ImageTag
			if len(op.extractedChartDigests) > 0 {
				tagForDir = op.ImageTag + "@" + value.String()
			}
			op.extractedChartDigests[value] = true
			extractLimits, err := op.nextChartExtractLimits()
			if err != nil {
				return err
			}
			dirName := chartOutputDirName(path.Base(op.ImageRepo), tagForDir)
			target, _, err := misc.PrepareOutput(op.Output, dirName)
			if err != nil {
				return err
			}
			defer func() { _ = target.Root.Close() }()
			fmt.Printf("---------------------- Extract chart %s (%s) to ./%s\n\n",
				misc.SanitizePrintableText(path.Base(op.ImageRepo)),
				misc.SanitizePrintableText(op.ImageTag),
				target.Path())
			stats, err := tgz.ExtractAllAtWithStats(work, name, target, extractLimits)
			if err != nil {
				return err
			}
			op.consumeChartExtractStats(stats)
			return nil
		}
	} else {
		fmt.Printf("-------------------- %s blob:%s... mediaType:'%s'\n%s\n",
			prefix, value[:15], safeMediaType, "CONTENT TYPE NOT YET HANDLED")
	}
	return nil
}

func sanitizeOCIDirPrefix(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c >= 0x7f || c == '/' || c == '\\' || c == ':' || c == '@' {
			b.WriteByte('-')
			continue
		}
		b.WriteByte(c)
	}
	clean := b.String()
	for strings.Contains(clean, "..") {
		clean = strings.ReplaceAll(clean, "..", "-")
	}
	return strings.Trim(clean, ".-")
}

func chartOutputDirName(repoBase, imageTag string) string {
	rawName := fmt.Sprintf("%s-%s", repoBase, imageTag)
	if !strings.ContainsAny(imageTag, ":@") &&
		strings.TrimRight(rawName, ".-") == rawName &&
		misc.ValidateSafePathSegment(rawName) == nil {
		return rawName
	}
	sum := sha256.Sum256([]byte(repoBase + "\x00" + imageTag))
	suffix := hex.EncodeToString(sum[:8])
	maxPrefixLen := misc.MaxSafePathSegmentLen - 1 - len(suffix)
	prefix := sanitizeOCIDirPrefix(rawName)
	if len(prefix) > maxPrefixLen {
		prefix = prefix[:maxPrefixLen]
	}
	prefix = strings.Trim(prefix, ".-")
	if prefix == "" {
		prefix = "chart"
	}
	return prefix + "-" + suffix
}

func blobName(value digest.Digest) (string, error) {
	if err := value.Validate(); err != nil {
		return "", fmt.Errorf("invalid OCI digest %q: %w", value, err)
	}
	return path.Join("oci-image", "blobs", value.Algorithm().String(), value.Encoded()), nil
}

func loadJSONAt(source misc.RootedDir, name string, limits *archiveio.Limits, value interface{}) error {
	f, err := source.OpenRegular(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	data, err := archiveio.ReadMetadata(f, info.Size(), limits)
	if err != nil {
		return err
	}
	if err := misc.CheckJSONBounds(data, maxOCIJSONDepth, maxOCIJSONNodes); err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func loadBlobJSON(source misc.RootedDir, value digest.Digest, limits *archiveio.Limits, object interface{}) error {
	name, err := blobName(value)
	if err != nil {
		return err
	}
	return loadJSONAt(source, name, limits, object)
}

func (op *Operation) nextChartExtractLimits() (*archiveio.Limits, error) {
	return nextCumulativeArchiveLimits(op.ArchiveLimits, &op.cumulativeChartLimits, "extracted chart")
}

func (op *Operation) consumeChartExtractStats(stats archiveio.Stats) {
	consumeCumulativeStats(op.cumulativeChartLimits, stats)
}

func (op *Operation) nextArchiveListLimits() (*archiveio.Limits, error) {
	return nextCumulativeArchiveLimits(op.ArchiveLimits, &op.cumulativeListLimits, "listed OCI tar.gz")
}

func (op *Operation) consumeArchiveListStats(stats archiveio.Stats) {
	consumeCumulativeStats(op.cumulativeListLimits, stats)
}

func nextCumulativeArchiveLimits(
	rawBase *archiveio.Limits, state **archiveio.Limits, label string,
) (*archiveio.Limits, error) {
	base := archiveio.Defaults()
	if rawBase != nil {
		base = *rawBase
	}
	if base.Disabled {
		return &base, nil
	}
	if *state == nil {
		cum := base
		cum.StreamSize = scaleOCIBudget(base.StreamSize, 4)
		cum.ContentSize = scaleOCIBudget(base.ContentSize, 4)
		cum.Entries = min(scaleOCIBudget(base.Entries, 4), 1<<20)
		*state = &cum
	}
	cum := *state
	if cum.StreamSize <= 0 || cum.ContentSize <= 0 || cum.Entries <= 0 {
		return nil, fmt.Errorf("%w: cumulative %s archive budget exceeded", archiveio.ErrLimit, label)
	}
	next := base
	next.StreamSize = min(base.StreamSize, cum.StreamSize)
	next.ContentSize = min(base.ContentSize, cum.ContentSize)
	next.Entries = min(base.Entries, cum.Entries)
	return &next, nil
}

func consumeCumulativeStats(cum *archiveio.Limits, stats archiveio.Stats) {
	if cum == nil || cum.Disabled {
		return
	}
	cum.StreamSize -= stats.StreamBytes
	cum.ContentSize -= stats.ContentBytes
	cum.Entries -= stats.Entries
}

func scaleOCIBudget(base, mult int64) int64 {
	if base <= 0 {
		return 0
	}
	if base > (1<<62)/mult {
		return 1 << 62
	}
	return base * mult
}

func isValidASCIIRegistryHost(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || c == '/' || c == '@' || c == '\\' {
			return false
		}
	}
	return true
}

func toUpperASCII(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func toLowerASCII(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func equalFoldASCIIRegistry(a, b string) bool {
	if len(a) != len(b) || !isValidASCIIRegistryHost(a) || !isValidASCIIRegistryHost(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// GetCredentials retrieves registry-scoped credentials from environment variables
// (bound strictly to the exact registry host) or the configured Docker credential helper.
func GetCredentials(registry string) (string, string, error) {
	if !isValidASCIIRegistryHost(registry) {
		return "", "", fmt.Errorf("invalid OCI registry host %q", registry)
	}
	registryTag := foldRegistryTag(registry)

	userEnvVar := fmt.Sprintf(global.OciUserEnvVarFormat, registryTag)
	secretEnvVar := fmt.Sprintf(global.OciSecretEnvVarFormat, registryTag)
	hostEnvVar := fmt.Sprintf(global.OciHostEnvVarFormat, registryTag)

	if os.Getenv(global.DeprecatedOciUserEnvVar) != "" || os.Getenv(global.DeprecatedOciSecretEnvVar) != "" {
		return "", "", fmt.Errorf(
			"global %s/%s credentials are no longer supported: set registry-scoped %s and %s with %s=%s (or %s)",
			global.DeprecatedOciUserEnvVar, global.DeprecatedOciSecretEnvVar,
			userEnvVar, secretEnvVar, hostEnvVar, registry, global.OciCredentialHostsEnvVar,
		)
	}

	user := os.Getenv(userEnvVar)
	secret := os.Getenv(secretEnvVar)
	if user != "" && secret != "" {
		ok, err := checkRegistryEnvBinding(registry, registryTag, userEnvVar, secretEnvVar, hostEnvVar)
		if err != nil {
			return "", "", err
		}
		if ok {
			fmt.Printf("    User authentication for '%s' found in %s and %s\n", registry, userEnvVar, secretEnvVar)
			return user, secret, nil
		}
	} else {
		slog.Debug("Credential environment variables not found. Skipping",
			"registry", registry, "userEnvVar", userEnvVar, "secretEnvVar", secretEnvVar)
	}

	helper, err := getDockerCredentialsHelper()
	if err != nil {
		return "", "", err
	}
	if helper == "" {
		slog.Debug("No authentication credentials found. Will be anonymous")
		return "", "", nil
	}
	slog.Debug(fmt.Sprintf("Using credentials helper: %s", helper))
	ctx, cancel := context.WithTimeout(context.Background(), credentialHelperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, helper, "get")
	cmd.Stdin = bytes.NewBufferString(registry)
	var limitedOut limitedBuffer
	limitedOut.limit = maxCredentialHelperOutByte
	cmd.Stdout = &limitedOut
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", "", fmt.Errorf("credential helper %q timed out: %w", helper, ctx.Err())
		}
		if limitedOut.overflow {
			return "", "", fmt.Errorf("credential helper %q output exceeded %d bytes", helper, maxCredentialHelperOutByte)
		}
		return "", "", nil // No credentials stored for this registry host.
	}
	var creds struct {
		Username string `json:"Username"`
		Secret   string `json:"Secret"`
	}
	if err := json.Unmarshal(limitedOut.buf.Bytes(), &creds); err != nil {
		return "", "", fmt.Errorf("failed to parse credentials: %w", err)
	}
	return creds.Username, creds.Secret, nil
}

func foldRegistryTag(registry string) string {
	tag := strings.ReplaceAll(registry, ":", "_")
	tag = strings.ReplaceAll(tag, "/", "_")
	tag = strings.ReplaceAll(tag, "-", "_")
	tag = strings.ReplaceAll(tag, ".", "_")
	return toUpperASCII(tag)
}

func checkRegistryEnvBinding(registry, registryTag, userEnvVar, secretEnvVar, hostEnvVar string) (bool, error) {
	expectedHost := strings.TrimSpace(os.Getenv(hostEnvVar))
	allowedHosts := strings.TrimSpace(os.Getenv(global.OciCredentialHostsEnvVar))
	if expectedHost == "" && allowedHosts == "" {
		return false, fmt.Errorf(
			"credentials in %s/%s require exact host binding via %s=%s or %s",
			userEnvVar, secretEnvVar, hostEnvVar, registry, global.OciCredentialHostsEnvVar,
		)
	}
	if expectedHost != "" && !equalFoldASCIIRegistry(expectedHost, registry) {
		slog.Debug("Credential environment variables host binding does not match target registry. Skipping",
			"registry", registry, "boundHost", expectedHost, "userEnvVar", userEnvVar)
		return false, nil
	}
	if allowedHosts != "" {
		if expectedHost == "" && hasCollidingAllowedHost(registryTag, allowedHosts) {
			return false, fmt.Errorf(
				"%s lists multiple distinct hosts colliding on %s: set %s=%s to disambiguate",
				global.OciCredentialHostsEnvVar, userEnvVar, hostEnvVar, registry,
			)
		}
		if !registryHostAllowed(registry, allowedHosts) {
			slog.Debug("Target registry not listed in KCD_OCI_CREDENTIAL_HOSTS. Skipping env credentials",
				"registry", registry, "userEnvVar", userEnvVar)
			return false, nil
		}
	}
	return true, nil
}

func hasCollidingAllowedHost(registryTag, allowList string) bool {
	seen := make(map[string]struct{})
	for _, entry := range strings.Split(allowList, ",") {
		rawHost := strings.TrimSpace(entry)
		if !isValidASCIIRegistryHost(rawHost) {
			continue
		}
		host := toLowerASCII(rawHost)
		if foldRegistryTag(host) == registryTag {
			seen[host] = struct{}{}
			if len(seen) > 1 {
				return true
			}
		}
	}
	return false
}

func registryHostAllowed(registry, allowList string) bool {
	for _, entry := range strings.Split(allowList, ",") {
		if equalFoldASCIIRegistry(strings.TrimSpace(entry), registry) {
			return true
		}
	}
	return false
}

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.overflow = true
		return 0, fmt.Errorf("output limit exceeded")
	}
	return b.buf.Write(p)
}

func getDockerCredentialsHelper() (string, error) {
	helper := os.Getenv(global.DockerCredentialHelperEnvVar)
	if helper != "" {
		_, err := exec.LookPath(helper)
		if err != nil {
			return "", fmt.Errorf("could not find %s in PATH (Check '%s' env variable)", helper, global.DockerCredentialHelperEnvVar)
		}
		return helper, nil
	}
	var dockerCredentialsExec []string
	switch runtime.GOOS {
	case "windows":
		dockerCredentialsExec = []string{"docker-credential-wincred"}
	case "linux":
		dockerCredentialsExec = []string{"docker-credential-pass", "docker-credential-secretservice"}
	case "darwin":
		dockerCredentialsExec = []string{"docker-credential-osxkeychain"}
	default:
		dockerCredentialsExec = []string{}
	}
	for _, exe := range dockerCredentialsExec {
		_, err := exec.LookPath(exe)
		if err == nil {
			return exe, nil
		}
	}
	return "", nil
}

func GetContentFromOci(printPrefix string, op *Operation, mediaType string) (archivePath string, err error) {
	_, err = FetchOciImage(printPrefix, op)
	if err != nil {
		return "", err
	}
	work, err := misc.OpenRootedDir(op.WorkDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = work.Root.Close() }()
	index := &v1.Index{}
	if err = loadJSONAt(work, "oci-image/index.json", op.ArchiveLimits, index); err != nil {
		return "", fmt.Errorf("fail to decode index.json: %v", err)
	}
	seenDigests := make(map[digest.Digest]struct{}, len(index.Manifests))
	totalLayers := 0
	for _, descriptor := range index.Manifests {
		if _, dup := seenDigests[descriptor.Digest]; dup {
			continue
		}
		if totalLayers >= maxDumpOCILayers {
			return "", fmt.Errorf("OCI index exceeds maximum of %d descriptors", maxDumpOCILayers)
		}
		totalLayers++
		seenDigests[descriptor.Digest] = struct{}{}
		if descriptor.MediaType == "application/vnd.oci.image.manifest.v1+json" || descriptor.MediaType == "application/vnd.docker.distribution.manifest.v2+json" {
			manifest := &v1.Manifest{}
			if err := loadBlobJSON(work, descriptor.Digest, op.ArchiveLimits, manifest); err != nil {
				return "", fmt.Errorf("fail to decode manifest %q: %w", descriptor.Digest, err)
			}
			if len(manifest.Layers) > maxDumpOCILayers-totalLayers {
				return "", fmt.Errorf("OCI manifest exceeds maximum of %d layers", maxDumpOCILayers)
			}
			totalLayers += len(manifest.Layers)
			// And dump layers
			for _, layer := range manifest.Layers {
				if layer.MediaType == mediaType {
					// GOT IT
					name, err := blobName(layer.Digest)
					if err != nil {
						return "", err
					}
					f, err := work.OpenRegular(name)
					if err != nil {
						return "", err
					}
					if err := f.Close(); err != nil {
						return "", err
					}
					return path.Join(work.Path(), name), nil
				}
			}
		}
	}
	return "", fmt.Errorf("fail to find chart archive")
}
