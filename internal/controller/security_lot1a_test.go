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
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"kubocd/internal/kubopackage"
	"kubocd/internal/rolestore"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// TestFluxHelmReleaseSpecChartAndSourceFieldsAreClassified walks the Flux HelmReleaseSpec
// type graph so a future Flux upgrade cannot introduce an unchecked chart or source selector
// field silently.
func TestFluxHelmReleaseSpecChartAndSourceFieldsAreClassified(t *testing.T) {
	const (
		fluxPkg      = "github.com/fluxcd/helm-controller/api/v2"
		fluxMetaPkg  = "github.com/fluxcd/pkg/apis/meta"
		kustomizePkg = "github.com/fluxcd/pkg/apis/kustomize"
	)
	// Every exported struct field reachable from fluxv2.HelmReleaseSpec whose name or JSON
	// tag contains "chart", "source", "namespace", or (on HelmChartTemplateSpec) "version"
	// must be classified here using package-qualified type names.
	classified := map[string]string{
		fluxPkg + ".HelmReleaseSpec.Chart":                   "locked by validateHelmReleaseBoundary (must be non-nil)",
		fluxPkg + ".HelmReleaseSpec.ChartRef":                "locked by validateHelmReleaseBoundary (must be nil)",
		fluxPkg + ".HelmReleaseSpec.TargetNamespace":         "locked by validateHelmReleaseBoundary (must match effective Release targetNamespace)",
		fluxPkg + ".HelmReleaseSpec.StorageNamespace":        "pass-through to Flux (--default-service-account RBAC)",
		fluxPkg + ".HelmChartTemplateSpec.Chart":             "locked by validateHelmReleaseBoundary (must match chartRef.Name)",
		fluxPkg + ".HelmChartTemplateSpec.Version":           "locked by validateHelmReleaseBoundary (must match chartRef.Version)",
		fluxPkg + ".HelmChartTemplateSpec.SourceRef":         "locked by validateHelmReleaseBoundary (kind/name/namespace/apiVersion)",
		fluxPkg + ".Upgrade.ChartNameChangeStrategy":         "non-source Helm upgrade strategy (Reinstall or InPlaceUpdate)",
		fluxPkg + ".CrossNamespaceObjectReference.Namespace": "locked by validateHelmReleaseBoundary (must be empty or release.Namespace)",
		fluxPkg + ".CrossNamespaceSourceReference.Namespace": "inside ChartRef which is locked to nil",
		fluxMetaPkg + ".DependencyReference.Namespace":       "locked to empty or release.Namespace when executionIdentity is set (pass-through in open mode)",
		fluxPkg + ".Install.CreateNamespace":                 "pass-through Helm install option (enforced by Flux SA RBAC)",
		kustomizePkg + ".Selector.Namespace":                 "Kustomize postRenderer patch target selector on rendered manifests",
	}

	seenTypes := map[reflect.Type]bool{}
	found := map[string]bool{}
	var walk func(typ reflect.Type)
	walk = func(typ reflect.Type) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array || typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || seenTypes[typ] {
			return
		}
		seenTypes[typ] = true
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			tagName, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			lowerName := strings.ToLower(f.Name)
			lowerTag := strings.ToLower(tagName)
			isChartVersion := typ == reflect.TypeOf(fluxv2.HelmChartTemplateSpec{}) &&
				(strings.Contains(lowerName, "version") || strings.Contains(lowerTag, "version"))
			if isChartVersion ||
				strings.Contains(lowerName, "chart") || strings.Contains(lowerName, "source") ||
				strings.Contains(lowerName, "namespace") ||
				strings.Contains(lowerTag, "chart") || strings.Contains(lowerTag, "source") ||
				strings.Contains(lowerTag, "namespace") {
				key := typ.PkgPath() + "." + typ.Name() + "." + f.Name
				found[key] = true
				if _, ok := classified[key]; !ok {
					t.Errorf("unclassified chart/source/namespace/version field %q (json:%q) in Flux HelmReleaseSpec graph", key, tagName)
				}
			}
			walk(f.Type)
		}
	}

	walk(reflect.TypeOf(fluxv2.HelmReleaseSpec{}))

	for key := range classified {
		if !found[key] {
			t.Errorf("stale unused entry %q in classified map (removed or renamed in Flux)", key)
		}
	}
	for _, required := range []string{
		fluxPkg + ".HelmReleaseSpec.Chart",
		fluxPkg + ".HelmReleaseSpec.ChartRef",
		fluxPkg + ".HelmReleaseSpec.TargetNamespace",
		fluxPkg + ".HelmChartTemplateSpec.Chart",
		fluxPkg + ".HelmChartTemplateSpec.Version",
		fluxPkg + ".HelmChartTemplateSpec.SourceRef",
	} {
		if !found[required] {
			t.Errorf("expected field %q was not discovered in Flux HelmReleaseSpec", required)
		}
	}
}

// TestFluxExecutionIdentityAndAuthFieldsAreClassified walks both Flux HelmReleaseSpec
// and OCIRepositorySpec type graphs so a future Flux upgrade cannot introduce an
// unclassified ServiceAccount, kubeConfig, provider, secret, impersonation, auth,
// credential, or verification field silently.
func TestFluxExecutionIdentityAndAuthFieldsAreClassified(t *testing.T) {
	const (
		fluxHelmPkg   = "github.com/fluxcd/helm-controller/api/v2"
		fluxMetaPkg   = "github.com/fluxcd/pkg/apis/meta"
		fluxSourcePkg = "github.com/fluxcd/source-controller/api/v1"
	)
	keywords := []string{
		"serviceaccount",
		"kubeconfig",
		"provider",
		"secret",
		"impersonat",
		"auth",
		"cred",
		"verify",
	}
	classified := map[string]string{
		// HelmReleaseSpec identity and credential fields
		fluxHelmPkg + ".HelmReleaseSpec.ServiceAccountName":      "locked and stamped to executionIdentity when executionIdentity is set (pass-through in open mode)",
		fluxHelmPkg + ".HelmReleaseSpec.KubeConfig":              "forbidden (must be nil) when executionIdentity is set (pass-through in open mode)",
		fluxMetaPkg + ".KubeConfigReference.SecretRef":           "inside HelmReleaseSpec.KubeConfig which is forbidden when executionIdentity is set",
		fluxHelmPkg + ".HelmChartTemplateSpec.Verify":            "chart verification setting on companion HelmRepository chart",
		fluxHelmPkg + ".HelmChartTemplateVerification.Provider":  "chart signature verification provider (cosign or notation)",
		fluxHelmPkg + ".HelmChartTemplateVerification.SecretRef": "same-namespace Secret holding public keys for chart verification",
		// OCIRepositorySpec identity and credential fields
		fluxSourcePkg + ".OCIRepositorySpec.Provider":                     "restricted to empty or generic without matching packageRedirect when executionIdentity is set",
		fluxSourcePkg + ".OCIRepositorySpec.SecretRef":                    "same-namespace pull Secret reference (open under generic or empty provider)",
		fluxSourcePkg + ".OCIRepositorySpec.Verify":                       "OCI signature verification configuration",
		fluxSourcePkg + ".OCIRepositorySpec.ServiceAccountName":           "same-namespace ServiceAccount for imagePullSecrets under generic provider",
		fluxSourcePkg + ".OCIRepositorySpec.CertSecretRef":                "same-namespace TLS client/CA certificate Secret reference",
		fluxSourcePkg + ".OCIRepositorySpec.ProxySecretRef":               "same-namespace HTTP/HTTPS proxy Secret reference",
		fluxSourcePkg + ".OCIRepositoryVerification.Provider":             "OCI signature verification provider (cosign or notation)",
		fluxSourcePkg + ".OCIRepositoryVerification.SecretRef":            "same-namespace Secret holding public keys for OCI verification",
		fluxSourcePkg + ".OCIRepositoryVerification.TrustedRootSecretRef": "same-namespace Secret holding Sigstore trusted_root.json",
	}

	seenTypes := map[reflect.Type]bool{}
	found := map[string]bool{}
	matchesKeyword := func(s string) bool {
		lower := strings.ToLower(s)
		for _, kw := range keywords {
			if strings.Contains(lower, kw) {
				return true
			}
		}
		return false
	}
	var walk func(typ reflect.Type)
	walk = func(typ reflect.Type) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array || typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || seenTypes[typ] {
			return
		}
		seenTypes[typ] = true
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			tagName, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if matchesKeyword(f.Name) || matchesKeyword(tagName) {
				key := typ.PkgPath() + "." + typ.Name() + "." + f.Name
				found[key] = true
				if _, ok := classified[key]; !ok {
					t.Errorf("unclassified execution identity or credential field %q (json:%q) in Flux spec graph", key, tagName)
				}
			}
			walk(f.Type)
		}
	}

	walk(reflect.TypeOf(fluxv2.HelmReleaseSpec{}))
	walk(reflect.TypeOf(sourcev1.OCIRepositorySpec{}))

	for key := range classified {
		if !found[key] {
			t.Errorf("stale unused entry %q in classified map (removed or renamed in Flux)", key)
		}
	}
	for _, required := range []string{
		fluxHelmPkg + ".HelmReleaseSpec.ServiceAccountName",
		fluxHelmPkg + ".HelmReleaseSpec.KubeConfig",
		fluxSourcePkg + ".OCIRepositorySpec.Provider",
		fluxSourcePkg + ".OCIRepositorySpec.ServiceAccountName",
		fluxSourcePkg + ".OCIRepositorySpec.SecretRef",
	} {
		if !found[required] {
			t.Errorf("expected field %q was not discovered in Flux spec graph", required)
		}
	}
}

func TestPopulateHelmReleaseLocksChartSourceAndAllowsPassThrough(t *testing.T) {
	baseInputs := func(specPatch map[string]interface{}, releaseTargetNS string) (*fluxv2.HelmRelease, *kv1alpha1.Release, *kubopackage.PckContainer, *kubopackage.Rendered, *kubopackage.Module) {
		hr := &fluxv2.HelmRelease{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo-main"},
		}
		release := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo"},
			Spec: kv1alpha1.ReleaseSpec{
				TargetNamespace: releaseTargetNS,
				Package: kv1alpha1.PackageSourceSpec{
					Interval: kv1alpha1.NewDuration(5 * time.Minute),
				},
			},
		}
		mod := &kubopackage.Module{Name: "main"}
		pckContainer := &kubopackage.PckContainer{
			Status: &kubopackage.Status{
				ChartByModule: map[string]kubopackage.ChartRef{
					"main": {Name: "demo-chart", Version: "1.2.3"},
				},
			},
		}
		rendered := &kubopackage.Rendered{
			ModuleRenderedByName: map[string]*kubopackage.ModuleRendered{
				"main": {
					Enabled:         true,
					TargetNamespace: releaseTargetNS,
					Timeout:         metav1.Duration{Duration: 5 * time.Minute},
					Interval:        metav1.Duration{Duration: 5 * time.Minute},
					SpecPatch:       specPatch,
				},
			},
		}
		return hr, release, pckContainer, rendered, mod
	}

	store := configstore.New()

	t.Run("pass-through preserves Release targetNamespace and Flux deployment fields", func(t *testing.T) {
		specPatch := map[string]interface{}{
			"storageNamespace":   "external-storage",
			"serviceAccountName": "tenant-deployer",
			"dependsOn": []interface{}{
				map[string]interface{}{"name": "other-hr", "namespace": "shared-ns"},
			},
			"kubeConfig": map[string]interface{}{
				"secretRef": map[string]interface{}{"name": "remote-kubeconfig"},
			},
			"valuesFrom": []interface{}{
				map[string]interface{}{"kind": "ConfigMap", "name": "extra-values"},
			},
		}
		hr, release, pck, rendered, mod := baseInputs(specPatch, "external-target")
		if err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, ""); err != nil {
			t.Fatalf("pass-through PopulateHelmRelease failed: %v", err)
		}
		if hr.Spec.TargetNamespace != "external-target" {
			t.Errorf("targetNamespace = %q, want external-target", hr.Spec.TargetNamespace)
		}
		if hr.Spec.StorageNamespace != "external-storage" {
			t.Errorf("storageNamespace = %q, want external-storage", hr.Spec.StorageNamespace)
		}
		if hr.Spec.ServiceAccountName != "tenant-deployer" {
			t.Errorf("serviceAccountName = %q, want tenant-deployer", hr.Spec.ServiceAccountName)
		}
		if len(hr.Spec.DependsOn) != 1 || hr.Spec.DependsOn[0].Namespace != "shared-ns" {
			t.Errorf("dependsOn = %+v, want shared-ns/other-hr", hr.Spec.DependsOn)
		}
		if hr.Spec.KubeConfig == nil || hr.Spec.KubeConfig.SecretRef == nil || hr.Spec.KubeConfig.SecretRef.Name != "remote-kubeconfig" {
			t.Errorf("kubeConfig = %+v, want remote-kubeconfig", hr.Spec.KubeConfig)
		}
		if len(hr.Spec.ValuesFrom) != 1 || hr.Spec.ValuesFrom[0].Name != "extra-values" {
			t.Errorf("valuesFrom = %+v, want extra-values", hr.Spec.ValuesFrom)
		}
		if hr.Spec.ChartRef != nil || hr.Spec.Chart == nil || hr.Spec.Chart.Spec.SourceRef.Name != "kcd-demo" {
			t.Errorf("chart source was not preserved: %+v", hr.Spec)
		}
	})

	blockedPatches := map[string]map[string]interface{}{
		"chartRef injection": {
			"chartRef": map[string]interface{}{
				"kind":      "OCIRepository",
				"name":      "evil-oci",
				"namespace": "platform",
			},
		},
		"null chart": {
			"chart": nil,
		},
		"wrong sourceRef kind": {
			"chart": map[string]interface{}{
				"spec": map[string]interface{}{
					"sourceRef": map[string]interface{}{"kind": "GitRepository"},
				},
			},
		},
		"wrong sourceRef name": {
			"chart": map[string]interface{}{
				"spec": map[string]interface{}{
					"sourceRef": map[string]interface{}{"name": "other-repo"},
				},
			},
		},
		"cross-namespace sourceRef": {
			"chart": map[string]interface{}{
				"spec": map[string]interface{}{
					"sourceRef": map[string]interface{}{"namespace": "tenant-b"},
				},
			},
		},
		"wrong sourceRef apiVersion": {
			"chart": map[string]interface{}{
				"spec": map[string]interface{}{
					"sourceRef": map[string]interface{}{"apiVersion": "evil.example.io/v1"},
				},
			},
		},
		"altered chart name": {
			"chart": map[string]interface{}{
				"spec": map[string]interface{}{"chart": "backdoor-chart"},
			},
		},
		"altered chart version": {
			"chart": map[string]interface{}{
				"spec": map[string]interface{}{"version": "9.9.9"},
			},
		},
		"targetNamespace hijack via specPatch": {
			"targetNamespace": "kube-system",
		},
		"case-insensitive targetnamespace hijack via specPatch": {
			"targetnamespace": "kube-system",
		},
		"case-insensitive TargetNamespace with null targetNamespace hijack via specPatch": {
			"TargetNamespace": "kube-system",
			"targetNamespace": nil,
		},
		"case-variant ChartRef injection": {
			"ChartRef": map[string]interface{}{
				"kind": "OCIRepository",
				"name": "evil-oci",
			},
		},
		"case-variant chartref injection": {
			"chartref": map[string]interface{}{
				"kind": "OCIRepository",
				"name": "evil-oci",
			},
		},
		"case-variant CHART null alongside chart null": {
			"CHART": nil,
			"chart": nil,
		},
		"case-variant Chart overriding sourceRef with chart null": {
			"chart": nil,
			"Chart": map[string]interface{}{
				"spec": map[string]interface{}{
					"chart":   "demo-chart",
					"version": "1.2.3",
					"sourceRef": map[string]interface{}{
						"kind":      "HelmRepository",
						"name":      "evil-repo",
						"namespace": "tenant-a",
					},
				},
			},
		},
	}

	for name, patch := range blockedPatches {
		t.Run(name, func(t *testing.T) {
			hr, release, pck, rendered, mod := baseInputs(patch, "tenant-a")
			err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, "")
			if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
				t.Fatalf("expected ErrNamespaceBoundary for %s, got %v", name, err)
			}
		})
	}

	t.Run("Config.spec.specPatch cannot hijack chartRef, sourceRef, or targetNamespace", func(t *testing.T) {
		cfgPatches := map[string]string{
			"config chartRef":        `{"chartRef":{"kind":"OCIRepository","name":"evil-oci"}}`,
			"config sourceRef":       `{"chart":{"spec":{"sourceRef":{"name":"evil-repo"}}}}`,
			"config targetNamespace": `{"targetNamespace":"kube-system"}`,
		}
		for name, rawPatch := range cfgPatches {
			t.Run(name, func(t *testing.T) {
				cfgStore := configstore.New()
				if err := cfgStore.AddConfigs(&kv1alpha1.ConfigList{Items: []kv1alpha1.Config{{
					ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "conf"},
					Spec:       kv1alpha1.ConfigSpec{SpecPatch: &apiextensionsv1.JSON{Raw: []byte(rawPatch)}},
				}}}, "kubocd"); err != nil {
					t.Fatal(err)
				}
				hr, release, pck, rendered, mod := baseInputs(nil, "tenant-a")
				err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, cfgStore, "")
				if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
					t.Fatalf("expected ErrNamespaceBoundary for %s, got %v", name, err)
				}
			})
		}
	})

	t.Run("null targetNamespace in specPatch rejected when Release targets another namespace", func(t *testing.T) {
		hr, release, pck, rendered, mod := baseInputs(map[string]interface{}{"targetNamespace": nil}, "external-target")
		err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, "")
		if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
			t.Fatalf("expected ErrNamespaceBoundary for null targetNamespace on cross-ns Release, got %v", err)
		}
	})

	t.Run("null targetNamespace in specPatch allowed when Release targets its own namespace", func(t *testing.T) {
		hr, release, pck, rendered, mod := baseInputs(map[string]interface{}{"targetNamespace": nil}, "tenant-a")
		if err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, ""); err != nil {
			t.Fatalf("expected null targetNamespace on same-ns Release to succeed, got %v", err)
		}
	})

	t.Run("moduleOverrides specPatch cannot hijack targetNamespace", func(t *testing.T) {
		hr, release, pck, rendered, mod := baseInputs(nil, "tenant-a")
		release.Spec.ModuleOverrides = []kv1alpha1.ModuleOverrideSpec{{
			Module:    "main",
			SpecPatch: &apiextensionsv1.JSON{Raw: []byte(`{"targetNamespace":"other-ns"}`)},
		}}
		err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, "")
		if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
			t.Fatalf("expected ErrNamespaceBoundary for moduleOverride targetNamespace hijack, got %v", err)
		}
	})
}

