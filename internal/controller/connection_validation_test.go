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
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// hostSchema is a contract schema that declares host only.
const hostSchema = `{"properties":{"host":{"type":"string"}}}`

// databaseContract is the contract of the outputs.
const databaseContract = "database"

func TestConnectionValidationErrorsDoNotQuoteTheValues(t *testing.T) {
	cases := map[string]struct {
		schema string
		values string
		want   string
	}{
		"additional property named from the data": {hostSchema, `{"host":"pg","` + canaryPassword + `":"x"}`,
			"validation error on values: (root): a property is not declared in the schema"},
		"enum value from the data": {`{"properties":{"mode":{"type":"string","enum":["fast","safe"]}}}`, `{"mode":"` + canaryPassword + `"}`,
			`validation error on values: mode: must be one of the following: "fast", "safe"`},
		"pattern value from the data": {`{"properties":{"host":{"type":"string","pattern":"^pg"}}}`, `{"host":"` + canaryPassword + `"}`,
			"validation error on values: host: Does not match pattern '^pg'"},
		"enum value under a property named from the data": {`{"properties":{},"patternProperties":{"^s3":{"enum":["fast"]}}}`, `{"` + canaryPassword + `":"slow"}`,
			`validation error on values: (root): must be one of the following: "fast"`},
		"pattern value under a property named from the data": {`{"properties":{},"patternProperties":{"^s3":{"type":"string","pattern":"^pg"}}}`,
			`{"` + canaryPassword + `":"x"}`, "validation error on values: (root): Does not match pattern '^pg'"},
		"key twice": {hostSchema, `{"` + canaryPassword + `":1,"` + canaryPassword + `":2}`,
			"unable to parse connection values: they are not a map with distinct keys"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			contract := &kv1alpha1.ClusterContract{
				Spec:   kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(c.schema)}},
				Status: kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady},
			}
			err := checkConnection(contract, readyConnection("db", databaseContract, c.values))
			if err != nil && strings.Contains(err.Error(), canaryPassword[:7]) {
				t.Errorf("the error quotes the data: %s", err)
			}
			if err == nil || err.Error() != c.want {
				t.Fatalf("got error %v, want %q", err, c.want)
			}
		})
	}
}

// reconciledConnection is what one reconciliation of a connection left
// behind, in the sinks of a Release.
type reconciledConnection = reconciledRelease

// reconcileConnection reconciles once the Connection at key on the API server of k8sClient.
func reconcileConnection(t *testing.T, k8sClient client.WithWatch, key types.NamespacedName) reconciledConnection {
	t.Helper()
	log := &logBuffer{}
	recorder := record.NewFakeRecorder(100)
	logger := funcr.New(log.write, funcr.Options{Verbosity: 2})
	request := ctrl.Request{NamespacedName: key}
	result := reconciledConnection{}
	reconciler := &ConnectionReconciler{Client: k8sClient, EventRecorder: recorder, Logger: logger}
	_, result.err = reconciler.Reconcile(context.Background(), request)
	connection := &kv1alpha1.Connection{}
	if err := k8sClient.Get(context.Background(), key, connection); err != nil {
		t.Fatal(err)
	}
	result.status = connection.Status.Message
	result.log = log.buf.String()
	for len(recorder.Events) > 0 {
		result.events = append(result.events, <-recorder.Events)
	}
	return result
}

// outputPackage has one output, of the kind and the contract given, whose
// values add the property given to host.
const outputPackage = `outputs: |
  - contract: %s
    kind: %s
    name: db
    values:
      host: pg%s`

