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
package main

import (
	"context"
	"errors"
	"fmt"
	kubocdv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/controller"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// watchCanary is the name of the object of an event, which the selector of a
// map function holds, and the error of the cache can quote.
const watchCanary = "s3cr3t-SEC1-canary-name"

// mapFunction is a map function of a watch of the controller, the object
// whose event it maps, the message it logs and the selector it lists with.
type mapFunction struct {
	build    func(reader client.Reader, logger logr.Logger) handler.MapFunc
	object   client.Object
	msg      string
	selector string
}

func mapFunctions() map[string]mapFunction {
	named := metav1.ObjectMeta{Namespace: "apps", Name: watchCanary}
	clusterContract := &kubocdv1alpha1.ClusterContract{ObjectMeta: metav1.ObjectMeta{Name: watchCanary}}
	return map[string]mapFunction{
		"findConnectionFromContract": {findConnectionFromContract, clusterContract,
			"findConnectionFromContract(): Unable to find contract bindings",
			controller.ContractIndexOnConnection + "=" + watchCanary},
		"findClaimFromConnection": {findClaimFromConnection, &kubocdv1alpha1.Connection{ObjectMeta: named},
			"findClaimFromConnection(): Unable to find claim bindings",
			controller.ClaimIndexOnTargetConnection + "=" + watchCanary},
		"findClaimFromContract": {findClaimFromContract, clusterContract,
			"findClaimFromContract(): Unable to find claim bindings",
			controller.ClaimIndexOnContract + "=" + watchCanary},
		"findReleaseFromWatchedInputConnection": {findReleaseFromWatchedInputConnection,
			&kubocdv1alpha1.Connection{ObjectMeta: named},
			"findReleaseFromWatchedInputConnection(): Unable to find Connection bindings",
			watchedInputConnectionIndexOnRelease + "=apps:" + watchCanary},
		"findReleaseFromContext": {func(r client.Reader, l logr.Logger) handler.MapFunc {
			return findReleaseFromContext(r, configstore.New(), l)
		}, &kubocdv1alpha1.Context{ObjectMeta: named},
			"findReleaseFromContext(): Unable to find Context bindings", contextIndexOnRelease + "=apps:" + watchCanary},
		"findReleaseFromConfig": {func(r client.Reader, l logr.Logger) handler.MapFunc {
			return findReleaseFromConfig(r, "apps", l)
		}, &kubocdv1alpha1.Config{ObjectMeta: named},
			"findReleaseFromConfig(): Unable to find releases", ""},
		"findChildFromParent": {findChildFromParent, &kubocdv1alpha1.Context{ObjectMeta: named},
			"findChildFromParent(): Unable to find Context bindings", parentIndexOnChild + "=apps:" + watchCanary},
	}
}

// listing is a client whose lists answer list, with the selector they ask
// for.
func listing(t *testing.T, list func(list client.ObjectList, selector string) error) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := kubocdv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build(), interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, objects client.ObjectList, opts ...client.ListOption) error {
			options := client.ListOptions{}
			options.ApplyOptions(opts)
			selector := ""
			if options.FieldSelector != nil {
				selector = options.FieldSelector.String()
			}
			return list(objects, selector)
		},
	})
}

// twoObjects fills list with the objects ns-a/a and ns-b/b.
func twoObjects(list client.ObjectList) error {
	items := make([]runtime.Object, 0, 2)
	for _, name := range []string{"a", "b"} {
		var item client.Object
		switch list.(type) {
		case *kubocdv1alpha1.ConnectionList:
			item = &kubocdv1alpha1.Connection{}
		case *kubocdv1alpha1.ReleaseList:
			item = &kubocdv1alpha1.Release{}
		case *kubocdv1alpha1.ContextList:
			item = &kubocdv1alpha1.Context{}
		case *kubocdv1alpha1.ClaimList:
			item = &kubocdv1alpha1.Claim{}
		default:
			return fmt.Errorf("unexpected list %T", list)
		}
		item.SetNamespace("ns-" + name)
		item.SetName(name)
		items = append(items, item)
	}
	return apimeta.SetList(list, items)
}