func TestHandleHelmReleaseFailsFatallyOnChartSourceHijackCreateAndPatch(t *testing.T) {
	hijackPkg := fmt.Sprintf(afterRenderPackage, "", `    specPatch:
      chart:
        spec:
          sourceRef:
            namespace: other-ns
`)

	t.Run("create path returns fatal NamespaceBoundary without creating HelmRelease", func(t *testing.T) {
		bed := newReleaseTestbed(t, hijackPkg, "", afterRenderContext)
		got := bed.reconcile(t)
		if got.err != nil {
			t.Fatalf("expected fatal non-retrying error (err == nil), got %v", got.err)
		}
		if bed.phase(t) != kv1alpha1.ReleasePhaseError {
			t.Fatalf("phase = %q, want ERROR", bed.phase(t))
		}
		got.mustReportEvent(t, "namespace boundary violation")
		if !slices.ContainsFunc(got.events, func(e string) bool { return strings.Contains(e, "NamespaceBoundary") }) {
			t.Fatalf("expected NamespaceBoundary event reason, got %v", got.events)
		}
		hr := &fluxv2.HelmRelease{}
		if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-main"}, hr); !apierrors.IsNotFound(err) {
			t.Fatalf("HelmRelease should not have been created, got err=%v", err)
		}
	})

	t.Run("patch path returns fatal NamespaceBoundary and leaves existing HelmRelease intact", func(t *testing.T) {
		existing := readyHelmRelease()
		existing.Spec.Chart = &fluxv2.HelmChartTemplate{
			Spec: fluxv2.HelmChartTemplateSpec{
				Chart:   "demo",
				Version: "1.0.0",
				SourceRef: fluxv2.CrossNamespaceObjectReference{
					Kind:      sourcev1.HelmRepositoryKind,
					Name:      "kcd-demo",
					Namespace: "apps",
				},
			},
		}
		bed := newReleaseTestbed(t, hijackPkg, "", afterRenderContext, withObjects(t, existing))
		got := bed.reconcile(t)
		if got.err != nil {
			t.Fatalf("expected fatal non-retrying error (err == nil), got %v", got.err)
		}
		if bed.phase(t) != kv1alpha1.ReleasePhaseError {
			t.Fatalf("phase = %q, want ERROR", bed.phase(t))
		}
		got.mustReportEvent(t, "namespace boundary violation")
		if !slices.ContainsFunc(got.events, func(e string) bool { return strings.Contains(e, "NamespaceBoundary") }) {
			t.Fatalf("expected NamespaceBoundary event reason, got %v", got.events)
		}
		after := &fluxv2.HelmRelease{}
		if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-main"}, after); err != nil {
			t.Fatal(err)
		}
		if after.Spec.Chart.Spec.SourceRef.Namespace != "apps" {
			t.Fatalf("existing HelmRelease sourceRef.namespace was mutated to %q", after.Spec.Chart.Spec.SourceRef.Namespace)
		}
	})
}

func TestConnectionReconcilerObservedGenerationContractResetAndInvalidAllowedNamespaces(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	t.Run("tracks ObservedGeneration and resets ContractKind when ClusterContract is deleted on valueless Connection", func(t *testing.T) {
		cc := &kv1alpha1.ClusterContract{
			ObjectMeta: metav1.ObjectMeta{Name: "signal", Generation: 3},
			Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(`{"properties":{}}`)}},
			Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady},
		}
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared-signal", Generation: 4},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "signal", AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a"}},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(conn, cc).WithObjects(cc, conn).Build()
		key := types.NamespacedName{Namespace: "platform", Name: "shared-signal"}

		res := reconcileConnection(t, cl, key)
		if res.err != nil {
			t.Fatalf("initial reconcile failed: %v", res.err)
		}
		got := &kv1alpha1.Connection{}
		if err := cl.Get(context.Background(), key, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ConnectionPhaseReady || got.Status.ObservedGeneration != 4 ||
			got.Status.ContractKind != kv1alpha1.KindClusterContract || got.Status.ContractGeneration != 3 {
			t.Fatalf("unexpected status after ready reconcile: %+v", got.Status)
		}

		if err := cl.Delete(context.Background(), cc); err != nil {
			t.Fatal(err)
		}
		got.Generation = 5
		if err := cl.Update(context.Background(), got); err != nil {
			t.Fatal(err)
		}

		res = reconcileConnection(t, cl, key)
		if res.err == nil || !strings.Contains(res.err.Error(), "the ClusterContract named in spec.contract is missing") {
			t.Fatalf("expected missing ClusterContract error after deletion on valueless Connection, got: %v", res.err)
		}
		if err := cl.Get(context.Background(), key, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ConnectionPhaseError || got.Status.ObservedGeneration != 5 {
			t.Fatalf("expected ERROR at generation 5 when ClusterContract is deleted, got %+v", got.Status)
		}
		if got.Status.ContractKind != "" || got.Status.ContractGeneration != 0 {
			t.Fatalf("ContractKind/ContractGeneration were not cleared after ClusterContract deletion: %+v", got.Status)
		}
	})

	t.Run("marks ERROR and clears ContractKind on invalid allowedNamespaces without quoting input", func(t *testing.T) {
		const canary = "CANARY_BAD_NS"
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "bad-acl", Generation: 7},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "signal", AllowedNamespaces: kv1alpha1.AllowedNamespaces{canary}},
			Status:     kv1alpha1.ConnectionStatus{Phase: kv1alpha1.ConnectionPhaseReady, ContractKind: kv1alpha1.KindClusterContract, ContractGeneration: 2},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(conn).WithObjects(conn).Build()
		key := types.NamespacedName{Namespace: "platform", Name: "bad-acl"}

		res := reconcileConnection(t, cl, key)
		if res.err != nil {
			t.Fatalf("invalid allowedNamespaces should be non-retrying ERROR, got err=%v", res.err)
		}
		got := &kv1alpha1.Connection{}
		if err := cl.Get(context.Background(), key, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ConnectionPhaseError || got.Status.ObservedGeneration != 7 ||
			got.Status.ContractKind != "" || got.Status.ContractGeneration != 0 {
			t.Fatalf("unexpected status on invalid allowedNamespaces: %+v", got.Status)
		}
		if strings.Contains(got.Status.Message, canary) {
			t.Fatalf("status message %q leaked canary value", got.Status.Message)
		}
	})
}

type stubBIMHelper struct {
	client.Client
	releaseConns []kv1alpha1.Connection
}

func (h *stubBIMHelper) FindOutputConnectionsFromRelease(_ context.Context, _ *kv1alpha1.Release) ([]kv1alpha1.Connection, ReconcileError) {
	return h.releaseConns, nil
}

func (h *stubBIMHelper) FindConnectionsFromContract(_ context.Context, _ string, _ string) ([]kv1alpha1.Connection, ReconcileError) {
	return nil, nil
}

func TestCrossNamespaceConnectionAntiOracleAndLiveClusterContractFreshness(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	makeInput := func(optional bool) []*kubopackage.InputRendered {
		ir := &kubopackage.InputRendered{}
		ir.Contract = "database"
		ir.Alias = "db"
		ir.Kind = kv1alpha1.KindConnection
		ir.Optional = optional
		ir.ConnectionRef.Namespace = "platform"
		ir.ConnectionRef.Name = "shared-pg"
		return []*kubopackage.InputRendered{ir}
	}

	clusterContract := func(schemaJSON string) *kv1alpha1.ClusterContract {
		return &kv1alpha1.ClusterContract{
			ObjectMeta: metav1.ObjectMeta{Name: "database", Generation: 1},
			Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(schemaJSON)}},
			Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady},
		}
	}

	t.Run("denied cross-namespace Connection is indistinguishable from NotFound even with contract mismatch and canary", func(t *testing.T) {
		for _, optional := range []bool{false, true} {
			missingHelper := &stubBIMHelper{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
			missingRes, missingErr := BuildInputModel(context.Background(), missingHelper, "tenant-a", makeInput(optional))
			if missingErr != nil {
				t.Fatalf("missing optional=%v returned unexpected error %v", optional, missingErr)
			}

			// Private cross-namespace connection with DIFFERENT contract and canary values.
			deniedConn := &kv1alpha1.Connection{
				ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared-pg", Generation: 1},
				Spec: kv1alpha1.ConnectionSpec{
					Contract: "completely-different-contract",
					Values:   &apiextensionsv1.JSON{Raw: []byte(`{"secret":"` + canaryPassword + `"}`)},
				},
				Status: kv1alpha1.ConnectionStatus{
					Phase:              kv1alpha1.ConnectionPhaseReady,
					ObservedGeneration: 1,
					ContractKind:       kv1alpha1.KindClusterContract,
				},
			}
			deniedHelper := &stubBIMHelper{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(deniedConn).Build()}
			deniedRes, deniedErr := BuildInputModel(context.Background(), deniedHelper, "tenant-a", makeInput(optional))
			if deniedErr != nil {
				t.Fatalf("denied optional=%v returned unexpected error %v", optional, deniedErr)
			}
			if !reflect.DeepEqual(deniedRes, missingRes) {
				t.Fatalf("optional=%v oracle leak:\n denied=%+v\nmissing=%+v", optional, deniedRes, missingRes)
			}
			if len(deniedRes.WatchedInputConnections) != 1 || deniedRes.WatchedInputConnections[0].Namespace != "platform" {
				t.Fatalf("expected WatchedInputConnections to record denied ref for future grant wakeup, got %+v", deniedRes.WatchedInputConnections)
			}
		}
	})

	t.Run("authorized cross-namespace Connection requires READY ClusterContract and fails closed on every stale or shadow case", func(t *testing.T) {
		validConn := func() *kv1alpha1.Connection {
			return &kv1alpha1.Connection{
				ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared-pg", Generation: 2},
				Spec: kv1alpha1.ConnectionSpec{
					Contract:          "database",
					AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a"},
					Values:            &apiextensionsv1.JSON{Raw: []byte(`{"host":"pg.platform.svc"}`)},
				},
				Status: kv1alpha1.ConnectionStatus{
					Phase:              kv1alpha1.ConnectionPhaseReady,
					ObservedGeneration: 2,
					ContractKind:       kv1alpha1.KindClusterContract,
					ContractGeneration: 1,
				},
			}
		}

		// Happy path: allowed + READY at current generation + live ClusterContract validates values.
		okClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(validConn(), clusterContract(hostSchema)).Build()
		okRes, okErr := BuildInputModel(context.Background(), &stubBIMHelper{Client: okClient}, "tenant-a", makeInput(false))
		if okErr != nil || len(okRes.Messages) != 0 {
			t.Fatalf("authorized cross-namespace Connection failed: res=%+v err=%v", okRes, okErr)
		}
		if m, ok := okRes.InputModel["db"].(map[string]interface{}); !ok || m["host"] != "pg.platform.svc" {
			t.Fatalf("unexpected resolved input values: %#v", okRes.InputModel)
		}

		failClosedCases := map[string][]client.Object{
			"stale ObservedGeneration": func() []client.Object {
				c := validConn()
				c.Status.ObservedGeneration = 1
				return []client.Object{c, clusterContract(hostSchema)}
			}(),
			"no ClusterContract (valueless)": func() []client.Object {
				c := validConn()
				c.Spec.Values = nil
				return []client.Object{c}
			}(),
			"unready ClusterContract": func() []client.Object {
				cc := clusterContract(hostSchema)
				cc.Status.Phase = kv1alpha1.ContractPhaseError
				return []client.Object{validConn(), cc}
			}(),
			"ClusterContract schema rejects current Connection values": func() []client.Object {
				strict := `{"properties":{"host":{"type":"string","pattern":"^prod-"}},"required":["host"]}`
				return []client.Object{validConn(), clusterContract(strict)}
			}(),
			"invalid entry alongside tenant-a in allowedNamespaces (stale CRD fail-closed)": func() []client.Object {
				c := validConn()
				c.Spec.AllowedNamespaces = kv1alpha1.AllowedNamespaces{"tenant-a", "*"}
				return []client.Object{c, clusterContract(hostSchema)}
			}(),
			"recreated ClusterContract at generation 1 with different UID": func() []client.Object {
				c := validConn()
				c.Status.ContractUID = "old-contract-uid"
				cc := clusterContract(hostSchema)
				cc.UID = "new-contract-uid"
				return []client.Object{c, cc}
			}(),
		}

		for name, objs := range failClosedCases {
			t.Run(name, func(t *testing.T) {
				cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
				res, err := BuildInputModel(context.Background(), &stubBIMHelper{Client: cl}, "tenant-a", makeInput(false))
				if err != nil {
					t.Fatalf("expected soft WAIT_ICNX message, got error %v", err)
				}
				if len(res.Messages) != 1 || len(res.InputModel) != 0 {
					t.Fatalf("expected fail-closed waiting result, got messages=%v model=%v", res.Messages, res.InputModel)
				}
			})
		}
	})

	t.Run("bimHandleReleaseRef filters Connections not controlled by target Release UID", func(t *testing.T) {
		ctrlTrue := true
		targetRel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "pg", UID: "new-uid"},
		}
		staleConn := kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant-a", Name: "kcd-pg-db", Generation: 1,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: kv1alpha1.GroupVersion.String(), Kind: "Release", Name: "pg", UID: "old-uid", Controller: &ctrlTrue,
				}},
			},
			Spec:   kv1alpha1.ConnectionSpec{Contract: "database", OutputName: "db", Values: &apiextensionsv1.JSON{Raw: []byte(`{"host":"stale"}`)}},
			Status: kv1alpha1.ConnectionStatus{Phase: kv1alpha1.ConnectionPhaseReady, ObservedGeneration: 1},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(targetRel).Build()
		helper := &stubBIMHelper{Client: cl, releaseConns: []kv1alpha1.Connection{staleConn}}
		ir := &kubopackage.InputRendered{}
		ir.Contract = "database"
		ir.Alias = "db"
		ir.Kind = kv1alpha1.KindConnection
		ir.ReleaseRef.Namespace = "tenant-a"
		ir.ReleaseRef.Name = "pg"

		res, err := BuildInputModel(context.Background(), helper, "tenant-a", []*kubopackage.InputRendered{ir})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(res.InputModel) != 0 || len(res.Messages) != 1 {
			t.Fatalf("stale UID Connection should have been filtered out, got model=%v messages=%v", res.InputModel, res.Messages)
		}
	})
}