// The Connection controller and the Release controller are not run by the
// envtest suite: the test chains their reconciliations on one fake client.
func TestAContractRefusalReachesTheReleaseWithoutTheValues(t *testing.T) {
	const (
		propertyFromTheContext = "\n      \"{{ .Context.db.password }}\": x"
		contractFromTheContext = `"{{ .Context.db.password }}"`
		notDeclared            = "validation error on values: (root): a property is not declared in the schema"
	)
	clusterContract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: databaseContract},
		Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(hostSchema)}},
		Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady},
	}
	connectionKey := types.NamespacedName{Namespace: "apps", Name: BuildConnectionName("demo", "db")}
	cases := map[string]struct {
		contract string
		property string
		objects  []client.Object
		key      types.NamespacedName
		want     string
	}{
		"Connection refused by its ClusterContract": {databaseContract, propertyFromTheContext,
			[]client.Object{clusterContract}, connectionKey, notDeclared},
		"Connection whose contract is missing": {contractFromTheContext, "",
			nil, connectionKey, "the ClusterContract named in spec.contract is missing"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			objects := make([]client.Object, 0, 1+len(c.objects))
			objects = append(objects, readyHelmRelease())
			for _, object := range c.objects {
				objects = append(objects, object.DeepCopyObject().(client.Object))
			}
			manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, c.contract, kv1alpha1.KindConnection, c.property), "")
			testbed := newReleaseTestbed(t, manifest, "", afterRenderContext, withObjects(t, objects...), withConnectionsGate)
			if created := testbed.reconcile(t); created.err != nil {
				t.Fatalf("the output was not created: %v", created.err)
			}
			connection := reconcileConnection(t, testbed.client, c.key)
			release := testbed.reconcile(t)
			for sink, text := range connection.sinks() {
				if strings.Contains(text, canaryPassword[:7]) {
					t.Errorf("the %s of the Connection quotes the data:\n%s", sink, text)
				}
			}
			for sink, text := range release.sinks() {
				if strings.Contains(text, canaryPassword[:7]) {
					t.Errorf("the %s of the Release quotes the data:\n%s", sink, text)
				}
			}
			if !strings.Contains(connection.status, c.want) ||
				!slices.ContainsFunc(connection.events, func(event string) bool { return strings.Contains(event, c.want) }) ||
				connection.err == nil || !strings.Contains(connection.err.Error(), c.want) {
				t.Fatalf("got status %q, events %q and error %v of the Connection, want them to hold %q", connection.status, connection.events, connection.err, c.want)
			}
			release.mustReport(t, c.want)
			if want := "Connection 'db': " + c.want; release.status != want {
				t.Fatalf("got status %q of the Release, want %q", release.status, want)
			}
		})
	}
}

// withConnectionsGate turns on the connections feature gate.
func withConnectionsGate(r *ReleaseReconciler) {
	r.ConnectionsGate = true
}

func TestAnOutputConnectionThatNoControllerCheckedIsNamed(t *testing.T) {
	t.Run("gate off fails closed without creating connections", func(t *testing.T) {
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		testbed := newReleaseTestbed(t, manifest, "", afterRenderContext, withObjects(t, readyHelmRelease()))
		got := testbed.reconcile(t)
		release := &kv1alpha1.Release{}
		if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, release); err != nil {
			t.Fatal(err)
		}
		const want = "package outputs require the connections feature gate to be enabled"
		if got.err != nil || got.status != want || release.Status.Phase != kv1alpha1.ReleasePhaseError {
			t.Fatalf("got error %v, phase %q and status %q, want phase %q and status %q", got.err,
				release.Status.Phase, got.status, kv1alpha1.ReleasePhaseError, want)
		}
		conns := &kv1alpha1.ConnectionList{}
		if err := testbed.client.List(context.Background(), conns, client.InNamespace("apps")); err != nil {
			t.Fatal(err)
		}
		if len(conns.Items) != 0 {
			t.Fatalf("expected 0 Connection objects when connections feature gate is off, got %d", len(conns.Items))
		}
	})
	t.Run("gate on", func(t *testing.T) {
		const want = "Connection 'db': not checked yet"
		manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, ""), "")
		testbed := newReleaseTestbed(t, manifest, "", afterRenderContext, withObjects(t, readyHelmRelease()), withConnectionsGate)
		for _, reconciliation := range []string{"creation of the connection", "next reconciliation"} {
			got := testbed.reconcile(t)
			release := &kv1alpha1.Release{}
			if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, release); err != nil {
				t.Fatal(err)
			}
			if got.err != nil || got.status != want || release.Status.Phase != kv1alpha1.ReleasePhaseWaitOutputConnections {
				t.Fatalf("%s: got error %v, phase %q and status %q, want phase %q and status %q", reconciliation, got.err,
					release.Status.Phase, got.status, kv1alpha1.ReleasePhaseWaitOutputConnections, want)
			}
		}
	})
}

// twoOutputsPackage has the outputs a and b.
const twoOutputsPackage = `outputs: |
  - contract: database
    name: a
    values:
      host: pg
  - contract: database
    name: b
    values:
      host: pg`

