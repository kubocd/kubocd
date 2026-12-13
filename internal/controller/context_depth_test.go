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

package controller

import (
	"context"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"testing"

	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestContextParentDepthExactBoundaryNodeCapAndTransientGetError(t *testing.T) {
	const (
		ctxDepth32 = "c-32"
		ctxDepth33 = "c-33"
	)
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	buildChain := func(ancestors int) client.WithWatch {
		objs := make([]client.Object, 0, ancestors+1)
		for i := 0; i <= ancestors; i++ {
			c := &kv1alpha1.Context{
				ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: fmt.Sprintf("c-%02d", i)},
				Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"k":"v"}`)}},
				Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
			}
			if i > 0 {
				c.Spec.Parents = []kv1alpha1.NamespacedName{{Name: fmt.Sprintf("c-%02d", i-1)}}
			}
			objs = append(objs, c)
		}
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&kv1alpha1.Context{}).Build()
	}

	t.Run("exact depth 32 ancestors passes", func(t *testing.T) {
		cl := buildChain(32)
		rec := &ContextReconciler{Client: cl, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxDepth32}}); err != nil {
			t.Fatalf("depth 32 should succeed, got error: %v", err)
		}
		got := &kv1alpha1.Context{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxDepth32}, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ContextPhaseReady {
			t.Fatalf("depth 32 phase = %q, want READY", got.Status.Phase)
		}
	})

	t.Run("depth 33 ancestors fails recoverably", func(t *testing.T) {
		cl := buildChain(33)
		rec := &ContextReconciler{Client: cl, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxDepth33}}); err == nil {
			t.Fatal("depth 33 must return recoverable error")
		}
		got := &kv1alpha1.Context{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxDepth33}, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ContextPhaseError {
			t.Fatalf("depth 33 phase = %q, want ERROR", got.Status.Phase)
		}
	})

	t.Run("node cap over 256 fails recoverably", func(t *testing.T) {
		objs := make([]client.Object, 0, 260)
		parents := make([]kv1alpha1.NamespacedName, 0, 256)
		for i := range 256 {
			name := fmt.Sprintf("p-%03d", i)
			objs = append(objs, &kv1alpha1.Context{
				ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: name},
				Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"a":1}`)}},
				Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
			})
			parents = append(parents, kv1alpha1.NamespacedName{Name: name})
		}
		objs = append(objs, &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "root"},
			Spec:       kv1alpha1.ContextSpec{Parents: parents},
		})
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		rec := &ContextReconciler{Client: cl, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: "root"}}); err == nil {
			t.Fatal("expected recoverable error when parent graph exceeds 256 visited nodes")
		}
	})

	t.Run("transient Get error in parentCycle is propagated", func(t *testing.T) {
		base := buildChain(2)
		wrapped := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == "c-00" {
					return errors.New("apiserver temporary unavailable")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		rec := &ContextReconciler{Client: wrapped, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: "c-02"}}); err == nil {
			t.Fatal("expected transient Get error in ancestor traversal to be propagated")
		}
	})

	t.Run("DAG shortcut edge cannot bypass depth 32 cap", func(t *testing.T) {
		objs := make([]client.Object, 0, 34)
		for i := 0; i <= 32; i++ {
			c := &kv1alpha1.Context{
				ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: fmt.Sprintf("c-%02d", i)},
				Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"k":"v"}`)}},
				Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
			}
			if i > 0 {
				c.Spec.Parents = []kv1alpha1.NamespacedName{{Name: fmt.Sprintf("c-%02d", i-1)}}
			}
			objs = append(objs, c)
		}
		// Shortcut parent c-01 is visited at depth 1 before c-32 -> ... -> c-02 -> c-01 reaches depth 32 + height 1 = 33.
		objs = append(objs, &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: ctxDepth33},
			Spec: kv1alpha1.ContextSpec{
				Parents: []kv1alpha1.NamespacedName{{Name: "c-01"}, {Name: ctxDepth32}},
			},
		})
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		rec := &ContextReconciler{Client: cl, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxDepth33},
		}); err == nil {
			t.Fatal("DAG shortcut edge bypassed depth 32 cap")
		}
	})
}
