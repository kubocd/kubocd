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
	"testing"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// getDemo reads the Release demo.
func getDemo(t *testing.T, testbed *releaseTestbed) *kv1alpha1.Release {
	t.Helper()
	release := &kv1alpha1.Release{}
	if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, release); err != nil {
		t.Fatal(err)
	}
	return release
}

// outputOfDemo returns the status of the output db of the Release demo.
func outputOfDemo(t *testing.T, testbed *releaseTestbed) kv1alpha1.ReleaseOutputConnection {
	t.Helper()
	return getDemo(t, testbed).Status.OutputConnectionByName["db"]
}

func TestTheStatusOfAReleaseNamesItsOutputConnectionFromItsCreation(t *testing.T) {
	want := kv1alpha1.ReleaseOutputConnection{Kind: kv1alpha1.KindConnection, Name: "kcd-demo-db", Namespace: "apps"}
	manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
	testbed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease()))
	for _, pass := range []string{"creation", "update"} {
		if got := testbed.reconcile(t); got.err != nil {
			t.Fatalf("%s: got error %v", pass, got.err)
		}
		if got := outputOfDemo(t, testbed); got != want {
			t.Fatalf("%s: got the output %+v, want %+v", pass, got, want)
		}
	}
}

func outputConnectionDb(owner *metav1.OwnerReference, values string) *kv1alpha1.Connection {
	conn := &kv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "kcd-demo-db"},
		Spec:       kv1alpha1.ConnectionSpec{Contract: databaseContract, OutputName: "db", Values: &apiextensionsv1.JSON{Raw: []byte(values)}},
		Status:     kv1alpha1.ConnectionStatus{Phase: kv1alpha1.ConnectionPhaseReady},
	}
	if owner != nil {
		conn.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return conn
}