func TestMissingConnectionsEventIsDeduplicatedAcrossRepeatedReconciles(t *testing.T) {
	pkg := fmt.Sprintf(afterRenderPackage, `inputs: |
  - contract: database
    alias: db
    connectionRef:
      namespace: platform
      name: private-pg`, "")

	bed := newReleaseTestbed(t, pkg, "", afterRenderContext, withConnectionsGate)
	first := bed.reconcile(t)
	if first.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseWaitInputConnections {
		t.Fatalf("first reconcile: err=%v phase=%q", first.err, bed.phase(t))
	}
	if !slices.ContainsFunc(first.events, func(e string) bool { return strings.Contains(e, "MissingConnections") }) {
		t.Fatalf("first reconcile did not emit MissingConnections event: %v", first.events)
	}

	second := bed.reconcile(t)
	if second.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseWaitInputConnections {
		t.Fatalf("second reconcile: err=%v phase=%q", second.err, bed.phase(t))
	}
	if slices.ContainsFunc(second.events, func(e string) bool { return strings.Contains(e, "MissingConnections") }) {
		t.Fatalf("repeated unchanged WAIT_ICNX emitted duplicate MissingConnections event: %v", second.events)
	}
}

func TestFullReconcileDeniedVsMissingCrossNamespaceConnectionParity(t *testing.T) {
	pkg := fmt.Sprintf(afterRenderPackage, `inputs: |
  - contract: database
    alias: db
    connectionRef:
      namespace: platform
      name: shared-pg`, "")

	deniedConn := &kv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared-pg", Generation: 1},
		Spec: kv1alpha1.ConnectionSpec{
			Contract: "completely-different-contract",
			Values:   &apiextensionsv1.JSON{Raw: []byte(`{"secret":"` + canaryPassword + `"}`)},
		},
		Status: kv1alpha1.ConnectionStatus{
			Phase:              kv1alpha1.ConnectionPhaseReady,
			ObservedGeneration: 1,
			ContractKind:       kv1alpha1.KindClusterContract,
		},
	}

	missingBed := newReleaseTestbed(t, pkg, "", afterRenderContext, withConnectionsGate)
	missingGot := missingBed.reconcile(t)
	missingRel := getDemo(t, missingBed)

	deniedBed := newReleaseTestbed(t, pkg, "", afterRenderContext, withConnectionsGate, withObjects(t, deniedConn))
	deniedGot := deniedBed.reconcile(t)
	deniedRel := getDemo(t, deniedBed)

	if missingGot.err != nil || deniedGot.err != nil {
		t.Fatalf("unexpected errors: missing=%v denied=%v", missingGot.err, deniedGot.err)
	}
	if deniedRel.Status.Phase != missingRel.Status.Phase || deniedRel.Status.Phase != kv1alpha1.ReleasePhaseWaitInputConnections {
		t.Fatalf("phase mismatch: denied=%q missing=%q", deniedRel.Status.Phase, missingRel.Status.Phase)
	}
	if deniedRel.Status.Message != missingRel.Status.Message {
		t.Fatalf("status message oracle: denied=%q missing=%q", deniedRel.Status.Message, missingRel.Status.Message)
	}
	if !reflect.DeepEqual(deniedRel.Status.WatchedInputConnections, missingRel.Status.WatchedInputConnections) {
		t.Fatalf("WatchedInputConnections oracle: denied=%+v missing=%+v",
			deniedRel.Status.WatchedInputConnections, missingRel.Status.WatchedInputConnections)
	}
	if !slices.Equal(deniedGot.events, missingGot.events) {
		t.Fatalf("events oracle: denied=%v missing=%v", deniedGot.events, missingGot.events)
	}
	for sink, text := range deniedGot.sinks() {
		if strings.Contains(text, canaryPassword[:7]) {
			t.Errorf("denied %s leaked canary: %s", sink, text)
		}
	}
}

func TestSyncOwnedOutputConnectionGrantsRunsBeforeSuspendDurationFailureAndOrphanUIDChecks(t *testing.T) {
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}

	t.Run("revokes drift on owned Connection even when Release is suspended", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-db", UID: "conn-1",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          databaseContract,
				OutputName:        "db",
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a", "tenant-rogue"},
			},
		}
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), conn))

		rel := getDemo(t, bed)
		rel.Spec.Suspended = true
		rel.Spec.OutputAllowedNamespaces = map[string]kv1alpha1.AllowedNamespaces{
			"db": {"tenant-a"},
		}
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil {
			t.Fatalf("suspended reconcile failed: %v", got.err)
		}
		after := getConnectionDb(t, bed)
		if !slices.Equal(after.Spec.AllowedNamespaces, kv1alpha1.AllowedNamespaces{"tenant-a"}) {
			t.Fatalf("allowedNamespaces = %v, want [tenant-a] even while Release is suspended", after.Spec.AllowedNamespaces)
		}
	})

	t.Run("revokes owned Connection grants immediately on a terminating Release stuck on child finalizer", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-db", UID: "conn-del",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          databaseContract,
				OutputName:        "db",
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-revoked"},
			},
		}
		stuckHR := readyHelmRelease()
		stuckHR.Finalizers = []string{"test.kubocd.io/stuck"}
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, stuckHR, conn))

		rel := getDemo(t, bed)
		rel.Finalizers = []string{global.FinalizerName}
		rel.Spec.OutputAllowedNamespaces = nil
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}
		if err := bed.client.Delete(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil {
			t.Fatalf("terminating reconcile failed: %v", got.err)
		}
		if bed.phase(t) != kv1alpha1.ReleasePhaseDeleting {
			t.Fatalf("phase = %q, want DELETING while child HelmRelease is stuck", bed.phase(t))
		}
		after := getConnectionDb(t, bed)
		if len(after.Spec.AllowedNamespaces) != 0 {
			t.Fatalf("owned Connection grants were not revoked during DELETING: %v", after.Spec.AllowedNamespaces)
		}
	})

	t.Run("revokes owned Connection grants even when Release fails ValidateDurations", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-db", UID: "conn-dur",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          databaseContract,
				OutputName:        "db",
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-revoked"},
			},
		}
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), conn))

		rel := getDemo(t, bed)
		if err := json.Unmarshal([]byte(`"9999999h"`), &rel.Spec.Package.Interval); err != nil {
			t.Fatal(err)
		}
		rel.Spec.OutputAllowedNamespaces = nil
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseError {
			t.Fatalf("expected fatal InvalidDuration ERROR, got err=%v phase=%q", got.err, bed.phase(t))
		}
		after := getConnectionDb(t, bed)
		if len(after.Spec.AllowedNamespaces) != 0 {
			t.Fatalf("owned Connection grants were not revoked before InvalidDuration: %v", after.Spec.AllowedNamespaces)
		}
	})

	t.Run("revokes owned Connection grants even when Release waits on WAIT_DEPS", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-db", UID: "conn-deps",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          databaseContract,
				OutputName:        "db",
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-revoked"},
			},
		}
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), conn))

		rel := getDemo(t, bed)
		rel.Spec.Dependencies = []string{"missing-role"}
		rel.Spec.OutputAllowedNamespaces = nil
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseWaitDependencies {
			t.Fatalf("expected WAIT_DEPS, got err=%v phase=%q", got.err, bed.phase(t))
		}
		after := getConnectionDb(t, bed)
		if len(after.Spec.AllowedNamespaces) != 0 {
			t.Fatalf("owned Connection grants were not revoked before WAIT_DEPS: %v", after.Spec.AllowedNamespaces)
		}
	})
}

func TestSyncOwnedOutputConnectionGrantsIsStrictlyShrinkOnly(t *testing.T) {
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}

	t.Run("does not widen grants on stale values while suspended, and revokes drift without widening", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-db", UID: "conn-shrink-only",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          databaseContract,
				OutputName:        "db",
				Values:            &apiextensionsv1.JSON{Raw: []byte(`{"host":"stale-gen1-private"}`)},
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a", "tenant-rogue"},
			},
		}
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), conn))

		rel := getDemo(t, bed)
		rel.Spec.Suspended = true
		rel.Spec.OutputAllowedNamespaces = map[string]kv1alpha1.AllowedNamespaces{
			"db": {"tenant-a", "tenant-new"},
		}
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil {
			t.Fatalf("suspended reconcile failed: %v", got.err)
		}
		after := getConnectionDb(t, bed)
		if !slices.Equal(after.Spec.AllowedNamespaces, kv1alpha1.AllowedNamespaces{"tenant-a"}) {
			t.Fatalf("allowedNamespaces = %v, want strictly [tenant-a] (revoke drift without granting tenant-new on stale values)", after.Spec.AllowedNamespaces)
		}

		// Also verify an already-private Connection stays private while suspended.
		after.Spec.AllowedNamespaces = nil
		if err := bed.client.Update(context.Background(), after); err != nil {
			t.Fatal(err)
		}
		if got := bed.reconcile(t); got.err != nil {
			t.Fatalf("second suspended reconcile failed: %v", got.err)
		}
		stillPrivate := getConnectionDb(t, bed)
		if len(stillPrivate.Spec.AllowedNamespaces) != 0 {
			t.Fatalf("private Connection was widened while suspended: %v", stillPrivate.Spec.AllowedNamespaces)
		}

		// Unsuspending performs full reconcile and atomically updates values + widened grants.
		rel = getDemo(t, bed)
		rel.Spec.Suspended = false
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}
		if got := bed.reconcile(t); got.err != nil {
			t.Fatalf("active reconcile failed: %v", got.err)
		}
		updated := getConnectionDb(t, bed)
		if !slices.Equal(updated.Spec.AllowedNamespaces, kv1alpha1.AllowedNamespaces{"tenant-a", "tenant-new"}) {
			t.Fatalf("allowedNamespaces after active reconcile = %v, want [tenant-a tenant-new]", updated.Spec.AllowedNamespaces)
		}
		if updated.Spec.Values == nil || strings.Contains(string(updated.Spec.Values.Raw), "stale-gen1-private") {
			t.Fatalf("expected Connection spec.values to be refreshed atomically with grant widening, got %v", updated.Spec.Values)
		}
	})
}