func TestAnOutputConnectionInErrorComesBeforeAnUncheckedOne(t *testing.T) {
	manifest := fmt.Sprintf(afterRenderPackage, twoOutputsPackage, "")
	testbed := newReleaseTestbed(t, manifest, "", afterRenderContext, withObjects(t, readyHelmRelease()), withConnectionsGate)
	if created := testbed.reconcile(t); created.err != nil {
		t.Fatalf("the outputs were not created: %v", created.err)
	}
	b := &kv1alpha1.Connection{}
	if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: BuildConnectionName("demo", "b")}, b); err != nil {
		t.Fatal(err)
	}
	b.Status.Phase = kv1alpha1.ConnectionPhaseError
	if err := testbed.client.Status().Update(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	if got, want := testbed.reconcile(t), "Connection 'b': the ClusterContract named in spec.contract is missing"; got.status != want {
		t.Fatalf("got status %q, want %q", got.status, want)
	}
}

// storedMessage is a status message that names a property of the values, the
// canary, as gojsonschema words a property that the contract does not
// declare.
const storedMessage = "validation error on values: Additional property " + canaryPassword + "( is not allowed"

// withStoredMessage puts the output db of the Release demo in error with
// storedMessage, which the status of the Release copies.
func withStoredMessage(t *testing.T) func(*ReleaseReconciler) {
	return func(r *ReleaseReconciler) {
		ctx := context.Background()
		values := &apiextensionsv1.JSON{Raw: []byte(`{"host":"pg","` + canaryPassword + `(":"x"}`)}
		status := kv1alpha1.ConnectionStatus{Phase: kv1alpha1.ConnectionPhaseError, Message: storedMessage}
		connection := ownedByDemo(&kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Name: BuildConnectionName("demo", "db"), Namespace: "apps"},
			Spec:       kv1alpha1.ConnectionSpec{Contract: databaseContract, Values: values, OutputName: "db"},
		}).(*kv1alpha1.Connection)
		if err := r.Create(ctx, connection); err != nil {
			t.Fatal(err)
		}
		connection.Status = status
		if err := r.Status().Update(ctx, connection); err != nil {
			t.Fatal(err)
		}
		release := &kv1alpha1.Release{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "demo"}, release); err != nil {
			t.Fatal(err)
		}
		release.Status.Phase = kv1alpha1.ReleasePhaseWaitOutputConnections
		release.Status.Message = "Connection 'db': " + storedMessage
		release.Status.OutputConnectionByName = map[string]kv1alpha1.ReleaseOutputConnection{"db": {Kind: kv1alpha1.KindConnection,
			Name: connection.GetName(), Namespace: connection.GetNamespace(), Phase: status.Phase, Message: storedMessage}}
		if err := r.Status().Update(ctx, release); err != nil {
			t.Fatal(err)
		}
	}
}

