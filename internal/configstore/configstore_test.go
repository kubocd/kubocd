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

package configstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kubocd/api/v1alpha1"
	"kubocd/internal/configstore"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultNamespace = "kubocd"
	packageUrl       = "quay.io/kubocd/packages/demo:0.1.0"
	keptPackageUrl   = "ghcr.io/kubocd/packages/demo:0.1.0"
	changed          = "changed"
)

type reader struct {
	name string
	read func(c configstore.Configuration) interface{}
}

// readers call every method of Configuration, once each: two calls to a
// ConfigStore can see two configurations.
var readers = []reader{
	{"IsClusterRole", func(s configstore.Configuration) interface{} { return s.IsClusterRole("role-a") }},
	{"GetPackageRedirect", packageRedirect(packageUrl)},
	{"GetPackageRedirect with no NewPrefix", packageRedirect(keptPackageUrl)},
	{"GetImageRedirects", func(s configstore.Configuration) interface{} { return s.GetImageRedirects() }},
	{"GetDefaultContexts", func(s configstore.Configuration) interface{} { return s.GetDefaultContexts() }},
	{"GetDefaultNamespaceContexts", func(s configstore.Configuration) interface{} { return s.GetDefaultNamespaceContexts() }},
	{"ObjectMap", func(s configstore.Configuration) interface{} { return sortedObjectMap(s.ObjectMap()) }},
	{"GetOnFailureStrategy", func(s configstore.Configuration) interface{} { return s.GetOnFailureStrategy("retry") }},
	{"GetDefaultOnFailureStrategy", func(s configstore.Configuration) interface{} { return s.GetDefaultOnFailureStrategy() }},
	{"GetDefaultHelmTimeout", func(s configstore.Configuration) interface{} { return s.GetDefaultHelmTimeout().String() }},
	{"GetDefaultHelmInterval", func(s configstore.Configuration) interface{} { return s.GetDefaultHelmInterval().String() }},
	{"GetSpecPatch", func(s configstore.Configuration) interface{} { return s.GetSpecPatch() }},
	{"GetDefaultPackageInterval", func(s configstore.Configuration) interface{} { return s.GetDefaultPackageInterval().String() }},
}

func packageRedirect(url string) func(c configstore.Configuration) interface{} {
	return func(s configstore.Configuration) interface{} {
		spec, newUrl := s.GetPackageRedirect(url)
		return []interface{}{spec, newUrl}
	}
}

// sortedObjectMap sorts the two lists that ObjectMap builds from maps.
func sortedObjectMap(m map[string]interface{}) map[string]interface{} {
	sort.Strings(m["clusterRoles"].([]string))
	strategies := m["onFailureStrategies"].([]map[string]interface{})
	sort.Slice(strategies, func(i, j int) bool {
		return strategies[i]["name"].(string) < strategies[j]["name"].(string)
	})
	return m
}

func answer(t *testing.T, r reader, c configstore.Configuration) string {
	data, err := json.Marshal(r.read(c))
	if err != nil {
		t.Errorf("%s: %v", r.name, err)
	}
	return string(data)
}

// answers gives the answer of every reader, marshalled, so that it can be
// compared once the store changed.
func answers(t *testing.T, c configstore.Configuration) map[string]string {
	result := make(map[string]string, len(readers))
	for _, r := range readers {
		result[r.name] = answer(t, r, c)
	}
	return result
}

func strategy(name string, value string) *v1alpha1.OnFailureStrategySpec {
	return &v1alpha1.OnFailureStrategySpec{Name: name, Strategy: &apiextensionsv1.JSON{Raw: []byte(value)}}
}

func duration(d time.Duration) *v1alpha1.Duration {
	v := v1alpha1.NewDuration(d)
	return &v
}

// configsA and configsB set every field of the configuration, each to another value.
func configsA() *v1alpha1.ConfigList {
	return &v1alpha1.ConfigList{Items: []v1alpha1.Config{
		{ObjectMeta: metav1.ObjectMeta{Name: "a-routing"}, Spec: v1alpha1.ConfigSpec{
			ClusterRoles: []string{"role-a"},
			PackageRedirects: []*v1alpha1.PackageRedirectSpec{
				{OldPrefix: "quay.io/kubocd/", NewPrefix: "mirror-a.local/kubocd/",
					OciAddOn: v1alpha1.OciAddOn{SecretRef: &fluxmeta.LocalObjectReference{Name: "pull-a"}}},
				{OldPrefix: "ghcr.io/kubocd/", OciAddOn: v1alpha1.OciAddOn{SecretRef: &fluxmeta.LocalObjectReference{Name: "ghcr-a"}}},
			},
			ImageRedirects: []*v1alpha1.ImageRedirectSpec{
				{OldPrefix: "docker.io/", NewPrefix: "mirror-a.local/", ImagePullSecrets: []string{"pull-a"}},
			},
			DefaultContexts:          []v1alpha1.NamespacedName{{Name: "cluster-a"}},
			DefaultNamespaceContexts: []string{"project-a"},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "a-tuning"}, Spec: v1alpha1.ConfigSpec{
			OnFailureStrategies: []*v1alpha1.OnFailureStrategySpec{
				strategy("retry", `{"install":{"remediation":{"retries":3}}}`),
				strategy("keep-a", `{"upgrade":{"remediation":{"retries":1}}}`),
			},
			DefaultOnFailureStrategy: "retry",
			DefaultHelmTimeout:       duration(3 * time.Minute),
			DefaultHelmInterval:      duration(10 * time.Minute),
			DefaultPackageInterval:   duration(15 * time.Minute),
			SpecPatch:                &apiextensionsv1.JSON{Raw: []byte(`{"timeout":"3m"}`)},
		}},
	}}
}