func TestOutputAllowedNamespacesValidationAndOrphanUIDChecks(t *testing.T) {
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}

	t.Run("outputs rendering null still rejects non-empty outputAllowedNamespaces as unknown key", func(t *testing.T) {
		nullOutputsPkg := fmt.Sprintf(afterRenderPackage, "outputs: \"null\"", "")
		bed := newReleaseTestbed(t, nullOutputsPkg, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease()))

		rel := getDemo(t, bed)
		rel.Spec.OutputAllowedNamespaces = map[string]kv1alpha1.AllowedNamespaces{
			"db": {"tenant-a"},
		}
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseError {
			t.Fatalf("expected fatal ERROR when outputs renders null with non-empty outputAllowedNamespaces, got err=%v phase=%q", got.err, bed.phase(t))
		}
		got.mustReportEvent(t, "unknown output 'db'")
		if !slices.ContainsFunc(got.events, func(e string) bool { return strings.Contains(e, "InvalidOutputAllowedNamespaces") }) {
			t.Fatalf("expected InvalidOutputAllowedNamespaces event reason, got %v", got.events)
		}
	})

	t.Run("invalid outputAllowedNamespaces clears owned Connection grants fail-closed before fatal error", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-db", UID: "conn-2",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          databaseContract,
				OutputName:        "db",
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a"},
			},
		}
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), conn))

		rel := getDemo(t, bed)
		rel.Spec.OutputAllowedNamespaces = map[string]kv1alpha1.AllowedNamespaces{
			"db": {"tenant-a", "*"},
		}
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseError {
			t.Fatalf("expected fatal ERROR on invalid outputAllowedNamespaces, got err=%v phase=%q", got.err, bed.phase(t))
		}
		got.mustReportEvent(t, "allowedNamespaces[1] is not a valid namespace name")
		if !slices.ContainsFunc(got.events, func(e string) bool { return strings.Contains(e, "InvalidOutputAllowedNamespaces") }) {
			t.Fatalf("expected InvalidOutputAllowedNamespaces event reason, got %v", got.events)
		}
		after := getConnectionDb(t, bed)
		if len(after.Spec.AllowedNamespaces) != 0 {
			t.Fatalf("owned Connection grants were not cleared fail-closed: %v", after.Spec.AllowedNamespaces)
		}
	})

	t.Run("oversized outputAllowedNamespaces clears owned Connection grants fail-closed before fatal error", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-db", UID: "conn-over",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          databaseContract,
				OutputName:        "db",
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a"},
			},
		}
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), conn))

		rel := getDemo(t, bed)
		rel.Spec.OutputAllowedNamespaces = make(map[string]kv1alpha1.AllowedNamespaces, kv1alpha1.MaxOutputAllowedNamespaces+1)
		rel.Spec.OutputAllowedNamespaces["db"] = kv1alpha1.AllowedNamespaces{"tenant-a"}
		for i := range kv1alpha1.MaxOutputAllowedNamespaces {
			rel.Spec.OutputAllowedNamespaces[fmt.Sprintf("extra-%d", i)] = kv1alpha1.AllowedNamespaces{"tenant-a"}
		}
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseError {
			t.Fatalf("expected fatal ERROR on oversized outputAllowedNamespaces, got err=%v phase=%q", got.err, bed.phase(t))
		}
		got.mustReportEvent(t, "exceeds the maximum")
		after := getConnectionDb(t, bed)
		if len(after.Spec.AllowedNamespaces) != 0 {
			t.Fatalf("owned Connection grants were not cleared fail-closed on oversized map: %v", after.Spec.AllowedNamespaces)
		}
	})

	t.Run("unknown output key in outputAllowedNamespaces fails fatally after Package.Render without undoing valid revocations", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-db", UID: "conn-3",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          databaseContract,
				OutputName:        "db",
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-revoked"},
			},
		}
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), conn))

		rel := getDemo(t, bed)
		rel.Spec.OutputAllowedNamespaces = map[string]kv1alpha1.AllowedNamespaces{
			"typo-output": {"tenant-a"},
		}
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseError {
			t.Fatalf("expected fatal ERROR for unknown output key, got err=%v phase=%q", got.err, bed.phase(t))
		}
		got.mustReportEvent(t, "unknown output 'typo-output'")
		if !slices.ContainsFunc(got.events, func(e string) bool { return strings.Contains(e, "InvalidOutputAllowedNamespaces") }) {
			t.Fatalf("expected InvalidOutputAllowedNamespaces event reason, got %v", got.events)
		}
		after := getConnectionDb(t, bed)
		if len(after.Spec.AllowedNamespaces) != 0 {
			t.Fatalf("revocation on real output 'db' should have persisted, got %v", after.Spec.AllowedNamespaces)
		}
	})

	t.Run("orphan Connection deletion skips foreign UID owner and uses UID precondition on owned orphan", func(t *testing.T) {
		staleOwner := metav1.OwnerReference{
			APIVersion: kv1alpha1.GroupVersion.String(),
			Kind:       "Release",
			Name:       "demo",
			UID:        "previous-release-uid",
			Controller: &ctrlTrue,
		}
		ownedOrphan := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-old", UID: "orphan-uid-1",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{Contract: databaseContract},
		}
		foreignOrphan := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "kcd-demo-foreign", UID: "foreign-uid-1",
				OwnerReferences: []metav1.OwnerReference{staleOwner},
			},
			Spec: kv1alpha1.ConnectionSpec{Contract: databaseContract},
		}

		var deletedUIDs []types.UID
		recordDeletes := func(r *ReleaseReconciler) {
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*kv1alpha1.Connection); ok {
						do := &client.DeleteOptions{}
						do.ApplyOptions(opts)
						if do.Preconditions == nil || do.Preconditions.UID == nil {
							return errors.New("missing UID precondition on orphan Connection delete")
						}
						deletedUIDs = append(deletedUIDs, *do.Preconditions.UID)
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
		}

		manifest := fmt.Sprintf(afterRenderPackage, "", "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext,
			withConnectionsGate, withObjects(t, readyHelmRelease(), ownedOrphan, foreignOrphan), recordDeletes)
		got := bed.reconcile(t)
		if got.err != nil {
			t.Fatalf("reconcile failed: %v", got.err)
		}
		if !slices.Equal(deletedUIDs, []types.UID{"orphan-uid-1"}) {
			t.Fatalf("deleted Connection UIDs = %v, want [orphan-uid-1]", deletedUIDs)
		}
		if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "kcd-demo-foreign"}, &kv1alpha1.Connection{}); err != nil {
			t.Fatalf("foreign UID Connection should not have been deleted: %v", err)
		}
	})
}

func TestContextAllowedNamespacesIsolationInComputeContextAndContextReconciler(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	t.Run("ComputeContext denies private cross-namespace Context identically to NotFound and exempts defaultContexts", func(t *testing.T) {
		platformDefault := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "global-default"},
			Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"platform":"default"}`)}},
			Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
		}
		privateErrCtx := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-b", Name: "secret-ctx"},
			Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"secret":"` + canaryPassword + `"}`)}},
			Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseError},
		}
		sharedCtx := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-b", Name: "shared-ctx"},
			Spec: kv1alpha1.ContextSpec{
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a"},
				Context:           &apiextensionsv1.JSON{Raw: []byte(`{"shared":"yes"}`)},
			},
			Status: kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(platformDefault, privateErrCtx, sharedCtx).Build()
		store := configstore.New()
		if err := store.AddConfigs(&kv1alpha1.ConfigList{Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "conf"},
			Spec: kv1alpha1.ConfigSpec{
				DefaultContexts: []kv1alpha1.NamespacedName{{Namespace: "kubocd", Name: "global-default"}},
			},
		}}}, "kubocd"); err != nil {
			t.Fatal(err)
		}

		// Denied foreign Context (even when Phase == ERROR) must return exact same message/reason as NotFound.
		relDenied := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "app"},
			Spec: kv1alpha1.ReleaseSpec{
				Contexts: []kv1alpha1.NamespacedName{{Namespace: "tenant-b", Name: "secret-ctx"}},
			},
		}
		_, _, deniedErr := ComputeContext(context.Background(), cl, relDenied, store, map[string]interface{}{})
		relMissing := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "app"},
			Spec: kv1alpha1.ReleaseSpec{
				Contexts: []kv1alpha1.NamespacedName{{Namespace: "tenant-b", Name: "does-not-exist"}},
			},
		}
		_, _, missingErr := ComputeContext(context.Background(), cl, relMissing, store, map[string]interface{}{})
		if deniedErr == nil || missingErr == nil {
			t.Fatalf("expected errors: denied=%v missing=%v", deniedErr, missingErr)
		}
		if deniedErr.GetEventReason() != "ContextNotFound" || missingErr.GetEventReason() != "ContextNotFound" {
			t.Fatalf("reasons differ: denied=%q missing=%q", deniedErr.GetEventReason(), missingErr.GetEventReason())
		}
		wantDenied := "context 'tenant-b:secret-ctx' not found or not accessible"
		if deniedErr.Error() != wantDenied {
			t.Fatalf("denied error = %q, want %q", deniedErr.Error(), wantDenied)
		}

		// Authorized shared Context plus exempted platform defaultContext both succeed.
		relAllowed := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "app"},
			Spec: kv1alpha1.ReleaseSpec{
				Contexts: []kv1alpha1.NamespacedName{{Namespace: "tenant-b", Name: "shared-ctx"}},
			},
		}
		merged, _, err := ComputeContext(context.Background(), cl, relAllowed, store, map[string]interface{}{})
		if err != nil {
			t.Fatalf("expected authorized + defaultContext merge to succeed, got %v", err)
		}
		if merged["platform"] != "default" || merged["shared"] != "yes" {
			t.Fatalf("unexpected merged context: %#v", merged)
		}
	})

	t.Run("ContextReconciler denies unauthorized parent uniformly and parentCycle does not traverse unauthorized parents", func(t *testing.T) {
		// tenant-b:b points back to tenant-a:a, AND is in ERROR, AND is private (does not allow tenant-a).
		// tenant-a:a points to tenant-b:b. Neither ParentCycle nor ParentError may leak.
		ctxA := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "a"},
			Spec: kv1alpha1.ContextSpec{
				Parents: []kv1alpha1.NamespacedName{{Namespace: "tenant-b", Name: "b"}},
			},
		}
		ctxB := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-b", Name: "b"},
			Spec: kv1alpha1.ContextSpec{
				Parents: []kv1alpha1.NamespacedName{{Namespace: "tenant-a", Name: "a"}},
			},
			Status: kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseError},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ctxA, ctxB).WithObjects(ctxA, ctxB).Build()
		rec := record.NewFakeRecorder(10)
		reconciler := &ContextReconciler{Client: cl, EventRecorder: rec, Logger: logr.Discard()}

		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "a"}})
		if err != nil {
			t.Fatalf("expected fatal MissingParent (err == nil), got %v", err)
		}
		gotA := &kv1alpha1.Context{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: "a"}, gotA); err != nil {
			t.Fatal(err)
		}
		if gotA.Status.Phase != kv1alpha1.ContextPhaseError {
			t.Fatalf("phase = %q, want ERROR", gotA.Status.Phase)
		}
		if len(rec.Events) == 0 {
			t.Fatal("expected MissingParent event")
		}
		ev := <-rec.Events
		if !strings.Contains(ev, "MissingParent") || !strings.Contains(ev, "parent 'tenant-b:b' not found or not accessible") {
			t.Fatalf("unexpected event (possible oracle leak): %q", ev)
		}
	})

	t.Run("parentCycle still catches real cycle when target node was first reached through a denied edge", func(t *testing.T) {
		// tenant-a:a -> [tenant-b:c (denied to tenant-a), tenant-b:b (allows tenant-a)]
		// tenant-b:b -> [tenant-b:c (same-ns allowed)] -> [tenant-a:a (allows tenant-b)]
		ctxA := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "a"},
			Spec: kv1alpha1.ContextSpec{
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-b"},
				Parents: []kv1alpha1.NamespacedName{
					{Namespace: "tenant-b", Name: "c"},
					{Namespace: "tenant-b", Name: "b"},
				},
			},
		}
		ctxB := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-b", Name: "b"},
			Spec: kv1alpha1.ContextSpec{
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a"},
				Parents:           []kv1alpha1.NamespacedName{{Namespace: "tenant-b", Name: "c"}},
			},
			Status: kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
		}
		ctxC := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-b", Name: "c"},
			Spec: kv1alpha1.ContextSpec{
				Parents: []kv1alpha1.NamespacedName{{Namespace: "tenant-a", Name: "a"}},
			},
			Status: kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ctxA, ctxB, ctxC).WithObjects(ctxA, ctxB, ctxC).Build()
		cycle, _, err := parentCycle(context.Background(), cl, ctxA)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := "tenant-a:a -> tenant-b:b -> tenant-b:c -> tenant-a:a"
		if cycle != want {
			t.Fatalf("parentCycle = %q, want %q", cycle, want)
		}
	})

	t.Run("revoking parent allowedNamespaces clears stale child status.context", func(t *testing.T) {
		parent := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-b", Name: "shared"},
			Spec: kv1alpha1.ContextSpec{
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a"},
				Context:           &apiextensionsv1.JSON{Raw: []byte(`{"secret":"` + canaryPassword + `"}`)},
			},
			Status: kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
		}
		child := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "consumer"},
			Spec: kv1alpha1.ContextSpec{
				Parents: []kv1alpha1.NamespacedName{{Namespace: "tenant-b", Name: "shared"}},
				Context: &apiextensionsv1.JSON{Raw: []byte(`{"own":"val"}`)},
			},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(parent, child).WithObjects(parent, child).Build()
		reconciler := &ContextReconciler{Client: cl, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "consumer"}}

		if _, err := reconciler.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("initial reconcile failed: %v", err)
		}
		got := &kv1alpha1.Context{}
		if err := cl.Get(context.Background(), req.NamespacedName, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ContextPhaseReady || got.Status.Context == nil || !strings.Contains(string(got.Status.Context.Raw), canaryPassword) {
			t.Fatalf("expected merged READY child context before revocation, got %+v", got.Status)
		}

		// Revoke tenant-a from parent.spec.allowedNamespaces and reconcile child again.
		storedParent := &kv1alpha1.Context{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "tenant-b", Name: "shared"}, storedParent); err != nil {
			t.Fatal(err)
		}
		storedParent.Spec.AllowedNamespaces = nil
		if err := cl.Update(context.Background(), storedParent); err != nil {
			t.Fatal(err)
		}

		if _, err := reconciler.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("post-revocation reconcile failed: %v", err)
		}
		if err := cl.Get(context.Background(), req.NamespacedName, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ContextPhaseError || got.Status.Context != nil {
			t.Fatalf("stale child status.context was not cleared after parent revocation: phase=%q context=%v", got.Status.Phase, got.Status.Context)
		}
	})
}

