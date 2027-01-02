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
package v1alpha1

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestValidateAndNormalizeAllowedNamespaces(t *testing.T) {
	if err := ValidateAllowedNamespaces(nil); err != nil {
		t.Fatalf("nil allowlist should be valid, got %v", err)
	}
	if got, err := NormalizeAllowedNamespaces([]string{}); err != nil || got != nil {
		t.Fatalf("empty allowlist = (%v, %v), want (nil, nil)", got, err)
	}

	raw := []string{"tenant-b", "tenant-a", "tenant-b", "alpha"}
	orig := slices.Clone(raw)
	got, err := NormalizeAllowedNamespaces(raw)
	if err != nil {
		t.Fatalf("valid allowlist rejected: %v", err)
	}
	want := AllowedNamespaces{"alpha", "tenant-a", "tenant-b"}
	if !slices.Equal(got, want) {
		t.Fatalf("normalized = %v, want %v", got, want)
	}
	if !slices.Equal(raw, orig) {
		t.Fatalf("NormalizeAllowedNamespaces mutated input slice: %v", raw)
	}

	const canary = "CANARY_NS_VALUE"
	invalidCases := []string{
		"",
		"*",
		"tenant-*",
		"TenantA",
		"tenant/a",
		"-leading",
		"trailing-",
		"has.dot",
		strings.Repeat("a", 64),
		canary,
	}
	for _, bad := range invalidCases {
		err := ValidateAllowedNamespaces([]string{"tenant-a", bad})
		if err == nil {
			t.Errorf("ValidateAllowedNamespaces accepted %q", bad)
			continue
		}
		if bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("error %q quoted invalid namespace %q", err.Error(), bad)
		}
		if _, err := NormalizeAllowedNamespaces([]string{bad}); err == nil {
			t.Errorf("NormalizeAllowedNamespaces accepted %q", bad)
		}
	}

	tooMany := make([]string, MaxAllowedNamespaces+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("ns-%d", i)
	}
	if err := ValidateAllowedNamespaces(tooMany); err == nil {
		t.Fatalf("ValidateAllowedNamespaces accepted %d entries (max %d)", len(tooMany), MaxAllowedNamespaces)
	}
}

func TestAllowedNamespacesAllowsNamespace(t *testing.T) {
	if AllowedNamespaces(nil).AllowsNamespace("", "tenant-a") {
		t.Fatal("empty owner namespace must be denied")
	}
	if AllowedNamespaces(nil).AllowsNamespace("tenant-a", "") {
		t.Fatal("empty consumer namespace must be denied")
	}
	if !AllowedNamespaces(nil).AllowsNamespace("tenant-a", "tenant-a") {
		t.Fatal("same-namespace access must be allowed when allowlist is nil")
	}
	if !(AllowedNamespaces{"INVALID*"}).AllowsNamespace("tenant-a", "tenant-a") {
		t.Fatal("same-namespace access must always be allowed")
	}
	if AllowedNamespaces(nil).AllowsNamespace("tenant-a", "tenant-b") {
		t.Fatal("cross-namespace access must be denied by default")
	}
	if (AllowedNamespaces{}).AllowsNamespace("tenant-a", "tenant-b") {
		t.Fatal("cross-namespace access must be denied when allowlist is empty")
	}
	if !(AllowedNamespaces{"tenant-b", "tenant-c"}).AllowsNamespace("tenant-a", "tenant-b") {
		t.Fatal("explicitly listed consumer namespace should be allowed")
	}
	if (AllowedNamespaces{"tenant-b"}).AllowsNamespace("tenant-a", "tenant-c") {
		t.Fatal("unlisted consumer namespace must be denied")
	}
	if (AllowedNamespaces{"tenant-b", "*"}).AllowsNamespace("tenant-a", "tenant-b") {
		t.Fatal("cross-namespace access must fail closed when any entry is invalid")
	}
	if (AllowedNamespaces{"tenant-b", "BAD"}).AllowsNamespace("tenant-a", "tenant-b") {
		t.Fatal("cross-namespace access must fail closed on uppercase entry")
	}

	oversized := make(AllowedNamespaces, MaxAllowedNamespaces+1)
	for i := range oversized {
		oversized[i] = fmt.Sprintf("ns-%d", i)
	}
	if oversized.AllowsNamespace("tenant-a", "ns-0") {
		t.Fatal("cross-namespace access must fail closed when allowlist exceeds MaxAllowedNamespaces")
	}
}

func TestParseConnectionRef(t *testing.T) {
	valid := []struct {
		raw       string
		defaultNS string
		wantNS    string
		wantName  string
	}{
		{"pg", "apps", "apps", "pg"},
		{"db.prod", "apps", "apps", "db.prod"},
		{"platform/pg", "apps", "platform", "pg"},
		{"platform/db.prod", "apps", "platform", "db.prod"},
	}
	for _, tc := range valid {
		ns, name, err := ParseConnectionRef(tc.raw, tc.defaultNS)
		if err != nil {
			t.Errorf("ParseConnectionRef(%q, %q) failed: %v", tc.raw, tc.defaultNS, err)
			continue
		}
		if ns != tc.wantNS || name != tc.wantName {
			t.Errorf("ParseConnectionRef(%q, %q) = (%q, %q), want (%q, %q)", tc.raw, tc.defaultNS, ns, name, tc.wantNS, tc.wantName)
		}
	}

	const canary = "CANARY_SECRET_REF"
	invalid := []struct {
		raw       string
		defaultNS string
	}{
		{"", "apps"},
		{"/pg", "apps"},
		{"platform/", "apps"},
		{"a/b/c", "apps"},
		{"BAD/pg", "apps"},
		{"platform/BAD", "apps"},
		{"platform/a..b", "apps"},
		{"plat.form/pg", "apps"},
		{"pg", ""},
		{"pg", "BAD"},
		{canary, "apps"},
		{"platform/" + canary, "apps"},
	}
	for _, tc := range invalid {
		_, _, err := ParseConnectionRef(tc.raw, tc.defaultNS)
		if err == nil {
			t.Errorf("ParseConnectionRef(%q, %q) unexpectedly succeeded", tc.raw, tc.defaultNS)
			continue
		}
		if !errors.Is(err, ErrInvalidConnectionRef) {
			t.Errorf("ParseConnectionRef(%q, %q) error %v does not wrap ErrInvalidConnectionRef", tc.raw, tc.defaultNS, err)
		}
		if strings.Contains(err.Error(), canary) {
			t.Errorf("ParseConnectionRef error %q leaked canary input", err.Error())
		}
	}
}