// logLines collects the lines of a logger.
type logLines struct {
	lines []string
}

func (l *logLines) write(prefix, args string) {
	l.lines = append(l.lines, prefix+" "+args)
}

// releases is the resource of the lists that the API server refuses.
var releases = schema.GroupResource{Group: "kubocd.kubotal.io", Resource: "releases"}

func TestAFailedListOfAWatchIsLoggedWithoutItsMessage(t *testing.T) {
	failures := map[string]struct {
		err  error
		want string
	}{
		"cache error": {fmt.Errorf("unable to list the objects of %s: no such index in the cache", watchCanary),
			"the request to the API server failed, message withheld, as it can quote the object"},
		"refused by the API server": {apierrors.NewForbidden(releases, watchCanary, errors.New("access denied")),
			"the API server answered Forbidden, message withheld, as it can quote the object"},
	}
	for name, m := range mapFunctions() {
		for failure, f := range failures {
			t.Run(name+", "+failure, func(t *testing.T) {
				if !strings.Contains(f.err.Error(), watchCanary) {
					t.Fatalf("the error %q does not quote the canary", f.err)
				}
				log := &logLines{}
				reader := listing(t, func(client.ObjectList, string) error { return f.err })
				got := m.build(reader, funcr.New(log.write, funcr.Options{}))(context.Background(), m.object)
				text := strings.Join(log.lines, "\n")
				if len(got) != 0 || len(log.lines) != 1 || strings.Contains(text, watchCanary) ||
					!strings.Contains(text, `"msg"="`+m.msg+`"`) || !strings.Contains(text, `"error"="`+f.want+`"`) {
					t.Fatalf("got requests %v and log\n%s\nwant no request and one line %q with %q", got, text, m.msg, f.want)
				}
			})
		}
	}
}

func TestAWatchThatFindsNothingLogsNothing(t *testing.T) {
	for name, m := range mapFunctions() {
		t.Run(name, func(t *testing.T) {
			log := &logLines{}
			reader := listing(t, func(client.ObjectList, string) error { return apierrors.NewNotFound(releases, watchCanary) })
			got := m.build(reader, funcr.New(log.write, funcr.Options{}))(context.Background(), m.object)
			if len(got) != 0 || len(log.lines) != 0 {
				t.Fatalf("got requests %v and log %v, want neither", got, log.lines)
			}
		})
	}
}

func TestAWatchRequestsTheObjectsItLists(t *testing.T) {
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "ns-a", Name: "a"}},
		{NamespacedName: types.NamespacedName{Namespace: "ns-b", Name: "b"}}}
	for name, m := range mapFunctions() {
		t.Run(name, func(t *testing.T) {
			selectors := make([]string, 0, 1)
			reader := listing(t, func(list client.ObjectList, selector string) error {
				selectors = append(selectors, selector)
				return twoObjects(list)
			})
			got := m.build(reader, logr.Discard())(context.Background(), m.object)
			if !slices.Equal(got, want) || !slices.Equal(selectors, []string{m.selector}) {
				t.Fatalf("got requests %v from the lists %q, want %v from %q", got, selectors, want, m.selector)
			}
		})
	}
}

// failingIndexer records the indexes it creates, and fails to create the one
// named failing.
type failingIndexer struct {
	failing string
	created []string
}

func (f *failingIndexer) IndexField(_ context.Context, _ client.Object, field string, _ client.IndexerFunc) error {
	if field == f.failing {
		return errors.New("unable to get the informer")
	}
	f.created = append(f.created, field)
	return nil
}