func TestStatusPatchCarriesUIDAndResourceVersionAndRejectsRecreationRace(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	assertPatchCarriesIdentity := func(t *testing.T, data []byte, wantUID types.UID, wantRV string) {
		t.Helper()
		var payload struct {
			Metadata struct {
				UID             string `json:"uid"`
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("invalid status patch JSON: %v", err)
		}
		if payload.Metadata.UID != string(wantUID) {
			t.Errorf("status patch metadata.uid = %q, want %q (patch=%s)", payload.Metadata.UID, wantUID, string(data))
		}
		if payload.Metadata.ResourceVersion != wantRV {
			t.Errorf("status patch metadata.resourceVersion = %q, want %q (patch=%s)", payload.Metadata.ResourceVersion, wantRV, string(data))
		}
	}

	t.Run("ConnectionReconciler status patch rejects deleted-and-recreated same-name Connection", func(t *testing.T) {
		orig := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared-pg", UID: "uid-old", Generation: 1},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "signal"},
		}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(orig).WithObjects(orig).Build()
		key := types.NamespacedName{Namespace: "platform", Name: "shared-pg"}
		stored := &kv1alpha1.Connection{}
		if err := base.Get(context.Background(), key, stored); err != nil {
			t.Fatal(err)
		}
		origRV := stored.ResourceVersion

		raced := interceptor.NewClient(base, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" {
					data, err := patch.Data(obj)
					if err != nil {
						return err
					}
					assertPatchCarriesIdentity(t, data, "uid-old", origRV)
					// Simulate delete + recreate at generation 1 with a new UID and higher ResourceVersion.
					if err := base.Delete(ctx, stored); err != nil {
						return err
					}
					recreated := &kv1alpha1.Connection{
						ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared-pg", UID: "uid-new", Generation: 1},
						Spec:       kv1alpha1.ConnectionSpec{Contract: "signal", Values: &apiextensionsv1.JSON{Raw: []byte(`{"host":"new"}`)}},
					}
					if err := base.Create(ctx, recreated); err != nil {
						return err
					}
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		})
		reconciler := &ConnectionReconciler{Client: raced, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		if err == nil {
			t.Fatal("expected stale Connection status patch to be rejected on recreation race")
		}
		after := &kv1alpha1.Connection{}
		if err := base.Get(context.Background(), key, after); err != nil {
			t.Fatal(err)
		}
		if after.UID != "uid-new" || after.Status.Phase != "" || after.Status.ObservedGeneration != 0 {
			t.Fatalf("recreated Connection status was polluted: uid=%q status=%+v", after.UID, after.Status)
		}
	})

	t.Run("ClaimReconciler status patch rejects deleted-and-recreated same-name Claim", func(t *testing.T) {
		conn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "local-pg", Generation: 1},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "signal"},
			Status:     kv1alpha1.ConnectionStatus{Phase: kv1alpha1.ConnectionPhaseReady, ObservedGeneration: 1},
		}
		orig := &kv1alpha1.Claim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "app-db", UID: "claim-old", Generation: 1},
			Spec:       kv1alpha1.ClaimSpec{Contract: "signal", Target: kv1alpha1.ClaimTarget{Connection: "local-pg"}},
		}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(orig).WithObjects(conn, orig).Build()
		key := types.NamespacedName{Namespace: "tenant-a", Name: "app-db"}
		stored := &kv1alpha1.Claim{}
		if err := base.Get(context.Background(), key, stored); err != nil {
			t.Fatal(err)
		}
		origRV := stored.ResourceVersion

		raced := interceptor.NewClient(base, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" {
					data, err := patch.Data(obj)
					if err != nil {
						return err
					}
					assertPatchCarriesIdentity(t, data, "claim-old", origRV)
					if err := base.Delete(ctx, stored); err != nil {
						return err
					}
					recreated := &kv1alpha1.Claim{
						ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "app-db", UID: "claim-new", Generation: 1},
						Spec:       kv1alpha1.ClaimSpec{Contract: "signal", Target: kv1alpha1.ClaimTarget{Connection: "other-pg"}},
					}
					if err := base.Create(ctx, recreated); err != nil {
						return err
					}
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		})
		reconciler := &ClaimReconciler{Client: raced, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		if err == nil {
			t.Fatal("expected stale Claim status patch to be rejected on recreation race")
		}
		after := &kv1alpha1.Claim{}
		if err := base.Get(context.Background(), key, after); err != nil {
			t.Fatal(err)
		}
		if after.UID != "claim-new" || after.Status.Phase != "" || after.Status.ObservedGeneration != 0 {
			t.Fatalf("recreated Claim status was polluted: uid=%q status=%+v", after.UID, after.Status)
		}
	})
}

func TestClaimHardeningRejectsInvalidTargetConnectionAndStaleConnectionAndUsesUIDPreconditions(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	t.Run("ClaimReconciler rejects cross-namespace slash name and stale Connection ObservedGeneration", func(t *testing.T) {
		badClaim := &kv1alpha1.Claim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "bad-claim", Generation: 1},
			Spec: kv1alpha1.ClaimSpec{
				Contract: "database",
				Target:   kv1alpha1.ClaimTarget{Connection: "platform/shared-pg"},
			},
		}
		staleConn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "local-pg", Generation: 3},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "database"},
			Status:     kv1alpha1.ConnectionStatus{Phase: kv1alpha1.ConnectionPhaseReady, ObservedGeneration: 2},
		}
		staleClaim := &kv1alpha1.Claim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "stale-claim", Generation: 1},
			Spec: kv1alpha1.ClaimSpec{
				Contract: "database",
				Target:   kv1alpha1.ClaimTarget{Connection: "local-pg"},
			},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(badClaim, staleClaim).WithObjects(badClaim, staleConn, staleClaim).Build()
		reconciler := &ClaimReconciler{Client: cl, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}

		if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "bad-claim"}}); err != nil {
			t.Fatal(err)
		}
		gotBad := &kv1alpha1.Claim{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: "bad-claim"}, gotBad); err != nil {
			t.Fatal(err)
		}
		if gotBad.Status.Phase != kv1alpha1.ClaimPhaseUnbound || !strings.Contains(gotBad.Status.Message, "invalid") {
			t.Fatalf("badClaim status = %+v, want Unbound invalid", gotBad.Status)
		}

		if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "stale-claim"}}); err != nil {
			t.Fatal(err)
		}
		gotStale := &kv1alpha1.Claim{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: "stale-claim"}, gotStale); err != nil {
			t.Fatal(err)
		}
		if gotStale.Status.Phase != kv1alpha1.ClaimPhaseUnbound || !strings.Contains(gotStale.Status.Message, "not ready") {
			t.Fatalf("staleClaim status = %+v, want Unbound not ready", gotStale.Status)
		}
	})

	t.Run("release_claims rejects invalid claim.Status.Connection and sends UID preconditions on patch and delete", func(t *testing.T) {
		var sawPatchUID, sawDeleteUID bool
		checkClaimPreconditions := func(r *ReleaseReconciler) {
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if claim, ok := obj.(*kv1alpha1.Claim); ok {
						data, err := patch.Data(obj)
						if err != nil {
							return err
						}
						if !strings.Contains(string(data), string(claim.UID)) {
							return errors.New("missing UID precondition on Claim patch")
						}
						sawPatchUID = true
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*kv1alpha1.Claim); ok {
						do := &client.DeleteOptions{}
						do.ApplyOptions(opts)
						if do.Preconditions == nil || do.Preconditions.UID == nil {
							return errors.New("missing UID precondition on Claim delete")
						}
						sawDeleteUID = true
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
		}

		bed := newReleaseTestbed(t, claimPackage, `{"db": {"provisioner": "postgresql", "requirements": {"dbName": "a"}}}`, "", withConnectionsGate, checkClaimPreconditions)
		if got := bed.reconcile(t); got.err != nil {
			t.Fatalf("initial claim creation failed: %v", got.err)
		}
		claim := bed.claim(t, "demo-db")
		if claim == nil {
			t.Fatal("expected Claim demo-db to be created")
		}
		claim.UID = "claim-uid-1"
		if err := bed.client.Update(context.Background(), claim); err != nil {
			t.Fatal(err)
		}

		// Patching requirements must carry UID precondition.
		bed.setParameters(t, `{"db": {"provisioner": "postgresql", "requirements": {"dbName": "b"}}}`)
		if got := bed.reconcile(t); got.err != nil {
			t.Fatalf("requirements patch failed: %v", got.err)
		}
		if !sawPatchUID {
			t.Fatal("Claim requirements patch did not include UID precondition")
		}

		// Changing target provisioner replaces the Claim and must carry UID precondition on delete.
		bed.setParameters(t, `{"db": {"provisioner": "mysql"}}`)
		if got := bed.reconcile(t); got.err != nil {
			t.Fatalf("claim replacement delete failed: %v", got.err)
		}
		if !sawDeleteUID {
			t.Fatal("Claim replacement delete did not include UID precondition")
		}
		if got := bed.reconcile(t); got.err != nil {
			t.Fatalf("claim replacement create failed: %v", got.err)
		}

		// Bound Claim with an invalid cross-namespace status.connection must fail fatally.
		claim = bed.claim(t, "demo-db")
		if claim == nil {
			t.Fatal("expected replacement Claim demo-db to be created")
		}
		claim.Status = kv1alpha1.ClaimStatus{
			Phase:              kv1alpha1.ClaimPhaseBound,
			ObservedGeneration: claim.Generation,
			Connection:         "other-ns/escaped",
		}
		if err := bed.client.Update(context.Background(), claim); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseError {
			t.Fatalf("expected fatal ERROR on invalid claim.Status.Connection, got err=%v phase=%q", got.err, bed.phase(t))
		}
		if !strings.Contains(got.status, "bound connection name is invalid") || strings.Contains(got.status, "other-ns") {
			t.Fatalf("unexpected status message: %q", got.status)
		}
	})
}

func TestValidateExecutionIdentity(t *testing.T) {
	for _, valid := range []string{"", "kubocd-deployer", "deployer.tenant-a", "sa-1"} {
		if err := ValidateExecutionIdentity(valid); err != nil {
			t.Errorf("ValidateExecutionIdentity(%q) returned unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"UPPERCASE", "-leading-dash", "trailing-", "sa/slash", "sa with space", "../escape"} {
		if err := ValidateExecutionIdentity(invalid); err == nil {
			t.Errorf("ValidateExecutionIdentity(%q) succeeded, want DNS-1123 subdomain validation error", invalid)
		}
	}
}

func TestPopulateHelmReleaseEnforcesExecutionIdentityAndBlocksEscapes(t *testing.T) {
	const execID = "kubocd-deployer"
	baseInputs := func(specPatch map[string]interface{}, releaseTargetNS string) (*fluxv2.HelmRelease, *kv1alpha1.Release, *kubopackage.PckContainer, *kubopackage.Rendered, *kubopackage.Module) {
		hr := &fluxv2.HelmRelease{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo-main"},
		}
		release := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "demo"},
			Spec: kv1alpha1.ReleaseSpec{
				TargetNamespace: releaseTargetNS,
				Package: kv1alpha1.PackageSourceSpec{
					Interval: kv1alpha1.NewDuration(5 * time.Minute),
				},
			},
		}
		mod := &kubopackage.Module{Name: "main"}
		pckContainer := &kubopackage.PckContainer{
			Status: &kubopackage.Status{
				ChartByModule: map[string]kubopackage.ChartRef{
					"main": {Name: "demo-chart", Version: "1.2.3"},
				},
			},
		}
		rendered := &kubopackage.Rendered{
			ModuleRenderedByName: map[string]*kubopackage.ModuleRendered{
				"main": {
					Enabled:         true,
					TargetNamespace: releaseTargetNS,
					Timeout:         metav1.Duration{Duration: 5 * time.Minute},
					Interval:        metav1.Duration{Duration: 5 * time.Minute},
					SpecPatch:       specPatch,
				},
			},
		}
		return hr, release, pckContainer, rendered, mod
	}

	store := configstore.New()

	t.Run("stamps executionIdentity when unset and preserves pass-through deployment fields", func(t *testing.T) {
		specPatch := map[string]interface{}{
			"storageNamespace": "tenant-storage",
			"install": map[string]interface{}{
				"createNamespace": true,
				"crds":            "CreateReplace",
			},
			"postRenderers": []interface{}{
				map[string]interface{}{
					"kustomize": map[string]interface{}{
						"images": []interface{}{
							map[string]interface{}{"name": "nginx", "newTag": "1.27"},
						},
					},
				},
			},
			"valuesFrom": []interface{}{
				map[string]interface{}{"kind": "ConfigMap", "name": "extra-values"},
			},
			"dependsOn": []interface{}{
				map[string]interface{}{"name": "local-empty-ns"},
				map[string]interface{}{"name": "local-same-ns", "namespace": "tenant-a"},
			},
		}
		hr, release, pck, rendered, mod := baseInputs(specPatch, "external-target")
		if err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, execID); err != nil {
			t.Fatalf("PopulateHelmRelease with executionIdentity failed: %v", err)
		}
		if hr.Spec.ServiceAccountName != execID {
			t.Fatalf("serviceAccountName = %q, want %q", hr.Spec.ServiceAccountName, execID)
		}
		if hr.Spec.TargetNamespace != "external-target" {
			t.Errorf("targetNamespace = %q, want external-target", hr.Spec.TargetNamespace)
		}
		if hr.Spec.StorageNamespace != "tenant-storage" {
			t.Errorf("storageNamespace = %q, want tenant-storage", hr.Spec.StorageNamespace)
		}
		if hr.Spec.Install == nil || !hr.Spec.Install.CreateNamespace || hr.Spec.Install.CRDs != fluxv2.CreateReplace {
			t.Errorf("install = %+v, want createNamespace=true and crds=CreateReplace", hr.Spec.Install)
		}
		if len(hr.Spec.PostRenderers) != 1 || hr.Spec.PostRenderers[0].Kustomize == nil {
			t.Errorf("postRenderers = %+v, want 1 kustomize postRenderer", hr.Spec.PostRenderers)
		}
		if len(hr.Spec.ValuesFrom) != 1 || hr.Spec.ValuesFrom[0].Name != "extra-values" {
			t.Errorf("valuesFrom = %+v, want extra-values", hr.Spec.ValuesFrom)
		}
		if len(hr.Spec.DependsOn) != 2 || hr.Spec.DependsOn[0].Name != "local-empty-ns" || hr.Spec.DependsOn[1].Namespace != "tenant-a" {
			t.Errorf("dependsOn = %+v, want same-namespace dependencies preserved", hr.Spec.DependsOn)
		}
	})

	t.Run("accepts explicit matching serviceAccountName, empty string, and nil on already-stamped HelmRelease", func(t *testing.T) {
		for name, patch := range map[string]map[string]interface{}{
			"explicit matching": {"serviceAccountName": execID},
			"explicit empty":    {"serviceAccountName": ""},
			"explicit nil":      {"serviceAccountName": nil},
		} {
			t.Run(name, func(t *testing.T) {
				hr, release, pck, rendered, mod := baseInputs(patch, "tenant-a")
				hr.Spec.ServiceAccountName = execID
				if err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, execID); err != nil {
					t.Fatalf("expected %s to succeed, got %v", name, err)
				}
				if hr.Spec.ServiceAccountName != execID {
					t.Fatalf("serviceAccountName = %q, want %q", hr.Spec.ServiceAccountName, execID)
				}
			})
		}
	})

	t.Run("rejects explicit nil serviceAccountName when existing HelmRelease has divergent serviceAccountName", func(t *testing.T) {
		hr, release, pck, rendered, mod := baseInputs(map[string]interface{}{"serviceAccountName": nil}, "tenant-a")
		hr.Spec.ServiceAccountName = "evil-sa"
		err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, execID)
		if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
			t.Fatalf("expected ErrNamespaceBoundary when nil retains divergent existing serviceAccountName, got %v", err)
		}
	})

	t.Run("rejects divergent serviceAccountName across Config, Package, and Release overrides including case-folded keys", func(t *testing.T) {
		// 1. Config.spec.specPatch
		for name, rawCfgPatch := range map[string]string{
			"Config lowercase serviceAccountName":   `{"serviceAccountName":"platform-admin"}`,
			"Config case-folded ServiceAccountName": `{"ServiceAccountName":"evil-sa"}`,
		} {
			t.Run(name, func(t *testing.T) {
				cfgStore := configstore.New()
				if err := cfgStore.AddConfigs(&kv1alpha1.ConfigList{Items: []kv1alpha1.Config{{
					ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "conf"},
					Spec:       kv1alpha1.ConfigSpec{SpecPatch: &apiextensionsv1.JSON{Raw: []byte(rawCfgPatch)}},
				}}}, "kubocd"); err != nil {
					t.Fatal(err)
				}
				hr, release, pck, rendered, mod := baseInputs(nil, "tenant-a")
				err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, cfgStore, execID)
				if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
					t.Fatalf("expected ErrNamespaceBoundary for %s, got %v", name, err)
				}
			})
		}

		// 2. Package module.specPatch (including case-folded keys)
		for name, pkgPatch := range map[string]map[string]interface{}{
			"Package serviceAccountName":                    {"serviceAccountName": "evil-sa"},
			"Package case-folded ServiceAccountName":        {"ServiceAccountName": "evil-sa"},
			"Package lowercase serviceaccountname":          {"serviceaccountname": "evil-sa"},
			"Package ServiceAccountName with nil lowercase": {"ServiceAccountName": "evil-sa", "serviceAccountName": nil},
		} {
			t.Run(name, func(t *testing.T) {
				hr, release, pck, rendered, mod := baseInputs(pkgPatch, "tenant-a")
				err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, execID)
				if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
					t.Fatalf("expected ErrNamespaceBoundary for %s, got %v", name, err)
				}
			})
		}

		// 3. Release.spec.moduleOverrides[].specPatch (including case-folded keys)
		for name, rawOvrPatch := range map[string]string{
			"Release override serviceAccountName":             `{"serviceAccountName":"evil-sa"}`,
			"Release override case-folded ServiceAccountName": `{"ServiceAccountName":"evil-sa"}`,
		} {
			t.Run(name, func(t *testing.T) {
				hr, release, pck, rendered, mod := baseInputs(nil, "tenant-a")
				release.Spec.ModuleOverrides = []kv1alpha1.ModuleOverrideSpec{{
					Module:    "main",
					SpecPatch: &apiextensionsv1.JSON{Raw: []byte(rawOvrPatch)},
				}}
				err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, execID)
				if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
					t.Fatalf("expected ErrNamespaceBoundary for %s, got %v", name, err)
				}
			})
		}
	})

	t.Run("rejects kubeConfig secretRef, kubeConfig configMapRef, and cross-namespace dependsOn", func(t *testing.T) {
		escapePatches := map[string]map[string]interface{}{
			"kubeConfig secretRef": {
				"kubeConfig": map[string]interface{}{
					"secretRef": map[string]interface{}{"name": "remote-cluster"},
				},
			},
			"kubeConfig configMapRef": {
				"kubeConfig": map[string]interface{}{
					"configMapRef": map[string]interface{}{"name": "workload-identity-cfg"},
				},
			},
			"case-folded KubeConfig": {
				"KubeConfig": map[string]interface{}{
					"secretRef": map[string]interface{}{"name": "remote-cluster"},
				},
			},
			"cross-namespace dependsOn": {
				"dependsOn": []interface{}{
					map[string]interface{}{"name": "probe-hr", "namespace": "tenant-b"},
				},
			},
			"mixed same-ns and cross-ns dependsOn": {
				"dependsOn": []interface{}{
					map[string]interface{}{"name": "local-hr", "namespace": "tenant-a"},
					map[string]interface{}{"name": "foreign-hr", "namespace": "kube-system"},
				},
			},
		}
		for name, patch := range escapePatches {
			t.Run(name, func(t *testing.T) {
				hr, release, pck, rendered, mod := baseInputs(patch, "tenant-a")
				err := PopulateHelmRelease(hr, release, pck, rendered, "kcd-demo", mod, map[string]string{"main": "demo-main"}, store, execID)
				if !errors.Is(err, kubopackage.ErrNamespaceBoundary) {
					t.Fatalf("expected ErrNamespaceBoundary for %s, got %v", name, err)
				}
			})
		}
	})
}

