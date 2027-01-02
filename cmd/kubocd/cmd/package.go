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

package cmd

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/cmd/kubocd/cmd/cmn"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/archiveio"
	"kubocd/internal/controller"
	"kubocd/internal/global"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/repo/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/file"
	"oras.land/oras-go/v2/registry/remote"
	"sigs.k8s.io/yaml"
)

/*
	Folder layout in workDir

	fs/assembly.tgz
	assembly/manifest.yaml
	assembly/index.yaml
	assembly/module01.tgz
	assembly/module0X.tgz
	....

*/

const (
	chartIndexFileName       = "index.yaml"
	originalManifestFileName = "original.yaml"
	groomedManifestFileName  = "groomed.yaml"
	statusManifestFileName   = "status.yaml"
)

// maxPackageImageConfigBytes bounds custom --config blobs read into memory (1 MiB).
const maxPackageImageConfigBytes = 1 << 20

var packageParams struct {
	sourceOptions cmn.SourceOptions
	logConfig     misc.LogConfig
	ociRepoPrefix string
	plainHTTP     bool
	workDir       string
	// Image config. Default to the groomed package
	config          string
	configMediaType string
	artifactType    string
}

// imageConfig is the config and the artifact type of a package image.
type imageConfig struct {
	file, mediaType, artifactType string
}

// packageImage is the image config by default: the groomed package, in manifest.json.
var packageImage = imageConfig{file: "manifest.json", mediaType: global.PackageConfigMediaType}

func init() {
	packageCmd.PersistentFlags().BoolVar(&packageParams.sourceOptions.AllowInsecureCredentials,
		"allowInsecureCredentials", false, oci.CredentialHelp)
	packageParams.sourceOptions.ArchiveLimits = registerArchiveFlags(packageCmd)
	packageCmd.PersistentFlags().BoolVar(&packageParams.sourceOptions.AllowExternalLinks, "allowExternalLinks", false,
		"Allow Git and local charts to read files and file:// dependencies outside their source root; "+
			"special files remain refused.")

	packageCmd.PersistentFlags().StringVar(&packageParams.logConfig.Level, "logLevel", "INFO", "Log level")
	packageCmd.PersistentFlags().StringVarP(&packageParams.ociRepoPrefix, "ociRepoPrefix", "r", "", "OCI repository prefix (i.e 'quay.io/your-organization/packages'). Can also be specified with OCI_REPO_PREFIX environment variable")
	packageCmd.PersistentFlags().BoolVarP(&packageParams.plainHTTP, "plainHTTP", "p", false,
		"Use plain HTTP instead of HTTPS when pushing image; authentication over HTTP requires --allowInsecureCredentials")
	packageCmd.PersistentFlags().StringVarP(&packageParams.workDir, "workDir", "w", "",
		"Working directory (default: temporary directory removed on exit)")
	packageCmd.PersistentFlags().StringVar(&packageParams.config, "config", "",
		"File to set as image config, instead of the groomed package. Requires --configMediaType")
	packageCmd.PersistentFlags().StringVar(&packageParams.configMediaType, "configMediaType", "",
		"Media type of the --config file")
	packageCmd.PersistentFlags().StringVar(&packageParams.artifactType, "artifactType", "", "Artifact type of the image")

}

var packageCmd = &cobra.Command{
	Use:     "package <Package manifest>",
	Short:   "Assemble a KuboCd Package from a manifest to an OCI image",
	Long:    "Assemble a KuboCd Package from a manifest to an OCI image.\n\n" + cmn.ChartSourceHelp,
	Args:    cobra.ExactArgs(1),
	Aliases: []string{"pack", "build"},
	Example: `	Build and push a package:
	$ kubocd package podinfo-p01.yaml --ociRepoPrefix quay.io/kubodoc/packages

	or
	$ export OCI_REPO_PREFIX=quay.io/kubodoc/packages
	$ kubocd package podinfo-p01.yaml`,

	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		packageParams.logConfig.Mode = "text"
		packageLogger, err := misc.NewSlogLogger(&packageParams.logConfig)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Unable to load logging configuration: %v\n", err)
			os.Exit(2)
		}
		slog.SetDefault(packageLogger)
	},
	Run: func(cmd *cobra.Command, args []string) {
		err := pack(args[0])
		if err != nil {
			cmn.PrintCLIError(err)
			os.Exit(1)
		}
	},
}