func TestAnIndexOfTheReleasesThatCannotBeCreatedIsReturned(t *testing.T) {
	names := []string{watchedInputConnectionIndexOnRelease, watchedInputContractIndexOnRelease, contextIndexOnRelease}
	for _, name := range names {
		err := indexReleases(&failingIndexer{failing: name}, true)
		want := "could not create the index " + name + " of the Releases: unable to get the informer"
		if err == nil || err.Error() != want {
			t.Errorf("got %v, want %q", err, want)
		}
	}
	indexer := &failingIndexer{}
	if err := indexReleases(indexer, true); err != nil || !slices.Equal(indexer.created, names) {
		t.Fatalf("got error %v and the indexes %q, want %q", err, indexer.created, names)
	}
	// With connectionsGate=false, only contextIndexOnRelease is registered.
	noConnIndexer := &failingIndexer{}
	if err := indexReleases(noConnIndexer, false); err != nil ||
		!slices.Equal(noConnIndexer.created, []string{contextIndexOnRelease}) {
		t.Fatalf("connectionsGate=false: got error %v and indexes %q, want [%q]",
			err, noConnIndexer.created, contextIndexOnRelease)
	}
}

func TestFindReleaseFromConfigIgnoresForeignNamespaces(t *testing.T) {
	called := false
	reader := listing(t, func(list client.ObjectList, _ string) error {
		called = true
		return twoObjects(list)
	})
	fn := findReleaseFromConfig(reader, "kubocd", logr.Discard())
	foreignCfg := &kubocdv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "evil"}}
	if got := fn(context.Background(), foreignCfg); len(got) != 0 || called {
		t.Fatalf("foreign namespace Config should be ignored without listing Releases, got=%v called=%t", got, called)
	}
	ctrlCfg := &kubocdv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Namespace: "kubocd", Name: "ok"}}
	if got := fn(context.Background(), ctrlCfg); len(got) != 2 || !called {
		t.Fatalf("controller namespace Config should list Releases, got=%v called=%t", got, called)
	}
}

func TestContractWatchesScopeLocalContractsToNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kubocdv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		build  func(client.Reader, logr.Logger) handler.MapFunc
		object client.Object
		wantNS string
	}{
		{"Connection from ClusterContract", findConnectionFromContract,
			&kubocdv1alpha1.ClusterContract{ObjectMeta: metav1.ObjectMeta{Name: "db"}}, ""},
		{"Claim from ClusterContract", findClaimFromContract,
			&kubocdv1alpha1.ClusterContract{ObjectMeta: metav1.ObjectMeta{Name: "db"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotNS string
			reader := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build(), interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, opts ...client.ListOption) error {
					options := client.ListOptions{}
					options.ApplyOptions(opts)
					gotNS = options.Namespace
					return nil
				},
			})
			_ = tc.build(reader, logr.Discard())(context.Background(), tc.object)
			if gotNS != tc.wantNS {
				t.Fatalf("got list namespace %q, want %q", gotNS, tc.wantNS)
			}
		})
	}
}

// recordingIndexer keeps the function of each index it creates.
type recordingIndexer map[string]client.IndexerFunc

func (r recordingIndexer) IndexField(_ context.Context, _ client.Object, field string,
	extract client.IndexerFunc) error {
	r[field] = extract
	return nil
}