func configsB() *v1alpha1.ConfigList {
	return &v1alpha1.ConfigList{Items: []v1alpha1.Config{
		{ObjectMeta: metav1.ObjectMeta{Name: "b-routing"}, Spec: v1alpha1.ConfigSpec{
			ClusterRoles: []string{"role-b"},
			PackageRedirects: []*v1alpha1.PackageRedirectSpec{
				{OldPrefix: "quay.io/kubocd/", NewPrefix: "mirror-b.local/kubocd/",
					OciAddOn: v1alpha1.OciAddOn{SecretRef: &fluxmeta.LocalObjectReference{Name: "pull-b"}}},
				{OldPrefix: "ghcr.io/kubocd/", OciAddOn: v1alpha1.OciAddOn{SecretRef: &fluxmeta.LocalObjectReference{Name: "ghcr-b"}}},
			},
			ImageRedirects: []*v1alpha1.ImageRedirectSpec{
				{OldPrefix: "docker.io/", NewPrefix: "mirror-b.local/", ImagePullSecrets: []string{"pull-b"}},
			},
			DefaultContexts:          []v1alpha1.NamespacedName{{Namespace: "platform", Name: "cluster-b"}},
			DefaultNamespaceContexts: []string{"project-b"},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b-tuning"}, Spec: v1alpha1.ConfigSpec{
			OnFailureStrategies: []*v1alpha1.OnFailureStrategySpec{
				strategy("retry", `{"install":{"remediation":{"retries":5}}}`),
				strategy("keep-b", `{"upgrade":{"remediation":{"retries":2}}}`),
			},
			DefaultOnFailureStrategy: "keep-b",
			DefaultHelmTimeout:       duration(4 * time.Minute),
			DefaultHelmInterval:      duration(20 * time.Minute),
			DefaultPackageInterval:   duration(25 * time.Minute),
			SpecPatch:                &apiextensionsv1.JSON{Raw: []byte(`{"timeout":"4m"}`)},
		}},
	}}
}

func loadedStore(t *testing.T, configs *v1alpha1.ConfigList) configstore.ConfigStore {
	t.Helper()
	store := configstore.New()
	if err := store.AddConfigs(configs, defaultNamespace); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestEveryReaderGetsAWholeConfigurationWhileAddConfigsRuns(t *testing.T) {
	lists := []*v1alpha1.ConfigList{configsA(), configsB()}
	wants := []map[string]string{answers(t, loadedStore(t, lists[0])), answers(t, loadedStore(t, lists[1]))}
	for _, r := range readers {
		if wants[0][r.name] == wants[1][r.name] {
			t.Fatalf("%s gives the same answer for both configurations: %s", r.name, wants[0][r.name])
		}
	}
	store := loadedStore(t, lists[0])
	var done atomic.Bool
	var rounds atomic.Int64
	var started, finished sync.WaitGroup
	for range 4 {
		started.Add(1)
		finished.Add(1)
		go func() {
			defer finished.Done()
			started.Done()
			for !done.Load() {
				for _, r := range readers {
					if got := answer(t, r, store); got != wants[0][r.name] && got != wants[1][r.name] {
						t.Errorf("%s gives %s, the answer of neither configuration", r.name, got)
						return
					}
				}
				rounds.Add(1)
			}
		}()
	}
	started.Wait()
	roundsBefore := rounds.Load()
	// With one CPU, the readers may not run at all during the first 1000 calls.
	for i := 0; i < 1000 || rounds.Load() == roundsBefore; i++ {
		if err := store.AddConfigs(lists[i%2], defaultNamespace); err != nil {
			t.Error(err)
		}
		if t.Failed() {
			break
		}
	}
	done.Store(true)
	finished.Wait()
}

func TestAFailedAddConfigsKeepsThePreviousConfiguration(t *testing.T) {
	notAMap := configsB()
	notAMap.Items = append(notAMap.Items, v1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: "z-broken"},
		Spec: v1alpha1.ConfigSpec{OnFailureStrategies: []*v1alpha1.OnFailureStrategySpec{strategy("broken", `[1, 2]`)}}})
	twoDefaults := configsB()
	twoDefaults.Items = append(twoDefaults.Items, v1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: "z-default"},
		Spec: v1alpha1.ConfigSpec{DefaultOnFailureStrategy: "retry"}})
	undefinedDefault := configsB()
	undefinedDefault.Items[1].Spec.DefaultOnFailureStrategy = "missing"
	for _, test := range []struct {
		name    string
		configs *v1alpha1.ConfigList
		wantErr string
	}{
		{"a strategy that is not a map", notAMap, "'broken' failed to unmarshal"},
		{"two different default strategies", twoDefaults, "DefaultOnFailureStrategy is defined multiple times"},
		{"an undefined default strategy", undefinedDefault, "'missing' is not defined"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := loadedStore(t, configsA())
			want := answers(t, store)
			err := store.AddConfigs(test.configs, defaultNamespace)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("AddConfigs returned %v, want an error with %q", err, test.wantErr)
			}
			got := answers(t, store)
			for _, r := range readers {
				if got[r.name] != want[r.name] {
					t.Errorf("after the failure, %s gives %s, want %s", r.name, got[r.name], want[r.name])
				}
			}
		})
	}
}

