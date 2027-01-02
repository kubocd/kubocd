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

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWorkDirCLIProcess(t *testing.T) {
	encoded := os.Getenv("KUBOCD_WORKDIR_TEST_ARGS")
	if encoded == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(encoded), &args); err != nil {
		t.Fatal(err)
	}
	rootCmd.SetArgs(args)
	Execute()
}

func TestConcurrentCLIDumpAndPackageWithoutWorkDirOrHome(t *testing.T) {
	base := t.TempDir()
	chartDir := filepath.Join(base, "chart")
	if err := os.MkdirAll(chartDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "Chart.yaml"),
		[]byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "helm"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(base, "package.yaml")
	pkgYAML := fmt.Sprintf(
		"apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\nmodules:\n- name: main\n  source:\n    local:\n      path: %q\n",
		chartDir,
	)
	if err := os.WriteFile(manifest, []byte(pkgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	tmpRoot := filepath.Join(base, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args []string) (string, error) {
		encoded, err := json.Marshal(args)
		if err != nil {
			return "", err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkDirCLIProcess$")
		cmd.Env = []string{
			"HOME=",
			"TMPDIR=" + tmpRoot,
			"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"KUBOCD_WORKDIR_TEST_ARGS=" + string(encoded),
		}
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return string(out), fmt.Errorf("CLI timed out: %w", ctx.Err())
		}
		return string(out), err
	}

	// Run two dump package --charts invocations concurrently with HOME="" and no -w.
	const parallel = 2
	var wg sync.WaitGroup
	errs := make(chan error, parallel)
	for i := range parallel {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			outDir := filepath.Join(base, fmt.Sprintf("out-%d", idx))
			out, err := runCLI([]string{sourceDumpCommand, sourcePackageCommand, manifest, sourceChartsFlag, "-o", outDir})
			if err != nil {
				errs <- fmt.Errorf("worker %d failed: %w\n%s", idx, err, out)
				return
			}
			chartOut := filepath.Join(outDir, "demo", "charts", "main", "main", "Chart.yaml")
			if _, statErr := os.Stat(chartOut); statErr != nil {
				errs <- fmt.Errorf("worker %d missing extracted chart %s: %v", idx, chartOut, statErr)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// A failing package invocation without -w and with HOME="" also cleans up its temporary workDir.
	failOut, failErr := runCLI([]string{sourcePackageCommand, manifest, "--ociRepoPrefix=invalid registry!"})
	if failErr == nil || !strings.Contains(failOut, "Packaging package") {
		t.Fatalf("expected failing package invocation after staging, got err=%v\n%s", failErr, failOut)
	}

	entries, err := os.ReadDir(tmpRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "kubocd-work-") {
			t.Fatalf("temporary work directory leaked in TMPDIR: %s", entry.Name())
		}
	}
}
