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
	"encoding/json"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"strings"
	"testing"
	"time"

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

	t.Run("exact 256 direct parents succeeds and 258 visited nodes fails recoverably", func(t *testing.T) {
		const ctxRootName = "root"
		buildStar := func(withGrandparent bool) client.Client {
			objs := make([]client.Object, 0, 260)
			parents := make([]kv1alpha1.NamespacedName, 0, 256)
			if withGrandparent {
				objs = append(objs, &kv1alpha1.Context{
					ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "gp-000"},
					Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"a":1}`)}},
					Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
				})
			}
			for i := range 256 {
				name := fmt.Sprintf("p-%03d", i)
				spec := kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"a":1}`)}}
				if withGrandparent && i == 0 {
					spec.Parents = []kv1alpha1.NamespacedName{{Name: "gp-000"}}
				}
				objs = append(objs, &kv1alpha1.Context{
					ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: name},
					Spec:       spec,
					Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
				})
				parents = append(parents, kv1alpha1.NamespacedName{Name: name})
			}
			objs = append(objs, &kv1alpha1.Context{
				ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: ctxRootName},
				Spec:       kv1alpha1.ContextSpec{Parents: parents},
			})
			return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		}

		// Positive: root + 256 direct parents = 257 visited nodes (MaxContextParents + 1) succeeds.
		clOK := buildStar(false)
		recOK := &ContextReconciler{Client: clOK, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		if _, err := recOK.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxRootName}}); err != nil {
			t.Fatalf("expected 256 direct parents (257 visited nodes) to succeed, got %v", err)
		}

		// Negative: root + 256 parents + 1 grandparent = 258 visited nodes (> maxContextVisitedNodes) fails recoverably.
		clFail := buildStar(true)
		recFail := &ContextReconciler{Client: clFail, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		if _, err := recFail.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxRootName}}); err == nil {
			t.Fatal("expected recoverable error when parent graph exceeds 257 visited nodes")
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

func TestContextNegativeCacheBoundsAndEventDeduplication(t *testing.T) {
	const (
		ctxRootName    = "root"
		ctxMissingLeaf = "missing-leaf"
		ctxTooMany     = "too-many"
		ctxOtherNS     = "other-ns"
		ctxProbe       = "probe"
	)
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	t.Run("missing diamond DAG queries missing parent once via negative cache", func(t *testing.T) {
		// 10-layer binary diamond converging on a single missing leaf ("missing-leaf")
		// has 2^10 = 1024 paths, and negative caching must keep Get("missing-leaf") at 1.
		objs := make([]client.Object, 0, 25)
		objs = append(objs, &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "d-0-a"},
			Spec:       kv1alpha1.ContextSpec{Parents: []kv1alpha1.NamespacedName{{Name: ctxMissingLeaf}}},
		}, &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "d-0-b"},
			Spec:       kv1alpha1.ContextSpec{Parents: []kv1alpha1.NamespacedName{{Name: ctxMissingLeaf}}},
		})
		for layer := 1; layer <= 10; layer++ {
			prevA := fmt.Sprintf("d-%d-a", layer-1)
			prevB := fmt.Sprintf("d-%d-b", layer-1)
			objs = append(objs, &kv1alpha1.Context{
				ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: fmt.Sprintf("d-%d-a", layer)},
				Spec:       kv1alpha1.ContextSpec{Parents: []kv1alpha1.NamespacedName{{Name: prevA}, {Name: prevB}}},
			}, &kv1alpha1.Context{
				ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: fmt.Sprintf("d-%d-b", layer)},
				Spec:       kv1alpha1.ContextSpec{Parents: []kv1alpha1.NamespacedName{{Name: prevA}, {Name: prevB}}},
			})
		}
		objs = append(objs, &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: ctxRootName},
			Spec:       kv1alpha1.ContextSpec{Parents: []kv1alpha1.NamespacedName{{Name: "d-10-a"}, {Name: "d-10-b"}}},
		})
		base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		missingGets := 0
		wrapped := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == ctxMissingLeaf {
					missingGets++
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		rec := &ContextReconciler{Client: wrapped, EventRecorder: record.NewFakeRecorder(10), Logger: logr.Discard()}
		_, _ = rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxRootName}})
		if missingGets != 1 {
			t.Fatalf("missing diamond leaf queried %d times, want 1", missingGets)
		}
	})

	t.Run("spec.parents over 256 is rejected fatally", func(t *testing.T) {
		parents := make([]kv1alpha1.NamespacedName, MaxContextParents+1)
		for i := range parents {
			parents[i] = kv1alpha1.NamespacedName{Name: "p"}
		}
		ctxObj := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: ctxTooMany},
			Spec:       kv1alpha1.ContextSpec{Parents: parents},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ctxObj).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		recorder := record.NewFakeRecorder(10)
		rec := &ContextReconciler{Client: cl, EventRecorder: recorder, Logger: logr.Discard()}
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxTooMany},
		}); err != nil {
			t.Fatalf("expected fatal non-retrying TooManyParents error, got %v", err)
		}
		got := &kv1alpha1.Context{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxTooMany}, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ContextPhaseError {
			t.Fatalf("phase = %q, want ERROR", got.Status.Phase)
		}
		select {
		case ev := <-recorder.Events:
			if !strings.Contains(ev, "TooManyParents") {
				t.Fatalf("unexpected event %q, want TooManyParents", ev)
			}
		default:
			t.Fatal("expected TooManyParents Warning event")
		}
	})

	t.Run("MissingParent events are deduplicated across unchanged reconciles", func(t *testing.T) {
		secretParent := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: ctxOtherNS, Name: "private"},
			Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"secret":"v1"}`)}},
			Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
		}
		child := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: ctxProbe},
			Spec:       kv1alpha1.ContextSpec{Parents: []kv1alpha1.NamespacedName{{Namespace: ctxOtherNS, Name: "private"}}},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secretParent, child).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		recorder := record.NewFakeRecorder(10)
		rec := &ContextReconciler{Client: cl, EventRecorder: recorder, Logger: logr.Discard()}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: ctxProbe}}

		if _, err := rec.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("first reconcile error: %v", err)
		}
		if len(recorder.Events) != 1 {
			t.Fatalf("first reconcile emitted %d events, want 1", len(recorder.Events))
		}
		<-recorder.Events

		// Repeated reconciles triggered by cross-namespace parent edits must emit zero extra MissingParent events.
		for range 3 {
			if _, err := rec.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("repeat reconcile error: %v", err)
			}
		}
		if len(recorder.Events) != 0 {
			t.Fatalf("repeat reconciles emitted %d duplicate MissingParent events, want 0", len(recorder.Events))
		}
	})
}

func TestReleaseContextsCapAndContextNotFoundEventDeduplication(t *testing.T) {
	t.Run("spec.contexts over 256 is rejected fatally", func(t *testing.T) {
		tb := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicas: 1"), "", "")
		ctxs := make([]kv1alpha1.NamespacedName, MaxReleaseContexts+1)
		for i := range ctxs {
			ctxs[i] = kv1alpha1.NamespacedName{Namespace: sourceOwnerNamespace, Name: "c"}
		}
		changeRelease(t, tb, func(r *kv1alpha1.Release) { r.Spec.Contexts = ctxs })
		got := tb.reconcile(t)
		if got.err != nil {
			t.Fatalf("expected fatal non-retrying TooManyContexts error, got %v", got.err)
		}
		rel := demoRelease(t, tb)
		if rel.Status.Phase != kv1alpha1.ReleasePhaseError || !strings.Contains(rel.Status.Message, "spec.contexts exceeds maximum of 256") {
			t.Fatalf("unexpected status: phase=%q msg=%q", rel.Status.Phase, rel.Status.Message)
		}
	})

	t.Run("ContextNotFound Warning events are deduplicated on unchanged status", func(t *testing.T) {
		tb := newReleaseTestbed(t, fmt.Sprintf(reconciledPackage, "replicas: 1"), "", "", withMissingContext(t))
		rec1 := tb.reconcile(t)
		if rec1.err != nil {
			t.Fatalf("reconcile 1 error: %v", rec1.err)
		}
		countContextNotFound := func(events []string) int {
			n := 0
			for _, ev := range events {
				if strings.Contains(ev, "ContextNotFound") {
					n++
				}
			}
			return n
		}
		if n := countContextNotFound(rec1.events); n != 1 {
			t.Fatalf("first reconcile emitted %d ContextNotFound events, want 1 (%v)", n, rec1.events)
		}
		// Subsequent reconciles with unchanged missing/denied context must emit 0 duplicate ContextNotFound events.
		rec2 := tb.reconcile(t)
		if rec2.err != nil {
			t.Fatalf("reconcile 2 error: %v", rec2.err)
		}
		if n := countContextNotFound(rec2.events); n != 0 {
			t.Fatalf("second reconcile emitted %d duplicate ContextNotFound events, want 0 (%v)", n, rec2.events)
		}
	})
}

func TestMergedContextSizeBudgets(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	makePayload := func(key string, valBytes int) *apiextensionsv1.JSON {
		return &apiextensionsv1.JSON{
			Raw: []byte(fmt.Sprintf(`{%q:%q}`, key, strings.Repeat("x", valBytes))),
		}
	}

	t.Run("single oversized Context is rejected fatally by ContextReconciler and ComputeContext", func(t *testing.T) {
		huge := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "huge"},
			Spec:       kv1alpha1.ContextSpec{Context: makePayload("k", MaxContextRawBytes+64)},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(huge).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		recorder := record.NewFakeRecorder(10)
		rec := &ContextReconciler{Client: cl, EventRecorder: recorder, Logger: logr.Discard()}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: "huge"}}
		if _, err := rec.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("expected fatal non-retrying ContextTooLarge error, got %v", err)
		}
		got := &kv1alpha1.Context{}
		if err := cl.Get(context.Background(), req.NamespacedName, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != kv1alpha1.ContextPhaseError {
			t.Fatalf("unexpected oversized Context phase: %q, want ERROR", got.Status.Phase)
		}
		select {
		case ev := <-recorder.Events:
			if !strings.Contains(ev, "ContextTooLarge") {
				t.Fatalf("unexpected oversized Context event: %q", ev)
			}
		default:
			t.Fatal("expected ContextTooLarge Warning event")
		}
	})

	t.Run("multiple valid parent Contexts whose merged status exceeds 1 MiB or cumulative raw exceeds 4 MiB fail fatally", func(t *testing.T) {
		objs := make([]client.Object, 0, 8)
		parents := make([]kv1alpha1.NamespacedName, 0, 6)
		for i := range 6 {
			name := fmt.Sprintf("p-%d", i)
			p := &kv1alpha1.Context{
				ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: name},
				Spec:       kv1alpha1.ContextSpec{Context: makePayload(fmt.Sprintf("k%d", i), 800*1024)},
				Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
			}
			objs = append(objs, p)
			parents = append(parents, kv1alpha1.NamespacedName{Namespace: sourceOwnerNamespace, Name: name})
		}
		// 2 parents (1.6 MiB total) exceed MaxContextStatusBytes (1 MiB) on ContextReconciler.
		statusOverflow := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "status-overflow"},
			Spec:       kv1alpha1.ContextSpec{Parents: parents[:2]},
		}
		// 6 parents (4.8 MiB total) exceed MaxMergedContextBytes (4 MiB) before decoding all parents.
		rawOverflow := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "raw-overflow"},
			Spec:       kv1alpha1.ContextSpec{Parents: parents},
		}
		objs = append(objs, statusOverflow, rawOverflow)
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		recorder := record.NewFakeRecorder(10)
		rec := &ContextReconciler{Client: cl, EventRecorder: recorder, Logger: logr.Discard()}
		for _, name := range []string{"status-overflow", "raw-overflow"} {
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: name}}
			if _, err := rec.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("%s: expected fatal ContextTooLarge, got %v", name, err)
			}
			got := &kv1alpha1.Context{}
			if err := cl.Get(context.Background(), req.NamespacedName, got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != kv1alpha1.ContextPhaseError {
				t.Fatalf("%s: unexpected status phase=%q, want ERROR", name, got.Status.Phase)
			}
			select {
			case ev := <-recorder.Events:
				if !strings.Contains(ev, "ContextTooLarge") {
					t.Fatalf("%s: unexpected event %q", name, ev)
				}
			default:
				t.Fatalf("%s: expected ContextTooLarge Warning event", name)
			}
		}

		// ComputeContext rejects 6 valid contexts whose cumulative size exceeds 4 MiB, while accepting 1 valid/empty context.
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "rel"},
			Spec:       kv1alpha1.ReleaseSpec{Contexts: parents},
		}
		store := configstore.New()
		if _, _, rerr := ComputeContext(context.Background(), cl, rel, store, nil); rerr == nil || !rerr.IsFatal() || !strings.Contains(rerr.Error(), "exceeds maximum size limit") {
			t.Fatalf("expected fatal ContextTooLarge in ComputeContext, got %v", rerr)
		}
		emptyCtx := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "empty-ctx"},
			Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady},
		}
		clOK := fake.NewClientBuilder().WithScheme(scheme).WithObjects(emptyCtx).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		relOK := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "rel-ok"},
			Spec:       kv1alpha1.ReleaseSpec{Contexts: []kv1alpha1.NamespacedName{{Namespace: sourceOwnerNamespace, Name: "empty-ctx"}}},
		}
		if _, _, rerr := ComputeContext(context.Background(), clOK, relOK, store, map[string]interface{}{"d": 1}); rerr != nil {
			t.Fatalf("valid empty Context failed ComputeContext: %v", rerr)
		}
	})

	t.Run("rejects over-deep and high-node Context JSON and huge json.Number exponents in sameValue", func(t *testing.T) {
		deepJSON := []byte(strings.Repeat(`{"a":`, 80) + `1` + strings.Repeat(`}`, 80))
		manyNodesJSON := []byte(`{"a":[` + strings.Repeat(`0,`, 50005) + `0]}`)
		for name, raw := range map[string][]byte{
			"too_deep": deepJSON,
			"too_many": manyNodesJSON,
		} {
			ctxObj := &kv1alpha1.Context{
				ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: name},
				Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: raw}},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ctxObj).WithStatusSubresource(&kv1alpha1.Context{}).Build()
			recorder := record.NewFakeRecorder(10)
			reconciler := &ContextReconciler{Client: cl, EventRecorder: recorder, Logger: logr.Discard()}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sourceOwnerNamespace, Name: name}}
			if _, err := reconciler.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("%s: expected fatal ContextTooLarge (nil error), got %v", name, err)
			}
			got := &kv1alpha1.Context{}
			if err := cl.Get(context.Background(), req.NamespacedName, got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != kv1alpha1.ContextPhaseError {
				t.Fatalf("%s: got phase %q, want ERROR", name, got.Status.Phase)
			}
		}

		// Huge scientific-notation exponents fall back to string equality instead of big.Rat blowup.
		if sameValue(json.Number("1e99999999"), json.Number("1e99999998")) {
			t.Fatal("distinct huge exponents must not compare equal")
		}
		if !sameValue(json.Number("1e99999999"), json.Number("1e99999999")) {
			t.Fatal("identical huge exponents should compare equal")
		}
		if !sameValue(json.Number("1e-500000"), json.Number("1e-500000")) {
			t.Fatal("identical huge negative exponents should compare equal")
		}
		if !sameValue(json.Number("1.0"), json.Number("1e0")) {
			t.Fatal("normal equivalent numbers must still compare equal")
		}
	})
}

func TestContextLinearMergeAndNodeBudget(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	t.Run("context merge stays linear across 256 refs, bounds cumulative nodes, and preserves defaultContext", func(t *testing.T) {
		buildFlatContext := func(prefix string, count int) []byte {
			var b strings.Builder
			b.WriteByte('{')
			for i := range count {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `"%s%05d":0`, prefix, i)
			}
			b.WriteByte('}')
			return []byte(b.String())
		}
		c0 := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "c0"},
			Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady, Context: &apiextensionsv1.JSON{Raw: buildFlatContext("a", 40000)}},
		}
		c1 := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "c1"},
			Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady, Context: &apiextensionsv1.JSON{Raw: buildFlatContext("b", 40000)}},
		}
		c2 := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "c2"},
			Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady, Context: &apiextensionsv1.JSON{Raw: buildFlatContext("c", 40000)}},
		}
		cEmpty := &kv1alpha1.Context{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "c-empty"},
			Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady, Context: &apiextensionsv1.JSON{Raw: []byte(`{}`)}},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c0, c1, c2, cEmpty).WithStatusSubresource(&kv1alpha1.Context{}).Build()
		store := configstore.New()

		// 3 x 40k nodes = 120k > MaxMergedContextNodes (100k) -> rejected promptly with fatal ContextTooLarge.
		relOver := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "rel-over"},
			Spec: kv1alpha1.ReleaseSpec{Contexts: []kv1alpha1.NamespacedName{
				{Namespace: sourceOwnerNamespace, Name: "c0"},
				{Namespace: sourceOwnerNamespace, Name: "c1"},
				{Namespace: sourceOwnerNamespace, Name: "c2"},
			}},
		}
		if _, _, rerr := ComputeContext(context.Background(), cl, relOver, store, nil); rerr == nil || !rerr.IsFatal() || !strings.Contains(rerr.Error(), "exceed") {
			t.Fatalf("expected fatal cumulative node limit error, got %v", rerr)
		}

		// 2 x 40k nodes + 254 empty contexts = 256 entries -> strictly linear (no quadratic cloning) and defaultContext untouched.
		refs := make([]kv1alpha1.NamespacedName, 0, MaxReleaseContexts)
		refs = append(refs,
			kv1alpha1.NamespacedName{Namespace: sourceOwnerNamespace, Name: "c0"},
			kv1alpha1.NamespacedName{Namespace: sourceOwnerNamespace, Name: "c1"},
		)
		for len(refs) < MaxReleaseContexts {
			refs = append(refs, kv1alpha1.NamespacedName{Namespace: sourceOwnerNamespace, Name: "c-empty"})
		}
		relLin := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "rel-lin"},
			Spec:       kv1alpha1.ReleaseSpec{Contexts: refs},
		}
		defaultCtx := map[string]interface{}{"nested": map[string]interface{}{"orig": "keep"}}
		start := time.Now()
		merged, _, rerr := ComputeContext(context.Background(), cl, relLin, store, defaultCtx)
		if rerr != nil {
			t.Fatalf("linear 256-entry merge failed: %v", rerr)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("256-entry Context merge took too long (possible quadratic clone): %s", elapsed)
		}
		if len(merged) != 80001 {
			t.Fatalf("expected 80001 merged keys, got %d", len(merged))
		}
		if _, leaked := defaultCtx["a00000"]; leaked {
			t.Fatal("in-place merge mutated caller defaultContext")
		}
	})
}

func TestContextObservedGenerationBlocksStaleCrossNamespaceReads(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const (
		ownerNS      = "platform-obs"
		consumerNS   = "tenant-obs"
		sharedName   = "shared-obs"
		legacyName   = "legacy-obs"
		deletingName = "deleting-obs"
		childName    = "child-obs"
	)

	parent := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: ownerNS, Name: sharedName, Generation: 2},
		Spec: kv1alpha1.ContextSpec{
			AllowedNamespaces: kv1alpha1.AllowedNamespaces{consumerNS},
			Context:           &apiextensionsv1.JSON{Raw: []byte(`{"public":"fresh-gen2"}`)},
		},
		Status: kv1alpha1.ContextStatus{
			Phase:              kv1alpha1.ContextPhaseReady,
			ObservedGeneration: 1,
			Context:            &apiextensionsv1.JSON{Raw: []byte(`{"secret":"stale-gen1-private"}`)},
		},
	}
	legacy := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: ownerNS, Name: legacyName, Generation: 1},
		Spec: kv1alpha1.ContextSpec{
			AllowedNamespaces: kv1alpha1.AllowedNamespaces{consumerNS},
			Context:           &apiextensionsv1.JSON{Raw: []byte(`{"public":"ok"}`)},
		},
		Status: kv1alpha1.ContextStatus{
			Phase:              kv1alpha1.ContextPhaseReady,
			ObservedGeneration: 0,
		},
	}
	now := metav1.Now()
	deleting := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: ownerNS, Name: deletingName, Generation: 1, DeletionTimestamp: &now, Finalizers: []string{"test/finalizer"}},
		Spec: kv1alpha1.ContextSpec{
			AllowedNamespaces: kv1alpha1.AllowedNamespaces{consumerNS},
			Context:           &apiextensionsv1.JSON{Raw: []byte(`{"public":"ok"}`)},
		},
		Status: kv1alpha1.ContextStatus{
			Phase:              kv1alpha1.ContextPhaseReady,
			ObservedGeneration: 1,
		},
	}
	child := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: consumerNS, Name: childName, Generation: 1},
		Spec: kv1alpha1.ContextSpec{
			Parents: []kv1alpha1.NamespacedName{{Namespace: ownerNS, Name: sharedName}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent, legacy, deleting, child).WithStatusSubresource(&kv1alpha1.Context{}).Build()
	rec := &ContextReconciler{Client: cl, EventRecorder: record.NewFakeRecorder(16), Logger: logr.Discard()}
	store := configstore.New()

	// Stale gen-1, legacy ObservedGeneration=0, and deleting Contexts must all be rejected by ComputeContext.
	for _, name := range []string{sharedName, legacyName, deletingName} {
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: consumerNS, Name: "rel-" + name},
			Spec: kv1alpha1.ReleaseSpec{
				Contexts: []kv1alpha1.NamespacedName{{Namespace: ownerNS, Name: name}},
			},
		}
		if merged, _, rerr := ComputeContext(context.Background(), cl, rel, store, nil); rerr == nil || merged != nil {
			t.Fatalf("ComputeContext(%s) should reject stale/unready Context, got merged=%v err=%v", name, merged, rerr)
		}
	}

	// Child ContextReconciler must refuse to copy stale gen-1 Status.Context from parent.
	childKey := types.NamespacedName{Namespace: consumerNS, Name: childName}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: childKey}); err == nil {
		t.Fatal("expected child Context reconcile to fail while parent ObservedGeneration < Generation")
	}
	gotChild := &kv1alpha1.Context{}
	if err := cl.Get(context.Background(), childKey, gotChild); err != nil {
		t.Fatal(err)
	}
	if gotChild.Status.Phase != kv1alpha1.ContextPhaseError || gotChild.Status.Context != nil {
		t.Fatalf("child Context must stay ERROR with nil status.context, got phase=%q ctx=%v", gotChild.Status.Phase, gotChild.Status.Context)
	}

	// Reconciling parent clears stale status.context and stamps ObservedGeneration = 2.
	parentKey := types.NamespacedName{Namespace: ownerNS, Name: sharedName}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: parentKey}); err != nil {
		t.Fatalf("parent reconcile failed: %v", err)
	}
	gotParent := &kv1alpha1.Context{}
	if err := cl.Get(context.Background(), parentKey, gotParent); err != nil {
		t.Fatal(err)
	}
	if !gotParent.IsReady() || gotParent.Status.ObservedGeneration != 2 || gotParent.Status.Context != nil {
		t.Fatalf("expected reconciled parent READY gen 2 with nil status.context, got %+v", gotParent.Status)
	}

	// Now both ComputeContext and child ContextReconciler succeed and observe only fresh gen-2 values.
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: consumerNS, Name: "rel-" + sharedName},
		Spec: kv1alpha1.ReleaseSpec{
			Contexts: []kv1alpha1.NamespacedName{{Namespace: ownerNS, Name: sharedName}},
		},
	}
	merged, _, rerr := ComputeContext(context.Background(), cl, rel, store, nil)
	if rerr != nil || merged["public"] != "fresh-gen2" || merged["secret"] != nil {
		t.Fatalf("ComputeContext after parent reconcile got %v (%v), want fresh-gen2 without secret", merged, rerr)
	}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: childKey}); err != nil {
		t.Fatalf("child reconcile after parent ready failed: %v", err)
	}
	if err := cl.Get(context.Background(), childKey, gotChild); err != nil {
		t.Fatal(err)
	}
	if !gotChild.IsReady() || gotChild.Status.ObservedGeneration != 1 || gotChild.Status.Context == nil ||
		!strings.Contains(string(gotChild.Status.Context.Raw), "fresh-gen2") ||
		strings.Contains(string(gotChild.Status.Context.Raw), "stale-gen1-private") {
		t.Fatalf("child Context status mismatch after parent reconcile: %+v", gotChild.Status)
	}
}

func TestMergedContextEnforcesSingleDocumentNodeCapBeforeReady(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	makeArrayPayload := func(key string, count int) *apiextensionsv1.JSON {
		var b strings.Builder
		b.WriteString(`{"`)
		b.WriteString(key)
		b.WriteString(`":[`)
		for i := range count {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('1')
		}
		b.WriteString(`]}`)
		return &apiextensionsv1.JSON{Raw: []byte(b.String())}
	}

	const (
		parent30kName    = "parent-30k"
		childOverlapName = "child-overlap"
	)
	parent := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: parent30kName, Generation: 1},
		Spec:       kv1alpha1.ContextSpec{Context: makeArrayPayload("a", 30000)},
		Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady, ObservedGeneration: 1},
	}
	// Disjoint 25k + 30k = 55k merged nodes (> MaxCRDJSONNodes=50k, < MaxMergedContextNodes=100k).
	childOver := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "child-over", Generation: 1},
		Spec: kv1alpha1.ContextSpec{
			Parents: []kv1alpha1.NamespacedName{{Name: parent30kName}},
			Context: makeArrayPayload("b", 25000),
		},
	}
	// Overlapping key "a": cumulative input = 60k (<= 100k), merged output = 30k (<= 50k) -> READY and readable.
	childOverlap := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: childOverlapName, Generation: 1},
		Spec: kv1alpha1.ContextSpec{
			Parents: []kv1alpha1.NamespacedName{{Name: parent30kName}},
			Context: makeArrayPayload("a", 30000),
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent, childOver, childOverlap).WithStatusSubresource(&kv1alpha1.Context{}).Build()
	recorder := record.NewFakeRecorder(16)
	rec := &ContextReconciler{Client: cl, EventRecorder: recorder, Logger: logr.Discard()}

	// Disjoint merged Context exceeding MaxCRDJSONNodes must fail fatally instead of publishing an unreadable READY Context.
	overKey := types.NamespacedName{Namespace: sourceOwnerNamespace, Name: "child-over"}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: overKey}); err != nil {
		t.Fatalf("expected fatal non-retrying ContextTooLarge error, got %v", err)
	}
	gotOver := &kv1alpha1.Context{}
	if err := cl.Get(context.Background(), overKey, gotOver); err != nil {
		t.Fatal(err)
	}
	if gotOver.Status.Phase != kv1alpha1.ContextPhaseError || gotOver.Status.Context != nil {
		t.Fatalf("merged Context > MaxCRDJSONNodes must be ERROR with nil status.context, got phase=%q", gotOver.Status.Phase)
	}

	// Overlapping merged Context staying <= MaxCRDJSONNodes becomes READY and ComputeContext reads it cleanly.
	overlapKey := types.NamespacedName{Namespace: sourceOwnerNamespace, Name: childOverlapName}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: overlapKey}); err != nil {
		t.Fatalf("overlapping Context reconcile failed: %v", err)
	}
	gotOverlap := &kv1alpha1.Context{}
	if err := cl.Get(context.Background(), overlapKey, gotOverlap); err != nil {
		t.Fatal(err)
	}
	if !gotOverlap.IsReady() || gotOverlap.Status.Context == nil {
		t.Fatalf("expected overlapping Context READY, got %+v", gotOverlap.Status)
	}
	rel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: sourceOwnerNamespace, Name: "reader"},
		Spec:       kv1alpha1.ReleaseSpec{Contexts: []kv1alpha1.NamespacedName{{Name: childOverlapName}}},
	}
	merged, _, rerr := ComputeContext(context.Background(), cl, rel, configstore.New(), nil)
	if rerr != nil || len(merged["a"].([]interface{})) != 30000 {
		t.Fatalf("ComputeContext failed on READY overlapping Context: rerr=%v", rerr)
	}
}
