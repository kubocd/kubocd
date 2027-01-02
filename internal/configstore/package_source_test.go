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

package configstore

import (
	"kubocd/api/v1alpha1"
	"regexp"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const testConfigNamespace = "kubocd"

func TestAllowedPackageSourcesPolicyAndVersionBump(t *testing.T) {
	store := New()
	if err := store.AddConfigs(&v1alpha1.ConfigList{}, testConfigNamespace); err != nil {
		t.Fatal(err)
	}
	v1 := store.Version()
	// Empty allowlist denies everything (fail-closed).
	if store.IsPackageSourceAllowed("ghcr.io/org/pkg") {
		t.Fatal("empty allowlist must deny all package sources")
	}

	// Allowlist-only edit must bump ConfigStore.Version().
	cfgs := &v1alpha1.ConfigList{
		Items: []v1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: testConfigNamespace, Name: "policy"},
			Spec: v1alpha1.ConfigSpec{
				AllowedPackageSources: []string{
					"GHCR.IO/org",
					"Registry.Local:5000/catalog/",
				},
			},
		}},
	}
	if err := store.AddConfigs(cfgs, testConfigNamespace); err != nil {
		t.Fatalf("AddConfigs failed: %v", err)
	}
	v2 := store.Version()
	if v2 <= v1 {
		t.Fatalf("allowlist-only edit did not bump ConfigStore.Version(): v1=%d v2=%d", v1, v2)
	}
	// Identical re-publish does not bump version.
	if err := store.AddConfigs(cfgs, testConfigNamespace); err != nil {
		t.Fatal(err)
	}
	if store.Version() != v2 {
		t.Fatalf("identical config re-publish bumped version: got %d want %d", store.Version(), v2)
	}

	// Exact entry "ghcr.io/org" matches case-insensitively on host, never org-evil or subpaths.
	if !store.IsPackageSourceAllowed("ghcr.io/org") {
		t.Fatal("expected exact entry ghcr.io/org to match")
	}
	if !store.IsPackageSourceAllowed("GHCR.IO/org") {
		t.Fatal("expected host lowercasing on matched repository")
	}
	for _, denied := range []string{
		"ghcr.io/org-evil/pkg",
		"ghcr.io/org/pkg",
		"ghcr.io/ORG",
		"registry.local:5000/catalog-evil/pkg",
		"registry.local:5000/catalog/../other",
		"registry.local:5000/catalog//pkg",
		"registry.local:5000/catalog/pkg@sha256:deadbeef",
		"oci://registry.local:5000/catalog/pkg",
		"registry.local:5000/catalog/pkg with space",
	} {
		if store.IsPackageSourceAllowed(denied) {
			t.Errorf("expected repository %q to be denied", denied)
		}
	}

	// Prefix entry ending with '/' matches nested repositories under that prefix.
	for _, allowed := range []string{
		"registry.local:5000/catalog/app",
		"REGISTRY.LOCAL:5000/catalog/team/sub",
	} {
		if !store.IsPackageSourceAllowed(allowed) {
			t.Errorf("expected repository %q to be allowed", allowed)
		}
	}

	// Invalid allowlist entries are rejected.
	for _, bad := range []string{
		"",
		"oci://ghcr.io/org/",
		"ghcr.io/org/../other",
		"ghcr.io/org//pkg",
		"ghcr.io/org/pkg@sha256:abc",
		"ghcr.io/org pkg",
		"/ghcr.io/org",
		"ghcr.io/org/pkg:1.0",
	} {
		badCfg := &v1alpha1.ConfigList{
			Items: []v1alpha1.Config{{
				ObjectMeta: metav1.ObjectMeta{Namespace: testConfigNamespace, Name: "bad"},
				Spec:       v1alpha1.ConfigSpec{AllowedPackageSources: []string{bad}},
			}},
		}
		if err := store.AddConfigs(badCfg, testConfigNamespace); err == nil {
			t.Errorf("expected invalid allowlist entry %q to be rejected", bad)
		}
	}
}

func TestGetTrustedRoleNamespacesReturnsSortedIndependentCopy(t *testing.T) {
	store := New()
	err := store.AddConfigs(&v1alpha1.ConfigList{
		Items: []v1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Namespace: testConfigNamespace, Name: "cfg"},
			Spec:       v1alpha1.ConfigSpec{TrustedRoleNamespaces: v1alpha1.AllowedNamespaces{"zeta", "alpha", "mid"}},
		}},
	}, testConfigNamespace)
	if err != nil {
		t.Fatal(err)
	}
	got := store.GetTrustedRoleNamespaces()
	want := []string{"alpha", "mid", "zeta"}
	if !slices.Equal(got, want) {
		t.Fatalf("GetTrustedRoleNamespaces() = %v, want %v", got, want)
	}
	got[0] = "mutated"
	if !slices.Equal(store.GetTrustedRoleNamespaces(), want) {
		t.Fatal("mutating returned trustedRoleNamespaces slice corrupted cached snapshot")
	}
}

func TestAllowedPackageSourcesCRDRegexMatchesNormalizePackageSource(t *testing.T) {
	re := regexp.MustCompile(`^[]!"$-.0->A-[^-~]+(/[]!"$-9;->A-[^-~]*)?$`)
	for b := 0; b <= 0x7f; b++ {
		hostCandidate := "a" + string(rune(b)) + "b/pkg"
		if b == '/' || b == '.' {
			continue
		}
		_, goErr := v1alpha1.NormalizePackageSource(hostCandidate)
		reOK := re.MatchString(hostCandidate)
		if (goErr == nil) != reOK {
			t.Errorf("host byte 0x%02x: NormalizePackageSource err=%v, regex=%v", b, goErr, reOK)
		}
		pathCandidate := "ghcr.io/a" + string(rune(b)) + "b"
		_, goPathErr := v1alpha1.NormalizePackageSource(pathCandidate)
		rePathOK := re.MatchString(pathCandidate)
		if (goPathErr == nil) != rePathOK {
			t.Errorf("path byte 0x%02x: NormalizePackageSource err=%v, regex=%v", b, goPathErr, rePathOK)
		}
	}
	if re.MatchString("ghcr.io/café") {
		t.Fatal("regex unexpectedly matched non-ASCII UTF-8")
	}
}