func TestSyncOwnedHelmReleaseExecutionIdentityEarlyRePin(t *testing.T) {
	const execID = "kubocd-deployer"
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}
	withExecutionIdentity := func(r *ReleaseReconciler) {
		r.OCIRepositoryOptions.ExecutionIdentity = execID
	}

	t.Run("re-pins unpinned HelmRelease and strips cross-ns dependsOn while Release is suspended without touching foreign HelmRelease", func(t *testing.T) {
		ownedHR := readyHelmRelease()
		ownedHR.Spec.ServiceAccountName = ""
		ownedHR.Spec.DependsOn = []fluxv2.DependencyReference{
			{Name: "same-ns-empty", Namespace: ""},
			{Name: "foreign-secret-probe", Namespace: "tenant-b"},
			{Name: "same-ns-explicit", Namespace: "apps"},
		}
		foreignHR := &fluxv2.HelmRelease{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "foreign-hr", UID: "foreign-uid"},
			Spec: fluxv2.HelmReleaseSpec{
				ServiceAccountName: "custom-foreign-sa",
				DependsOn:          []fluxv2.DependencyReference{{Name: "ext", Namespace: "tenant-b"}},
			},
		}

		manifest := fmt.Sprintf(afterRenderPackage, "", "")
		bed := newReleaseTestbed(t, manifest, "", afterRenderContext, withExecutionIdentity, withObjects(t, ownedHR, foreignHR))

		rel := getDemo(t, bed)
		rel.Spec.Suspended = true
		if err := bed.client.Update(context.Background(), rel); err != nil {
			t.Fatal(err)
		}

		got := bed.reconcile(t)
		if got.err != nil || bed.phase(t) != kv1alpha1.ReleasePhaseSuspended {
			t.Fatalf("suspended reconcile: err=%v phase=%q, want nil and SUSPENDED", got.err, bed.phase(t))
		}

		afterOwned := &fluxv2.HelmRelease{}
		if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-main"}, afterOwned); err != nil {
			t.Fatal(err)
		}
		if afterOwned.Spec.ServiceAccountName != execID {
			t.Fatalf("owned HelmRelease serviceAccountName = %q, want %q", afterOwned.Spec.ServiceAccountName, execID)
		}
		wantDeps := []fluxv2.DependencyReference{
			{Name: "same-ns-empty", Namespace: ""},
			{Name: "same-ns-explicit", Namespace: "apps"},
		}
		if !reflect.DeepEqual(afterOwned.Spec.DependsOn, wantDeps) {
			t.Fatalf("owned HelmRelease dependsOn = %+v, want %+v", afterOwned.Spec.DependsOn, wantDeps)
		}

		afterForeign := &fluxv2.HelmRelease{}
		if err := bed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "foreign-hr"}, afterForeign); err != nil {
			t.Fatal(err)
		}
		if afterForeign.Spec.ServiceAccountName != "custom-foreign-sa" || len(afterForeign.Spec.DependsOn) != 1 {
			t.Fatalf("foreign HelmRelease was unexpectedly modified: %+v", afterForeign.Spec)
		}
	})

	t.Run("re-pins unpinned HelmRelease and clears cross-ns-only dependsOn to nil even when ValidateDurations or package fetch fails", func(t *testing.T) {
		scheme := runtime.NewScheme()
		if err := kv1alpha1.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		if err := fluxv2.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		if err := sourcev1.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}

		for _, mode := range []string{"invalid duration", "waiting on unready package source"} {
			t.Run(mode, func(t *testing.T) {
				rel := &kv1alpha1.Release{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:  "apps",
						Name:       "demo",
						UID:        "demo",
						Finalizers: []string{global.FinalizerName},
					},
					Spec: kv1alpha1.ReleaseSpec{
						Package: kv1alpha1.PackageSourceSpec{
							Repository: "ghcr.io/kubocd/demo",
							Tag:        "0.1.0",
							Interval:   kv1alpha1.NewDuration(5 * time.Minute),
						},
					},
				}
				if mode == "invalid duration" {
					if err := json.Unmarshal([]byte(`"9999999h"`), &rel.Spec.Package.Interval); err != nil {
						t.Fatal(err)
					}
				}
				ownedHR := &fluxv2.HelmRelease{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:       "apps",
						Name:            "demo-main",
						UID:             "hr-uid-1",
						OwnerReferences: []metav1.OwnerReference{demoOwner},
					},
					Spec: fluxv2.HelmReleaseSpec{
						ServiceAccountName: "legacy-privileged-sa",
						DependsOn:          []fluxv2.DependencyReference{{Name: "cross", Namespace: "kube-system"}},
					},
				}
				cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rel).WithObjects(rel, ownedHR).Build()
				store := configstore.New()
				rec := &ReleaseReconciler{
					Client:               cl,
					EventRecorder:        record.NewFakeRecorder(10),
					Logger:               logr.Discard(),
					ConfigStore:          store,
					RoleStore:            rolestore.New(store, logr.Discard()),
					OCIRepositoryOptions: OCIRepositoryOptions{ExecutionIdentity: execID},
				}
				_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}})
				if err != nil {
					t.Fatalf("unexpected reconcile error: %v", err)
				}

				afterHR := &fluxv2.HelmRelease{}
				if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-main"}, afterHR); err != nil {
					t.Fatal(err)
				}
				if afterHR.Spec.ServiceAccountName != execID {
					t.Fatalf("serviceAccountName = %q, want %q", afterHR.Spec.ServiceAccountName, execID)
				}
				if afterHR.Spec.DependsOn != nil {
					t.Fatalf("dependsOn = %+v, want nil when all entries were cross-namespace", afterHR.Spec.DependsOn)
				}
			})
		}
	})
}

func newKubeConfigGuardTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		kv1alpha1.AddToScheme,
		fluxv2.AddToScheme,
		sourcev1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func TestSyncOwnedHelmReleaseExecutionIdentityKubeConfigFailClosed(t *testing.T) {
	const execID = "kubocd-deployer"
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}
	scheme := newKubeConfigGuardTestScheme(t)
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "apps",
			Name:       "demo",
			UID:        "demo",
			Finalizers: []string{global.FinalizerName},
		},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{
				Repository: "ghcr.io/kubocd/demo",
				Tag:        "0.1.0",
				Interval:   kv1alpha1.NewDuration(5 * time.Minute),
			},
		},
	}
	remoteHR := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "apps",
			Name:            "demo-a-remote",
			UID:             "hr-remote-uid",
			Finalizers:      []string{"test.kubocd.io/hold"},
			OwnerReferences: []metav1.OwnerReference{demoOwner},
		},
		Spec: fluxv2.HelmReleaseSpec{
			ServiceAccountName: "remote-sa",
			KubeConfig: &fluxmeta.KubeConfigReference{
				SecretRef: &fluxmeta.SecretKeyReference{Name: "remote-kubeconfig"},
			},
		},
	}
	siblingLocalHR := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "apps",
			Name:            "demo-z-local",
			UID:             "hr-local-uid",
			OwnerReferences: []metav1.OwnerReference{demoOwner},
		},
		Spec: fluxv2.HelmReleaseSpec{
			ServiceAccountName: "legacy-privileged-sa",
			DependsOn: []fluxv2.DependencyReference{
				{Name: "same-ns-dep", Namespace: ""},
				{Name: "cross-ns-dep", Namespace: "kube-system"},
			},
		},
	}

	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rel).WithObjects(rel, remoteHR, siblingLocalHR).Build()
	var hrPatches, ociWrites int
	trackedClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*sourcev1.OCIRepository); ok {
				ociWrites++
			}
			return c.Create(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			switch obj.(type) {
			case *fluxv2.HelmRelease:
				hrPatches++
			case *sourcev1.OCIRepository:
				ociWrites++
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	store := configstore.New()
	rec := &ReleaseReconciler{
		Client:               trackedClient,
		EventRecorder:        record.NewFakeRecorder(10),
		Logger:               logr.Discard(),
		ConfigStore:          store,
		RoleStore:            rolestore.New(store, logr.Discard()),
		ServerRoot:           t.TempDir(),
		OCIRepositoryOptions: OCIRepositoryOptions{ExecutionIdentity: execID},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}}

	// 1. Live reconcile suspends the kubeConfig HelmRelease in place, still re-pins sibling local HelmReleases,
	// and fails closed with fatal NamespaceBoundary without creating OCIRepository.
	if _, err := rec.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("expected fatal non-retrying NamespaceBoundary error (err == nil), got %v", err)
	}
	if hrPatches != 2 || ociWrites != 0 {
		t.Fatalf("expected 2 HelmRelease patches (suspend remote + re-pin sibling) and 0 OCIRepository writes, got hrPatches=%d ociWrites=%d", hrPatches, ociWrites)
	}
	afterRel := &kv1alpha1.Release{}
	if err := baseClient.Get(context.Background(), req.NamespacedName, afterRel); err != nil {
		t.Fatal(err)
	}
	if afterRel.Status.Phase != kv1alpha1.ReleasePhaseError || !strings.Contains(afterRel.Status.Message, "has kubeConfig set") {
		t.Fatalf("unexpected Release status: phase=%q message=%q", afterRel.Status.Phase, afterRel.Status.Message)
	}
	afterRemote := &fluxv2.HelmRelease{}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-a-remote"}, afterRemote); err != nil {
		t.Fatal(err)
	}
	if !afterRemote.Spec.Suspend || afterRemote.Spec.KubeConfig == nil || afterRemote.Spec.ServiceAccountName != "remote-sa" {
		t.Fatalf("expected remote HelmRelease suspended in place without wiping kubeConfig, got %+v", afterRemote.Spec)
	}
	afterSibling := &fluxv2.HelmRelease{}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-z-local"}, afterSibling); err != nil {
		t.Fatal(err)
	}
	if afterSibling.Spec.ServiceAccountName != execID || len(afterSibling.Spec.DependsOn) != 1 || afterSibling.Spec.DependsOn[0].Name != "same-ns-dep" {
		t.Fatalf("expected sibling local HelmRelease re-pinned and cross-ns dependsOn stripped, got %+v", afterSibling.Spec)
	}
}

