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
	"kubocd/internal/kubopackage"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// releaseConnections serves the Connections given as the outputs of every Release.
type releaseConnections struct {
	client.Client
	connections []kv1alpha1.Connection
}

func (c releaseConnections) FindOutputConnectionsFromRelease(context.Context, *kv1alpha1.Release) ([]kv1alpha1.Connection, ReconcileError) {
	return c.connections, nil
}

func (c releaseConnections) FindConnectionsFromContract(context.Context, string, string) ([]kv1alpha1.Connection, ReconcileError) {
	return nil, nil
}

func TestTheErrorOnTheValuesOfAConnectionNumbersItsInput(t *testing.T) {
	provider := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "provider", UID: types.UID("provider-uid")},
	}
	ctrlTrue := true
	ownerRef := metav1.OwnerReference{
		APIVersion: kv1alpha1.GroupVersion.String(),
		Kind:       "Release",
		Name:       provider.Name,
		UID:        provider.UID,
		Controller: &ctrlTrue,
	}
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	// Connections of equal priority are sorted by name, the last name first.
	cases := map[string]struct{ invalid, valid string }{
		"connection sorted first":  {"pg-b", "pg-a"},
		"connection sorted second": {"pg-a", "pg-b"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			validConn := *readyConnection(c.valid, databaseContract, `{"host":"pg"}`)
			validConn.OwnerReferences = []metav1.OwnerReference{ownerRef}
			invalidConn := *readyConnection(c.invalid, databaseContract, `["pg"]`)
			invalidConn.OwnerReferences = []metav1.OwnerReference{ownerRef}
			helper := releaseConnections{
				Client:      fake.NewClientBuilder().WithScheme(scheme).WithObjects(provider).Build(),
				connections: []kv1alpha1.Connection{validConn, invalidConn},
			}
			inputs := []*kubopackage.InputRendered{
				{Contract: "cache", Alias: "cache", Optional: true},
				{Contract: "queue", Alias: "queue", Optional: true},
				{Contract: databaseContract, Alias: "db", AllowMultiple: true},
			}
			for _, input := range inputs {
				input.ReleaseRef.Namespace, input.ReleaseRef.Name = "apps", "provider"
			}
			_, rErr := BuildInputModel(context.Background(), helper, "apps", inputs)
			if want := "input#3: the values of the connection are not a map"; rErr == nil || rErr.Error() != want {
				t.Fatalf("got %v, want %q", rErr, want)
			}
		})
	}
}
