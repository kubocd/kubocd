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

//nolint:goconst // Keep fixture values beside their assertions.
package pck

import (
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDumpPackageContainsMetadataPaths(t *testing.T) {
	base := t.TempDir()
	output := filepath.Join(base, "output")
	victim := filepath.Join(base, "victim")
	for _, dir := range []string{output, victim} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{".transient": "", "sentinel": "keep"} {
		if err := os.WriteFile(filepath.Join(victim, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(victim, filepath.Join(output, "demo")); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(base, "package.yaml")
	content := "apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\n" +
		"modules:\n- name: main\n  source:\n    local:\n      path: ./chart\n"
	if err := os.WriteFile(manifest, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	err := Dump(manifest, filepath.Join(base, "work"), false, false, false, output)
	data, readErr := os.ReadFile(filepath.Join(victim, "sentinel"))
	if readErr != nil || string(data) != "keep" {
		t.Fatal("outside sentinel changed")
	}
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("package path was not refused: %v", err)
	}
}

func TestDumpSanitizesURLCredentialsAndResolvesEmptyWorkDir(t *testing.T) {
	base := t.TempDir()
	tmpRoot := filepath.Join(base, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "")
	t.Setenv("TMPDIR", tmpRoot)

	manifest := filepath.Join(base, "package.yaml")
	content := `apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: gitpass
    source:
      git:
        url: https://alice:git-secret-pass@git.example.com/org/repo.git
        branch: main
        path: chart
  - name: gitpat
    source:
      git:
        url: https://ghp_secretPatToken99@github.com/org/repo.git
        branch: main
        path: chart
  - name: helmrepo
    source:
      helmRepository:
        url: https://bob:helm-secret-pass@charts.example.com/repo
        chart: demo
        version: 1.0.0
`
	if err := os.WriteFile(manifest, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(base, "output")
	if err := Dump(manifest, "", false, false, false, output); err != nil {
		t.Fatalf("Dump with empty workDir failed: %v", err)
	}
	for _, dumped := range []string{"original.yaml", "groomed.yaml"} {
		data, err := os.ReadFile(filepath.Join(output, "demo", dumped))
		if err != nil {
			t.Fatalf("read %s: %v", dumped, err)
		}
		text := string(data)
		for _, secret := range []string{"alice", "git-secret-pass", "ghp_secretPatToken99", "bob", "helm-secret-pass"} {
			if strings.Contains(text, secret) {
				t.Fatalf("%s leaked embedded URL credential %q:\n%s", dumped, secret, text)
			}
		}
		for _, clean := range []string{
			"https://git.example.com/org/repo.git",
			"https://github.com/org/repo.git",
			"https://charts.example.com/repo",
		} {
			if !strings.Contains(text, clean) {
				t.Fatalf("%s lost sanitized URL %q:\n%s", dumped, clean, text)
			}
		}
	}

	// Verify pre-groomed archive output path also strips embedded credentials from groomed-oci.yaml.
	type moduleSource struct {
		HelmRepository *struct {
			Url     string `json:"url"`
			Chart   string `yaml:"chart" json:"chart"`
			Version string `json:"version,omitempty"`
		} `json:"helmRepository,omitempty"`
		Oci *struct {
			Repository string `json:"repository"`
			Tag        string `json:"tag"`
			Insecure   bool   `json:"insecure"`
		} `json:"oci,omitempty"`
		Git *struct {
			Url               string   `json:"url"`
			Branch            string   `json:"branch,omitempty"`
			Tag               string   `json:"tag,omitempty"`
			Path              string   `json:"path"`
			ExtraFilePrefixes []string `json:"extraFilePrefixes,omitempty"`
		} `json:"git,omitempty"`
		Local *struct {
			Path string `json:"path"`
		} `json:"local,omitempty"`
	}
	makeHelmModule := func(rawURL string) []*kubopackage.Module {
		return []*kubopackage.Module{{
			Name: "m",
			Type: "HelmChart",
			Source: moduleSource{
				HelmRepository: &struct {
					Url     string `json:"url"`
					Chart   string `yaml:"chart" json:"chart"`
					Version string `json:"version,omitempty"`
				}{Url: rawURL, Chart: "demo", Version: "1.0.0"},
			},
		}}
	}
	legacyOrig := &kubopackage.Package{
		ApiVersion: "v1alpha1",
		Name:       "legacy",
		Tag:        "0.1.0",
		Modules:    makeHelmModule("https://orig:orig-secret@charts.example.com/repo"),
	}
	legacyGroomed := &kubopackage.Package{
		ApiVersion: "v1alpha1",
		Name:       "legacy",
		Tag:        "0.1.0",
		Modules:    makeHelmModule("https://carol:legacy-helm-secret@charts.example.com/repo"),
	}
	legacyOut := filepath.Join(base, "legacy-out")
	if err := dumpPackageOutput(legacyOrig, legacyGroomed, nil, misc.RootedDir{}, legacyOut, false); err != nil {
		t.Fatalf("dumpPackageOutput failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(legacyOut, "legacy", "groomed-oci.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "legacy-helm-secret") || strings.Contains(string(data), "carol") {
		t.Fatalf("groomed-oci.yaml leaked URL credentials:\n%s", data)
	}
	if !strings.Contains(string(data), "https://charts.example.com/repo") {
		t.Fatalf("groomed-oci.yaml lost clean URL:\n%s", data)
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