func pack(pck string) error {
	fmt.Printf("\n====================================== Packaging package '%s'\n", pck)
	if (packageParams.config == "") != (packageParams.configMediaType == "") {
		return fmt.Errorf("--config and --configMediaType must be set together")
	}
	pckOriginal := &kubopackage.Package{}
	pckGroomed := &kubopackage.Package{}
	pckCheck := &kubopackage.Package{}
	err := misc.LoadYaml(pck, pckOriginal, pckGroomed, pckCheck)
	if err != nil {
		return err
	}
	err = pckGroomed.Groom(nil, tmpl.PackageFunctions(false))
	if err != nil {
		return err
	}
	if err = (&kubopackage.PckContainer{}).SetPackage(
		pckCheck, nil, "0.0.0@sha256:"+strings.Repeat("0", 64), nil, tmpl.PackageFunctions(false),
	); err != nil {
		return err
	}
	abs, err := filepath.Abs(pck)
	if err != nil {
		return err
	}
	packageFolder := filepath.Dir(abs)

	// --------------------- Handle entry parameters
	repository := packageParams.ociRepoPrefix
	if repository == "" {
		repository = os.Getenv("OCI_REPO_PREFIX")
		if repository == "" {
			return fmt.Errorf("an OCI repository prefix must be definded. Use OCI_REPO_PREFIX environment variable or --ociRepoPrefix option")
		}
	}
	repository = path.Join(kv1alpha1.StripOCIScheme(repository), pckGroomed.Name)

	tag := pckGroomed.Tag

	// ---------- Prepare the target layout
	workDir, cleanupWorkDir, err := cmn.ResolveWorkDir(packageParams.workDir)
	if err != nil {
		return err
	}
	defer cleanupWorkDir()
	work, err := misc.OpenRootedDir(workDir)
	if err != nil {
		return err
	}
	defer func() { _ = work.Root.Close() }()
	assembly, err := misc.PrepareDir(work, "assembly")
	if err != nil {
		return err
	}
	assemblyPath := assembly.Path()
	// -------------------------- Collect all archives, store them in assembly, and reference them in a []moduleInfo
	chartSet, status, err := cmn.FetchArchivesAt("", pckGroomed, assembly, work,
		packageFolder, packageParams.sourceOptions)
	if err != nil {
		return err
	}

	fmt.Printf("--- Packaging\n")

	// ------------------------------------- Build index.yaml from validated Chart.yaml metadata only
	fmt.Printf("    Generating index file\n")
	index, err := buildPackageChartIndexAt(assembly, chartSet, packageParams.sourceOptions.ArchiveLimits)
	if err != nil {
		return err
	}

	// Strip any embedded Git/HelmRepository URL credentials before serializing into the OCI package (C1).
	cmn.SanitizePackageURLCredentials(pckOriginal)
	cmn.SanitizePackageURLCredentials(pckGroomed)

	// ------------------------------------- Produce meta files
	for _, metaSpec := range []struct {
		name string
		val  interface{}
	}{
		{chartIndexFileName, index},
		{originalManifestFileName, pckOriginal},
		{groomedManifestFileName, pckGroomed},
		{statusManifestFileName, status},
	} {
		data, merr := misc.MarshalYAML(metaSpec.val)
		if merr != nil {
			return fmt.Errorf("unable to encode %s: %w", metaSpec.name, merr)
		}
		if err := assembly.WriteFile(metaSpec.name, data, 0o600); err != nil {
			return err
		}
	}
	// Generate the file to be set as config in the image
	image, config := packageImage, misc.Map2Json(pckGroomed)
	if packageParams.config != "" {
		image = imageConfig{file: "config.json", mediaType: packageParams.configMediaType}
		if config, err = readBoundedConfigFile(packageParams.config, maxPackageImageConfigBytes); err != nil {
			return err
		}
	}
	image.artifactType = packageParams.artifactType
	err = assembly.WriteFile(image.file, config, 0o600)
	if err != nil {
		return err
	}

	// ------------------------------------- Package
	fmt.Printf("    Wrap all in assembly.tgz\n")
	err = buildAssembly(assembly, chartSet)
	if err != nil {
		return err
	}
	warnIfPackageExceedsControllerDefaults(assembly, chartSet, os.Stderr)

	// Build and push image
	err = pushImage(assemblyPath, repository, tag, packageParams.plainHTTP, image,
		oci.CredentialOptions{AllowInsecureCredentials: packageParams.sourceOptions.AllowInsecureCredentials})
	if err != nil {
		return err
	}
	return nil

}

