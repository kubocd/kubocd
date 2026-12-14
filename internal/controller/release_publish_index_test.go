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

//nolint:goconst // chart index test fixtures read better inline
package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kubocd/internal/kubopackage"

	repo "helm.sh/helm/v4/pkg/repo/v1"
)

func TestBuildVerifiedChartIndexHelmV4CompatibilityAndDeterminism(t *testing.T) {
	richChartYAML := strings.TrimSpace(`
apiVersion: v2
name: demo
version: 1.2.3
type: application
description: "Demo\tchart\x00\nwith\x07controls"
home: "https://example.invalid/demo\n"
icon: "https://example.invalid/icon.png\t"
appVersion: "2.5.0\r\n"
kubeVersion: ">=1.30.0-0"
condition: "demo.enabled\t"
tags: "core\x00"
deprecated: true
sources:
  - "https://example.invalid/src\n"
keywords:
  - "gitops\t"
  - "helm\x07"
annotations:
  artifacthub.io/license: Apache-2.0
maintainers:
  - name: "Alice\tDev"
    email: "alice@example.invalid\x00"
    url: "https://example.invalid/alice\n"
dependencies:
  - name: common
    version: "^1.0.0"
    repository: "oci://registry.example.invalid/charts"
    alias: common_primary
    condition: "common.enabled\t"
    tags:
      - "shared\n"
    enabled: true
    import-values:
      - data
  - name: common
    version: "~1.2.0"
    repository: "oci://registry.example.invalid/charts"
    alias: common-secondary
`) + "\n"

	chartV1Bytes := packageArchive(t, map[string]string{
		"demo/Chart.yaml": "apiVersion: v1\nname: demo\nversion: 1.0.0\n",
	})
	chartV2Bytes := packageArchive(t, map[string]string{
		"demo/Chart.yaml": richChartYAML,
	})
	chartV2PreBytes := packageArchive(t, map[string]string{
		"demo/Chart.yaml": "apiVersion: v2\nname: demo\nversion: 2.0.0-rc.1\ntype: library\n",
	})
	chartV2FinalBytes := packageArchive(t, map[string]string{
		"demo/Chart.yaml": "apiVersion: v2\nname: demo\nversion: 2.0.0\n",
	})

	stageDir := t.TempDir()
	archives := map[string][]byte{
		"demo-1.0.0.tgz":      chartV1Bytes,
		"demo-1.2.3.tgz":      chartV2Bytes,
		"demo-2.0.0-rc.1.tgz": chartV2PreBytes,
		"demo-2.0.0.tgz":      chartV2FinalBytes,
	}
	for name, content := range archives {
		if err := os.WriteFile(filepath.Join(stageDir, name), content, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	chartsByFile := map[string]kubopackage.ChartRef{
		"demo-1.0.0.tgz":      {Name: "demo", Version: "1.0.0"},
		"demo-1.2.3.tgz":      {Name: "demo", Version: "1.2.3"},
		"demo-2.0.0-rc.1.tgz": {Name: "demo", Version: "2.0.0-rc.1"},
		"demo-2.0.0.tgz":      {Name: "demo", Version: "2.0.0"},
	}
	sortedFiles := []string{
		"demo-1.0.0.tgz",
		"demo-1.2.3.tgz",
		"demo-2.0.0-rc.1.tgz",
		"demo-2.0.0.tgz",
	}

	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		t.Fatalf("open stage root: %v", err)
	}
	defer func() { _ = stageRoot.Close() }()

	reconciler := &ReleaseReconciler{
		Fetcher: NewPackageFetcher(DefaultPackageLimits, 0, ""),
	}
	op := &releaseOperation{ctx: context.Background()}

	firstBytes, rerr := reconciler.buildVerifiedChartIndex(op, stageRoot, sortedFiles, chartsByFile)
	if rerr != nil {
		t.Fatalf("first buildVerifiedChartIndex failed: %v", rerr)
	}
	secondBytes, rerr := reconciler.buildVerifiedChartIndex(op, stageRoot, sortedFiles, chartsByFile)
	if rerr != nil {
		t.Fatalf("second buildVerifiedChartIndex failed: %v", rerr)
	}
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatalf("generated index.yaml must be deterministic across calls:\nfirst:\n%s\nsecond:\n%s", firstBytes, secondBytes)
	}

	// Verify semantic wire compatibility with Helm v4 strict YAML index loader.
	indexPath := filepath.Join(t.TempDir(), "index.yaml")
	if err := os.WriteFile(indexPath, firstBytes, 0o600); err != nil {
		t.Fatalf("write index.yaml: %v", err)
	}
	loaded, err := repo.LoadIndexFile(indexPath)
	if err != nil {
		t.Fatalf("helm repo.LoadIndexFile rejected pure-Go index.yaml: %v\n%s", err, firstBytes)
	}
	if loaded.APIVersion != repo.APIVersionV1 {
		t.Fatalf("loaded apiVersion = %q, want %q", loaded.APIVersion, repo.APIVersionV1)
	}

	versions := loaded.Entries["demo"]
	wantOrder := []string{"2.0.0", "2.0.0-rc.1", "1.2.3", "1.0.0"}
	gotOrder := make([]string, 0, len(versions))
	for _, v := range versions {
		gotOrder = append(gotOrder, v.Version)
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("version order = %v, want descending SemVer %v", gotOrder, wantOrder)
	}

	cv, err := loaded.Get("demo", "1.2.3")
	if err != nil {
		t.Fatalf("loaded.Get(demo, 1.2.3): %v", err)
	}
	wantDigestBytes := sha256.Sum256(chartV2Bytes)
	wantDigest := hex.EncodeToString(wantDigestBytes[:])
	if cv.Digest != wantDigest {
		t.Fatalf("digest = %q, want %q", cv.Digest, wantDigest)
	}
	if !slices.Equal(cv.URLs, []string{"demo-1.2.3.tgz"}) {
		t.Fatalf("urls = %v, want [demo-1.2.3.tgz]", cv.URLs)
	}
	if cv.Description != "Demo chart withcontrols" {
		t.Fatalf("sanitized description = %q, want %q", cv.Description, "Demo chart withcontrols")
	}
	if cv.Home != "https://example.invalid/demo " {
		t.Fatalf("sanitized home = %q", cv.Home)
	}
	if len(cv.Maintainers) != 1 || cv.Maintainers[0].Name != "Alice Dev" || cv.Maintainers[0].Email != "alice@example.invalid" {
		t.Fatalf("unexpected maintainers: %+v", cv.Maintainers)
	}
	if len(cv.Dependencies) != 2 || cv.Dependencies[0].Alias != "common_primary" || cv.Dependencies[1].Alias != "common-secondary" {
		t.Fatalf("unexpected dependencies: %+v", cv.Dependencies)
	}
	if cv.Annotations["artifacthub.io/license"] != "Apache-2.0" {
		t.Fatalf("annotations not preserved: %+v", cv.Annotations)
	}

	// Verify deterministic bytes allow publishedChartsMatch to skip redundant rewrites.
	releaseHRDir := filepath.Join(t.TempDir(), "hr", "default", "demo")
	publishedDir := filepath.Join(releaseHRDir, "deadbeef")
	if rerr := publishChartsAtomically(stageRoot, releaseHRDir, publishedDir, sortedFiles, firstBytes); rerr != nil {
		t.Fatalf("publishChartsAtomically failed: %v", rerr)
	}
	if !publishedChartsMatch(publishedDir, sortedFiles, secondBytes) {
		t.Fatal("publishedChartsMatch returned false for identical deterministic chart index")
	}
}

