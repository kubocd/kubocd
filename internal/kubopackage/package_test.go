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

package kubopackage

import (
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/tmpl"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

func groomManifest(t *testing.T, manifest string) error {
	t.Helper()
	pck := &Package{}
	if err := yaml.Unmarshal([]byte(manifest), pck); err != nil {
		t.Fatalf("invalid test manifest: %v", err)
	}
	return pck.Groom(nil, tmpl.PackageFunctions(false))
}

func TestOutputsParseErrorNamesTheField(t *testing.T) {
	err := groomManifest(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
outputs: "{{ if }}"
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`)
	if err == nil || !strings.Contains(err.Error(), "'outputs'") {
		t.Fatalf("expected an error naming 'outputs', got %v", err)
	}
}

func TestExcludedFunctionInPackageIsRejected(t *testing.T) {
	err := groomManifest(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
    values: |
      ca: {{ readFile "/etc/ssl/ca.crt" }}
`)
	if err == nil {
		t.Fatal("grooming should fail")
	}
	for _, want := range []string{"module 'main'", "'values'", `function "readFile" not defined`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err.Error(), want)
		}
	}
}

func TestPackageCallingResolveDNSIsAccepted(t *testing.T) {
	err := groomManifest(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
    values: |
      ip: {{ resolveDNS .Parameters.host }}
`)
	if err != nil {
		t.Fatalf("a package calling resolveDNS should groom: %v", err)
	}
}

func TestParseErrorInABlockHeaderNamesBothPlaces(t *testing.T) {
	err := groomManifest(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
templateHeader: |-
  {{- $host := .Context.host }}
  {{- $now := now }}
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
    values: |
      host: {{ $host }}
`)
	want := `could not parse 'values' template: in templateHeader or on the first line of the template: template: :2: function "now" not defined`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got error %v, want one containing %q", err, want)
	}
}

func TestAModuleTypeOtherThanHelmChartOrPackageIsRejected(t *testing.T) {
	manifest := `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: main
    type: %s
    source:
      oci:
        repository: registry.example/demo
        tag: 1.0.0
`
	for moduleType, want := range map[string]string{
		"HelmChart": "",
		"Package":   "",
		"Helmchart": "module 'main': 'type' must be HelmChart or Package (is 'Helmchart')",
	} {
		t.Run(moduleType, func(t *testing.T) {
			err := groomManifest(t, fmt.Sprintf(manifest, moduleType))
			if (want == "" && err != nil) || (want != "" && (err == nil || err.Error() != want)) {
				t.Fatalf("got error %v, want %q", err, want)
			}
		})
	}
}

func TestConditionalEmptyRolesAndDependenciesReturnNonNilSlices(t *testing.T) {
	pck := groomedPackage(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
roles: "{{- if false }}\n- x\n{{- end }}"
dependencies: "{{- if false }}\n- y\n{{- end }}"
outputs: "{{- if false }}\n- name: out\n  contract: db\n{{- end }}"
inputs: "{{- if false }}\n- contract: db\n{{- end }}"
provisioners: "{{- if false }}\n- name: prov\n  contract: db\n  namespaces: [tenant-a]\n{{- end }}"
modules:
  - name: main
    dependsOn: "{{- if false }}\n- other\n{{- end }}"
    values: "{{- if false }}\nfoo: bar\n{{- end }}"
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`)
	release := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "cond-ns", Name: "cond-rel"},
	}
	model := renderModel(t, release)
	rendered, err := pck.Render(model, release)
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	if rendered.Roles == nil || len(rendered.Roles) != 0 {
		t.Fatalf("Roles = %#v, want non-nil empty slice", rendered.Roles)
	}
	if rendered.Dependencies == nil || len(rendered.Dependencies) != 0 {
		t.Fatalf("Dependencies = %#v, want non-nil empty slice", rendered.Dependencies)
	}
	if rendered.Outputs == nil || len(rendered.Outputs) != 0 {
		t.Fatalf("Outputs = %#v, want non-nil empty slice", rendered.Outputs)
	}
	if rendered.Provisioners == nil || len(rendered.Provisioners) != 0 {
		t.Fatalf("Provisioners = %#v, want non-nil empty slice", rendered.Provisioners)
	}
	mod := rendered.ModuleRenderedByName["main"]
	if mod.DependsOn == nil || len(mod.DependsOn) != 0 {
		t.Fatalf("module DependsOn = %#v, want non-nil empty slice", mod.DependsOn)
	}
	if mod.Values == nil || len(mod.Values) != 0 {
		t.Fatalf("module Values = %#v, want non-nil empty map", mod.Values)
	}
	inputs, err := pck.RenderInputs(model, release.Namespace)
	if err != nil {
		t.Fatalf("RenderInputs failed: %v", err)
	}
	if inputs == nil || len(inputs) != 0 {
		t.Fatalf("Inputs = %#v, want non-nil empty slice", inputs)
	}
}