func buildAssembly(assembly misc.RootedDir, archives []cmn.ArchiveInfo) (err error) {
	out, err := assembly.Create("assembly.tgz")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	gw := gzip.NewWriter(out)
	defer func() { err = errors.Join(err, gw.Close()) }()
	tw := tar.NewWriter(gw)
	defer func() { err = errors.Join(err, tw.Close()) }()
	for _, name := range []string{
		originalManifestFileName, groomedManifestFileName, chartIndexFileName, statusManifestFileName,
	} {
		if err := tgz.AddToArchiveAt(tw, assembly, name, name); err != nil {
			return err
		}
	}
	for _, archive := range archives {
		if err := tgz.AddToArchiveAt(tw, assembly, archive.Name, archive.Name); err != nil {
			return err
		}
	}
	return nil
}

func readBoundedConfigFile(filePath string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(filePath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("--config path %q must be a regular file", filePath)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("--config file %q exceeds maximum size of %d bytes", filePath, maxBytes)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fInfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return nil, fmt.Errorf("--config path %q changed while opening", filePath)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("--config file %q exceeds maximum size of %d bytes", filePath, maxBytes)
	}
	return data, nil
}

func warnIfPackageExceedsControllerDefaults(assembly misc.RootedDir, archives []cmn.ArchiveInfo, warnOut *os.File) {
	defaults := controller.DefaultPackageLimits
	if f, err := assembly.OpenRegular("assembly.tgz"); err == nil {
		if info, statErr := f.Stat(); statErr == nil && info.Size() > defaults.ArtifactSize {
			_, _ = fmt.Fprintf(warnOut,
				"WARNING: assembled package archive is %d bytes, exceeding controller default "+
					"--maxPackageArtifactSize (%d bytes)\n",
				info.Size(), defaults.ArtifactSize)
		}
		_ = f.Close()
	}
	var totalContent int64
	entries := 0
	for _, name := range []string{
		originalManifestFileName, groomedManifestFileName, chartIndexFileName, statusManifestFileName,
	} {
		if f, err := assembly.OpenRegular(name); err == nil {
			if info, statErr := f.Stat(); statErr == nil {
				totalContent += info.Size()
				entries++
				if (name == originalManifestFileName || name == statusManifestFileName) && info.Size() > defaults.ManifestSize {
					_, _ = fmt.Fprintf(warnOut,
						"WARNING: package manifest %s is %d bytes, exceeding controller default "+
							"--maxPackageManifestSize (%d bytes)\n",
						name, info.Size(), defaults.ManifestSize)
				}
			}
			_ = f.Close()
		}
	}
	for _, archive := range archives {
		if f, err := assembly.OpenRegular(archive.Name); err == nil {
			if info, statErr := f.Stat(); statErr == nil {
				totalContent += info.Size()
				entries++
			}
			_ = f.Close()
		}
	}
	if totalContent > defaults.ContentSize {
		_, _ = fmt.Fprintf(warnOut,
			"WARNING: assembled package content is %d bytes, exceeding controller default --maxPackageContentSize (%d bytes)\n",
			totalContent, defaults.ContentSize)
	}
	if entries > defaults.Entries {
		_, _ = fmt.Fprintf(warnOut,
			"WARNING: assembled package contains %d entries, exceeding controller default --maxPackageEntries (%d)\n",
			entries, defaults.Entries)
	}
}

