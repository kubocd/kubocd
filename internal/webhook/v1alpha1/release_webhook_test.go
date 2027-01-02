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
package v1alpha1

import (
	kubocdv1alpha1 "kubocd/api/v1alpha1"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func protection(protected bool) *bool {
	return &protected
}

const (
	protectedDemo   = "release demo is protected"
	notComputedDemo = "release demo may be protected by its package, and the controller has not computed its protection " +
		"yet: set spec.protected to false to delete it anyway"
)

var _ = Describe("Release webhook", func() {
	DescribeTable("checks spec.protected, observedGeneration, protectedGeneration, and computed status protection on delete",
		func(spec *bool, generation, observed, protectedGen int64, protected bool, printProtected string, refusal string) {
			release := &kubocdv1alpha1.Release{
				ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "apps", Generation: generation},
				Spec:       kubocdv1alpha1.ReleaseSpec{Protected: spec},
				Status: kubocdv1alpha1.ReleaseStatus{
					ObservedGeneration:  observed,
					ProtectedGeneration: protectedGen,
					Protected:           protected,
					PrintProtected:      printProtected,
				},
			}
			_, err := (&ReleaseCustomValidator{logger: logr.Discard()}).ValidateDelete(ctx, release)
			if refusal != "" {
				Expect(err).To(MatchError(refusal), "the deletion is not refused with %q", refusal)
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
		},
		Entry("spec true, protection not computed yet", protection(true), int64(1), int64(0), int64(0), false, "", protectedDemo),
		Entry("spec true, status protected (control)", protection(true), int64(1), int64(1), int64(1), true, "X", protectedDemo),
		Entry("spec true, status unprotected (spec authoritative)", protection(true), int64(1), int64(1), int64(1), false, "-", protectedDemo),
		Entry("spec false, protection not computed yet", protection(false), int64(1), int64(0), int64(0), false, "", ""),
		Entry("spec false, status not computed again since spec was true", protection(false), int64(2), int64(1), int64(1), true, "X", ""),
		Entry("spec false, status unprotected (control)", protection(false), int64(1), int64(1), int64(1), false, "-", ""),
		Entry("spec unset, protection not computed yet", nil, int64(1), int64(0), int64(0), false, "", notComputedDemo),
		Entry("spec unset, status protected", nil, int64(1), int64(1), int64(1), true, "X", protectedDemo),
		Entry("spec unset, status unprotected at matching generation", nil, int64(2), int64(2), int64(2), false, "-", ""),
		Entry("spec unset, legacy status without protectedGeneration refused", nil, int64(2), int64(2), int64(0), false, "-",
			"release demo may be protected by its package, and the controller has not computed its protection yet for generation 2 (protectedGeneration 0): set spec.protected to false to delete it anyway"),
		Entry("spec unset, status unprotected from stale protectedGeneration", nil, int64(2), int64(2), int64(1), false, "-",
			"release demo may be protected by its package, and the controller has not computed its protection yet for generation 2 (protectedGeneration 1): set spec.protected to false to delete it anyway"),
		Entry("spec unset, status unprotected from stale observedGeneration", nil, int64(2), int64(1), int64(2), false, "-",
			"release demo may be protected by its package, and the controller has not computed its protection yet for generation 2 (observed 1): set spec.protected to false to delete it anyway"),
		Entry("spec unset, inconsistent printProtected marker refused", nil, int64(2), int64(2), int64(2), false, "?", protectedDemo),
	)

	It("refuses deleting a Release whose spec generation advanced ahead of status.observedGeneration", func() {
		release := &kubocdv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: "stale-gen", Namespace: "default"},
			Spec: kubocdv1alpha1.ReleaseSpec{
				Package: kubocdv1alpha1.PackageSourceSpec{Repository: "registry.example/packages/demo", Tag: "0.1.0"},
			},
		}
		Expect(k8sClient.Create(ctx, release)).To(Succeed())
		key := types.NamespacedName{Namespace: "default", Name: "stale-gen"}
		Expect(k8sClient.Get(ctx, key, release)).To(Succeed())
		gen1 := release.Generation
		release.Status = kubocdv1alpha1.ReleaseStatus{
			ObservedGeneration:        gen1,
			ProtectedGeneration:       gen1,
			Protected:                 false,
			PrintProtected:            "-",
			HelmReleaseStates:         map[string]kubocdv1alpha1.HelmReleaseState{},
			Dependencies:              []string{},
			Roles:                     []string{},
			WatchedInputConnections:   []kubocdv1alpha1.InputConnectionReference{},
			EffectiveInputConnections: []kubocdv1alpha1.InputConnectionReference{},
		}
		Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())

		// Update spec.package.tag to advance generation ahead of status.protectedGeneration.
		Expect(k8sClient.Get(ctx, key, release)).To(Succeed())
		release.Spec.Package.Tag = "0.2.0"
		Expect(k8sClient.Update(ctx, release)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, release)).To(Succeed())
		Expect(release.Generation).To(BeNumerically(">", gen1))
		Expect(release.Status.ObservedGeneration).To(Equal(gen1))

		Expect(k8sClient.Delete(ctx, release)).To(MatchError(ContainSubstring("has not computed its protection yet for generation")))

		// Observing the generation alone without updating protectedGeneration still fails closed.
		release.Status.ObservedGeneration = release.Generation
		Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())
		Expect(k8sClient.Delete(ctx, release)).To(MatchError(ContainSubstring("protectedGeneration")))

		// Once controller computes protection for the current generation with PrintProtected "-", deletion succeeds.
		release.Status.ProtectedGeneration = release.Generation
		Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())
		Expect(k8sClient.Delete(ctx, release)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, release))).To(BeTrue())
	})

	// The suite installs the webhook configurations of config/webhook, and runs
	// no controller: the status of a Release stays empty.
	It("refuses the deletion of a Release whose spec protects it, before any status", func() {
		release := &kubocdv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: "protected", Namespace: "default"},
			Spec: kubocdv1alpha1.ReleaseSpec{
				Protected: protection(true),
				Package:   kubocdv1alpha1.PackageSourceSpec{Repository: "registry.example/packages/demo", Tag: "0.1.0"},
			},
		}
		Expect(k8sClient.Create(ctx, release)).To(Succeed())
		Expect(k8sClient.Delete(ctx, release)).To(MatchError(ContainSubstring("release protected is protected")))
		key := types.NamespacedName{Namespace: "default", Name: "protected"}
		Expect(k8sClient.Get(ctx, key, release)).To(Succeed())

		release.Spec.Protected = protection(false)
		Expect(k8sClient.Update(ctx, release)).To(Succeed())
		Expect(k8sClient.Delete(ctx, release)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, release))).To(BeTrue())
	})

	It("refuses the deletion of a Release whose protection is not computed, until spec.protected is false", func() {
		release := &kubocdv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: "unknown", Namespace: "default"},
			Spec: kubocdv1alpha1.ReleaseSpec{
				Package: kubocdv1alpha1.PackageSourceSpec{Repository: "registry.example/packages/missing", Tag: "0.0.0"},
			},
		}
		Expect(k8sClient.Create(ctx, release)).To(Succeed())
		Expect(k8sClient.Delete(ctx, release)).To(MatchError(ContainSubstring("release unknown may be protected by its "+
			"package, and the controller has not computed its protection yet: set spec.protected to false to delete it anyway")),
			"the deletion of a Release whose protection is not computed is not refused")
		key := types.NamespacedName{Namespace: "default", Name: "unknown"}
		Expect(k8sClient.Get(ctx, key, release)).To(Succeed())

		release.Spec.Protected = protection(false)
		Expect(k8sClient.Update(ctx, release)).To(Succeed())
		Expect(k8sClient.Delete(ctx, release)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, release))).To(BeTrue())
	})

	It("rejects new out-of-range durations via CRD CEL, yet decodes and allows deleting pre-existing ones", func() {
		release := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": kubocdv1alpha1.GroupVersion.String(), "kind": "Release",
			"metadata": map[string]interface{}{"name": "overflow", "namespace": "default"},
			"spec": map[string]interface{}{"package": map[string]interface{}{
				"repository": "registry.example/packages/demo", "tag": "0.1.0", "interval": "9999999h"}},
		}}
		// Under v0.6.0 CRD CEL validation, creating a new out-of-range duration must fail immediately.
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, release.DeepCopy()))).To(BeTrue())

		// Simulate a pre-v0.6.0 Release already stored in etcd before the CRD upgrade.
		crdScheme := runtime.NewScheme()
		Expect(apiextensionsv1.AddToScheme(crdScheme)).To(Succeed())
		crdClient, err := client.New(cfg, client.Options{Scheme: crdScheme})
		Expect(err).NotTo(HaveOccurred())

		crdKey := types.NamespacedName{Name: "releases.kubocd.kubotal.io"}
		originalCRD := &apiextensionsv1.CustomResourceDefinition{}
		Expect(crdClient.Get(ctx, crdKey, originalCRD)).To(Succeed())
		savedVersions := make([]apiextensionsv1.CustomResourceDefinitionVersion, len(originalCRD.Spec.Versions))
		for i := range originalCRD.Spec.Versions {
			originalCRD.Spec.Versions[i].DeepCopyInto(&savedVersions[i])
		}
		restoreCRD := func() {
			current := &apiextensionsv1.CustomResourceDefinition{}
			Expect(crdClient.Get(ctx, crdKey, current)).To(Succeed())
			current.Spec.Versions = savedVersions
			Expect(crdClient.Update(ctx, current)).To(Succeed())
			Eventually(func() bool {
				probe := &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": kubocdv1alpha1.GroupVersion.String(), "kind": "Release",
					"metadata": map[string]interface{}{"name": "cel-probe-wh", "namespace": "default"},
					"spec": map[string]interface{}{"package": map[string]interface{}{
						"repository": "registry.example/packages/demo", "tag": "0.1.0", "interval": "9999999h"}},
				}}
				return apierrors.IsInvalid(k8sClient.Create(ctx, probe, client.DryRunAll))
			}).WithTimeout(10 * time.Second).Should(BeTrue())
		}
		defer restoreCRD()

		relaxed := originalCRD.DeepCopy()
		pkgProps := relaxed.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["package"].Properties
		intervalProp := pkgProps["interval"]
		intervalProp.XValidations = nil
		pkgProps["interval"] = intervalProp
		Expect(crdClient.Update(ctx, relaxed)).To(Succeed())

		Eventually(func() error {
			return k8sClient.Create(ctx, release.DeepCopy())
		}).WithTimeout(10 * time.Second).Should(Succeed())

		// Upgrade back to the v0.6.0 CRD with CEL duration validation enabled.
		restoreCRD()

		Expect(k8sClient.Delete(ctx, release)).To(MatchError(ContainSubstring("release overflow may be protected by its " +
			"package, and the controller has not computed its protection yet: set spec.protected to false to delete it anyway")))
		key := types.NamespacedName{Namespace: "default", Name: "overflow"}
		typed := &kubocdv1alpha1.Release{}
		Expect(k8sClient.Get(ctx, key, typed)).To(Succeed())
		typed.Spec.Protected = protection(false)
		Expect(k8sClient.Update(ctx, typed)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, release)).To(Succeed())
		interval, _, _ := unstructured.NestedString(release.Object, "spec", "package", "interval")
		Expect(interval).To(Equal("9999999h"), "the typed update does not keep the text of the user")
		Expect(k8sClient.Delete(ctx, release)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, typed))).To(BeTrue())
	})

	It("admits repeated DELETE on an already-terminating Release unless spec.protected is true", func() {
		release := &kubocdv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "idempotent-del",
				Namespace:  "default",
				Finalizers: []string{"kubocd.kubotal.io/finalizer"},
			},
			Spec: kubocdv1alpha1.ReleaseSpec{
				Package: kubocdv1alpha1.PackageSourceSpec{Repository: "registry.example/packages/demo", Tag: "0.1.0"},
			},
		}
		Expect(k8sClient.Create(ctx, release)).To(Succeed())
		key := types.NamespacedName{Namespace: "default", Name: "idempotent-del"}
		Expect(k8sClient.Get(ctx, key, release)).To(Succeed())
		gen1 := release.Generation
		release.Status = kubocdv1alpha1.ReleaseStatus{
			ObservedGeneration:        gen1,
			ProtectedGeneration:       gen1,
			Protected:                 false,
			PrintProtected:            "-",
			HelmReleaseStates:         map[string]kubocdv1alpha1.HelmReleaseState{},
			Dependencies:              []string{},
			Roles:                     []string{},
			WatchedInputConnections:   []kubocdv1alpha1.InputConnectionReference{},
			EffectiveInputConnections: []kubocdv1alpha1.InputConnectionReference{},
		}
		Expect(k8sClient.Status().Update(ctx, release)).To(Succeed())

		// First DELETE sets DeletionTimestamp and bumps Generation because of the finalizer.
		Expect(k8sClient.Delete(ctx, release)).To(Succeed())
		Expect(k8sClient.Get(ctx, key, release)).To(Succeed())
		Expect(release.DeletionTimestamp.IsZero()).To(BeFalse())

		// Second DELETE on the already-terminating Release must succeed idempotently.
		Expect(k8sClient.Delete(ctx, release)).To(Succeed())

		// Even while terminating, explicit spec.protected: true still refuses a new DELETE.
		now := metav1.Now()
		_, err := (&ReleaseCustomValidator{logger: logr.Discard()}).ValidateDelete(ctx, &kubocdv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: "idempotent-del", DeletionTimestamp: &now, Generation: 2},
			Spec:       kubocdv1alpha1.ReleaseSpec{Protected: protection(true)},
		})
		Expect(err).To(MatchError(ContainSubstring("is protected")))

		// Clean up finalizer.
		release.Finalizers = nil
		Expect(k8sClient.Update(ctx, release)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, release))).To(BeTrue())
	})
})