func getConnectionDb(t *testing.T, testbed *releaseTestbed) *kv1alpha1.Connection {
	t.Helper()
	conn := &kv1alpha1.Connection{}
	if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "kcd-demo-db"}, conn); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestAConnectionNotControlledByTheReleaseIsLeftAlone(t *testing.T) {
	const theirs = `{"host":"theirs"}`
	const refused = "output[0]: Connection 'kcd-demo-db' exists and is not controlled by this Release"
	ctrlTrue := true
	demoOwner := &metav1.OwnerReference{APIVersion: kv1alpha1.GroupVersion.String(), Kind: "Release", Name: "demo", UID: "demo", Controller: &ctrlTrue}
	otherOwner := &metav1.OwnerReference{APIVersion: kv1alpha1.GroupVersion.String(), Kind: "Release", Name: "other", UID: "other", Controller: &ctrlTrue}
	staleUIDOwner := &metav1.OwnerReference{APIVersion: kv1alpha1.GroupVersion.String(), Kind: "Release", Name: "demo", UID: "old-demo-uid", Controller: &ctrlTrue}

	cases := map[string]struct {
		owner      *metav1.OwnerReference
		wantStatus string
		wantValues string
	}{
		"controlled by another Release":     {otherOwner, refused, theirs},
		"controlled by stale UID same name": {staleUIDOwner, refused, theirs},
		"unowned pre-existing Connection":   {nil, refused, theirs},
		"controlled by the current Release": {demoOwner, "", `{"host":"pg"}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
			testbed := newReleaseTestbed(t, manifest, "", afterRenderContext,
				withConnectionsGate, withObjects(t, readyHelmRelease(), outputConnectionDb(c.owner, theirs)))
			got := testbed.reconcile(t)
			if got.status != c.wantStatus {
				t.Fatalf("got the status %q, want %q", got.status, c.wantStatus)
			}
			if phase := getDemo(t, testbed).Status.Phase; c.wantStatus == refused && (got.err == nil || phase != kv1alpha1.ReleasePhaseError) {
				t.Fatalf("got the error %v and the phase %q, want an error to retry and ERROR", got.err, phase)
			}
			left := getConnectionDb(t, testbed)
			if values := string(left.Spec.Values.Raw); values != c.wantValues {
				t.Fatalf("got the values %s, want %s", values, c.wantValues)
			}
		})
	}
}

// changingAfterRead applies change to the object of key once the controller
// read it (skipListReads skips earlier read-only HelmRelease policy Lists when > 0,
// and negative values trigger only on Get). Its API server refuses, as a real one
// does, a patch that carries another UID than that of the object it holds, and a
// deletion whose precondition names another UID.
func changingAfterRead(
	t *testing.T,
	key client.ObjectKey,
	change func(ctx context.Context, c client.WithWatch, read client.Object),
	skipListReads ...int,
) func(*ReleaseReconciler) {
	skipLists := 0
	if len(skipListReads) > 0 {
		skipLists = skipListReads[0]
	}
	return func(r *ReleaseReconciler) {
		changed := false
		listSeen := 0
		heldUID := func(ctx context.Context, c client.WithWatch, obj client.Object) types.UID {
			current := obj.DeepCopyObject().(client.Object)
			if err := c.Get(ctx, key, current); err != nil {
				t.Fatal(err)
			}
			return current.GetUID()
		}
		r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, k, obj, opts...); err != nil || k != key || changed {
					return err
				}
				changed = true
				change(ctx, c, obj.DeepCopyObject().(client.Object))
				return nil
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil || changed || skipLists < 0 {
					return err
				}
				if hrList, ok := list.(*fluxv2.HelmReleaseList); ok {
					for i := range hrList.Items {
						if client.ObjectKeyFromObject(&hrList.Items[i]) == key {
							listSeen++
							if listSeen > skipLists {
								changed = true
								change(ctx, c, hrList.Items[i].DeepCopy())
							}
							break
						}
					}
				}
				return nil
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if client.ObjectKeyFromObject(obj) == key {
					data, err := patch.Data(obj)
					if err != nil {
						return err
					}
					var meta struct {
						Metadata struct {
							UID types.UID `json:"uid"`
						} `json:"metadata"`
					}
					if err := json.Unmarshal(data, &meta); err != nil {
						return err
					}
					if uid := meta.Metadata.UID; uid != "" && uid != heldUID(ctx, c, obj) {
						gvk, err := apiutil.GVKForObject(obj, c.Scheme())
						if err != nil {
							return err
						}
						return apierrors.NewInvalid(gvk.GroupKind(), obj.GetName(),
							field.ErrorList{field.Invalid(field.NewPath("metadata", "uid"), uid, "field is immutable")})
					}
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if client.ObjectKeyFromObject(obj) == key {
					deleteOptions := client.DeleteOptions{}
					deleteOptions.ApplyOptions(opts)
					if p := deleteOptions.Preconditions; p != nil && p.UID != nil && *p.UID != heldUID(ctx, c, obj) {
						gvk, err := apiutil.GVKForObject(obj, c.Scheme())
						if err != nil {
							return err
						}
						return apierrors.NewConflict(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, obj.GetName(),
							errors.New("the UID in the precondition does not match the UID in record"))
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		})
	}
}

// replacedBy deletes the object read and creates replacement, under the same name.
func replacedBy(t *testing.T, replacement client.Object) func(ctx context.Context, c client.WithWatch, read client.Object) {
	return func(ctx context.Context, c client.WithWatch, read client.Object) {
		if err := c.Delete(ctx, read); err != nil {
			t.Fatal(err)
		}
		if err := c.Create(ctx, replacement); err != nil {
			t.Fatal(err)
		}
	}
}

// rewritten writes the object read again, as its controller does with its
// status, which changes its resourceVersion and keeps its UID.
func rewritten(t *testing.T) func(ctx context.Context, c client.WithWatch, read client.Object) {
	return func(ctx context.Context, c client.WithWatch, read client.Object) {
		read.SetAnnotations(map[string]string{"test.kubocd.kubotal.io/written": "again"})
		if err := c.Update(ctx, read); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAConnectionReplacedOnceReadIsLeftAlone(t *testing.T) {
	const theirs = `{"host":"theirs"}`
	ctrlTrue := true
	demoOwner := &metav1.OwnerReference{APIVersion: kv1alpha1.GroupVersion.String(), Kind: "Release", Name: "demo", UID: "demo", Controller: &ctrlTrue}
	otherOwner := &metav1.OwnerReference{APIVersion: kv1alpha1.GroupVersion.String(), Kind: "Release", Name: "other", UID: "other", Controller: &ctrlTrue}
	mine := outputConnectionDb(demoOwner, `{"host":"old"}`)
	mine.UID = "mine"
	replacement := outputConnectionDb(otherOwner, theirs)
	replacement.UID = "theirs"
	manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
	key := client.ObjectKeyFromObject(mine)
	testbed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), mine),
		changingAfterRead(t, key, replacedBy(t, replacement)))
	if got := testbed.reconcile(t); got.err == nil {
		t.Fatalf("got no error and the status %q, want the patch refused", got.status)
	}
	left := getConnectionDb(t, testbed)
	if values := string(left.Spec.Values.Raw); left.UID != "theirs" || values != theirs {
		t.Fatalf("got the Connection %s with the values %s, want the replacement unchanged", left.UID, values)
	}
}

// A control: an object written again between the read and the patch, with the
// same UID, does not make the patch fail.
func TestARewriteOfTheConnectionOnceReadDoesNotFailThePatch(t *testing.T) {
	ctrlTrue := true
	demoOwner := &metav1.OwnerReference{APIVersion: kv1alpha1.GroupVersion.String(), Kind: "Release", Name: "demo", UID: "demo", Controller: &ctrlTrue}
	mine := outputConnectionDb(demoOwner, `{"host":"old"}`)
	mine.UID = "mine"
	manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
	testbed := newReleaseTestbed(t, manifest, "", afterRenderContext, withConnectionsGate, withObjects(t, readyHelmRelease(), mine),
		changingAfterRead(t, client.ObjectKeyFromObject(mine), rewritten(t)))
	if got := testbed.reconcile(t); got.err != nil {
		t.Fatalf("got the error %v, want the Connection patched", got.err)
	}
	if values := string(getConnectionDb(t, testbed).Spec.Values.Raw); values != `{"host":"pg"}` {
		t.Fatalf("got the values %s, want those of the output", values)
	}
}