func TestSyncOwnedHelmReleaseExecutionIdentityKubeConfigRecoveryAndDelete(t *testing.T) {
	const execID = "kubocd-deployer"
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}
	scheme := newKubeConfigGuardTestScheme(t)
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "apps",
			Name:       "demo",
			UID:        "demo",
			Finalizers: []string{global.FinalizerName},
		},
		Spec: kv1alpha1.ReleaseSpec{
			Package: kv1alpha1.PackageSourceSpec{
				Repository: "ghcr.io/kubocd/demo",
				Tag:        "0.1.0",
				Interval:   kv1alpha1.NewDuration(5 * time.Minute),
			},
		},
	}
	remoteHR := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "apps",
			Name:            "demo-a-remote",
			UID:             "hr-remote-uid",
			Finalizers:      []string{"test.kubocd.io/hold"},
			OwnerReferences: []metav1.OwnerReference{demoOwner},
		},
		Spec: fluxv2.HelmReleaseSpec{
			ServiceAccountName: "remote-sa",
			KubeConfig: &fluxmeta.KubeConfigReference{
				SecretRef: &fluxmeta.SecretKeyReference{Name: "remote-kubeconfig"},
			},
		},
	}
	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rel).WithObjects(rel, remoteHR).Build()
	var hrPatches int
	trackedClient := interceptor.NewClient(baseClient, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*fluxv2.HelmRelease); ok {
				hrPatches++
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	store := configstore.New()
	rec := &ReleaseReconciler{
		Client:               trackedClient,
		EventRecorder:        record.NewFakeRecorder(10),
		Logger:               logr.Discard(),
		ConfigStore:          store,
		RoleStore:            rolestore.New(store, logr.Discard()),
		ServerRoot:           t.TempDir(),
		OCIRepositoryOptions: OCIRepositoryOptions{ExecutionIdentity: execID},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}}

	// 1. Admin removing the offending kubeConfig HelmRelease unblocks reconciliation to WAIT_OCI.
	liveRemote := &fluxv2.HelmRelease{}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-a-remote"}, liveRemote); err != nil {
		t.Fatal(err)
	}
	liveRemote.Finalizers = nil
	if err := baseClient.Update(context.Background(), liveRemote); err != nil {
		t.Fatal(err)
	}
	if err := baseClient.Delete(context.Background(), liveRemote); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile after admin removed kubeConfig HelmRelease failed: %v", err)
	}
	afterRel := &kv1alpha1.Release{}
	if err := baseClient.Get(context.Background(), req.NamespacedName, afterRel); err != nil {
		t.Fatal(err)
	}
	if afterRel.Status.Phase != kv1alpha1.ReleasePhaseWaitOci {
		t.Fatalf("expected Release phase WAIT_OCI after removing kubeConfig HelmRelease, got %q", afterRel.Status.Phase)
	}

	// 2. Deleting the Release while a non-terminating kubeConfig HelmRelease exists suspends it
	// and fails closed before reconcileDelete can trigger Flux uninstall, while a sibling unpinned
	// local HelmRelease is pinned to executionIdentity in the same pass.
	heldRemote := remoteHR.DeepCopy()
	heldRemote.ResourceVersion = ""
	if err := baseClient.Create(context.Background(), heldRemote); err != nil {
		t.Fatal(err)
	}
	unpinnedLocal := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "apps",
			Name:            "demo-z-local",
			UID:             "hr-local-delete-uid",
			Finalizers:      []string{"test.kubocd.io/hold"},
			OwnerReferences: []metav1.OwnerReference{demoOwner},
		},
		Spec: fluxv2.HelmReleaseSpec{
			ServiceAccountName: "",
		},
	}
	if err := baseClient.Create(context.Background(), unpinnedLocal); err != nil {
		t.Fatal(err)
	}
	hrPatches = 0
	if err := baseClient.Delete(context.Background(), afterRel); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("delete reconcile with kubeConfig HelmRelease failed unexpectedly: %v", err)
	}
	if hrPatches != 2 {
		t.Fatalf("expected 2 HelmRelease patches (suspend kubeConfig + pin unpinned local), got %d", hrPatches)
	}
	afterHeld := &fluxv2.HelmRelease{}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-a-remote"}, afterHeld); err != nil {
		t.Fatal(err)
	}
	if !afterHeld.DeletionTimestamp.IsZero() {
		t.Fatal("expected kubeConfig HelmRelease not to be deleted before admin intervention")
	}
	if !afterHeld.Spec.Suspend || afterHeld.Spec.ServiceAccountName != "remote-sa" || afterHeld.Spec.KubeConfig == nil {
		t.Fatalf("expected non-terminating kubeConfig HelmRelease suspended in place, got %+v", afterHeld.Spec)
	}
	afterLocal := &fluxv2.HelmRelease{}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-z-local"}, afterLocal); err != nil {
		t.Fatal(err)
	}
	if afterLocal.Spec.ServiceAccountName != execID {
		t.Fatalf("expected unpinned local HelmRelease pinned to %q before delete, got %q", execID, afterLocal.Spec.ServiceAccountName)
	}

	// 3. Once the offending kubeConfig HelmRelease is already terminating (admin initiated delete),
	// reconcile does not mutate its spec mid-uninstall and deletes the now-pinned local HelmRelease.
	if err := baseClient.Delete(context.Background(), afterHeld); err != nil {
		t.Fatal(err)
	}
	hrPatches = 0
	if _, err := rec.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("delete reconcile after terminating kubeConfig HelmRelease failed: %v", err)
	}
	if hrPatches != 0 {
		t.Fatalf("expected 0 HelmRelease patches once local is pinned and remote is terminating, got %d", hrPatches)
	}
	if err := baseClient.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-z-local"}, afterLocal); err != nil {
		t.Fatal(err)
	}
	if afterLocal.DeletionTimestamp.IsZero() {
		t.Fatal("expected reconcileDelete to issue Delete on the pinned local HelmRelease")
	}
}

func TestSyncOwnedHelmReleaseSuspendsChartRefAndCrossNamespaceSourceRef(t *testing.T) {
	const execID = "kubocd-deployer"
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}
	scheme := newKubeConfigGuardTestScheme(t)

	for _, tc := range []struct {
		name        string
		offendingHR *fluxv2.HelmRelease
		wantSubstr  string
	}{
		{
			name: "chartRef set",
			offendingHR: &fluxv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       "apps",
					Name:            "demo-a-chartref",
					UID:             "hr-chartref-uid",
					OwnerReferences: []metav1.OwnerReference{demoOwner},
				},
				Spec: fluxv2.HelmReleaseSpec{
					ChartRef: &fluxv2.CrossNamespaceSourceReference{
						Kind:      "OCIRepository",
						Name:      "foreign-oci",
						Namespace: "other-ns",
					},
				},
			},
			wantSubstr: "has chartRef set",
		},
		{
			name: "cross-namespace chart sourceRef set",
			offendingHR: &fluxv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       "apps",
					Name:            "demo-a-crossns",
					UID:             "hr-crossns-uid",
					OwnerReferences: []metav1.OwnerReference{demoOwner},
				},
				Spec: fluxv2.HelmReleaseSpec{
					Chart: &fluxv2.HelmChartTemplate{
						Spec: fluxv2.HelmChartTemplateSpec{
							Chart: "demo",
							SourceRef: fluxv2.CrossNamespaceObjectReference{
								Kind:      sourcev1.HelmRepositoryKind,
								Name:      "foreign-repo",
								Namespace: "other-ns",
							},
						},
					},
				},
			},
			wantSubstr: "has cross-namespace chart sourceRef set",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel := &kv1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:  "apps",
					Name:       "demo",
					UID:        "demo",
					Finalizers: []string{global.FinalizerName},
				},
				Spec: kv1alpha1.ReleaseSpec{
					Package: kv1alpha1.PackageSourceSpec{
						Repository: "ghcr.io/kubocd/demo",
						Tag:        "0.1.0",
						Interval:   kv1alpha1.NewDuration(5 * time.Minute),
					},
				},
			}
			siblingLocal := &fluxv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       "apps",
					Name:            "demo-z-local",
					UID:             "hr-local-uid",
					OwnerReferences: []metav1.OwnerReference{demoOwner},
				},
				Spec: fluxv2.HelmReleaseSpec{ServiceAccountName: "legacy-sa"},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rel).
				WithObjects(rel, tc.offendingHR, siblingLocal).Build()
			store := configstore.New()
			rec := &ReleaseReconciler{
				Client:               cl,
				EventRecorder:        record.NewFakeRecorder(10),
				Logger:               logr.Discard(),
				ConfigStore:          store,
				RoleStore:            rolestore.New(store, logr.Discard()),
				ServerRoot:           t.TempDir(),
				OCIRepositoryOptions: OCIRepositoryOptions{ExecutionIdentity: execID},
			}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}}
			if _, err := rec.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("expected fatal NamespaceBoundary error, got %v", err)
			}
			afterRel := &kv1alpha1.Release{}
			if err := cl.Get(context.Background(), req.NamespacedName, afterRel); err != nil {
				t.Fatal(err)
			}
			if afterRel.Status.Phase != kv1alpha1.ReleasePhaseError || !strings.Contains(afterRel.Status.Message, tc.wantSubstr) {
				t.Fatalf("unexpected Release status: phase=%q message=%q", afterRel.Status.Phase, afterRel.Status.Message)
			}
			afterOffending := &fluxv2.HelmRelease{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: tc.offendingHR.Name}, afterOffending); err != nil {
				t.Fatal(err)
			}
			if !afterOffending.Spec.Suspend {
				t.Fatalf("expected offending HelmRelease %s to be suspended", tc.offendingHR.Name)
			}
			afterSibling := &fluxv2.HelmRelease{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-z-local"}, afterSibling); err != nil {
				t.Fatal(err)
			}
			if afterSibling.Spec.ServiceAccountName != execID {
				t.Fatalf("expected sibling local HelmRelease pinned to %q, got %q", execID, afterSibling.Spec.ServiceAccountName)
			}

			// Deleting the Release after normal migration suspended the offending chartRef/cross-ns sourceRef
			// HelmRelease holds Release finalization fail-closed (preventing Flux from skipping helm uninstall
			// on a suspended HelmRelease and silently orphaning workloads) until admin removes the offending HR.
			if err := cl.Delete(context.Background(), afterRel); err != nil {
				t.Fatal(err)
			}
			if _, err := rec.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("delete reconcile error: %v", err)
			}
			stillPresentRel := &kv1alpha1.Release{}
			if err := cl.Get(context.Background(), req.NamespacedName, stillPresentRel); err != nil {
				t.Fatalf("expected Release deletion held fail-closed while offending %s HelmRelease exists: %v", tc.name, err)
			}
			if !slices.Contains(stillPresentRel.Finalizers, global.FinalizerName) {
				t.Fatalf("expected Release finalizer retained while offending %s HelmRelease exists", tc.name)
			}
			afterDelHR := &fluxv2.HelmRelease{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: tc.offendingHR.Name}, afterDelHR); err != nil {
				t.Fatal(err)
			}
			if !afterDelHR.Spec.Suspend || !afterDelHR.DeletionTimestamp.IsZero() {
				t.Fatalf("expected offending %s HelmRelease kept suspended and not deleted before admin cleanup, got suspend=%t del=%v",
					tc.name, afterDelHR.Spec.Suspend, afterDelHR.DeletionTimestamp)
			}
		})
	}
}

func TestSyncOwnedOciRepositoryPolicyEnforcedBeforeEarlyReturns(t *testing.T) {
	const execID = "kubocd-deployer"
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}
	scheme := newKubeConfigGuardTestScheme(t)

	for _, earlyPath := range []string{"connections-gate-disabled", "invalid-duration", "deleting"} {
		t.Run(earlyPath, func(t *testing.T) {
			rel := &kv1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:  "apps",
					Name:       "demo",
					UID:        "demo",
					Finalizers: []string{global.FinalizerName},
				},
				Spec: kv1alpha1.ReleaseSpec{
					Package: kv1alpha1.PackageSourceSpec{
						Repository: "ghcr.io/approved/demo",
						Tag:        "0.1.0",
						Interval:   kv1alpha1.NewDuration(5 * time.Minute),
					},
				},
			}
			switch earlyPath {
			case "connections-gate-disabled":
				rel.Spec.OutputAllowedNamespaces = map[string]kv1alpha1.AllowedNamespaces{"out": {"apps"}}
			case "invalid-duration":
				if err := json.Unmarshal([]byte(`"9999999h"`), &rel.Spec.Package.Interval); err != nil {
					t.Fatal(err)
				}
			}
			violatingOCI := &sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       "apps",
					Name:            fmt.Sprintf(OciRepositoryNameFormat, "demo"),
					UID:             "oci-violating-uid",
					Finalizers:      []string{"test.kubocd.io/hold"},
					OwnerReferences: []metav1.OwnerReference{demoOwner},
				},
				Spec: sourcev1.OCIRepositorySpec{
					URL:            "oci://untrusted.example/evil",
					Provider:       sourcev1.AmazonOCIProvider,
					CertSecretRef:  &fluxmeta.LocalObjectReference{Name: "tenant-ca"},
					ProxySecretRef: &fluxmeta.LocalObjectReference{Name: "tenant-proxy"},
					Insecure:       true,
					Suspend:        false,
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rel).
				WithObjects(rel, violatingOCI).Build()
			if earlyPath == "deleting" {
				if err := cl.Delete(context.Background(), rel); err != nil {
					t.Fatal(err)
				}
			}
			store := configstore.New()
			if err := store.AddConfigs(&kv1alpha1.ConfigList{
				Items: []kv1alpha1.Config{{
					ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
					Spec:       kv1alpha1.ConfigSpec{AllowedPackageSources: []string{"ghcr.io/approved/"}},
				}},
			}, "kubocd"); err != nil {
				t.Fatal(err)
			}
			rec := &ReleaseReconciler{
				Client:          cl,
				EventRecorder:   record.NewFakeRecorder(10),
				Logger:          logr.Discard(),
				ConfigStore:     store,
				RoleStore:       rolestore.New(store, logr.Discard()),
				ServerRoot:      t.TempDir(),
				ConnectionsGate: false,
				OCIRepositoryOptions: OCIRepositoryOptions{
					ExecutionIdentity:      execID,
					RestrictPackageSources: true,
				},
			}
			_, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}})
			if err != nil {
				t.Fatalf("unexpected error on %s: %v", earlyPath, err)
			}
			afterOCI := &sourcev1.OCIRepository{}
			if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: violatingOCI.Name}, afterOCI); err != nil {
				t.Fatal(err)
			}
			if !afterOCI.Spec.Suspend || afterOCI.Spec.Insecure || afterOCI.Spec.CertSecretRef != nil || afterOCI.Spec.ProxySecretRef != nil {
				t.Fatalf("%s: expected violating OCIRepository suspended and sanitized early, got %+v", earlyPath, afterOCI.Spec)
			}
		})
	}

	t.Run("redirect mismatch on existing OCIRepository does not exempt provider, insecure, or certSecretRef during early return", func(t *testing.T) {
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "apps",
				Name:       "demo",
				UID:        "demo",
				Finalizers: []string{global.FinalizerName},
			},
			Spec: kv1alpha1.ReleaseSpec{
				Package: kv1alpha1.PackageSourceSpec{
					Repository: "corp-mirror/app",
					Tag:        "1.0.0",
					Interval:   kv1alpha1.NewDuration(5 * time.Minute),
				},
				OutputAllowedNamespaces: map[string]kv1alpha1.AllowedNamespaces{"out": {"apps"}},
			},
		}
		mismatchedOCI := &sourcev1.OCIRepository{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "apps",
				Name:            fmt.Sprintf(OciRepositoryNameFormat, "demo"),
				UID:             "oci-mismatch-uid",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: sourcev1.OCIRepositorySpec{
				URL:            "oci://ghcr.io/approved/unrelated",
				Provider:       sourcev1.AmazonOCIProvider,
				CertSecretRef:  &fluxmeta.LocalObjectReference{Name: "corp-ca"},
				ProxySecretRef: &fluxmeta.LocalObjectReference{Name: "corp-proxy"},
				Insecure:       true,
				Suspend:        false,
			},
		}
		store := configstore.New()
		if err := store.AddConfigs(&kv1alpha1.ConfigList{
			Items: []kv1alpha1.Config{{
				ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "cfg"},
				Spec: kv1alpha1.ConfigSpec{
					AllowedPackageSources: []string{"ghcr.io/approved/", "123456.dkr.ecr.eu-west-1.amazonaws.com/corp/"},
					PackageRedirects: []*kv1alpha1.PackageRedirectSpec{{
						OldPrefix: "corp-mirror/",
						NewPrefix: "123456.dkr.ecr.eu-west-1.amazonaws.com/corp/",
						OciAddOn: kv1alpha1.OciAddOn{
							Provider:       sourcev1.AmazonOCIProvider,
							CertSecretRef:  &fluxmeta.LocalObjectReference{Name: "corp-ca"},
							ProxySecretRef: &fluxmeta.LocalObjectReference{Name: "corp-proxy"},
							Insecure:       true,
						},
					}},
				},
			}},
		}, "kubocd"); err != nil {
			t.Fatal(err)
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rel).WithObjects(rel, mismatchedOCI).Build()
		rec := &ReleaseReconciler{
			Client:          cl,
			EventRecorder:   record.NewFakeRecorder(10),
			Logger:          logr.Discard(),
			ConfigStore:     store,
			RoleStore:       rolestore.New(store, logr.Discard()),
			ServerRoot:      t.TempDir(),
			ConnectionsGate: false,
			OCIRepositoryOptions: OCIRepositoryOptions{
				ExecutionIdentity:      execID,
				RestrictPackageSources: true,
			},
		}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "apps", Name: "demo"}}); err != nil {
			t.Fatalf("unexpected reconcile error: %v", err)
		}
		afterOCI := &sourcev1.OCIRepository{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: mismatchedOCI.Name}, afterOCI); err != nil {
			t.Fatal(err)
		}
		if !afterOCI.Spec.Suspend || afterOCI.Spec.Insecure || afterOCI.Spec.CertSecretRef != nil || afterOCI.Spec.ProxySecretRef != nil {
			t.Fatalf("expected redirect-mismatched OCIRepository to be suspended and stripped on early return, got %+v", afterOCI.Spec)
		}
	})
}

