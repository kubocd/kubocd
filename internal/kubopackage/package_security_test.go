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
package kubopackage

import (
	"errors"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

func renderModel(t *testing.T, release *kv1alpha1.Release) map[string]interface{} {
	t.Helper()
	relMap, err := misc.ObjectToMap(release)
	if err != nil {
		t.Fatalf("failed to convert release to map: %v", err)
	}
	return map[string]interface{}{
		"Release": relMap,
	}
}

func groomedPackage(t *testing.T, manifest string) *Package {
	t.Helper()
	pck := &Package{}
	if err := yaml.Unmarshal([]byte(manifest), pck); err != nil {
		t.Fatalf("invalid test manifest: %v", err)
	}
	if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err != nil {
		t.Fatalf("groom failed: %v", err)
	}
	return pck
}

func TestNilElementsInModulesOutputsAndInputsAreRejectedWithoutPanic(t *testing.T) {
	t.Run("null module entry", func(t *testing.T) {
		err := groomManifest(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - null
`)
		if err == nil || !strings.Contains(err.Error(), "module[0]") {
			t.Fatalf("expected error for null module, got %v", err)
		}
	})

	t.Run("null output entry", func(t *testing.T) {
		pck := groomedPackage(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
outputs: |
  - null
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`)
		release := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo"},
			Spec:       kv1alpha1.ReleaseSpec{TargetNamespace: "tenant-a"},
		}
		_, err := pck.Render(renderModel(t, release), release)
		if err == nil || !strings.Contains(err.Error(), "output[0]") {
			t.Fatalf("expected error for null output, got %v", err)
		}
	})

	t.Run("null input entry", func(t *testing.T) {
		pck := groomedPackage(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
inputs: |
  - null
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`)
		release := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo"},
		}
		_, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace)
		if err == nil || !strings.Contains(err.Error(), "input[0]") {
			t.Fatalf("expected error for null input, got %v", err)
		}
	})
}

func TestPackageRenderRejectsMultiNamespaceModulesAndPreservesReleaseTargetNamespace(t *testing.T) {
	t.Run("rejects module overriding targetNamespace away from release namespace", func(t *testing.T) {
		pck := groomedPackage(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: main
    targetNamespace: kube-system
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`)
		release := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo"},
		}
		_, err := pck.Render(renderModel(t, release), release)
		if !errors.Is(err, ErrNamespaceBoundary) {
			t.Fatalf("expected ErrNamespaceBoundary, got %v", err)
		}
	})

	t.Run("rejects module overriding targetNamespace away from explicit Release.spec.targetNamespace", func(t *testing.T) {
		pck := groomedPackage(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: a
    targetNamespace: target-a
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
  - name: b
    targetNamespace: target-b
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`)
		release := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo"},
			Spec:       kv1alpha1.ReleaseSpec{TargetNamespace: "target-a"},
		}
		_, err := pck.Render(renderModel(t, release), release)
		if !errors.Is(err, ErrNamespaceBoundary) {
			t.Fatalf("expected ErrNamespaceBoundary, got %v", err)
		}
	})

	t.Run("passes through Release.spec.targetNamespace when all modules match it", func(t *testing.T) {
		pck := groomedPackage(t, `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: default-target
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
  - name: matching-target
    targetNamespace: external-ns
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`)
		release := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo"},
			Spec:       kv1alpha1.ReleaseSpec{TargetNamespace: "external-ns"},
		}
		rendered, err := pck.Render(renderModel(t, release), release)
		if err != nil {
			t.Fatalf("expected pass-through single-namespace render to succeed, got %v", err)
		}
		for _, mod := range []string{"default-target", "matching-target"} {
			if got := rendered.ModuleRenderedByName[mod].TargetNamespace; got != "external-ns" {
				t.Errorf("module %q targetNamespace = %q, want external-ns", mod, got)
			}
		}
	})
}

func TestRenderInputsNamespaceBoundariesAndConnectionRefFormat(t *testing.T) {
	release := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo"},
	}

	makePkg := func(inputsYAML string) *Package {
		manifest := "apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\ninputs: |\n" + inputsYAML +
			"\nmodules:\n  - name: main\n    source:\n      helmRepository:\n        url: https://example.com/charts\n        chart: demo\n        version: 1.0.0\n"
		return groomedPackage(t, manifest)
	}

	t.Run("structured cross-namespace connectionRef is accepted", func(t *testing.T) {
		pck := makePkg("  - contract: db\n    alias: db\n    connectionRef:\n      namespace: platform\n      name: shared-pg")
		inputs, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace)
		if err != nil {
			t.Fatalf("structured connectionRef rejected: %v", err)
		}
		if len(inputs) != 1 || inputs[0].ConnectionRef.Namespace != "platform" || inputs[0].ConnectionRef.Name != "shared-pg" {
			t.Fatalf("unexpected rendered input: %+v", inputs)
		}
	})

	t.Run("unqualified connectionRef defaults to release namespace", func(t *testing.T) {
		pck := makePkg("  - contract: db\n    alias: db\n    connectionRef:\n      name: local-pg")
		inputs, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace)
		if err != nil {
			t.Fatalf("local connectionRef rejected: %v", err)
		}
		if len(inputs) != 1 || inputs[0].ConnectionRef.Namespace != "tenant-a" || inputs[0].ConnectionRef.Name != "local-pg" {
			t.Fatalf("unexpected rendered input: %+v", inputs)
		}
	})

	t.Run("slash in connectionRef.name is rejected", func(t *testing.T) {
		pck := makePkg("  - contract: db\n    alias: db\n    connectionRef:\n      name: platform/shared-pg")
		if _, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace); err == nil {
			t.Fatal("expected slash in connectionRef.name to be rejected")
		}
	})

	t.Run("invalid connectionRef namespace is rejected", func(t *testing.T) {
		pck := makePkg("  - contract: db\n    alias: db\n    connectionRef:\n      namespace: BAD_NS\n      name: shared-pg")
		if _, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace); err == nil {
			t.Fatal("expected invalid connectionRef.namespace to be rejected")
		}
	})

	t.Run("ClusterConnection kind is rejected", func(t *testing.T) {
		pck := makePkg("  - contract: db\n    alias: db\n    kind: ClusterConnection\n    connectionRef:\n      name: pg")
		if _, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace); err == nil {
			t.Fatal("expected ClusterConnection kind to be rejected")
		}
	})

	t.Run("cross-namespace releaseRef is rejected with ErrNamespaceBoundary", func(t *testing.T) {
		pck := makePkg("  - contract: db\n    alias: db\n    releaseRef:\n      namespace: tenant-b\n      name: pg")
		_, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace)
		if !errors.Is(err, ErrNamespaceBoundary) {
			t.Fatalf("expected ErrNamespaceBoundary for cross-namespace releaseRef, got %v", err)
		}
	})

	t.Run("cross-namespace contract discovery is rejected with ErrNamespaceBoundary", func(t *testing.T) {
		for _, snippet := range []string{
			"  - contract: db\n    alias: db\n    connectionRef:\n      namespace: tenant-b",
			"  - contract: db\n    alias: db\n    releaseRef:\n      namespace: tenant-b",
		} {
			pck := makePkg(snippet)
			_, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace)
			if !errors.Is(err, ErrNamespaceBoundary) {
				t.Fatalf("expected ErrNamespaceBoundary for cross-namespace contract discovery, got %v", err)
			}
		}
	})

	t.Run("same-namespace releaseRef and contract discovery succeed", func(t *testing.T) {
		pck := makePkg("  - contract: db\n    alias: fromRel\n    releaseRef:\n      namespace: tenant-a\n      name: pg\n  - contract: db\n    alias: byContract")
		inputs, err := pck.RenderInputs(map[string]interface{}{}, release.Namespace)
		if err != nil {
			t.Fatalf("same-namespace inputs rejected: %v", err)
		}
		if len(inputs) != 2 || inputs[0].ReleaseRef.Namespace != "tenant-a" || inputs[1].GetContractLookupNamespace() != "tenant-a" {
			t.Fatalf("unexpected rendered inputs: %+v", inputs)
		}
	})
}

func TestPackageGroomEnforcesTemplateHeaderAndExpansionCaps(t *testing.T) {
	newMinimal := func() *Package {
		pck := &Package{}
		const raw = "apiVersion: v1alpha1\nname: demo\ntag: 0.1.0\nmodules:\n  - name: main\n    source:\n      helmRepository:\n        url: https://example.com/charts\n        chart: demo\n        version: 1.0.0\n"
		if err := yaml.Unmarshal([]byte(raw), pck); err != nil {
			t.Fatal(err)
		}
		return pck
	}

	t.Run("oversized templateHeader is rejected", func(t *testing.T) {
		pck := newMinimal()
		pck.TemplateHeader = strings.Repeat(" ", MaxTemplateHeaderBytes+1)
		if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err == nil ||
			!strings.Contains(err.Error(), "templateHeader") {
			t.Fatalf("expected oversized templateHeader rejection, got %v", err)
		}
	})

	t.Run("excessive usage entries are rejected", func(t *testing.T) {
		pck := newMinimal()
		pck.Usage = make(map[string]KcdTemplateString, MaxPackageUsageEntries+1)
		for i := range MaxPackageUsageEntries + 1 {
			pck.Usage[strings.Repeat("k", 1)+string(rune('a'+(i%26)))+strings.Repeat("x", i/26)] = "ok"
		}
		if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err == nil ||
			!strings.Contains(err.Error(), "usage") {
			t.Fatalf("expected excessive usage count rejection, got %v", err)
		}
	})

	t.Run("cumulative parsed template expansion is capped and accounted in CacheWeight", func(t *testing.T) {
		pck := newMinimal()
		pck.TemplateHeader = "{{- $x := \"" + strings.Repeat("a", 60<<10) + "\" -}}"
		pck.Usage = make(map[string]KcdTemplateString, 64)
		for i := range 64 {
			pck.Usage["u"+strings.Repeat("a", i/26)+string(rune('a'+(i%26)))] = "{{ $x }}"
		}
		// 64 usage + 7 package + 9 module templates = 80 * 60 KiB > 4 MiB cap
		if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err == nil ||
			!strings.Contains(err.Error(), "cumulative parsed size") {
			t.Fatalf("expected cumulative parsed size rejection, got %v", err)
		}

		bounded := newMinimal()
		bounded.TemplateHeader = "{{- $x := \"" + strings.Repeat("a", 16<<10) + "\" -}}"
		container := &PckContainer{}
		if err := container.SetPackage(bounded, &Status{}, "0.1.0@sha256:0123456789abcdef", nil, tmpl.PackageFunctions(false)); err != nil {
			t.Fatalf("valid bounded package rejected: %v", err)
		}
		if got := container.CacheWeight(1024); got <= 16<<10 {
			t.Fatalf("expected CacheWeight to account expanded templateHeader ASTs, got %d", got)
		}
	})

	t.Run("cumulative AST nodes are capped and headerless AST weight is accounted in CacheWeight", func(t *testing.T) {
		pck := newMinimal()
		// 12,000 {{.}} actions (~60 KiB header) = ~36,000 AST nodes per template;
		// 4 usage templates + package templates exceed MaxPackageASTNodes (100,000) well before 4 MiB source bytes.
		pck.TemplateHeader = strings.Repeat("{{.}}", 12000)
		pck.Usage = map[string]KcdTemplateString{"a": "1", "b": "2", "c": "3", "d": "4"}
		if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err == nil ||
			!strings.Contains(err.Error(), "AST node limit") {
			t.Fatalf("expected cumulative AST node limit rejection, got %v", err)
		}

		headerless := newMinimal()
		headerless.Description = KcdTemplateString(strings.Repeat("{{.}}", 2000))
		container := &PckContainer{}
		if err := container.SetPackage(headerless, &Status{}, "0.1.0@sha256:0123456789abcdef", nil, tmpl.PackageFunctions(false)); err != nil {
			t.Fatalf("valid headerless package rejected: %v", err)
		}
		if got := container.CacheWeight(10000); got < 10000+2000*3*256 {
			t.Fatalf("expected headerless CacheWeight to account AST nodes, got %d", got)
		}
	})

	t.Run("empty map schema.parameters compiles closed noParamSchema instead of nil wildcard", func(t *testing.T) {
		pck := newMinimal()
		pck.Schema = &PackageSchema{Parameters: map[string]interface{}{}}
		if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err != nil {
			t.Fatalf("Groom failed on empty parameters schema map: %v", err)
		}
		if pck.paramSchema == nil {
			t.Fatal("expected non-nil paramSchema when schema.parameters is {}")
		}
		if res, err := pck.paramSchema.Validate(map[string]interface{}{}); err != nil || !res.Valid() {
			t.Fatalf("empty parameters map rejected by empty schema.parameters: res=%v err=%v", res, err)
		}
		if res, err := pck.paramSchema.Validate(map[string]interface{}{"undeclared": "val"}); err != nil || res.Valid() {
			t.Fatalf("expected undeclared parameter to fail validation when schema.parameters is {}, got res=%v err=%v", res, err)
		}
	})

	t.Run("duplicate rendered provisioners error withholds rendered name and contract values", func(t *testing.T) {
		pck := newMinimal()
		pck.Provisioners = `
- name: "{{ .Parameters.secret }}"
  contract: "{{ .Parameters.secret }}"
- name: "{{ .Parameters.secret }}"
  contract: "{{ .Parameters.secret }}"
`
		if err := pck.Groom(nil, tmpl.PackageFunctions(false)); err != nil {
			t.Fatal(err)
		}
		_, err := pck.Render(map[string]interface{}{
			"Parameters": map[string]interface{}{"secret": "SUPER_SECRET_PROVISIONER_VAL"},
		}, &kv1alpha1.Release{})
		if err == nil || strings.Contains(err.Error(), "SUPER_SECRET_PROVISIONER_VAL") {
			t.Fatalf("duplicate provisioner error leaked rendered secret or succeeded: %v", err)
		}
	})
}
