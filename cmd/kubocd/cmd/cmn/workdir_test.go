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
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestResolveWorkDirConcurrentIsolationWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	dirs := make(chan string, workers)

	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			dir, cleanup, err := ResolveWorkDir("")
			if err != nil {
				errs <- fmt.Errorf("worker %d ResolveWorkDir: %w", id, err)
				return
			}
			info, statErr := os.Stat(dir)
			if statErr != nil {
				cleanup()
				errs <- fmt.Errorf("worker %d stat %s: %w", id, dir, statErr)
				return
			}
			if perm := info.Mode().Perm(); perm != 0o700 {
				cleanup()
				errs <- fmt.Errorf("worker %d dir perm = %o, want 0700", id, perm)
				return
			}
			sentinel := filepath.Join(dir, "worker.txt")
			if writeErr := os.WriteFile(sentinel, []byte(fmt.Sprintf("worker-%d", id)), 0o600); writeErr != nil {
				cleanup()
				errs <- fmt.Errorf("worker %d write: %w", id, writeErr)
				return
			}
			cleanup()
			if _, afterErr := os.Stat(dir); !os.IsNotExist(afterErr) {
				errs <- fmt.Errorf("worker %d temp dir %s not cleaned up (err=%v)", id, dir, afterErr)
				return
			}
			dirs <- dir
		}(i)
	}

	close(start)
	wg.Wait()
	close(errs)
	close(dirs)

	for err := range errs {
		t.Fatal(err)
	}
	seen := make(map[string]struct{}, workers)
	for dir := range dirs {
		if _, dup := seen[dir]; dup {
			t.Fatalf("concurrent ResolveWorkDir(\"\") reused directory %q", dir)
		}
		seen[dir] = struct{}{}
	}
	if len(seen) != workers {
		t.Fatalf("got %d unique work dirs, want %d", len(seen), workers)
	}
}

func TestResolveWorkDirExplicitAndTildeModes(t *testing.T) {
	base := t.TempDir()
	explicit := filepath.Join(base, "explicit-work")
	dir, cleanup, err := ResolveWorkDir(explicit)
	if err != nil {
		t.Fatalf("ResolveWorkDir(%q) failed: %v", explicit, err)
	}
	if dir != explicit {
		t.Fatalf("got %q, want %q", dir, explicit)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("explicit workDir stat=%v perm=%v", err, info)
	}
	sentinel := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanup()
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("explicit workDir was removed by cleanup: %v", err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	tildeDir, tildeCleanup, err := ResolveWorkDir("~/kubocd-work")
	if err != nil {
		t.Fatalf("ResolveWorkDir(~/kubocd-work) failed: %v", err)
	}
	wantTilde := filepath.Join(home, "kubocd-work")
	if tildeDir != wantTilde {
		t.Fatalf("got %q, want %q", tildeDir, wantTilde)
	}
	tildeCleanup()
	if _, err := os.Stat(wantTilde); err != nil {
		t.Fatalf("explicit tilde workDir was removed by cleanup: %v", err)
	}

	// Non-leading-slash ~user notation is not expanded as home.
	cwd := t.TempDir()
	t.Chdir(cwd)
	literalTilde, literalCleanup, err := ResolveWorkDir("~other/work")
	if err != nil {
		t.Fatalf("ResolveWorkDir(~other/work) failed: %v", err)
	}
	if literalTilde != "~other/work" {
		t.Fatalf("got %q, want ~other/work", literalTilde)
	}
	literalCleanup()
	if _, err := os.Stat(filepath.Join(cwd, "~other", "work")); err != nil {
		t.Fatalf("literal ~other/work directory not created in cwd: %v", err)
	}

	// ~/ fails cleanly when HOME is unset.
	t.Setenv("HOME", "")
	if _, _, err := ResolveWorkDir("~/kubocd-work"); err == nil {
		t.Fatal("expected error expanding ~/ with unset HOME")
	}

	// Regular file path fails cleanly.
	filePath := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ResolveWorkDir(filePath); err == nil {
		t.Fatal("expected error when explicit workDir is a regular file")
	}
}