func TestChartMetadataAndIndexValidation(t *testing.T) {
	validBase := func() *chartMetadata {
		return &chartMetadata{
			APIVersion: "v2",
			Name:       "demo",
			Version:    "1.0.0",
			Type:       "application",
		}
	}

	cases := []struct {
		name      string
		mutate    func(*chartMetadata)
		filename  string
		wantError bool
	}{
		{
			name:      "valid v2 application",
			mutate:    func(*chartMetadata) {},
			filename:  "demo-1.0.0.tgz",
			wantError: false,
		},
		{
			name: "valid v1 empty type",
			mutate: func(md *chartMetadata) {
				md.APIVersion = "v1"
				md.Type = ""
			},
			filename:  "demo-1.0.0.tgz",
			wantError: false,
		},
		{
			name: "valid library type",
			mutate: func(md *chartMetadata) {
				md.Type = "library"
			},
			filename:  "demo-1.0.0.tgz",
			wantError: false,
		},
		{
			name: "missing apiVersion defaults to v1",
			mutate: func(md *chartMetadata) {
				md.APIVersion = ""
			},
			filename:  "demo-1.0.0.tgz",
			wantError: false,
		},
		{
			name: "unknown apiVersion rejected",
			mutate: func(md *chartMetadata) {
				md.APIVersion = "v3"
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "empty name rejected",
			mutate: func(md *chartMetadata) {
				md.Name = ""
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "path separator in name rejected",
			mutate: func(md *chartMetadata) {
				md.Name = "sub/demo"
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "dotdot name rejected",
			mutate: func(md *chartMetadata) {
				md.Name = ".."
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "empty version rejected",
			mutate: func(md *chartMetadata) {
				md.Version = ""
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "invalid semver rejected",
			mutate: func(md *chartMetadata) {
				md.Version = "not-a-semver"
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "invalid chart type rejected",
			mutate: func(md *chartMetadata) {
				md.Type = "daemon"
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "nil maintainer rejected",
			mutate: func(md *chartMetadata) {
				md.Maintainers = []*chartMaintainer{nil}
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "nil dependency rejected",
			mutate: func(md *chartMetadata) {
				md.Dependencies = []*chartDependency{nil}
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "dependency loose version constraint accepted like Helm",
			mutate: func(md *chartMetadata) {
				md.Dependencies = []*chartDependency{{Name: "dep", Version: "latest-custom"}}
			},
			filename:  "demo-1.0.0.tgz",
			wantError: false,
		},
		{
			name: "valid dependency with empty version accepted",
			mutate: func(md *chartMetadata) {
				md.Dependencies = []*chartDependency{{Name: "local-subchart", Version: ""}}
			},
			filename:  "demo-1.0.0.tgz",
			wantError: false,
		},
		{
			name: "invalid dependency alias rejected",
			mutate: func(md *chartMetadata) {
				md.Dependencies = []*chartDependency{{Name: "dep", Version: "^1.0.0", Alias: "../bad"}}
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "duplicate dependency name rejected",
			mutate: func(md *chartMetadata) {
				md.Dependencies = []*chartDependency{
					{Name: "dep", Version: "1.0.0"},
					{Name: "dep", Version: "1.1.0"},
				}
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "duplicate dependency alias colliding with name rejected",
			mutate: func(md *chartMetadata) {
				md.Dependencies = []*chartDependency{
					{Name: "dep", Version: "1.0.0"},
					{Name: "other", Version: "1.0.0", Alias: "dep"},
				}
			},
			filename:  "demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name: "duplicate dependency name with distinct aliases accepted",
			mutate: func(md *chartMetadata) {
				md.Dependencies = []*chartDependency{
					{Name: "dep", Version: "1.0.0", Alias: "dep_a"},
					{Name: "dep", Version: "1.1.0", Alias: "dep-b"},
				}
			},
			filename:  "demo-1.0.0.tgz",
			wantError: false,
		},
		{
			name:      "slash in filename rejected",
			mutate:    func(*chartMetadata) {},
			filename:  "sub/demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name:      "backslash in filename rejected",
			mutate:    func(*chartMetadata) {},
			filename:  `sub\demo-1.0.0.tgz`,
			wantError: true,
		},
		{
			name:      "url scheme in filename rejected",
			mutate:    func(*chartMetadata) {},
			filename:  "https://evil.example/demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name:      "dotdot in filename rejected",
			mutate:    func(*chartMetadata) {},
			filename:  "..demo-1.0.0.tgz",
			wantError: true,
		},
		{
			name:      "empty filename rejected",
			mutate:    func(*chartMetadata) {},
			filename:  "",
			wantError: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx := newChartIndexFile()
			md := validBase()
			tc.mutate(md)
			err := idx.add(md, tc.filename, "0123456789abcdef")
			if tc.wantError && err == nil {
				t.Fatalf("expected validation error, got nil")
			}
			if !tc.wantError && err != nil {
				t.Fatalf("expected valid metadata, got error: %v", err)
			}
			if !tc.wantError && md.APIVersion == "" {
				t.Fatalf("expected apiVersion to be populated after add")
			}
		})
	}
}

func TestBuildVerifiedChartIndexDefaultsLegacyEmptyAPIVersionToV1(t *testing.T) {
	stageDir := t.TempDir()
	tgz := packageArchive(t, map[string]string{
		"demo/Chart.yaml": "name: demo\nversion: 1.0.0\n",
	})
	if err := os.WriteFile(filepath.Join(stageDir, "demo-1.0.0.tgz"), tgz, 0o600); err != nil {
		t.Fatalf("write chart archive: %v", err)
	}
	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		t.Fatalf("open stage root: %v", err)
	}
	defer func() { _ = stageRoot.Close() }()

	reconciler := &ReleaseReconciler{
		Fetcher: NewPackageFetcher(DefaultPackageLimits, 0, ""),
	}
	indexBytes, rerr := reconciler.buildVerifiedChartIndex(
		&releaseOperation{ctx: context.Background()},
		stageRoot,
		[]string{"demo-1.0.0.tgz"},
		map[string]kubopackage.ChartRef{"demo-1.0.0.tgz": {Name: "demo", Version: "1.0.0"}},
	)
	if rerr != nil {
		t.Fatalf("legacy chart without apiVersion should default to v1, got error: %v", rerr)
	}
	indexPath := filepath.Join(t.TempDir(), "index.yaml")
	if err := os.WriteFile(indexPath, indexBytes, 0o600); err != nil {
		t.Fatalf("write index.yaml: %v", err)
	}
	loaded, err := repo.LoadIndexFile(indexPath)
	if err != nil {
		t.Fatalf("repo.LoadIndexFile failed: %v", err)
	}
	cv, err := loaded.Get("demo", "1.0.0")
	if err != nil {
		t.Fatalf("loaded.Get(demo, 1.0.0): %v", err)
	}
	if cv.APIVersion != chartAPIVersionV1 {
		t.Fatalf("defaulted apiVersion = %q, want %q", cv.APIVersion, chartAPIVersionV1)
	}
}

func TestBuildVerifiedChartIndexRejectsInvalidChartMetadataInArchive(t *testing.T) {
	cases := []struct {
		name      string
		chartYAML string
	}{
		{
			name:      "unknown apiVersion",
			chartYAML: "apiVersion: v3\nname: demo\nversion: 1.0.0\n",
		},
		{
			name:      "invalid type",
			chartYAML: "apiVersion: v2\nname: demo\nversion: 1.0.0\ntype: invalid\n",
		},
		{
			name:      "duplicate dependencies",
			chartYAML: "apiVersion: v2\nname: demo\nversion: 1.0.0\ndependencies:\n  - name: sub\n  - name: sub\n",
		},
		{
			name:      "invalid dependency alias",
			chartYAML: "apiVersion: v2\nname: demo\nversion: 1.0.0\ndependencies:\n  - name: sub\n    alias: bad/alias\n",
		},
	}

	reconciler := &ReleaseReconciler{
		Fetcher: NewPackageFetcher(DefaultPackageLimits, 0, ""),
	}
	op := &releaseOperation{ctx: context.Background()}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stageDir := t.TempDir()
			tgz := packageArchive(t, map[string]string{
				"demo/Chart.yaml": tc.chartYAML,
			})
			if err := os.WriteFile(filepath.Join(stageDir, "demo-1.0.0.tgz"), tgz, 0o600); err != nil {
				t.Fatalf("write chart archive: %v", err)
			}
			stageRoot, err := os.OpenRoot(stageDir)
			if err != nil {
				t.Fatalf("open stage root: %v", err)
			}
			defer func() { _ = stageRoot.Close() }()

			_, rerr := reconciler.buildVerifiedChartIndex(
				op,
				stageRoot,
				[]string{"demo-1.0.0.tgz"},
				map[string]kubopackage.ChartRef{"demo-1.0.0.tgz": {Name: "demo", Version: "1.0.0"}},
			)
			if rerr == nil {
				t.Fatalf("expected invalid Chart.yaml (%s) to be rejected", tc.name)
			}
			if !rerr.IsFatal() {
				t.Fatalf("expected fatal OCIImage error, got recoverable: %v", rerr)
			}
		})
	}
}
