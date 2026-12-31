//go:build darwin || linux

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
package misc

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestChartReaderRejectsFIFOWithoutOpening(t *testing.T) {
	if os.Getenv("CHART_READER_PROBE") == "1" {
		dir := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0600); err != nil {
			t.Fatal(err)
		}
		source, err := OpenChartSource(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = source.Close() }()
		f, err := source.OpenRegular("fifo")
		if f != nil {
			_ = f.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "not a regular file or directory") {
			t.Fatalf("special file was not refused: %v", err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChartReaderRejectsFIFOWithoutOpening$")
	cmd.Env = append(os.Environ(), "CHART_READER_PROBE=1")
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatal("special file was opened before rejection (probe timed out)")
	}
	if err != nil {
		t.Fatalf("special file probe failed: %s", output)
	}
}

func TestChartSourceSymlinkedRootCopyAndRootLinkTargetNormalization(t *testing.T) {
	base := t.TempDir()
	realChart := filepath.Join(base, "real-chart")
	if err := os.MkdirAll(realChart, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realChart, "Chart.yaml"), []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkChart := filepath.Join(base, "linked-chart")
	if err := os.Symlink("real-chart", linkChart); err != nil {
		t.Fatal(err)
	}

	src, err := OpenChartSource(linkChart, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()

	dstDir := t.TempDir()
	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstRoot.Close() }()

	if err := src.CopyTreeWithTracker(".", dstRoot, "staged", true, nil); err != nil {
		t.Fatalf("CopyTreeWithTracker on symlinked root chart failed: %v", err)
	}
	st, err := dstRoot.Lstat("staged")
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		t.Fatalf("expected staged target to be a real directory copy, got mode=%v", st.Mode())
	}
	if _, err := dstRoot.Stat("staged/Chart.yaml"); err != nil {
		t.Fatalf("staged Chart.yaml missing: %v", err)
	}

	if rel, ok := rootLinkTarget("/workspace/root", "/workspace/root/"); !ok || rel != "." {
		t.Fatalf("rootLinkTarget trailing slash = (%q, %v), want (\".\", true)", rel, ok)
	}
	if rel, ok := rootLinkTarget("/workspace/root", "/workspace/root//charts/demo"); !ok || rel != "charts/demo" {
		t.Fatalf("rootLinkTarget repeated slash = (%q, %v), want (\"charts/demo\", true)", rel, ok)
	}
	if _, _, err := src.Resolve(""); err == nil {
		t.Fatal("expected Resolve(\"\") to be rejected")
	}
	if _, _, err := src.Resolve("/Chart.yaml"); err == nil {
		t.Fatal("expected Resolve(\"/Chart.yaml\") to be rejected")
	}

	// CopyTree(preserveLinks=true) materializes symlinks that would escape dst rather than planting escaping links,
	// DecodeOCIReference rejects percent-encoded traversal/punctuation, ValidateK8sName caps length,
	// and MergeMapsInPlace does not mutate nested maps in b.
	subChart := filepath.Join(base, "sub-chart")
	if err := os.MkdirAll(subChart, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "outside-sib.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside-sib.txt", filepath.Join(subChart, "esc.txt")); err != nil {
		t.Fatal(err)
	}
	baseSrc, err := OpenChartSource(base, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = baseSrc.Close() }()
	if err := baseSrc.CopyTree("sub-chart", dstRoot, "sub-out", true); err != nil {
		t.Fatalf("CopyTree on escaping internal symlink failed: %v", err)
	}
	escInfo, err := dstRoot.Lstat("sub-out/esc.txt")
	if err != nil || escInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected escaping symlink to be materialized as regular file inside dstRoot: mode=%v err=%v", escInfo, err)
	}

	for _, badOCI := range []string{"registry.corp/approved/%2e%2e/evil:1.0", "registry.corp/org/app;evil:1.0"} {
		if _, _, _, err := DecodeOCIReference(badOCI); err == nil {
			t.Fatalf("DecodeOCIReference(%q) should reject non-OCI path characters", badOCI)
		}
	}
	if _, _, _, err := DecodeOCIReference("registry.corp/Org/App_1.0-rc:1.0"); err != nil {
		t.Fatalf("DecodeOCIReference rejected valid mixed-case OCI path: %v", err)
	}
	if ValidateK8sName(strings.Repeat("a", 254)) || !ValidateK8sName(strings.Repeat("a", 63)) {
		t.Fatal("ValidateK8sName failed length boundary check")
	}
	mA := map[string]interface{}{}
	mB := map[string]interface{}{"db": map[string]interface{}{"host": "prod"}}
	mC := map[string]interface{}{"db": map[string]interface{}{"port": 5432}}
	mA = MergeMapsInPlace(mA, mB)
	_ = MergeMapsInPlace(mA, mC)
	if _, mutated := mB["db"].(map[string]interface{})["port"]; mutated {
		t.Fatal("MergeMapsInPlace mutated nested map owned by b")
	}
}

