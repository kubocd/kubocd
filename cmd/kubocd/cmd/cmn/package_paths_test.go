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

//nolint:goconst // test inputs read better inline
package cmn

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"kubocd/internal/archiveio"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestChartTarball(t *testing.T, dir, name string, payloadSize int) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	payload := bytes.Repeat([]byte("a"), payloadSize)
	hdr := &tar.Header{Name: "chart/Chart.yaml", Mode: 0o644, Size: int64(len(payload))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestExtractPackageChartsEnforcesModuleCountAndCumulativeBudget(t *testing.T) {
	tmp := t.TempDir()
	manifestDir := filepath.Join(tmp, "manifest")
	outDir := filepath.Join(tmp, "out")
	if err := os.MkdirAll(manifestDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestChartTarball(t, manifestDir, "demo-1.0.0.tgz", 8192)

	manifestRoot, err := misc.OpenRootedDir(manifestDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manifestRoot.Root.Close() }()
	outRoot, err := misc.OpenRootedDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outRoot.Root.Close() }()

	t.Run("rejects chartByModule exceeding MaxPackageModules", func(t *testing.T) {
		over := make(map[string]kubopackage.ChartRef, kubopackage.MaxPackageModules+1)
		for i := range kubopackage.MaxPackageModules + 1 {
			over[fmt.Sprintf("m%03d", i)] = kubopackage.ChartRef{Name: "demo", Version: "1.0.0"}
		}
		err := ExtractPackageCharts(manifestRoot, outRoot, &kubopackage.Status{ChartByModule: over})
		if err == nil || !errors.Is(err, archiveio.ErrLimit) {
			t.Fatalf("expected archiveio.ErrLimit for >MaxPackageModules, got %v", err)
		}
	})

	t.Run("rejects cumulative extracted bytes amplification across repeated chart refs", func(t *testing.T) {
		// ContentSize=10 KiB -> cumulative cap=40 KiB; 6 modules x 8 KiB = 48 KiB must abort.
		lim := archiveio.Defaults()
		lim.ContentSize = 10 * 1024
		refs := make(map[string]kubopackage.ChartRef, 6)
		for i := range 6 {
			refs[fmt.Sprintf("m%d", i)] = kubopackage.ChartRef{Name: "demo", Version: "1.0.0"}
		}
		err := ExtractPackageCharts(manifestRoot, outRoot, &kubopackage.Status{ChartByModule: refs}, &lim)
		if err == nil || !errors.Is(err, archiveio.ErrLimit) {
			t.Fatalf("expected archiveio.ErrLimit on cumulative chart extraction bomb, got %v", err)
		}
	})

	t.Run("rejects cumulative decompressed stream amplification across repeated chart refs", func(t *testing.T) {
		// StreamSize=12 KiB -> cumulative stream cap=48 KiB; 6 modules x ~10 KiB tar stream > 48 KiB must abort.
		streamOutDir := filepath.Join(tmp, "out-stream")
		if err := os.MkdirAll(streamOutDir, 0o700); err != nil {
			t.Fatal(err)
		}
		streamOutRoot, err := misc.OpenRootedDir(streamOutDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = streamOutRoot.Root.Close() }()
		lim := archiveio.Defaults()
		lim.StreamSize = 12 * 1024
		refs := make(map[string]kubopackage.ChartRef, 6)
		for i := range 6 {
			refs[fmt.Sprintf("s%d", i)] = kubopackage.ChartRef{Name: "demo", Version: "1.0.0"}
		}
		err = ExtractPackageCharts(manifestRoot, streamOutRoot, &kubopackage.Status{ChartByModule: refs}, &lim)
		if err == nil || !errors.Is(err, archiveio.ErrLimit) {
			t.Fatalf("expected archiveio.ErrLimit on cumulative stream extraction bomb, got %v", err)
		}
	})

	t.Run("FetchArchivesAt rejects nil module without panicking", func(t *testing.T) {
		_, _, err := FetchArchivesAt("", &kubopackage.Package{
			Name:    "demo",
			Modules: []*kubopackage.Module{nil},
		}, manifestRoot, outRoot, "")
		if err == nil || !strings.Contains(err.Error(), "nil module") {
			t.Fatalf("expected nil module error, got %v", err)
		}
	})

	t.Run("rejects unsafe module names and accepts valid single segments", func(t *testing.T) {
		for name, badMod := range map[string]string{
			"nested_slash":  "a/b",
			"ansi_escape":   "mod\x1b[31mred",
			"dot_prefixed":  ".hidden",
			"backslash":     `a\b`,
			"empty_segment": "",
		} {
			err := ExtractPackageCharts(manifestRoot, outRoot, &kubopackage.Status{
				ChartByModule: map[string]kubopackage.ChartRef{
					badMod: {Name: "demo", Version: "1.0.0"},
				},
			})
			if err == nil {
				t.Fatalf("%s (%q): expected error, got nil", name, badMod)
			}
		}
		// Positive: valid single-segment module name extracts cleanly.
		okOutDir := filepath.Join(tmp, "out-ok")
		if err := os.MkdirAll(okOutDir, 0o700); err != nil {
			t.Fatal(err)
		}
		okRoot, err := misc.OpenRootedDir(okOutDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = okRoot.Root.Close() }()
		if err := ExtractPackageCharts(manifestRoot, okRoot, &kubopackage.Status{
			ChartByModule: map[string]kubopackage.ChartRef{
				"main_app-1": {Name: "demo", Version: "1.0.0"},
			},
		}); err != nil {
			t.Fatalf("expected valid module name to extract cleanly, got %v", err)
		}
	})
}

func TestCumulativeContentBudgetIsMonotonic(t *testing.T) {
	checkpoints := []struct {
		in   int64
		want int64
	}{
		{10 * 1024, 40 * 1024},
		{40 << 20, 160 << 20},
		{63 << 20, 252 << 20},
		{64 << 20, 256 << 20},
		{80 << 20, 320 << 20},
		{160 << 20, 640 << 20},
		{math.MaxInt64 / 4, (math.MaxInt64 / 4) * 4},
		{math.MaxInt64/4 + 1, math.MaxInt64},
		{math.MaxInt64, math.MaxInt64},
	}
	var prev int64
	for _, tc := range checkpoints {
		got := cumulativeContentBudget(tc.in)
		if got != tc.want {
			t.Fatalf("cumulativeContentBudget(%d) = %d, want %d", tc.in, got, tc.want)
		}
		if got < tc.in {
			t.Fatalf("cumulativeContentBudget(%d) = %d < per-archive input", tc.in, got)
		}
		if got < prev {
			t.Fatalf("non-monotonic cumulativeContentBudget at %d: got %d < previous %d", tc.in, got, prev)
		}
		prev = got
	}
}