// refusingContractReads refuses, as RBAC would, every read of a ClusterContract.
func refusingContractReads(base client.WithWatch) client.WithWatch {
	return interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj.(type) {
			case *kv1alpha1.ClusterContract:
				gvk, err := apiutil.GVKForObject(obj, c.Scheme())
				if err != nil {
					return err
				}
				resource := schema.GroupResource{Group: gvk.Group, Resource: strings.ToLower(gvk.Kind) + "s"}
				return apierrors.NewForbidden(resource, key.Name, errors.New("access denied"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

// The connection controllers and the Release controller are not run by the
// envtest suite: the test chains their reconciliations on one fake client.
func TestAnOutputConnectionKeepsItsStoredMessageOutOfTheRelease(t *testing.T) {
	const (
		propertyFromTheContext = "\n      \"{{ .Context.db.password }}\": x"
		notDeclared            = "validation error on values: (root): a property is not declared in the schema"
		refused                = ": the API server answered Forbidden, " + objectWithheld
	)
	clusterContract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: databaseContract},
		Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(hostSchema)}},
		Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady},
	}
	key := types.NamespacedName{Namespace: "apps", Name: BuildConnectionName("demo", "db")}
	scenarios := map[string]struct {
		refresh       func(base client.WithWatch) client.WithWatch // the connection controller runs before the Release
		refreshStatus string
		refreshError  string
		release       []func(*ReleaseReconciler)
		want          string
	}{
		"Release first": {want: notDeclared},
		"Release after a refused refresh": {refresh: refusingContractReads,
			refreshStatus: storedMessage,
			refreshError:  "could not get the ClusterContract" + refused,
			want:          notDeclared},
		"Release after the replacement": {refresh: func(base client.WithWatch) client.WithWatch { return base },
			refreshStatus: notDeclared,
			refreshError:  notDeclared,
			want:          notDeclared},
		"Release whose contract read is refused": {
			release: []func(*ReleaseReconciler){func(r *ReleaseReconciler) { r.Client = refusingContractReads(r.Client.(client.WithWatch)) }},
			want:    "could not get the ClusterContract" + refused},
	}
	for name, s := range scenarios {
		t.Run(name, func(t *testing.T) {
			manifest := fmt.Sprintf(afterRenderPackage, fmt.Sprintf(outputPackage, databaseContract, kv1alpha1.KindConnection, propertyFromTheContext), "")
			options := append([]func(*ReleaseReconciler){withConnectionsGate, withObjects(t, readyHelmRelease(), clusterContract.DeepCopy()),
				withStoredMessage(t)}, s.release...)
			testbed := newReleaseTestbed(t, manifest, "", afterRenderContext, options...)
			if s.refresh != nil {
				refreshed := reconcileConnection(t, s.refresh(testbed.client), key)
				for sink, text := range refreshed.sinks() {
					if sink != "status" && strings.Contains(text, canaryPassword[:7]) {
						t.Errorf("the %s of the Connection quotes the data:\n%s", sink, text)
					}
				}
				if refreshed.status != s.refreshStatus || refreshed.err == nil || refreshed.err.Error() != s.refreshError {
					t.Fatalf("got status %q and error %v of the Connection, want %q and %q", refreshed.status, refreshed.err,
						s.refreshStatus, s.refreshError)
				}
			}
			got := testbed.reconcile(t)
			for sink, text := range got.sinks() {
				if strings.Contains(text, canaryPassword[:7]) {
					t.Errorf("the %s of the Release quotes the data:\n%s", sink, text)
				}
			}
			got.mustReport(t, s.want)
			if got.status != "Connection 'db': "+s.want {
				t.Fatalf("got status %q of the Release, want %q", got.status, "Connection 'db': "+s.want)
			}
			release := &kv1alpha1.Release{}
			if err := testbed.client.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "demo"}, release); err != nil {
				t.Fatal(err)
			}
			if output := release.Status.OutputConnectionByName["db"]; output.Message != s.want || output.Phase != kv1alpha1.ConnectionPhaseError {
				t.Fatalf("got output %+v in the status of the Release, want phase ERROR and message %q", output, s.want)
			}
		})
	}
}

// refusingCanaryRequests refuses, as the API server would, to read a contract
// of the kinds given whose name holds the canary, quoting the name, and, as an
// admission webhook would, a status update of a connection whose values hold
// the canary, quoting the values.
func refusingCanaryRequests(base client.WithWatch, contractKinds ...string) client.WithWatch {
	return interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			gvk, err := apiutil.GVKForObject(obj, c.Scheme())
			if err != nil {
				return err
			}
			if slices.Contains(contractKinds, gvk.Kind) && strings.Contains(key.Name, canaryPassword[:7]) {
				resource := schema.GroupResource{Group: gvk.Group, Resource: strings.ToLower(gvk.Kind) + "s"}
				return apierrors.NewForbidden(resource, key.Name, errors.New("access denied"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch,
			opts ...client.SubResourcePatchOption) error {
			connection, ok := obj.(*kv1alpha1.Connection)
			if ok && strings.Contains(string(connection.GetValuesRaw()), canaryPassword[:7]) {
				gvk, err := apiutil.GVKForObject(obj, c.Scheme())
				if err != nil {
					return err
				}
				resource := schema.GroupResource{Group: gvk.Group, Resource: strings.ToLower(gvk.Kind) + "s"}
				return apierrors.NewForbidden(resource, obj.GetName(),
					fmt.Errorf("admission webhook \"policy.example.com\" denied the request: the values %s are protected", connection.GetValuesRaw()))
			}
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	})
}

func TestARefusedRequestOfTheConnectionControllersIsReturnedWithoutTheAnswer(t *testing.T) {
	values := &apiextensionsv1.JSON{Raw: []byte(`{"host":"pg","` + canaryPassword + `":"x"}`)}
	connection := func(contract string) client.Object {
		return &kv1alpha1.Connection{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "apps"},
			Spec: kv1alpha1.ConnectionSpec{Contract: contract, Values: values}}
	}
	clusterContract := &kv1alpha1.ClusterContract{ObjectMeta: metav1.ObjectMeta{Name: databaseContract},
		Spec:   kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(hostSchema)}},
		Status: kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady}}
	const answered = "the API server answered Forbidden, " + objectWithheld
	cases := map[string]struct {
		objects []client.Object
		refused []string
		want    string
	}{
		"ClusterContract of a Connection": {[]client.Object{connection(canaryPassword)},
			[]string{"ClusterContract"}, "could not get the ClusterContract: " + answered},
		"status of a Connection": {[]client.Object{connection(databaseContract), clusterContract},
			nil, "could not update the Connection status: " + answered},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := kv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			objects := make([]client.Object, 0, len(c.objects))
			for _, object := range c.objects {
				objects = append(objects, object.DeepCopyObject().(client.Object))
			}
			base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&kv1alpha1.Connection{}).Build()
			got := reconcileConnection(t, refusingCanaryRequests(base, c.refused...), client.ObjectKeyFromObject(c.objects[0]))
			for sink, text := range got.sinks() {
				if strings.Contains(text, canaryPassword[:7]) {
					t.Errorf("the %s quotes the data:\n%s", sink, text)
				}
			}
			if got.err == nil || got.err.Error() != c.want {
				t.Fatalf("got returned error %v, want %q", got.err, c.want)
			}
		})
	}
}