func TestChangingAnAnswerLeavesTheStoreAndItsConfigurationUnchanged(t *testing.T) {
	for _, test := range []struct {
		reader string
		change func(c configstore.Configuration)
	}{
		{"GetPackageRedirect", func(s configstore.Configuration) {
			redirect, _ := s.GetPackageRedirect(packageUrl)
			redirect.NewPrefix = "changed/"
			redirect.SecretRef.Name = changed
		}},
		{"GetPackageRedirect with no NewPrefix", func(s configstore.Configuration) {
			redirect, _ := s.GetPackageRedirect(keptPackageUrl)
			redirect.SecretRef.Name = changed
		}},
		{"GetImageRedirects", func(s configstore.Configuration) {
			redirects := s.GetImageRedirects()
			redirects[0].NewPrefix = "changed/"
			redirects[0].ImagePullSecrets[0] = changed
		}},
		{"GetDefaultContexts", func(s configstore.Configuration) { s.GetDefaultContexts()[0].Name = changed }},
		{"GetDefaultNamespaceContexts", func(s configstore.Configuration) { s.GetDefaultNamespaceContexts()[0] = changed }},
		{"GetOnFailureStrategy", func(s configstore.Configuration) {
			s.GetOnFailureStrategy("retry")["install"].(map[string]interface{})["remediation"] = changed
		}},
		{"GetDefaultOnFailureStrategy", func(s configstore.Configuration) {
			s.GetDefaultOnFailureStrategy()["install"].(map[string]interface{})["remediation"] = changed
		}},
		{"GetSpecPatch", func(s configstore.Configuration) { s.GetSpecPatch().Raw[2] = 'X' }},
		{"ObjectMap", func(s configstore.Configuration) {
			m := s.ObjectMap()
			m["packageRedirects"].([]*v1alpha1.PackageRedirectSpec)[0].SecretRef.Name = changed
			m["imageRedirects"].([]*v1alpha1.ImageRedirectSpec)[0].ImagePullSecrets[0] = changed
			m["defaultContexts"].([]v1alpha1.NamespacedName)[0].Name = changed
			m["defaultNamespaceContexts"].([]string)[0] = changed
			m["specPatch"].(*apiextensionsv1.JSON).Raw[2] = 'X'
			for _, item := range m["onFailureStrategies"].([]map[string]interface{}) {
				item["strategy"].(map[string]interface{})["install"] = changed
			}
		}},
	} {
		t.Run(test.reader, func(t *testing.T) {
			store := loadedStore(t, configsA())
			want := answers(t, store)
			test.change(store)
			test.change(store.Current())
			for name, c := range map[string]configstore.Configuration{"store": store, "configuration": store.Current()} {
				got := answers(t, c)
				for _, r := range readers {
					if got[r.name] != want[r.name] {
						t.Errorf("%s: %s gives %s, want %s", name, r.name, got[r.name], want[r.name])
					}
				}
			}
		})
	}
}

