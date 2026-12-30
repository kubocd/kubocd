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
	"kubocd/internal/kubopackage"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// kubocd render fetches the charts of a package whose grooming failed, which
// leaves the type and the source of a module unchecked.
func TestFetchArchivesRejectsAModuleItCannotFetch(t *testing.T) {
	cases := map[string]struct {
		module string
		want   string
	}{
		"Package module": {"type: Package\n    source: {oci: {repository: registry.example/demo, tag: 1.0.0}}",
			"module 'main': the module type 'Package' is not supported"},
		"unknown type": {"type: Helmchart\n    source: {oci: {repository: registry.example/demo, tag: 1.0.0}}",
			"module 'main': the module type 'Helmchart' is not supported"},
		"HelmChart module without a source": {"type: HelmChart", "module 'main': no source is set for its chart"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			pck := &kubopackage.Package{}
			if err := yaml.Unmarshal([]byte("modules:\n  - name: main\n    "+c.module+"\n"), pck); err != nil {
				t.Fatal(err)
			}
			_, _, err := FetchArchives("", pck, t.TempDir(), t.TempDir(), t.TempDir())
			if err == nil || err.Error() != c.want {
				t.Fatalf("got error %v, want %q", err, c.want)
			}
		})
	}
}

func TestFetchArchivesDeduplicatesIdenticalLocalSourceWithDependencies(t *testing.T) {
	const parentChartName = "parent"
	base := t.TempDir()
	// Build a local subchart dependency inside the chart directory so helm dependency update
	// runs under default strict staging and stamps Chart.lock.
	parentDir := filepath.Join(base, "charts-src", parentChartName)
	subDir := filepath.Join(parentDir, "subcharts", "sublib")
	if err := os.MkdirAll(filepath.Join(subDir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	subChart := "apiVersion: v2\nname: sublib\nversion: 0.1.0\n"
	if err := os.WriteFile(filepath.Join(subDir, "Chart.yaml"), []byte(subChart), 0o600); err != nil {
		t.Fatal(err)
	}
	subTpl := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sub\n"
	if err := os.WriteFile(filepath.Join(subDir, "templates", "cm.yaml"), []byte(subTpl), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(parentDir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	parentChart := "apiVersion: v2\nname: parent\nversion: 1.0.0\n" +
		"dependencies:\n  - name: sublib\n    version: 0.1.0\n    repository: file://./subcharts/sublib\n"
	if err := os.WriteFile(filepath.Join(parentDir, "Chart.yaml"), []byte(parentChart), 0o600); err != nil {
		t.Fatal(err)
	}
	parentTpl := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: parent\n"
	if err := os.WriteFile(filepath.Join(parentDir, "templates", "cm.yaml"), []byte(parentTpl), 0o600); err != nil {
		t.Fatal(err)
	}

	pck := &kubopackage.Package{}
	if err := yaml.Unmarshal([]byte(`
modules:
  - name: mod-a
    type: HelmChart
    source:
      local:
        path: charts-src/parent
  - name: mod-b
    type: HelmChart
    source:
      local:
        path: ./charts-src/parent
`), pck); err != nil {
		t.Fatal(err)
	}
	archives, status, err := FetchArchives("", pck, t.TempDir(), t.TempDir(), base)
	if err != nil {
		t.Fatalf("FetchArchives failed on identical local chart with dependencies used by two modules: %v", err)
	}
	if len(archives) != 1 || archives[0].Name != "parent-1.0.0.tgz" {
		t.Fatalf("archives = %+v, want single deduplicated parent-1.0.0.tgz", archives)
	}
	if status.ChartByModule["mod-a"] != status.ChartByModule["mod-b"] ||
		status.ChartByModule["mod-a"].Name != parentChartName {
		t.Fatalf("unexpected status.ChartByModule: %+v", status.ChartByModule)
	}

	// Negative case: two DIFFERENT local directories claiming the same chart name/version
	// with different contents must still fail closed with a conflict error.
	dirA := filepath.Join(base, "dup-a")
	dirB := filepath.Join(base, "dup-b")
	dupChart := "apiVersion: v2\nname: dup\nversion: 1.0.0\n"
	for _, d := range []struct {
		dir string
		val string
	}{
		{dirA, "one"},
		{dirB, "two"},
	} {
		if err := os.MkdirAll(filepath.Join(d.dir, "templates"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d.dir, "Chart.yaml"), []byte(dupChart), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d.dir, "templates", "cm.yaml"), []byte("data: "+d.val+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	conflictPkg := &kubopackage.Package{}
	conflictYAML := `
modules:
  - name: m1
    type: HelmChart
    source:
      local:
        path: dup-a
  - name: m2
    type: HelmChart
    source:
      local:
        path: dup-b
`
	if err := yaml.Unmarshal([]byte(conflictYAML), conflictPkg); err != nil {
		t.Fatal(err)
	}
	_, _, err = FetchArchives("", conflictPkg, t.TempDir(), t.TempDir(), base)
	if err == nil || !strings.Contains(err.Error(), "conflicts with a different chart archive") {
		t.Fatalf("expected chart archive conflict error for distinct local dirs, got %v", err)
	}
}