func TestEmptyValuesConnectionRequiresReadyClusterContract(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: "apps", Name: "empty-conn"}
	emptyConn := func() *kv1alpha1.Connection {
		return &kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Generation: 1},
			Spec:       kv1alpha1.ConnectionSpec{Contract: databaseContract, Values: nil},
		}
	}

	t.Run("missing ClusterContract fails closed even with nil values", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(emptyConn()).
			WithStatusSubresource(&kv1alpha1.Connection{}).Build()
		got := reconcileConnection(t, cl, key)
		conn := &kv1alpha1.Connection{}
		if err := cl.Get(context.Background(), key, conn); err != nil {
			t.Fatal(err)
		}
		if conn.Status.Phase != kv1alpha1.ConnectionPhaseError || got.err == nil ||
			!strings.Contains(conn.Status.Message, "the ClusterContract named in spec.contract is missing") {
			t.Fatalf("expected ERROR for missing ClusterContract on empty values, got phase=%q msg=%q err=%v",
				conn.Status.Phase, conn.Status.Message, got.err)
		}
	})

	t.Run("unready ClusterContract fails closed even with nil values", func(t *testing.T) {
		unready := &kv1alpha1.ClusterContract{
			ObjectMeta: metav1.ObjectMeta{Name: databaseContract},
			Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseError},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(emptyConn(), unready).
			WithStatusSubresource(&kv1alpha1.Connection{}).Build()
		_ = reconcileConnection(t, cl, key)
		conn := &kv1alpha1.Connection{}
		if err := cl.Get(context.Background(), key, conn); err != nil {
			t.Fatal(err)
		}
		if conn.Status.Phase != kv1alpha1.ConnectionPhaseError || !strings.Contains(conn.Status.Message, "contract is not ready") {
			t.Fatalf("expected ERROR for unready ClusterContract, got phase=%q msg=%q", conn.Status.Phase, conn.Status.Message)
		}
	})

	t.Run("ready ClusterContract with optional schema succeeds with nil values", func(t *testing.T) {
		ready := &kv1alpha1.ClusterContract{
			ObjectMeta: metav1.ObjectMeta{Name: databaseContract, Generation: 2},
			Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(hostSchema)}},
			Status:     kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady},
		}
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(emptyConn(), ready).
			WithStatusSubresource(&kv1alpha1.Connection{}).Build()
		got := reconcileConnection(t, cl, key)
		conn := &kv1alpha1.Connection{}
		if err := cl.Get(context.Background(), key, conn); err != nil {
			t.Fatal(err)
		}
		if got.err != nil || conn.Status.Phase != kv1alpha1.ConnectionPhaseReady ||
			conn.Status.ContractKind != kv1alpha1.KindClusterContract || conn.Status.ContractGeneration != 2 {
			t.Fatalf("expected READY Connection with ClusterContract metadata, got status=%+v err=%v", conn.Status, got.err)
		}
	})
}