func TestTheLastConfigThatSetsASpecPatchGivesIt(t *testing.T) {
	withPatch := func(name string, raw string) v1alpha1.Config {
		config := v1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if raw != "" {
			config.Spec.SpecPatch = &apiextensionsv1.JSON{Raw: []byte(raw)}
		}
		return config
	}
	for _, test := range []struct {
		name    string
		configs []v1alpha1.Config
		want    string
	}{
		{"a later Config without specPatch", []v1alpha1.Config{withPatch("b", ""), withPatch("a", `{"timeout":"3m"}`)},
			`{"timeout":"3m"}`},
		{"a later Config with a specPatch", []v1alpha1.Config{withPatch("b", `{"timeout":"4m"}`), withPatch("a", `{"timeout":"3m"}`)},
			`{"timeout":"4m"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := loadedStore(t, &v1alpha1.ConfigList{Items: test.configs})
			if got := store.GetSpecPatch(); got == nil || string(got.Raw) != test.want {
				t.Fatalf("got the specPatch %v, want %s", got, test.want)
			}
		})
	}
}

func TestTheVersionGrowsWithEachPublishedConfiguration(t *testing.T) {
	store := configstore.New()
	for i, configs := range []*v1alpha1.ConfigList{configsA(), configsB()} {
		if err := store.AddConfigs(configs, defaultNamespace); err != nil {
			t.Fatal(err)
		}
		if got := store.Version(); got != uint64(i+1) {
			t.Fatalf("after %d configurations, got the version %d", i+1, got)
		}
	}
	broken := configsB()
	broken.Items[1].Spec.DefaultOnFailureStrategy = "missing"
	if err := store.AddConfigs(broken, defaultNamespace); err == nil {
		t.Fatal("AddConfigs accepted an undefined default strategy")
	}
	if got := store.Version(); got != 2 {
		t.Fatalf("after a failed AddConfigs, got the version %d, want 2", got)
	}
}

func TestAConfigurationTakenBeforeAPublicationKeepsItsAnswers(t *testing.T) {
	store := loadedStore(t, configsA())
	want := answers(t, store)
	configuration := store.Current()
	if err := store.AddConfigs(configsB(), defaultNamespace); err != nil {
		t.Fatal(err)
	}
	if configuration.Version() != 1 || store.Version() != 2 {
		t.Fatalf("got the versions %d for the configuration and %d for the store, want 1 and 2", configuration.Version(),
			store.Version())
	}
	got := answers(t, configuration)
	published := answers(t, store)
	for _, r := range readers {
		if got[r.name] != want[r.name] {
			t.Errorf("%s gives %s once B is published, want %s", r.name, got[r.name], want[r.name])
		}
		if published[r.name] == want[r.name] {
			t.Errorf("%s of the store gives the answer of A once B is published: %s", r.name, published[r.name])
		}
	}
}

//nolint:goconst // test table literals read clearer inline
func TestGetPackageRedirectEnforcesSegmentBoundaries(t *testing.T) {
	cases := []struct {
		name      string
		oldPrefix string
		newPrefix string
		oldURL    string
		wantMatch bool
		wantURL   string
	}{
		{
			name:      "repo prefix without slash matches child repository path",
			oldPrefix: "ghcr.io/okdp",
			newPrefix: "mirror.internal/okdp",
			oldURL:    "ghcr.io/okdp/pkg:1.0",
			wantMatch: true,
			wantURL:   "mirror.internal/okdp/pkg:1.0",
		},
		{
			name:      "repo prefix without slash matches direct tag boundary",
			oldPrefix: "ghcr.io/okdp",
			newPrefix: "mirror.internal/okdp",
			oldURL:    "ghcr.io/okdp:1.0",
			wantMatch: true,
			wantURL:   "mirror.internal/okdp:1.0",
		},
		{
			name:      "repo prefix without slash rejects sibling look-alike org",
			oldPrefix: "ghcr.io/okdp",
			newPrefix: "mirror.internal/okdp",
			oldURL:    "ghcr.io/okdp-evil/pkg:1.0",
			wantMatch: false,
			wantURL:   "ghcr.io/okdp-evil/pkg:1.0",
		},
		{
			name:      "host prefix matches repository under host",
			oldPrefix: "ghcr.io",
			newPrefix: "mirror.internal",
			oldURL:    "ghcr.io/okdp/pkg:1.0",
			wantMatch: true,
			wantURL:   "mirror.internal/okdp/pkg:1.0",
		},
		{
			name:      "host prefix rejects look-alike domain suffix",
			oldPrefix: "ghcr.io",
			newPrefix: "mirror.internal",
			oldURL:    "ghcr.io.evil.tld/pkg:1.0",
			wantMatch: false,
			wantURL:   "ghcr.io.evil.tld/pkg:1.0",
		},
		{
			name:      "host prefix rejects explicit host:port colon boundary",
			oldPrefix: "ghcr.io",
			newPrefix: "mirror.internal",
			oldURL:    "ghcr.io:5000/pkg:1.0",
			wantMatch: false,
			wantURL:   "ghcr.io:5000/pkg:1.0",
		},
		{
			name:      "host prefix ending with colon rejects host:port",
			oldPrefix: "ghcr.io:",
			newPrefix: "mirror.internal:",
			oldURL:    "ghcr.io:5000/pkg:1.0",
			wantMatch: false,
			wantURL:   "ghcr.io:5000/pkg:1.0",
		},
		{
			name:      "repo prefix ending with colon matches tag boundary",
			oldPrefix: "ghcr.io/okdp:",
			newPrefix: "mirror.internal/okdp:",
			oldURL:    "ghcr.io/okdp:1.0",
			wantMatch: true,
			wantURL:   "mirror.internal/okdp:1.0",
		},
		{
			name:      "trailing slash prefix continues working identically",
			oldPrefix: "quay.io/kubocd/",
			newPrefix: "mirror.internal/kubocd/",
			oldURL:    "quay.io/kubocd/demo:0.1.0",
			wantMatch: true,
			wantURL:   "mirror.internal/kubocd/demo:0.1.0",
		},
		{
			name:      "trailing slash prefix does not match bare repo tag without slash",
			oldPrefix: "quay.io/kubocd/",
			newPrefix: "mirror.internal/kubocd/",
			oldURL:    "quay.io/kubocd:0.1.0",
			wantMatch: false,
			wantURL:   "quay.io/kubocd:0.1.0",
		},
		{
			name:      "exact repo and tag continues working identically",
			oldPrefix: "quay.io/kubocd/demo:0.1.0",
			newPrefix: "mirror.internal/kubocd/demo:0.1.0",
			oldURL:    "quay.io/kubocd/demo:0.1.0",
			wantMatch: true,
			wantURL:   "mirror.internal/kubocd/demo:0.1.0",
		},
		{
			name:      "exact repo and tag rejects longer tag suffix",
			oldPrefix: "quay.io/kubocd/demo:0.1.0",
			newPrefix: "mirror.internal/kubocd/demo:0.1.0",
			oldURL:    "quay.io/kubocd/demo:0.1.0-rc1",
			wantMatch: false,
			wantURL:   "quay.io/kubocd/demo:0.1.0-rc1",
		},
		{
			name:      "exact repo and tag rejects slash suffix after tag",
			oldPrefix: "ghcr.io/okdp/pkg:1.0",
			newPrefix: "123456.dkr.ecr.aws/approved/pkg",
			oldURL:    "ghcr.io/okdp/pkg:1.0/other:2.0",
			wantMatch: false,
			wantURL:   "ghcr.io/okdp/pkg:1.0/other:2.0",
		},
		{
			name:      "exact repo and tag rejects second colon suffix after tag",
			oldPrefix: "ghcr.io/okdp/pkg:1.0",
			newPrefix: "123456.dkr.ecr.aws/approved/pkg",
			oldURL:    "ghcr.io/okdp/pkg:1.0:evil",
			wantMatch: false,
			wantURL:   "ghcr.io/okdp/pkg:1.0:evil",
		},
		{
			name:      "addons-only redirect with empty NewPrefix preserves matched URL",
			oldPrefix: "ghcr.io/okdp",
			newPrefix: "",
			oldURL:    "ghcr.io/okdp/pkg:1.0",
			wantMatch: true,
			wantURL:   "ghcr.io/okdp/pkg:1.0",
		},
		{
			name:      "empty OldPrefix acts as explicit catch-all without panic",
			oldPrefix: "",
			newPrefix: "mirror.internal/",
			oldURL:    "quay.io/kubocd/demo:0.1.0",
			wantMatch: true,
			wantURL:   "mirror.internal/quay.io/kubocd/demo:0.1.0",
		},
		{
			name:      "empty OldPrefix catch-all handles empty URL safely",
			oldPrefix: "",
			newPrefix: "",
			oldURL:    "",
			wantMatch: true,
			wantURL:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := loadedStore(t, &v1alpha1.ConfigList{
				Items: []v1alpha1.Config{{
					ObjectMeta: metav1.ObjectMeta{Name: "redirect-cfg"},
					Spec: v1alpha1.ConfigSpec{
						PackageRedirects: []*v1alpha1.PackageRedirectSpec{{
							OldPrefix: tc.oldPrefix,
							NewPrefix: tc.newPrefix,
							OciAddOn: v1alpha1.OciAddOn{
								Provider: "aws",
							},
						}},
					},
				}},
			})
			spec, gotURL := store.GetPackageRedirect(tc.oldURL)
			if (spec != nil) != tc.wantMatch {
				t.Fatalf("GetPackageRedirect(%q) match=%v, want %v", tc.oldURL, spec != nil, tc.wantMatch)
			}
			if gotURL != tc.wantURL {
				t.Fatalf("GetPackageRedirect(%q) newURL=%q, want %q", tc.oldURL, gotURL, tc.wantURL)
			}
		})
	}
}

//nolint:goconst // test table literals read clearer inline
func TestGetPackageRedirectMatchesCaseInsensitiveHost(t *testing.T) {
	cases := []struct {
		name      string
		oldPrefix string
		newPrefix string
		oldURL    string
		wantMatch bool
		wantURL   string
	}{
		{
			name:      "uppercase host matches lowercase mirror rewrite",
			oldPrefix: "quay.io/kubocd/",
			newPrefix: "mirror.internal/kubocd/",
			oldURL:    "QUAY.IO/kubocd/demo:0.1.0",
			wantMatch: true,
			wantURL:   "mirror.internal/kubocd/demo:0.1.0",
		},
		{
			name:      "uppercase host matches addons-only cosign rule and lowercases host",
			oldPrefix: "ghcr.io/kubocd/",
			newPrefix: "",
			oldURL:    "GHCR.IO/kubocd/packages/demo:0.1.0",
			wantMatch: true,
			wantURL:   "ghcr.io/kubocd/packages/demo:0.1.0",
		},
		{
			name:      "uppercase prefixes normalize rewritten host while preserving path and tag case",
			oldPrefix: "QUAY.IO/kubocd",
			newPrefix: "MIRROR.INTERNAL/kubocd",
			oldURL:    "Quay.Io/kubocd/MyApp:v1.0-RC1",
			wantMatch: true,
			wantURL:   "mirror.internal/kubocd/MyApp:v1.0-RC1",
		},
		{
			name:      "addons-only redirect preserves path and tag case while lowercasing host",
			oldPrefix: "ghcr.io/kubocd",
			newPrefix: "",
			oldURL:    "GHCR.IO/kubocd/MyPkg:v2.0-Alpha",
			wantMatch: true,
			wantURL:   "ghcr.io/kubocd/MyPkg:v2.0-Alpha",
		},
		{
			name:      "path segment matching remains case sensitive",
			oldPrefix: "quay.io/kubocd/",
			newPrefix: "mirror.internal/kubocd/",
			oldURL:    "QUAY.IO/KUBOCD/demo:0.1.0",
			wantMatch: false,
			wantURL:   "QUAY.IO/KUBOCD/demo:0.1.0",
		},
		{
			name:      "uppercase host still rejects look-alike domain suffix",
			oldPrefix: "ghcr.io",
			newPrefix: "mirror.internal",
			oldURL:    "GHCR.IO.evil.tld/kubocd/demo:0.1.0",
			wantMatch: false,
			wantURL:   "GHCR.IO.evil.tld/kubocd/demo:0.1.0",
		},
		{
			name:      "uppercase host still rejects sibling org prefix",
			oldPrefix: "ghcr.io/kubocd",
			newPrefix: "mirror.internal/kubocd",
			oldURL:    "GHCR.IO/kubocd-evil/demo:0.1.0",
			wantMatch: false,
			wantURL:   "GHCR.IO/kubocd-evil/demo:0.1.0",
		},
		{
			name:      "uppercase host with explicit port matches matching port prefix",
			oldPrefix: "registry.local:5000/kubocd/",
			newPrefix: "",
			oldURL:    "REGISTRY.LOCAL:5000/kubocd/demo:0.1.0",
			wantMatch: true,
			wantURL:   "registry.local:5000/kubocd/demo:0.1.0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := loadedStore(t, &v1alpha1.ConfigList{
				Items: []v1alpha1.Config{{
					ObjectMeta: metav1.ObjectMeta{Name: "case-redirect-cfg"},
					Spec: v1alpha1.ConfigSpec{
						PackageRedirects: []*v1alpha1.PackageRedirectSpec{{
							OldPrefix: tc.oldPrefix,
							NewPrefix: tc.newPrefix,
							OciAddOn: v1alpha1.OciAddOn{
								SecretRef: &fluxmeta.LocalObjectReference{Name: "cosign-pub"},
							},
						}},
					},
				}},
			})
			spec, gotURL := store.GetPackageRedirect(tc.oldURL)
			if (spec != nil) != tc.wantMatch {
				t.Fatalf("GetPackageRedirect(%q) match=%v, want %v", tc.oldURL, spec != nil, tc.wantMatch)
			}
			if gotURL != tc.wantURL {
				t.Fatalf("GetPackageRedirect(%q) newURL=%q, want %q", tc.oldURL, gotURL, tc.wantURL)
			}
			if tc.wantMatch && (spec.SecretRef == nil || spec.SecretRef.Name != "cosign-pub") {
				t.Fatalf("GetPackageRedirect(%q) lost redirect addon fields: %+v", tc.oldURL, spec)
			}
		})
	}
}

func TestGetPackageRedirectNoAuthorityEscapeAndSlashNormalization(t *testing.T) {
	const quayPkgRef = "quay.io/org/pkg:1.0.0"
	cases := []struct {
		name      string
		oldPrefix string
		newPrefix string
		oldURL    string
		wantURL   string
	}{
		{
			name:      "trailing slash oldPrefix with bare host blocks dot-host escape",
			oldPrefix: "quay.io/",
			newPrefix: "mirror.corp",
			oldURL:    "quay.io/.attacker.example.com/pkg:1.0.0",
			wantURL:   "mirror.corp/.attacker.example.com/pkg:1.0.0",
		},
		{
			name:      "trailing slash oldPrefix with subpath joins with slash",
			oldPrefix: "quay.io/",
			newPrefix: "mirror.corp/cache",
			oldURL:    quayPkgRef,
			wantURL:   "mirror.corp/cache/org/pkg:1.0.0",
		},
		{
			name:      "bare host oldPrefix with trailing slash newPrefix avoids double slash",
			oldPrefix: "quay.io",
			newPrefix: "mirror.corp/",
			oldURL:    quayPkgRef,
			wantURL:   "mirror.corp/org/pkg:1.0.0",
		},
		{
			name:      "authority mutation via bare host and tag suffix fails closed",
			oldPrefix: "quay.io/org/pkg",
			newPrefix: "mirror.corp",
			oldURL:    quayPkgRef,
			wantURL:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := loadedStore(t, &v1alpha1.ConfigList{
				Items: []v1alpha1.Config{{
					ObjectMeta: metav1.ObjectMeta{Name: "slash-redirect-cfg"},
					Spec: v1alpha1.ConfigSpec{
						PackageRedirects: []*v1alpha1.PackageRedirectSpec{{
							OldPrefix: tc.oldPrefix,
							NewPrefix: tc.newPrefix,
						}},
					},
				}},
			})
			spec, gotURL := store.GetPackageRedirect(tc.oldURL)
			if spec == nil {
				t.Fatalf("GetPackageRedirect(%q) did not match redirect", tc.oldURL)
			}
			if gotURL != tc.wantURL {
				t.Fatalf("GetPackageRedirect(%q) = %q, want %q", tc.oldURL, gotURL, tc.wantURL)
			}
		})
	}
}

type blockingConfigReader struct {
	mu          sync.Mutex
	current     *v1alpha1.ConfigList
	listErr     error
	firstCalled chan struct{}
	release     chan struct{}
	calls       atomic.Int32
}

func (r *blockingConfigReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("not implemented")
}

func (r *blockingConfigReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	callNum := r.calls.Add(1)
	if callNum == 1 && r.firstCalled != nil {
		close(r.firstCalled)
		<-r.release
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listErr != nil {
		return r.listErr
	}
	out := list.(*v1alpha1.ConfigList)
	r.current.DeepCopyInto(out)
	return nil
}

func TestSyncFromSerializesListAndPublish(t *testing.T) {
	store := configstore.New()
	reader := &blockingConfigReader{
		current:     configsA(),
		firstCalled: make(chan struct{}),
		release:     make(chan struct{}),
	}

	// Caller 1 starts SyncFrom while cache holds configsA.
	errCh1 := make(chan error, 1)
	go func() {
		_, err := store.SyncFrom(context.Background(), reader, defaultNamespace)
		errCh1 <- err
	}()
	<-reader.firstCalled

	// While caller 1 holds the lock inside List, caller 2 (ConfigReconciler) queues up
	// after the cache advances to configsB.
	reader.mu.Lock()
	reader.current = configsB()
	reader.mu.Unlock()

	errCh2 := make(chan error, 1)
	go func() {
		_, err := store.SyncFrom(context.Background(), reader, defaultNamespace)
		errCh2 <- err
	}()
	// Give caller 2 time to block on addMutex before releasing caller 1.
	time.Sleep(20 * time.Millisecond)
	close(reader.release)

	if err := <-errCh1; err != nil {
		t.Fatalf("caller 1 SyncFrom failed: %v", err)
	}
	if err := <-errCh2; err != nil {
		t.Fatalf("caller 2 SyncFrom failed: %v", err)
	}

	// Both callers observed serialized snapshots so the final state MUST be configsB,
	// never overwritten by stale configsA.
	wantB := answers(t, loadedStore(t, configsB()))
	got := answers(t, store)
	for _, r := range readers {
		if got[r.name] != wantB[r.name] {
			t.Fatalf("after concurrent SyncFrom, %s = %s, want configsB %s", r.name, got[r.name], wantB[r.name])
		}
	}

	// Identical SyncFrom does not bump Version and reports changed=false.
	prevVer := store.Version()
	changed, err := store.SyncFrom(context.Background(), reader, defaultNamespace)
	if err != nil {
		t.Fatalf("no-op SyncFrom failed: %v", err)
	}
	if changed || store.Version() != prevVer {
		t.Fatalf("identical SyncFrom reported changed=%v version=%d (want false, %d)", changed, store.Version(), prevVer)
	}

	// List errors are wrapped with ErrConfigList while preserving existing state.
	reader.mu.Lock()
	reader.listErr = errors.New("apiserver timeout")
	reader.mu.Unlock()
	if _, err := store.SyncFrom(context.Background(), reader, defaultNamespace); !errors.Is(err, configstore.ErrConfigList) {
		t.Fatalf("expected ErrConfigList on reader.List failure, got %v", err)
	}
}

//nolint:goconst // test table literals read clearer inline
func TestGetPackageRedirectForTransportDefaultPortAddonsOnlyNoBypass(t *testing.T) {
	store := loadedStore(t, &v1alpha1.ConfigList{
		Items: []v1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "addons-port-cfg"},
			Spec: v1alpha1.ConfigSpec{
				PackageRedirects: []*v1alpha1.PackageRedirectSpec{
					{
						OldPrefix: "registry.internal/team/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  false,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "team-cosign"},
						},
					},
					{
						OldPrefix: "registry.internal/",
						NewPrefix: "mirror.internal/",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure: false,
						},
					},
					{
						OldPrefix: "preserve.local/org/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  true,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "preserve-cosign"},
						},
					},
					{
						OldPrefix: "pinned.local:443/org/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure: true,
						},
					},
					{
						OldPrefix: "10.0.0.5/org/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure: true,
						},
					},
				},
			},
		}},
	})

	// Explicit :80 on plain-HTTP input matches addons-only HTTPS rule and strips :80 instead of falling through to Rule 2.
	spec, gotURL := store.GetPackageRedirectForTransport("REGISTRY.INTERNAL:80/team/app:1.0.0", true)
	if spec == nil || spec.SecretRef == nil || spec.SecretRef.Name != "team-cosign" || spec.Insecure {
		t.Fatalf("explicit :80 plain-HTTP bypassed addons-only HTTPS rule: spec=%+v url=%q", spec, gotURL)
	}
	if gotURL != "registry.internal/team/app:1.0.0" {
		t.Fatalf("GetPackageRedirectForTransport(:80 -> HTTPS) url=%q, want registry.internal/team/app:1.0.0", gotURL)
	}

	// Explicit :443 on strict-HTTPS input matches addons-only HTTP rule and strips :443 so Flux uses HTTP default port.
	spec443, gotURL443 := store.GetPackageRedirectForTransport("preserve.local:443/org/pkg:1.0.0", false)
	if spec443 == nil || spec443.SecretRef == nil || spec443.SecretRef.Name != "preserve-cosign" || !spec443.Insecure {
		t.Fatalf("explicit :443 HTTPS bypassed addons-only HTTP rule: spec=%+v url=%q", spec443, gotURL443)
	}
	if gotURL443 != "preserve.local/org/pkg:1.0.0" {
		t.Fatalf("GetPackageRedirectForTransport(:443 -> HTTP) url=%q, want preserve.local/org/pkg:1.0.0", gotURL443)
	}

	// Explicit :443 pinned in oldPrefix still does NOT fold a portless HTTPS input into plain HTTP :80,
	// while literal pinned.local:443 matches and preserves :443.
	if specPinned, _ := store.GetPackageRedirectForTransport("pinned.local/org/pkg:1.0.0", false); specPinned != nil {
		t.Fatalf("explicit :443 oldPrefix wrongly folded portless input into plain HTTP: %+v", specPinned)
	}
	specPinnedExact, urlPinnedExact := store.GetPackageRedirectForTransport("pinned.local:443/org/pkg:1.0.0", false)
	if specPinnedExact == nil || urlPinnedExact != "pinned.local:443/org/pkg:1.0.0" {
		t.Fatalf("literal pinned.local:443 failed addons-only explicit-port match: (%+v, %q)", specPinnedExact, urlPinnedExact)
	}
	// Explicit :80 plain-HTTP rule must NEVER match portless or :443 HTTPS inputs (no silent HTTPS-to-HTTP downgrade),
	// while explicit :80 addons-only HTTPS upgrade matches literal :80 input.
	portGuardStore := loadedStore(t, &v1alpha1.ConfigList{
		Items: []v1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "port-guard"},
			Spec: v1alpha1.ConfigSpec{
				PackageRedirects: []*v1alpha1.PackageRedirectSpec{
					{
						OldPrefix: "corp.local:80/org/",
						NewPrefix: "",
						OciAddOn:  v1alpha1.OciAddOn{Insecure: true},
					},
					{
						OldPrefix: "corp.local:80/up/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  false,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "up-cosign"},
						},
					},
					{
						OldPrefix: "corp.local/org/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  false,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "corp-cosign"},
						},
					},
				},
			},
		}},
	})
	for _, httpsIn := range []string{"corp.local/org/app:1.0.0", "corp.local:443/org/app:1.0.0"} {
		specHTTPS, _ := portGuardStore.GetPackageRedirectForTransport(httpsIn, false)
		if specHTTPS == nil || specHTTPS.Insecure || specHTTPS.SecretRef == nil || specHTTPS.SecretRef.Name != "corp-cosign" {
			t.Fatalf("HTTPS input %q wrongly downgraded by explicit :80 rule: %+v", httpsIn, specHTTPS)
		}
	}
	specUp, urlUp := portGuardStore.GetPackageRedirectForTransport("corp.local:80/up/app:1.0.0", true)
	if specUp == nil || specUp.SecretRef == nil || specUp.SecretRef.Name != "up-cosign" || urlUp != "corp.local:80/up/app:1.0.0" {
		t.Fatalf("literal :80 addons-only HTTPS upgrade failed: (%+v, %q)", specUp, urlUp)
	}
	// Explicit :443 on an implicit-HTTP RFC 1918 host is non-default and must NOT fold into portless plain HTTP :80.
	if specImplicit, _ := store.GetPackageRedirectForTransport("10.0.0.5:443/org/pkg:1.0.0", false); specImplicit != nil {
		t.Fatalf("non-default :443 on RFC 1918 host wrongly folded into plain HTTP: %+v", specImplicit)
	}

	// Cross-transport :443 + insecure=true MUST still match Rule 1 (HTTPS team-cosign), never bypassing into Rule 2.
	spec443Insec, url443Insec := store.GetPackageRedirectForTransport("registry.internal:443/team/app:1.0.0", true)
	if spec443Insec == nil || spec443Insec.SecretRef == nil || spec443Insec.SecretRef.Name != "team-cosign" {
		t.Fatalf(":443 with insecure=true bypassed HTTPS Rule 1: spec=%+v url=%q", spec443Insec, url443Insec)
	}

	// Explicit :80 + insecure=false MUST still match preserve.local HTTP rule.
	spec80Sec, url80Sec := store.GetPackageRedirectForTransport("preserve.local:80/org/pkg:1.0.0", false)
	if spec80Sec == nil || spec80Sec.SecretRef == nil || spec80Sec.SecretRef.Name != "preserve-cosign" {
		t.Fatalf(":80 with insecure=false bypassed HTTP rule: spec=%+v url=%q", spec80Sec, url80Sec)
	}
}

func TestGetPackageRedirectForTransportIPv6AndRawAllowedPackageSources(t *testing.T) {
	// Expanded strict-HTTPS IPv6 with :80 (insecure=true) upgraded to HTTPS strips :80 WITHOUT compressing into ::1,
	// and catch-all oldPrefix=="" also strips input default :80 on HTTPS upgrade.
	ipv6Store := loadedStore(t, &v1alpha1.ConfigList{
		Items: []v1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "ipv6-cfg"},
			Spec: v1alpha1.ConfigSpec{
				AllowedPackageSources: []string{"[::ffff:127.0.0.1]:5000/org/"},
				PackageRedirects: []*v1alpha1.PackageRedirectSpec{
					{
						OldPrefix: "[2001:db8:0:0:0:0:0:100]/team/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  false,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "ipv6-cosign"},
						},
					},
					{
						OldPrefix: "",
						NewPrefix: "",
						OciAddOn:  v1alpha1.OciAddOn{Insecure: false},
					},
				},
			},
		}},
	})
	specV6, urlV6 := ipv6Store.GetPackageRedirectForTransport("[2001:db8:0:0:0:0:0:100]:80/team/app:1.0.0", true)
	if specV6 == nil || specV6.SecretRef == nil || specV6.SecretRef.Name != "ipv6-cosign" ||
		urlV6 != "[2001:db8:0:0:0:0:0:100]/team/app:1.0.0" {
		t.Fatalf("expanded IPv6 :80 -> HTTPS redirect = (%+v, %q), want expanded strict-HTTPS URL", specV6, urlV6)
	}
	_, catchURL := ipv6Store.GetPackageRedirectForTransport("other.internal:80/pkg:1.0.0", true)
	if catchURL != "other.internal/pkg:1.0.0" {
		t.Fatalf("catch-all HTTPS redirect failed to strip :80: %q", catchURL)
	}
	if !ipv6Store.IsPackageSourceAllowed("[::ffff:127.0.0.1]:5000/org/app") ||
		!ipv6Store.IsPackageSourceAllowed("[::ffff:7f00:0001]:5000/org/app") {
		t.Fatal("ConfigStore.IsPackageSourceAllowed dropped raw IPv6 marker fallback")
	}
	verBefore := ipv6Store.Version()
	if err := ipv6Store.AddConfigs(&v1alpha1.ConfigList{
		Items: []v1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "ipv6-cfg"},
			Spec:       v1alpha1.ConfigSpec{AllowedPackageSources: []string{"[::ffff:7f00:0001]:5000/org/"}},
		}},
	}, defaultNamespace); err != nil {
		t.Fatal(err)
	}
	if ipv6Store.Version() == verBefore || ipv6Store.IsPackageSourceAllowed("[::ffff:127.0.0.1]:5000/org/app") {
		t.Fatal("tightening [::ffff:127.0.0.1] to strict-HTTPS [::ffff:7f00:0001] did not update ConfigStore")
	}

	// Explicit-port IPv6 insecure:true rules match default insecure:false Releases, and explicit :443 HTTPS rules
	// cannot be bypassed by toggling Release.spec.package.insecure=true.
	portGuardStore := loadedStore(t, &v1alpha1.ConfigList{
		Items: []v1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "port-guard"},
			Spec: v1alpha1.ConfigSpec{
				PackageRedirects: []*v1alpha1.PackageRedirectSpec{
					{
						OldPrefix: "[2001:db8::2]:5000/team/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  true,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "ipv6-http-cosign"},
						},
					},
					{
						OldPrefix: "[0:0:0:0:0:0:0:1]:5000/loop/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  true,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "loop-http-cosign"},
						},
					},
					{
						OldPrefix: "reg.local:443/org/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  false,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "org-https-cosign"},
						},
					},
					{
						OldPrefix: "[2001:db8::100]:443/v6org/",
						NewPrefix: "",
						OciAddOn: v1alpha1.OciAddOn{
							Insecure:  false,
							SecretRef: &fluxmeta.LocalObjectReference{Name: "v6-https-cosign"},
						},
					},
					{
						OldPrefix: "",
						NewPrefix: "",
						OciAddOn:  v1alpha1.OciAddOn{Insecure: false},
					},
				},
			},
		}},
	})
	specIPv6HTTP, urlIPv6HTTP := portGuardStore.GetPackageRedirectForTransport("[2001:db8:0:0:0:0:0:2]:5000/team/app:1.0.0", false)
	if specIPv6HTTP == nil || !specIPv6HTTP.Insecure || specIPv6HTTP.SecretRef == nil || specIPv6HTTP.SecretRef.Name != "ipv6-http-cosign" ||
		urlIPv6HTTP != "[2001:db8::2]:5000/team/app:1.0.0" {
		t.Fatalf("explicit-port IPv6 insecure:true redirect missed: (%+v, %q)", specIPv6HTTP, urlIPv6HTTP)
	}
	specLoopHTTP, _ := portGuardStore.GetPackageRedirectForTransport("[::1]:5000/loop/app:1.0.0", false)
	if specLoopHTTP == nil || specLoopHTTP.SecretRef == nil || specLoopHTTP.SecretRef.Name != "loop-http-cosign" {
		t.Fatalf("expanded loopback explicit-port insecure:true redirect missed: %+v", specLoopHTTP)
	}
	for _, cand := range []string{"reg.local/org/app:1.0.0", "reg.local:80/org/app:1.0.0", "reg.local:443/org/app:1.0.0"} {
		spec443, url443 := portGuardStore.GetPackageRedirectForTransport(cand, true)
		if spec443 == nil || spec443.SecretRef == nil || spec443.SecretRef.Name != "org-https-cosign" {
			t.Fatalf("explicit :443 HTTPS rule bypassed via insecure:true on %q: (%+v, %q)", cand, spec443, url443)
		}
	}
	for _, v6Cand := range []string{"[2001:db8:0:0:0:0:0:100]/v6org/app:1.0.0", "[2001:db8:0:0:0:0:0:100]:80/v6org/app:1.0.0"} {
		specV6443, urlV6443 := portGuardStore.GetPackageRedirectForTransport(v6Cand, true)
		if specV6443 == nil || specV6443.SecretRef == nil || specV6443.SecretRef.Name != "v6-https-cosign" {
			t.Fatalf("strict-eligible IPv6 :443 HTTPS rule bypassed via insecure:true on %q: (%+v, %q)", v6Cand, specV6443, urlV6443)
		}
	}
}
