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

package k8sapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestKubeconfig(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGetRestConfigMultiFileKubeconfigWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	dir := t.TempDir()
	fileA := writeTestKubeconfig(t, dir, "a.yaml", `apiVersion: v1
kind: Config
clusters:
- name: cluster-a
  cluster:
    server: https://cluster-a.example:6443
contexts:
- name: ctx-a
  context:
    cluster: cluster-a
    user: user-a
current-context: ctx-a
`)
	fileB := writeTestKubeconfig(t, dir, "b.yaml", `apiVersion: v1
kind: Config
users:
- name: user-a
  user:
    token: token-from-file-b
`)

	sep := string(os.PathListSeparator)
	t.Setenv("KUBECONFIG", fileA+sep+fileB)
	cfg, err := GetRestConfig()
	if err != nil {
		t.Fatalf("multi-file KUBECONFIG failed with HOME unset: %v", err)
	}
	if cfg.Host != "https://cluster-a.example:6443" || cfg.BearerToken != "token-from-file-b" {
		t.Fatalf("unexpected merged config: host=%q token=%q", cfg.Host, cfg.BearerToken)
	}

	// Missing entry in KUBECONFIG list still loads subsequent valid kubeconfig without HOME.
	validSingle := writeTestKubeconfig(t, dir, "single.yaml", `apiVersion: v1
kind: Config
clusters:
- name: single
  cluster:
    server: https://single.example:6443
contexts:
- name: single
  context:
    cluster: single
    user: single
current-context: single
users:
- name: single
  user:
    token: single-token
`)
	t.Setenv("KUBECONFIG", filepath.Join(dir, "missing.yaml")+sep+validSingle)
	cfg, err = GetRestConfig()
	if err != nil {
		t.Fatalf("KUBECONFIG with missing entry + valid entry failed: %v", err)
	}
	if cfg.Host != "https://single.example:6443" || cfg.BearerToken != "single-token" {
		t.Fatalf("unexpected config from second entry: host=%q token=%q", cfg.Host, cfg.BearerToken)
	}

	// All KUBECONFIG entries missing fails cleanly without panicking.
	t.Setenv("KUBECONFIG", filepath.Join(dir, "missing1.yaml")+sep+filepath.Join(dir, "missing2.yaml"))
	if _, err := GetRestConfig(); err == nil {
		t.Fatal("expected error when all KUBECONFIG files are missing")
	}
}

func TestGetRestConfigExplicitPathAndHomeFallback(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	dir := t.TempDir()
	explicit := writeTestKubeconfig(t, dir, "explicit.yaml", `apiVersion: v1
kind: Config
clusters:
- name: exp
  cluster:
    server: https://explicit.example:6443
contexts:
- name: exp
  context:
    cluster: exp
    user: exp
current-context: exp
users:
- name: exp
  user:
    token: explicit-token
`)

	t.Setenv("HOME", "")
	t.Setenv("KUBECONFIG", "")
	cfg, err := GetRestConfigForPath(explicit)
	if err != nil {
		t.Fatalf("GetRestConfigForPath failed with HOME unset: %v", err)
	}
	if cfg.Host != "https://explicit.example:6443" || cfg.BearerToken != "explicit-token" {
		t.Fatalf("unexpected explicit config: host=%q token=%q", cfg.Host, cfg.BearerToken)
	}

	if _, err := GetRestConfigForPath(filepath.Join(dir, "does-not-exist.yaml")); err == nil ||
		!strings.Contains(err.Error(), "unable to access kubeconfig") {
		t.Fatalf("expected explicit missing kubeconfig error, got %v", err)
	}
	if _, err := GetRestConfigForPath(dir); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("expected directory error for explicit kubeconfig, got %v", err)
	}

	// When neither path nor KUBECONFIG is set, falls back to $HOME/.kube/config.
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	writeTestKubeconfig(t, homeDir, filepath.Join(".kube", "config"), `apiVersion: v1
kind: Config
clusters:
- name: home
  cluster:
    server: https://home.example:6443
contexts:
- name: home
  context:
    cluster: home
    user: home
current-context: home
users:
- name: home
  user:
    token: home-token
`)
	cfg, err = GetRestConfig()
	if err != nil {
		t.Fatalf("HOME/.kube/config fallback failed: %v", err)
	}
	if cfg.Host != "https://home.example:6443" || cfg.BearerToken != "home-token" {
		t.Fatalf("unexpected home config: host=%q token=%q", cfg.Host, cfg.BearerToken)
	}

	// With HOME="" and KUBECONFIG="" outside cluster, returns descriptive error without panic.
	t.Setenv("HOME", "")
	if _, err := GetRestConfig(); err == nil {
		t.Fatal("expected error with HOME unset, KUBECONFIG unset, and outside cluster")
	}
}