func TestTheIndexesOfTheClaimsHoldOnlyTheClaimsThatNameAConnection(t *testing.T) {
	for _, name := range []string{controller.ClaimIndexOnContract, controller.ClaimIndexOnTargetConnection} {
		err := indexClaims(&failingIndexer{failing: name})
		want := "could not create the index " + name + " of the Claims: unable to get the informer"
		if err == nil || err.Error() != want {
			t.Errorf("got %v, want %q", err, want)
		}
	}
	indexer := recordingIndexer{}
	if err := indexClaims(indexer); err != nil {
		t.Fatal(err)
	}
	toConnection := &kubocdv1alpha1.Claim{Spec: kubocdv1alpha1.ClaimSpec{Contract: "database-v1",
		Target: kubocdv1alpha1.ClaimTarget{Connection: "ext-pg"}}}
	toProvisioner := &kubocdv1alpha1.Claim{Spec: kubocdv1alpha1.ClaimSpec{Contract: "database-v1",
		Target: kubocdv1alpha1.ClaimTarget{Provisioner: "postgresql"}}}
	for index, want := range map[string][]string{
		controller.ClaimIndexOnContract: {"database-v1"}, controller.ClaimIndexOnTargetConnection: {"ext-pg"},
	} {
		if got := indexer[index](toConnection); !slices.Equal(got, want) {
			t.Errorf("%s of a claim on a connection: got %q, want %q", index, got, want)
		}
		if got := indexer[index](toProvisioner); len(got) != 0 {
			t.Errorf("%s of a claim on a provisioner: got %q, want nothing", index, got)
		}
	}
}

func TestFindReleaseFromWatchedInputConnectionWakesContractWatchers(t *testing.T) {
	indexer := recordingIndexer{}
	if err := indexReleases(indexer, true); err != nil {
		t.Fatal(err)
	}
	rel := &kubocdv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "consumer"},
		Status: kubocdv1alpha1.ReleaseStatus{
			WatchedInputConnections: []kubocdv1alpha1.InputConnectionReference{
				{Kind: kubocdv1alpha1.KindClusterContract, Namespace: "apps", Name: "postgres-v1"},
				{Kind: kubocdv1alpha1.KindConnection, Namespace: "apps", Name: "existing-pg"},
			},
		},
	}
	if got := indexer[watchedInputContractIndexOnRelease](rel); !slices.Equal(got, []string{"apps:postgres-v1"}) {
		t.Fatalf("contract index extracted %v, want [apps:postgres-v1]", got)
	}
	if got := indexer[watchedInputConnectionIndexOnRelease](rel); !slices.Equal(got, []string{"apps:existing-pg"}) {
		t.Fatalf("connection index extracted %v, want [apps:existing-pg]", got)
	}

	scheme := runtime.NewScheme()
	if err := kubocdv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rel).
		WithIndex(
			&kubocdv1alpha1.Release{},
			watchedInputConnectionIndexOnRelease,
			indexer[watchedInputConnectionIndexOnRelease],
		).
		WithIndex(
			&kubocdv1alpha1.Release{},
			watchedInputContractIndexOnRelease,
			indexer[watchedInputContractIndexOnRelease],
		).
		Build()

	mapper := findReleaseFromWatchedInputConnection(cl, logr.Discard())
	// A newly created Connection for postgres-v1 in "apps" wakes consumer even if its name is unseen.
	newConn := &kubocdv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "brand-new-pg"},
		Spec:       kubocdv1alpha1.ConnectionSpec{Contract: "postgres-v1"},
	}
	reqs := mapper(context.Background(), newConn)
	wantReq := reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "apps", Name: "consumer"},
	}
	if len(reqs) != 1 || reqs[0] != wantReq {
		t.Fatalf("new contract Connection mapped to %v, want [apps/consumer]", reqs)
	}
	// An update to existing-pg (matching both connection and contract indexes) is deduplicated to 1 request.
	dupConn := &kubocdv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "existing-pg"},
		Spec:       kubocdv1alpha1.ConnectionSpec{Contract: "postgres-v1"},
	}
	if reqsDup := mapper(context.Background(), dupConn); len(reqsDup) != 1 {
		t.Fatalf("expected deduplicated reconcile request, got %v", reqsDup)
	}
	// A Connection in another namespace does not wake apps/consumer.
	otherNSConn := &kubocdv1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "brand-new-pg"},
		Spec:       kubocdv1alpha1.ConnectionSpec{Contract: "postgres-v1"},
	}
	if reqsOther := mapper(context.Background(), otherNSConn); len(reqsOther) != 0 {
		t.Fatalf("foreign namespace contract Connection mapped to %v, want empty", reqsOther)
	}
}