func buildPackageChartIndexAt(
	assembly misc.RootedDir, chartSet []cmn.ArchiveInfo, limits *archiveio.Limits,
) (*repo.IndexFile, error) {
	index := repo.NewIndexFile()
	for _, arch := range chartSet {
		rawChartYAML, err := tgz.ExtractChartMetadataAt(assembly, arch.Name, limits)
		if err != nil {
			return nil, fmt.Errorf("unable to extract Chart.yaml from '%s': %w", arch.Name, err)
		}
		if err := misc.CheckYAMLKeys(rawChartYAML); err != nil {
			return nil, fmt.Errorf("invalid Chart.yaml in '%s': %w", arch.Name, err)
		}
		var md chart.Metadata
		if err := yaml.Unmarshal(rawChartYAML, &md); err != nil {
			return nil, fmt.Errorf("unable to decode Chart.yaml in '%s': %w", arch.Name, err)
		}
		if md.APIVersion == "" {
			md.APIVersion = chart.APIVersionV1
		}
		if err := md.Validate(); err != nil {
			return nil, fmt.Errorf("invalid chart metadata in '%s': %w", arch.Name, err)
		}
		f, err := assembly.OpenRegular(arch.Name)
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, f)
		closeErr := f.Close()
		if copyErr != nil || closeErr != nil {
			return nil, errors.Join(copyErr, closeErr)
		}
		if err := index.MustAdd(&md, arch.Name, "", hex.EncodeToString(h.Sum(nil))); err != nil {
			return nil, fmt.Errorf("unable to add '%s' to chart index: %w", arch.Name, err)
		}
	}
	index.SortEntries()
	return index, nil
}

func pushImage(assemblyPath string, repository string, tag string, plainHTTP bool, image imageConfig,
	credentialOptions ...oci.CredentialOptions) (err error) {
	fmt.Printf("--- push OCI image: %s:%s\n", misc.SanitizePrintableText(repository), misc.SanitizePrintableText(tag))
	// 0. Create a file store
	ociFs, err := file.New(assemblyPath)
	if err != nil {
		return fmt.Errorf("failed to create OCI file system: %w", err)
	}
	defer func() {
		err = errors.Join(err, ociFs.Close())
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// 1. Add files to the file store
	mediaType := global.PackageContentMediaType
	fileNames := []string{"assembly.tgz"}
	fileDescriptors := make([]v1.Descriptor, 0, len(fileNames))
	for _, name := range fileNames {
		fileDescriptor, err := ociFs.Add(ctx, name, mediaType, "")
		if err != nil {
			return fmt.Errorf("failed to add %s to the OCI file system: %w", name, err)
		}
		fileDescriptors = append(fileDescriptors, fileDescriptor)
	}

	// Add config stuff
	configFileDescriptor, err := ociFs.Add(ctx, image.file, image.mediaType, "")
	if err != nil {
		return fmt.Errorf("failed to add %s to the OCI file system: %w", image.file, err)
	}

	// 2. Pack the files and tag the packed manifest
	opts := oras.PackManifestOptions{
		Layers:           fileDescriptors,
		ConfigDescriptor: &configFileDescriptor,
	}
	manifestDescriptor, err := oras.PackManifest(ctx, ociFs, oras.PackManifestVersion1_1, image.artifactType, opts)
	if err != nil {
		return fmt.Errorf("failed to pack manifest: %w", err)
	}
	//fmt.Println("manifest descriptor:", manifestDescriptor)

	if err = ociFs.Tag(ctx, manifestDescriptor, tag); err != nil {
		return fmt.Errorf("failed to tag manifest: %w", err)
	}

	// 3. Connect to a remote repository
	remoteRepo, err := remote.NewRepository(repository)
	if err != nil {
		return fmt.Errorf("failed to create OCI repository: %w", err)
	}
	remoteRepo.PlainHTTP = plainHTTP

	options := oci.CredentialOptions{}
	if len(credentialOptions) > 0 {
		options = credentialOptions[0]
	}
	remoteRepo.Client, err = oci.NewRegistryClient(remoteRepo.Reference.Registry, plainHTTP, false, options)
	if err != nil {
		return err
	}
	// 4. Copy from the file store to the remote repository
	_, err = oras.Copy(ctx, ociFs, tag, remoteRepo, tag, oras.DefaultCopyOptions)
	if err != nil {
		return fmt.Errorf("failed to copy OCI image: %w", err)
	}
	fmt.Printf("    Successfully pushed\n")
	return nil
}
