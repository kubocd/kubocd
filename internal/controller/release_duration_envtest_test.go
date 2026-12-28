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
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"kubocd/internal/rolestore"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Release with a duration out of range", func() {
	It("is stored, does not stop the listing of the others, and fails alone with its text kept", func(sctx SpecContext) {
		const ns = "release-durations"
		Expect(k8sClient.Create(sctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		release := func(name string, pck map[string]interface{}, overrides ...interface{}) *unstructured.Unstructured {
			pck["repository"], pck["tag"] = "quay.io/kubocd/packages/demo", "0.1.0"
			spec := map[string]interface{}{"package": pck}
			if len(overrides) > 0 {
				spec["moduleOverrides"] = overrides
			}
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": kv1alpha1.GroupVersion.String(), "kind": "Release",
				"metadata": map[string]interface{}{"name": name, "namespace": ns}, "spec": spec,
			}}
		}
		// The patterns of spec.package refuse a text that is not a duration, a negative one, and hours on timeout
		for name, pck := range map[string]map[string]interface{}{
			"garbage-interval": {"interval": "garbage"}, "negative-interval": {"interval": "-5m"}, "hour-timeout": {"timeout": "9999999h"},
		} {
			Expect(apierrors.IsInvalid(k8sClient.Create(sctx, release(name, pck)))).To(BeTrue(), name)
		}
		// Under v0.6.0 CRD CEL validation, all invalid and out-of-range duration creates are rejected at admission.
		invalid := map[string]struct {
			object *unstructured.Unstructured
			field  []string
			want   string
		}{
			"interval": {release("interval", map[string]interface{}{"interval": "9999999h"}), []string{"package", "interval"},
				`spec.package.interval: "9999999h" is not a duration of at most about 2562047h, such as 90s or 2m30s`},
			"timeout": {release("timeout", map[string]interface{}{"timeout": "9999999999m"}), []string{"package", "timeout"},
				`spec.package.timeout: "9999999999m" is not a duration`},
			"override-timeout": {release("override-timeout", map[string]interface{}{},
				map[string]interface{}{"module": "main", "timeout": "9999999h"}), nil,
				`spec.moduleOverrides[0].timeout: "9999999h" is not a duration`},
			"override-interval": {release("override-interval", map[string]interface{}{},
				map[string]interface{}{"module": "main", "interval": "garbage"}), nil,
				`spec.moduleOverrides[0].interval: "garbage" is not a duration`},
			"override-mixed": {release("override-mixed", map[string]interface{}{},
				map[string]interface{}{"module": "main", "timeout": "abc", "interval": "300s"}), nil,
				`spec.moduleOverrides[0].timeout: "abc" is not a duration`},
		}
		for name, c := range invalid {
			Expect(apierrors.IsInvalid(k8sClient.Create(sctx, c.object.DeepCopy()))).To(BeTrue(), name)
		}
		// moduleOverrides must also reject sub-millisecond Go duration units (ns/us) at admission.
		for _, unit := range []string{"500ns", "10us"} {
			Expect(apierrors.IsInvalid(k8sClient.Create(sctx, release("override-unit-"+unit, map[string]interface{}{},
				map[string]interface{}{"module": "main", "timeout": unit})))).To(BeTrue(), unit)
		}
		// Config.spec.allowedPackageSources admission validation.
		validCfg := &kv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "valid-sources"},
			Spec: kv1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"ghcr.io/org", "registry.local:5000/catalog/", "[::1]:5000/org/"},
			},
		}
		Expect(k8sClient.Create(sctx, validCfg)).To(Succeed())
		for i, badSrc := range []string{
			"oci://ghcr.io/org",
			"ghcr.io/org/../evil",
			"ghcr.io/org//pkg",
			"ghcr.io/org@sha256:abc",
			"ghcr.io/org pkg",
			"ghcr.io/org\\evil",
			"ghcr.io/org?q=1",
			"ghcr.io/org#frag",
			"ghcr.io/org/café",
			"ghcr.io/org/pkg:1.0",
		} {
			badCfg := &kv1alpha1.Config{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "bad-src-" + string(rune('a'+i))},
				Spec:       kv1alpha1.ConfigSpec{AllowedPackageSources: []string{badSrc}},
			}
			Expect(apierrors.IsInvalid(k8sClient.Create(sctx, badCfg))).To(BeTrue(), badSrc)
		}

		// Simulate pre-v0.6.0 Releases already stored in etcd before upgrading to the v0.6.0 CRD.
		crdScheme := runtime.NewScheme()
		Expect(apiextensionsv1.AddToScheme(crdScheme)).To(Succeed())
		crdClient, err := client.New(cfg, client.Options{Scheme: crdScheme})
		Expect(err).NotTo(HaveOccurred())
		crdKey := types.NamespacedName{Name: "releases.kubocd.kubotal.io"}
		originalCRD := &apiextensionsv1.CustomResourceDefinition{}
		Expect(crdClient.Get(sctx, crdKey, originalCRD)).To(Succeed())
		savedVersions := make([]apiextensionsv1.CustomResourceDefinitionVersion, len(originalCRD.Spec.Versions))
		for i := range originalCRD.Spec.Versions {
			originalCRD.Spec.Versions[i].DeepCopyInto(&savedVersions[i])
		}
		restoreCRD := func() {
			current := &apiextensionsv1.CustomResourceDefinition{}
			Expect(crdClient.Get(sctx, crdKey, current)).To(Succeed())
			current.Spec.Versions = savedVersions
			Expect(crdClient.Update(sctx, current)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsInvalid(k8sClient.Create(sctx, release("cel-probe", map[string]interface{}{"interval": "9999999h"}), client.DryRunAll))
			}).WithTimeout(10 * time.Second).Should(BeTrue())
		}
		defer restoreCRD()

		relaxed := originalCRD.DeepCopy()
		specProps := relaxed.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
		pkgProps := specProps["package"].Properties
		for _, field := range []string{"interval", "timeout"} {
			prop := pkgProps[field]
			prop.XValidations = nil
			pkgProps[field] = prop
		}
		overridesProp := specProps["moduleOverrides"]
		overridesProp.XValidations = nil
		specProps["moduleOverrides"] = overridesProp
		Expect(crdClient.Update(sctx, relaxed)).To(Succeed())

		for _, c := range invalid {
			Eventually(func() error {
				return k8sClient.Create(sctx, c.object.DeepCopy())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		}
		restoreCRD()
		Expect(k8sClient.Create(sctx, release("sane", map[string]interface{}{"interval": "5m"}))).To(Succeed())

		releases := &kv1alpha1.ReleaseList{}
		Expect(k8sClient.List(sctx, releases, client.InNamespace(ns))).To(Succeed())
		Expect(releases.Items).To(HaveLen(6))

		informers, err := cache.New(cfg, cache.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		Expect(informers.IndexField(sctx, &kv1alpha1.Connection{}, ReleaseIndexOnOutputConnection, func(o client.Object) []string {
			return OutputConnectionReleaseKeys(o.(*kv1alpha1.Connection))
		})).To(Succeed())
		informerCtx, stop := context.WithCancel(sctx)
		defer stop()
		go func() { _ = informers.Start(informerCtx) }()
		// A Release the informer cannot decode would keep the cache from ever syncing
		cached := &kv1alpha1.ReleaseList{}
		Eventually(func() error {
			listCtx, cancelList := context.WithTimeout(sctx, 5*time.Second)
			defer cancelList()
			return informers.List(listCtx, cached, client.InNamespace(ns))
		}).WithTimeout(20 * time.Second).Should(Succeed())
		Expect(cached.Items).To(HaveLen(6))

		store := configstore.New()
		Expect(store.AddConfigs(&kv1alpha1.ConfigList{}, "kubocd")).To(Succeed())
		reconciler := &ReleaseReconciler{Client: k8sClient, EventRecorder: record.NewFakeRecorder(100), Logger: logr.Discard(),
			ServerRoot: GinkgoT().TempDir(), ConfigStore: store, RoleStore: rolestore.New(store, logr.Discard())}
		for name, c := range invalid {
			key := types.NamespacedName{Namespace: ns, Name: name}
			for range 2 { // The first reconciliation adds the finalizer
				result, err := reconciler.Reconcile(sctx, ctrl.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred(), name)
				Expect(result.RequeueAfter).To(BeZero(), name)
			}
			stored := &unstructured.Unstructured{}
			stored.SetGroupVersionKind(kv1alpha1.GroupVersion.WithKind("Release"))
			Expect(k8sClient.Get(sctx, key, stored)).To(Succeed())
			Expect(stored.GetFinalizers()).To(ContainElement(global.FinalizerName), name)
			field := c.field
			if field == nil {
				field = []string{"moduleOverrides"}
			}
			written, _, _ := unstructured.NestedFieldNoCopy(c.object.Object, append([]string{"spec"}, field...)...)
			kept, _, _ := unstructured.NestedFieldNoCopy(stored.Object, append([]string{"spec"}, field...)...)
			Expect(kept).To(Equal(written), "%s: the text of the user is not kept", name)
			phase, _, _ := unstructured.NestedString(stored.Object, "status", "phase")
			Expect(phase).To(Equal(string(kv1alpha1.ReleasePhaseError)), name)
			observed, _, _ := unstructured.NestedInt64(stored.Object, "status", "observedGeneration")
			Expect(observed).To(Equal(stored.GetGeneration()), name)
			conditions, _, _ := unstructured.NestedSlice(stored.Object, "status", "conditions")
			Expect(conditions).To(ConsistOf(SatisfyAll(
				HaveKeyWithValue("type", "Ready"), HaveKeyWithValue("status", "False"), HaveKeyWithValue("reason", "Failed"),
				HaveKeyWithValue("message", HavePrefix(c.want)),
				HaveKeyWithValue("observedGeneration", BeNumerically("==", stored.GetGeneration())))), name)
		}

		// The sane Release is reconciled from the same API server: it gets its finalizer
		sane := types.NamespacedName{Namespace: ns, Name: "sane"}
		_, _ = reconciler.Reconcile(sctx, ctrl.Request{NamespacedName: sane})
		saneRelease := &kv1alpha1.Release{}
		Expect(k8sClient.Get(sctx, sane, saneRelease)).To(Succeed())
		Expect(saneRelease.Finalizers).To(ContainElement(global.FinalizerName))

		// Every pre-existing invalid Release (including list-item overrides) can be deleted after CRD upgrade
		reconciler.Client, err = client.New(cfg, client.Options{Scheme: scheme.Scheme, Cache: &client.CacheOptions{Reader: informers}})
		Expect(err).NotTo(HaveOccurred())
		for _, name := range []string{"interval", "timeout", "override-timeout", "override-interval", "override-mixed"} {
			key := types.NamespacedName{Namespace: ns, Name: name}
			Expect(k8sClient.Delete(sctx, invalid[name].object)).To(Succeed(), name)
			Eventually(func() bool {
				_, _ = reconciler.Reconcile(sctx, ctrl.Request{NamespacedName: key})
				return apierrors.IsNotFound(k8sClient.Get(sctx, key, &kv1alpha1.Release{}))
			}).WithTimeout(20*time.Second).Should(BeTrue(), name)
		}
	})
})