func TestChartSourcePreserveLinksBlocksChainedBounceAndCyclicSymlinks(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "secret.txt"), []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "chart", "d1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "chart", "d1", "ok.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(base, "chart", "d2", "sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../d1", filepath.Join(subDir, "bridge")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("bridge/../../secret.txt", filepath.Join(subDir, "leak.txt")); err != nil {
		t.Fatal(err)
	}

	src, err := OpenChartSource(base, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()

	dstDir := t.TempDir()
	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstRoot.Close() }()

	if err := src.CopyTree("chart", dstRoot, "out", true); err != nil {
		t.Fatalf("CopyTree on chained relative symlink failed: %v", err)
	}
	// Genuine internal symlink stays preserved, while chained bounce escaping "chart" is materialized.
	bridgeInfo, err := dstRoot.Lstat("out/d2/sub/bridge")
	if err != nil || bridgeInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected confined internal symlink bridge to remain a symlink, got mode=%v err=%v", bridgeInfo, err)
	}
	leakInfo, err := dstRoot.Lstat("out/d2/sub/leak.txt")
	if err != nil || leakInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected chained escaping symlink leak.txt to be materialized as regular file, got %v (%v)", leakInfo, err)
	}

	// Cyclic directory symlink must still fail closed even when preserveLinks=true.
	cycBase := t.TempDir()
	if err := os.Symlink(".", filepath.Join(cycBase, "loop")); err != nil {
		t.Fatal(err)
	}
	cycSrc, err := OpenChartSource(cycBase, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cycSrc.Close() }()
	if err := cycSrc.CopyTree(".", dstRoot, "cyc", true); err == nil || !strings.Contains(err.Error(), "dangling or cyclic") {
		t.Fatalf("expected cyclic directory symlink rejection with preserveLinks=true, got %v", err)
	}
}

func TestChartSourceDepthShiftedDirSymlinkAndSafeRemoveGuards(t *testing.T) {
	dstRoot, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstRoot.Close() }()

	// Relative symlink inside a materialized directory symlink at a different depth must materialize
	// to the real resolved file rather than misdirecting in dst, and SafeRemove rejects symlink/.transient tricks.
	depthBase := t.TempDir()
	for _, p := range [][2]string{
		{"chart/ok.txt", "GOOD"},
		{"chart/a/ok.txt", "WRONG"},
		{"chart/x/real/dummy.txt", "x"},
	} {
		full := filepath.Join(depthBase, p[0])
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(p[1]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(depthBase, "chart", "a", "b", "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../ok.txt", filepath.Join(depthBase, "chart", "x", "real", "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("d/../../../x/real", filepath.Join(depthBase, "chart", "a", "b", "jump")); err != nil {
		t.Fatal(err)
	}
	depthSrc, err := OpenChartSource(depthBase, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = depthSrc.Close() }()
	if err := depthSrc.CopyTree("chart", dstRoot, "depth-out", true); err != nil {
		t.Fatalf("CopyTree on depth-shifted materialized dir symlink failed: %v", err)
	}
	gotLinkBytes, err := dstRoot.ReadFile("depth-out/a/b/jump/link.txt")
	if err != nil || string(gotLinkBytes) != "GOOD" {
		t.Fatalf("depth-shifted link.txt = (%q, %v), want GOOD", gotLinkBytes, err)
	}

	safeDir := filepath.Join(t.TempDir(), "protected-dir")
	if err := os.MkdirAll(filepath.Join(safeDir, ".transient"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SafeRemove(safeDir); err == nil {
		t.Fatal("expected SafeRemove to reject directory-typed .transient marker")
	}
	realTransient := filepath.Join(t.TempDir(), "real-transient")
	if err := SafeEnsureEmpty(realTransient); err != nil {
		t.Fatalf("SafeEnsureEmpty failed: %v", err)
	}
	symToTransient := filepath.Join(t.TempDir(), "sym-transient")
	if err := os.Symlink(realTransient, symToTransient); err != nil {
		t.Fatal(err)
	}
	if err := SafeRemove(symToTransient + "/"); err == nil {
		t.Fatal("expected SafeRemove to reject trailing-slash symlink target")
	}
	if err := os.MkdirAll(filepath.Join(realTransient, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTransient, "keep.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SafeRemove(symToTransient + "/."); err == nil {
		t.Fatal("expected SafeRemove to reject trailing-dot symlink target")
	}
	if err := SafeRemove(symToTransient + "/child/.."); err == nil {
		t.Fatal("expected SafeRemove to reject post-segment .. traversal through symlink")
	}
	if gotKeep, err := os.ReadFile(filepath.Join(realTransient, "keep.txt")); err != nil || string(gotKeep) != "secret" {
		t.Fatalf("SafeRemove traversal damaged realTransient/keep.txt: (%q, %v)", gotKeep, err)
	}
	emptyReal := filepath.Join(t.TempDir(), "empty-real")
	if err := os.MkdirAll(emptyReal, 0o700); err != nil {
		t.Fatal(err)
	}
	symToEmpty := filepath.Join(t.TempDir(), "sym-empty")
	if err := os.Symlink(emptyReal, symToEmpty); err != nil {
		t.Fatal(err)
	}
	if err := SafeEnsureEmpty(symToEmpty + "/."); err == nil {
		t.Fatal("expected SafeEnsureEmpty to reject trailing-dot symlink target")
	}
	if err := SafeRemove(realTransient); err != nil {
		t.Fatalf("SafeRemove on valid transient directory failed: %v", err)
	}
}
