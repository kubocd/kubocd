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

package pck

import (
	v1alpha1 "kubocd/api/v1alpha1"
	"kubocd/cmd/kubocd/cmd/cmn"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/archiveio"
	"kubocd/internal/global"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"
	"path/filepath"
)

func Dump(arg, workDir string, insecure, anonymous, charts bool, output string,
	sourceOpts ...cmn.SourceOptions) error {
	var limits *archiveio.Limits
	allowInsecureCredentials := false
	if len(sourceOpts) > 0 {
		limits = sourceOpts[0].ArchiveLimits
		allowInsecureCredentials = sourceOpts[0].AllowInsecureCredentials
	}
	resolvedWorkDir, cleanupWorkDir, err := cmn.ResolveWorkDir(workDir)
	if err != nil {
		return err
	}
	defer cleanupWorkDir()
	work, err := misc.OpenRootedDir(resolvedWorkDir)
	if err != nil {
		return err
	}
	defer func() { _ = work.Root.Close() }()
	if v1alpha1.StripOCIScheme(arg) != arg {
		imageRepo, imageTag, err := misc.DecodeImageUrl(arg)
		if err != nil {
			return err
		}
		op := &oci.Operation{AllowInsecureCredentials: allowInsecureCredentials,
			ArchiveLimits: limits,
			WorkDir:       work.Path(), ImageRepo: imageRepo, ImageTag: imageTag,
			Insecure: insecure, Anonymous: anonymous}
		archive, err := oci.GetContentFromOci("", op, global.PackageContentMediaType)
		if err != nil {
			return err
		}
		name, err := work.Relative(archive)
		if err != nil {
			return err
		}
		return dumpPackageArchive(work, name, output, charts, limits)
	}
	original, groomed := &kubopackage.Package{}, &kubopackage.Package{}
	if err := misc.LoadYaml(arg, original, groomed); err != nil {
		return err
	}
	if err := groomed.Groom(nil, tmpl.PackageFunctions(false)); err != nil {
		return err
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return err
	}
	var status *kubopackage.Status
	var manifest misc.RootedDir
	if charts {
		manifest, err = misc.PrepareDir(work, "manifest.tar")
		if err != nil {
			return err
		}
		_, status, err = cmn.FetchArchivesAt("", groomed, manifest, work, filepath.Dir(abs), sourceOpts...)
		if err != nil {
			return err
		}
	}
	return dumpPackageOutput(original, nil, status, manifest, output, charts, limits)
}

func dumpPackageArchive(work misc.RootedDir, archive, output string, charts bool, limits ...*archiveio.Limits) error {
	var option *archiveio.Limits
	if len(limits) > 0 {
		option = limits[0]
	}
	manifest, err := misc.PrepareDir(work, "manifest.tar")
	if err != nil {
		return err
	}
	if err := tgz.ExtractAllAt(work, archive, manifest, limits...); err != nil {
		return err
	}
	original, groomed := &kubopackage.Package{}, &kubopackage.Package{}
	status := &kubopackage.Status{}
	if err := misc.LoadArchiveYaml(manifest, "original.yaml", option, original); err != nil {
		return err
	}
	if err := misc.LoadArchiveYaml(manifest, "groomed.yaml", option, groomed); err != nil {
		return err
	}
	if err := misc.LoadArchiveYaml(manifest, "status.yaml", option, status); err != nil {
		return err
	}
	return dumpPackageOutput(original, groomed, status, manifest, output, charts, limits...)
}

func dumpPackageOutput(original, groomed *kubopackage.Package, status *kubopackage.Status,
	manifest misc.RootedDir, output string, charts bool, limits ...*archiveio.Limits) error {
	cmn.SanitizePackageURLCredentials(original)
	cmn.SanitizePackageURLCredentials(groomed)
	target, dumpPath, err := misc.PrepareOutput(output, original.Name)
	if err != nil {
		return err
	}
	defer func() { _ = target.Root.Close() }()
	if groomed != nil {
		if err := cmn.DumpErr(dumpPath, "groomed-oci.yaml", groomed); err != nil {
			return err
		}
	}
	if charts {
		if err := cmn.ExtractPackageCharts(manifest, target, status, limits...); err != nil {
			return err
		}
	}
	if status != nil {
		if err := cmn.DumpErr(dumpPath, "status.yaml", status); err != nil {
			return err
		}
	}
	if err := cmn.DumpErr(dumpPath, "original.yaml", original); err != nil {
		return err
	}
	container := &kubopackage.PckContainer{}
	err = container.SetPackage(original, nil, "0.0.0@sha256:0000000000000000000000000", nil, tmpl.PackageFunctions(false))
	cmn.SanitizePackageURLCredentials(container.Package)
	for _, item := range []struct {
		name string
		val  interface{}
	}{
		{"groomed.yaml", container.Package},
		{"default-parameters.yaml", container.DefaultParameters},
		{"default-context.yaml", container.DefaultContext},
	} {
		if werr := cmn.DumpErr(dumpPath, item.name, item.val); werr != nil {
			return werr
		}
	}
	return err
}
