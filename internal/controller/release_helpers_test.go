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
	"kubocd/internal/kubopackage"
	"kubocd/internal/kuboschema"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestComputeContextAllowsExplicitPlatformDefaultContextAcrossNamespaces(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	platformCtx := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: "okdp-system"},
		Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"ingress":{"suffix":"okdp.sandbox"}}`)}},
		Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady, Context: &apiextensionsv1.JSON{Raw: []byte(`{"ingress":{"suffix":"okdp.sandbox"}}`)}},
	}
	privateCtx := &kv1alpha1.Context{
		ObjectMeta: metav1.ObjectMeta{Name: "private-other", Namespace: "okdp-system"},
		Spec:       kv1alpha1.ContextSpec{Context: &apiextensionsv1.JSON{Raw: []byte(`{"secretKey":"no"}`)}},
		Status:     kv1alpha1.ContextStatus{Phase: kv1alpha1.ContextPhaseReady, Context: &apiextensionsv1.JSON{Raw: []byte(`{"secretKey":"no"}`)}},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(platformCtx, privateCtx).Build()

	store := configstore.New()
	if err := store.AddConfigs(&kv1alpha1.ConfigList{Items: []kv1alpha1.Config{{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "kubocd"},
		Spec: kv1alpha1.ConfigSpec{
			DefaultContexts: []kv1alpha1.NamespacedName{{Name: "platform", Namespace: "okdp-system"}},
		},
	}}}, "kubocd"); err != nil {
		t.Fatal(err)
	}

	for _, skipDefault := range []bool{false, true} {
		rel := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: "cert-manager", Namespace: "kubocd-system"},
			Spec: kv1alpha1.ReleaseSpec{
				SkipDefaultContext: skipDefault,
				Contexts:           []kv1alpha1.NamespacedName{{Name: "platform", Namespace: "okdp-system"}},
			},
		}
		merged, _, rerr := ComputeContext(context.Background(), cl, rel, store, map[string]interface{}{})
		if rerr != nil {
			t.Fatalf("skipDefault=%v: unexpected ComputeContext error on platform default context: %v", skipDefault, rerr)
		}
		ing, _ := merged["ingress"].(map[string]interface{})
		if ing["suffix"] != "okdp.sandbox" {
			t.Fatalf("skipDefault=%v: unexpected merged context: %v", skipDefault, merged)
		}
	}

	deniedRel := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "kubocd-system"},
		Spec: kv1alpha1.ReleaseSpec{
			Contexts: []kv1alpha1.NamespacedName{{Name: "private-other", Namespace: "okdp-system"}},
		},
	}
	if _, _, rerr := ComputeContext(context.Background(), cl, deniedRel, store, map[string]interface{}{}); rerr == nil {
		t.Fatal("expected non-default cross-namespace Context without allowedNamespaces to be denied")
	}
}

func TestExcludedFunctionInReleaseParametersIsRejected(t *testing.T) {
	for _, name := range []string{"now", "resolveDNS"} {
		t.Run(name, func(t *testing.T) {
			release := &kv1alpha1.Release{}
			release.Spec.Parameters = &apiextensionsv1.JSON{Raw: []byte(`{"value":"{{ ` + name + ` }}"}`)}
			_, err := HandleParameters(release, map[string]interface{}{}, configstore.New(), &kubopackage.PckContainer{})
			if err == nil {
				t.Fatal("parameters using an excluded function should be rejected")
			}
			for _, want := range []string{"parameters", `function "` + name + `" not defined`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err.Error(), want)
				}
			}
		})
	}
}

func TestExcludedFunctionInConnectionRefDefaultIsRejected(t *testing.T) {
	for _, name := range []string{"now", "resolveDNS"} {
		t.Run(name, func(t *testing.T) {
			def := `{{ ` + name + ` }}`
			pckContainer := &kubopackage.PckContainer{
				DefaultParameters:    map[string]interface{}{"db": def},
				ParamConnectionDecls: []kuboschema.ConnectionDecl{{Path: []string{"db"}, Contract: databaseContract, Default: def}},
			}
			_, err := HandleParameters(&kv1alpha1.Release{}, map[string]interface{}{}, configstore.New(), pckContainer)
			if err == nil {
				t.Fatal("a connectionRef default using an excluded function should be rejected")
			}
			for _, want := range []string{"default of connection parameter 'db'", `function "` + name + `" not defined`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err.Error(), want)
				}
			}
		})
	}
}