func TestOrphanAndChildHelmReleaseDeletionRepinsFromAPIReaderAndEnforcesResourceVersion(t *testing.T) {
	const execID = "kubocd-deployer"
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}

	t.Run("orphan absent from informer cache is re-pinned from APIReader and deleted with UID+ResourceVersion", func(t *testing.T) {
		scheme := newKubeConfigGuardTestScheme(t)
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: "demo"},
			Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseWaitHelmReleases},
		}
		orphan := &fluxv2.HelmRelease{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "demo-orphan", UID: "orphan-uid", ResourceVersion: "10",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: fluxv2.HelmReleaseSpec{
				ServiceAccountName: "legacy-priv-sa",
				DependsOn: []fluxv2.DependencyReference{
					{Name: "cross-ns", Namespace: "kube-system"},
				},
			},
		}

		// Live API store has the orphan, while the informer cache client does NOT return it on List.
		liveStore := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, orphan).Build()
		var patchedBeforeDelete bool
		var deleteRV string
		var deleteUID types.UID
		staleCacheClient := interceptor.NewClient(liveStore, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*fluxv2.HelmReleaseList); ok {
					return nil // Simulate stale informer cache missing demo-orphan.
				}
				return c.List(ctx, list, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if hr, ok := obj.(*fluxv2.HelmRelease); ok && hr.Name == "demo-orphan" {
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					if hr.Spec.ServiceAccountName == execID && len(hr.Spec.DependsOn) == 0 {
						patchedBeforeDelete = true
					}
					return nil
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if hr, ok := obj.(*fluxv2.HelmRelease); ok && hr.Name == "demo-orphan" {
					if !patchedBeforeDelete {
						t.Error("orphan HelmRelease was deleted BEFORE executionIdentity re-pinning")
					}
					do := &client.DeleteOptions{}
					do.ApplyOptions(opts)
					if do.Preconditions != nil && do.Preconditions.UID != nil {
						deleteUID = *do.Preconditions.UID
					}
					if do.Preconditions != nil && do.Preconditions.ResourceVersion != nil {
						deleteRV = *do.Preconditions.ResourceVersion
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		})

		r := &ReleaseReconciler{
			Client:               staleCacheClient,
			APIReader:            liveStore,
			Logger:               logr.Discard(),
			OCIRepositoryOptions: OCIRepositoryOptions{ExecutionIdentity: execID},
		}
		op := &releaseOperation{ctx: context.Background(), logger: logr.Discard(), release: rel, helmRepositoryName: "kcd-demo"}
		_, rerr := r.deleteOrphanHelmReleases(op, map[string]struct{}{})
		if rerr != nil {
			t.Fatalf("deleteOrphanHelmReleases failed: %v", rerr)
		}
		if !patchedBeforeDelete {
			t.Fatal("expected orphan absent from cache to be re-pinned via live APIReader before Delete")
		}
		if deleteUID != "orphan-uid" || deleteRV == "" || deleteRV == "10" {
			t.Fatalf("expected Delete preconditions with UID='orphan-uid' and post-patch RV (>10), got UID=%q RV=%q", deleteUID, deleteRV)
		}
	})

	t.Run("orphan mutated right before Delete fails on ResourceVersion Conflict and re-pins on retry", func(t *testing.T) {
		scheme := newKubeConfigGuardTestScheme(t)
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: "demo"},
			Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseWaitHelmReleases},
		}
		orphan := &fluxv2.HelmRelease{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps", Name: "demo-orphan", UID: "orphan-uid",
				OwnerReferences: []metav1.OwnerReference{demoOwner},
			},
			Spec: fluxv2.HelmReleaseSpec{ServiceAccountName: execID},
		}
		liveStore := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, orphan).Build()
		tamperedOnce := false
		racyClient := interceptor.NewClient(liveStore, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if hr, ok := obj.(*fluxv2.HelmRelease); ok && hr.Name == "demo-orphan" && !tamperedOnce {
					tamperedOnce = true
					live := &fluxv2.HelmRelease{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(hr), live); err != nil {
						return err
					}
					live.Spec.ServiceAccountName = "tampered-priv-sa"
					if err := c.Update(ctx, live); err != nil {
						return err
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		})
		r := &ReleaseReconciler{
			Client:               racyClient,
			APIReader:            liveStore,
			Logger:               logr.Discard(),
			OCIRepositoryOptions: OCIRepositoryOptions{ExecutionIdentity: execID},
		}
		op := &releaseOperation{ctx: context.Background(), logger: logr.Discard(), release: rel, helmRepositoryName: "kcd-demo"}
		_, rerr := r.deleteOrphanHelmReleases(op, map[string]struct{}{})
		if rerr == nil || !strings.Contains(rerr.Error(), "Conflict") {
			t.Fatalf("expected Conflict error when orphan mutated before Delete, got %v", rerr)
		}
		// Still present (NOT deleted under tampered-priv-sa).
		stillThere := &fluxv2.HelmRelease{}
		if err := liveStore.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-orphan"}, stillThere); err != nil {
			t.Fatalf("tampered orphan was wrongly deleted: %v", err)
		}
		// Retry pass re-pins tampered-priv-sa -> execID and deletes cleanly.
		if _, rerr2 := r.deleteOrphanHelmReleases(op, map[string]struct{}{}); rerr2 != nil {
			t.Fatalf("retry deleteOrphanHelmReleases failed: %v", rerr2)
		}
		if err := liveStore.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo-orphan"}, stillThere); !apierrors.IsNotFound(err) {
			t.Fatalf("expected orphan deleted after retry re-pin, got err=%v", err)
		}
	})
}

func TestBlockedOrphanRepinnedAndBoundaryErrorHaltsSiblingDeletes(t *testing.T) {
	const execID = "kubocd-deployer"
	ctrlTrue := true
	demoOwner := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       "demo",
		UID:        "demo",
		Controller: &ctrlTrue,
	}
	scheme := newKubeConfigGuardTestScheme(t)
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "demo", UID: "demo"},
		Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseWaitHelmReleases},
	}
	// demo-app depends on demo-db (so demo-db is blocked), while demo-bad has kubeConfig.
	orphanApp := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "apps", Name: "demo-app", UID: "app-uid",
			OwnerReferences: []metav1.OwnerReference{demoOwner},
		},
		Spec: fluxv2.HelmReleaseSpec{
			ServiceAccountName: "legacy-app-sa",
			DependsOn:          []fluxv2.DependencyReference{{Name: "demo-db"}},
		},
	}
	orphanDB := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "apps", Name: "demo-db", UID: "db-uid",
			OwnerReferences: []metav1.OwnerReference{demoOwner},
		},
		Spec: fluxv2.HelmReleaseSpec{ServiceAccountName: "legacy-db-sa"},
	}
	orphanBad := &fluxv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "apps", Name: "demo-bad", UID: "bad-uid",
			OwnerReferences: []metav1.OwnerReference{demoOwner},
		},
		Spec: fluxv2.HelmReleaseSpec{
			KubeConfig: &fluxmeta.KubeConfigReference{SecretRef: &fluxmeta.SecretKeyReference{Name: "remote"}},
		},
	}
	liveStore := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rel, orphanApp, orphanDB, orphanBad).Build()
	r := &ReleaseReconciler{
		Client:               liveStore,
		APIReader:            liveStore,
		Logger:               logr.Discard(),
		OCIRepositoryOptions: OCIRepositoryOptions{ExecutionIdentity: execID},
	}
	op := &releaseOperation{ctx: context.Background(), logger: logr.Discard(), release: rel, helmRepositoryName: "kcd-demo"}
	_, rerr := r.deleteOrphanHelmReleases(op, map[string]struct{}{})
	if rerr == nil || !errors.Is(rerr, kubopackage.ErrNamespaceBoundary) {
		t.Fatalf("expected ErrNamespaceBoundary, got %v", rerr)
	}
	// demo-bad must be suspended, demo-app AND blocked demo-db must both be re-pinned, and NONE deleted.
	for _, check := range []struct {
		name    string
		wantSA  string
		wantSus bool
	}{
		{"demo-bad", "", true},
		{"demo-app", execID, false},
		{"demo-db", execID, false},
	} {
		got := &fluxv2.HelmRelease{}
		if err := liveStore.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: check.name}, got); err != nil {
			t.Fatalf("expected %s still present after boundary error, got %v", check.name, err)
		}
		if got.Spec.Suspend != check.wantSus || (check.wantSA != "" && got.Spec.ServiceAccountName != check.wantSA) {
			t.Fatalf("%s: got suspend=%v sa=%q, want suspend=%v sa=%q",
				check.name, got.Spec.Suspend, got.Spec.ServiceAccountName, check.wantSus, check.wantSA)
		}
	}
}

func TestSeedRoleStoreOnceLoadsLiveReadyReleasesOnly(t *testing.T) {
	scheme := newKubeConfigGuardTestScheme(t)
	now := metav1.Now()
	readyRel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "db", Generation: 2},
		Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseReady, ObservedGeneration: 2, Roles: []string{"postgres"}},
	}
	notReadyRel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "pending", Generation: 1},
		Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseWaitHelmReleases, ObservedGeneration: 1, Roles: []string{"cache"}},
	}
	deletingRel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "gone", Generation: 1, DeletionTimestamp: &now, Finalizers: []string{global.FinalizerName}},
		Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseReady, ObservedGeneration: 1, Roles: []string{"ghost"}},
	}
	suspendedRel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "paused", Generation: 1},
		Spec:       kv1alpha1.ReleaseSpec{Suspended: true},
		Status:     kv1alpha1.ReleaseStatus{Phase: kv1alpha1.ReleasePhaseReady, ObservedGeneration: 1, Roles: []string{"paused-role"}},
	}
	var listCalls int
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(readyRel, notReadyRel, deletingRel, suspendedRel).Build()
	cl := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*kv1alpha1.ReleaseList); ok {
				listCalls++
			}
			return c.List(ctx, list, opts...)
		},
	})
	store := configstore.New()
	rs := rolestore.New(store, logr.Discard())
	rec := &ReleaseReconciler{
		Client:        cl,
		Logger:        logr.Discard(),
		ConfigStore:   store,
		RoleStore:     rs,
		SeedRoleStore: true,
	}
	if err := rec.seedRoleStoreOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := rec.seedRoleStoreOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if listCalls != 1 {
		t.Fatalf("seedRoleStoreOnce listed Releases %d times, want 1", listCalls)
	}
	consumer := types.NamespacedName{Namespace: "apps", Name: "consumer"}
	if got := rs.MissingDependency(consumer, []string{"postgres"}); got != "" {
		t.Fatalf("expected live READY Release role 'postgres' to be registered, missing=%q", got)
	}
	for _, excluded := range []string{"cache", "ghost", "paused-role"} {
		if got := rs.MissingDependency(consumer, []string{excluded}); got != excluded {
			t.Errorf("non-ready/deleting/suspended role %q must not be registered on seed (missing=%q)", excluded, got)
		}
	}
}

func TestSeedConfigStoreOnceResyncsDeletedConfigOnFailover(t *testing.T) {
	scheme := newKubeConfigGuardTestScheme(t)
	const ctrlNS = "kubocd-system"

	// Simulate pre-start ConfigStore.Init loading a Config before leader election.
	store := configstore.New()
	initial := &kv1alpha1.ConfigList{
		Items: []kv1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: ctrlNS, Name: "platform"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"ghcr.io/org/"},
				TrustedRoleNamespaces: []string{"shared-infra"},
			},
		}},
	}
	if err := store.AddConfigs(initial, ctrlNS); err != nil {
		t.Fatal(err)
	}
	prevVersion := store.Version()

	// Config was deleted while standby: synced cache now holds zero Config objects.
	var listCalls int
	base := fake.NewClientBuilder().WithScheme(scheme).Build()
	cl := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*kv1alpha1.ConfigList); ok {
				listCalls++
			}
			return c.List(ctx, list, opts...)
		},
	})
	published := make(chan event.GenericEvent, 1)
	rec := &ReleaseReconciler{
		Client:          cl,
		Logger:          logr.Discard(),
		ConfigStore:     store,
		SeedConfigStore: true,
		MyPodNamespace:  ctrlNS,
		ConfigPublished: published,
	}
	if err := rec.seedConfigStoreOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := rec.seedConfigStoreOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if listCalls != 1 {
		t.Fatalf("seedConfigStoreOnce listed Configs %d times, want 1", listCalls)
	}
	if store.IsPackageSourceAllowed("ghcr.io/org/app") || len(store.GetTrustedRoleNamespaces()) != 0 {
		t.Fatalf("stale Config remained active after failover sync: allowed=%v trusted=%v",
			store.IsPackageSourceAllowed("ghcr.io/org/app"), store.GetTrustedRoleNamespaces())
	}
	if store.Version() == prevVersion {
		t.Fatal("expected ConfigStore.Version to advance when deleted Config cleared")
	}
	select {
	case <-published:
	default:
		t.Fatal("expected ConfigPublished resync event when ConfigStore changed")
	}
}
