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
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Lot 1A CRD OpenAPI validation and status optimistic locking", func() {
	const ns = "lot1a-envtest"

	It("enforces OpenAPI validation on allowedNamespaces, outputAllowedNamespaces, trustedRoleNamespaces, and ClaimTarget.connection", func(sctx SpecContext) {
		Expect(k8sClient.Create(sctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())

		tooManyNS := make([]interface{}, kv1alpha1.MaxAllowedNamespaces+1)
		for i := range tooManyNS {
			tooManyNS[i] = fmt.Sprintf("ns-%d", i)
		}
		invalidAllowlists := map[string][]interface{}{
			"wildcard":   {"*"},
			"uppercase":  {"TenantA"},
			"slash":      {"a/b"},
			"duplicates": {"tenant-a", "tenant-a"},
			"over-256":   tooManyNS,
		}

		// Connection.spec.allowedNamespaces
		for label, list := range invalidAllowlists {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": kv1alpha1.GroupVersion.String(),
				"kind":       "Connection",
				"metadata":   map[string]interface{}{"name": "bad-conn-" + label, "namespace": ns},
				"spec": map[string]interface{}{
					"contract":          "database",
					"allowedNamespaces": list,
				},
			}}
			err := k8sClient.Create(sctx, obj)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Connection invalid allowlist %s: err=%v", label, err)
		}
		Expect(k8sClient.Create(sctx, &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Name: "valid-conn", Namespace: ns},
			Spec: kv1alpha1.ConnectionSpec{
				Contract:          "database",
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a", "tenant-b"},
			},
		})).To(Succeed())

		// Context.spec.allowedNamespaces
		for label, list := range invalidAllowlists {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": kv1alpha1.GroupVersion.String(),
				"kind":       "Context",
				"metadata":   map[string]interface{}{"name": "bad-ctx-" + label, "namespace": ns},
				"spec": map[string]interface{}{
					"allowedNamespaces": list,
				},
			}}
			err := k8sClient.Create(sctx, obj)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Context invalid allowlist %s: err=%v", label, err)
		}
		Expect(k8sClient.Create(sctx, &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Name: "valid-ctx", Namespace: ns},
			Spec: kv1alpha1.ContextSpec{
				AllowedNamespaces: kv1alpha1.AllowedNamespaces{"tenant-a"},
			},
		})).To(Succeed())

		// Config.spec.trustedRoleNamespaces
		for label, list := range invalidAllowlists {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": kv1alpha1.GroupVersion.String(),
				"kind":       "Config",
				"metadata":   map[string]interface{}{"name": "bad-cfg-" + label, "namespace": ns},
				"spec": map[string]interface{}{
					"trustedRoleNamespaces": list,
				},
			}}
			err := k8sClient.Create(sctx, obj)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Config invalid trustedRoleNamespaces %s: err=%v", label, err)
		}
		Expect(k8sClient.Create(sctx, &kv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Name: "valid-cfg", Namespace: ns},
			Spec: kv1alpha1.ConfigSpec{
				TrustedRoleNamespaces: kv1alpha1.AllowedNamespaces{"platform"},
			},
		})).To(Succeed())

		// Release.spec.outputAllowedNamespaces
		for label, list := range invalidAllowlists {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": kv1alpha1.GroupVersion.String(),
				"kind":       "Release",
				"metadata":   map[string]interface{}{"name": "bad-rel-" + label, "namespace": ns},
				"spec": map[string]interface{}{
					"package":                 map[string]interface{}{"repository": "quay.io/kubocd/packages/demo", "tag": "0.1.0"},
					"outputAllowedNamespaces": map[string]interface{}{"db": list},
				},
			}}
			err := k8sClient.Create(sctx, obj)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Release invalid outputAllowedNamespaces %s: err=%v", label, err)
		}
		tooManyOutputs := make(map[string]interface{}, kv1alpha1.MaxOutputAllowedNamespaces+1)
		for i := range kv1alpha1.MaxOutputAllowedNamespaces + 1 {
			tooManyOutputs[fmt.Sprintf("out-%d", i)] = []interface{}{"tenant-a"}
		}
		overMapRel := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": kv1alpha1.GroupVersion.String(),
			"kind":       "Release",
			"metadata":   map[string]interface{}{"name": "bad-rel-over-64", "namespace": ns},
			"spec": map[string]interface{}{
				"package":                 map[string]interface{}{"repository": "quay.io/kubocd/packages/demo", "tag": "0.1.0"},
				"outputAllowedNamespaces": tooManyOutputs,
			},
		}}
		Expect(apierrors.IsInvalid(k8sClient.Create(sctx, overMapRel))).To(BeTrue())
		Expect(k8sClient.Create(sctx, &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: "valid-rel", Namespace: ns},
			Spec: kv1alpha1.ReleaseSpec{
				Package: kv1alpha1.PackageSourceSpec{Repository: "quay.io/kubocd/packages/demo", Tag: "0.1.0"},
				OutputAllowedNamespaces: map[string]kv1alpha1.AllowedNamespaces{
					"db": {"tenant-a"},
				},
			},
		})).To(Succeed())

		// Claim.spec.target.connection
		for label, badConn := range map[string]string{
			"slash":     "other-ns/conn",
			"uppercase": "BadConn",
			"too-long":  strings.Repeat("a", 254),
		} {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": kv1alpha1.GroupVersion.String(),
				"kind":       "Claim",
				"metadata":   map[string]interface{}{"name": "bad-claim-" + label, "namespace": ns},
				"spec": map[string]interface{}{
					"contract": "database",
					"target":   map[string]interface{}{"connection": badConn},
				},
			}}
			err := k8sClient.Create(sctx, obj)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "Claim invalid target.connection %s: err=%v", label, err)
		}
		Expect(k8sClient.Create(sctx, &kv1alpha1.Claim{
			ObjectMeta: metav1.ObjectMeta{Name: "valid-claim", Namespace: ns},
			Spec: kv1alpha1.ClaimSpec{
				Contract: "database",
				Target:   kv1alpha1.ClaimTarget{Connection: "local-pg"},
			},
		})).To(Succeed())
	})

	It("rejects stale Connection and Claim status patches against deleted-and-recreated same-name objects", func(sctx SpecContext) {
		const raceNS = "lot1a-status-race"
		Expect(k8sClient.Create(sctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: raceNS}})).To(Succeed())

		// Connection recreation race at generation 1 against real Kubernetes API server.
		connKey := types.NamespacedName{Namespace: raceNS, Name: "raced-conn"}
		origConn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Name: connKey.Name, Namespace: connKey.Namespace},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "signal"},
		}
		Expect(k8sClient.Create(sctx, origConn)).To(Succeed())
		origConnUID := origConn.UID

		watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		var connStatusErr error
		var recreatedConnUID types.UID
		connRaceClient := interceptor.NewClient(watchClient, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" && obj.GetName() == connKey.Name {
					Expect(k8sClient.Delete(ctx, origConn)).To(Succeed())
					replacement := &kv1alpha1.Connection{
						ObjectMeta: metav1.ObjectMeta{Name: connKey.Name, Namespace: connKey.Namespace},
						Spec: kv1alpha1.ConnectionSpec{
							Contract: "signal",
							Values:   &apiextensionsv1.JSON{Raw: []byte(`{"host":"new"}`)},
						},
					}
					Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
					recreatedConnUID = replacement.UID
					Expect(recreatedConnUID).NotTo(Equal(origConnUID))
					connStatusErr = c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					return connStatusErr
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		})
		connReconciler := &ConnectionReconciler{
			Client:        connRaceClient,
			EventRecorder: record.NewFakeRecorder(10),
			Logger:        logr.Discard(),
		}
		_, err = connReconciler.Reconcile(sctx, ctrl.Request{NamespacedName: connKey})
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsConflict(connStatusErr)).To(BeTrue(), "expected API Conflict, got %v", connStatusErr)

		storedConn := &kv1alpha1.Connection{}
		Expect(k8sClient.Get(sctx, connKey, storedConn)).To(Succeed())
		Expect(storedConn.UID).To(Equal(recreatedConnUID))
		Expect(storedConn.Generation).To(Equal(int64(1)))
		Expect(storedConn.Status.Phase).To(BeEmpty())
		Expect(storedConn.Status.ObservedGeneration).To(Equal(int64(0)))

		// Claim recreation race at generation 1 against real Kubernetes API server.
		readyConn := &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Name: "target-pg", Namespace: raceNS},
			Spec:       kv1alpha1.ConnectionSpec{Contract: "signal"},
		}
		Expect(k8sClient.Create(sctx, readyConn)).To(Succeed())
		readyConn.Status = kv1alpha1.ConnectionStatus{
			Phase:              kv1alpha1.ConnectionPhaseReady,
			ObservedGeneration: readyConn.Generation,
		}
		Expect(k8sClient.Status().Update(sctx, readyConn)).To(Succeed())

		claimKey := types.NamespacedName{Namespace: raceNS, Name: "raced-claim"}
		origClaim := &kv1alpha1.Claim{
			ObjectMeta: metav1.ObjectMeta{Name: claimKey.Name, Namespace: claimKey.Namespace},
			Spec: kv1alpha1.ClaimSpec{
				Contract: "signal",
				Target:   kv1alpha1.ClaimTarget{Connection: "target-pg"},
			},
		}
		Expect(k8sClient.Create(sctx, origClaim)).To(Succeed())
		origClaimUID := origClaim.UID

		var claimStatusErr error
		var recreatedClaimUID types.UID
		claimRaceClient := interceptor.NewClient(watchClient, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" && obj.GetName() == claimKey.Name {
					Expect(k8sClient.Delete(ctx, origClaim)).To(Succeed())
					replacement := &kv1alpha1.Claim{
						ObjectMeta: metav1.ObjectMeta{Name: claimKey.Name, Namespace: claimKey.Namespace},
						Spec: kv1alpha1.ClaimSpec{
							Contract: "signal",
							Target:   kv1alpha1.ClaimTarget{Connection: "other-pg"},
						},
					}
					Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
					recreatedClaimUID = replacement.UID
					Expect(recreatedClaimUID).NotTo(Equal(origClaimUID))
					claimStatusErr = c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					return claimStatusErr
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		})
		claimReconciler := &ClaimReconciler{
			Client:        claimRaceClient,
			EventRecorder: record.NewFakeRecorder(10),
			Logger:        logr.Discard(),
		}
		_, err = claimReconciler.Reconcile(sctx, ctrl.Request{NamespacedName: claimKey})
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsConflict(claimStatusErr)).To(BeTrue(), "expected API Conflict, got %v", claimStatusErr)

		storedClaim := &kv1alpha1.Claim{}
		Expect(k8sClient.Get(sctx, claimKey, storedClaim)).To(Succeed())
		Expect(storedClaim.UID).To(Equal(recreatedClaimUID))
		Expect(storedClaim.Generation).To(Equal(int64(1)))
		Expect(storedClaim.Status.Phase).To(BeEmpty())
		Expect(storedClaim.Status.ObservedGeneration).To(Equal(int64(0)))
	})
})
