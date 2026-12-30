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

package v1alpha1

import (
	"strings"
	"testing"
)

func TestValidateOCITag(t *testing.T) {
	valid := []string{"1.0.0", "v0.6.0-rc1", "_internal", "2026_12_28.1", strings.Repeat("a", 128)}
	for _, tag := range valid {
		if err := ValidateOCITag(tag); err != nil {
			t.Errorf("ValidateOCITag(%q) unexpected error: %v", tag, err)
		}
	}
	invalid := []string{
		"",
		".leading-dot",
		"-leading-dash",
		"1.0:evil",
		"1.0/other",
		"1.0@sha256:abcd",
		"1.0?x=1",
		"1.0#frag",
		"1.0 space",
		strings.Repeat("a", 129),
	}
	for _, tag := range invalid {
		if err := ValidateOCITag(tag); err == nil {
			t.Errorf("ValidateOCITag(%q) expected error, got nil", tag)
		}
	}
}

func TestMatchOCIRedirectPrefix(t *testing.T) {
	const (
		demoTag    = "demo:0.1.0"
		quayHost   = "quay.io"
		quayPrefix = "quay.io/kubocd/"
	)
	cases := []struct {
		name       string
		ref        string
		oldPrefix  string
		wantMatch  bool
		wantSuffix string
	}{
		{"case-insensitive host with trailing slash", "QUAY.IO/kubocd/demo:0.1.0", quayPrefix, true, demoTag},
		{"case-insensitive host without slash", "GHCR.IO/okdp/pkg:1.0", "ghcr.io", true, "/okdp/pkg:1.0"},
		{"default port 443 canonicalized on ref", "QUAY.IO:443/kubocd/demo:0.1.0", quayPrefix, true, demoTag},
		{"leading-zero port 0443 canonicalized on ref", "QUAY.IO:0443/kubocd/demo:0.1.0", quayPrefix, true, demoTag},
		{"non-canonical ipv6 canonicalized on ref", "[2001:0db8::1]:0443/kubocd/demo:0.1.0", "[2001:db8::1]/kubocd/", true, demoTag},
		{"default port 443 canonicalized on prefix", "quay.io/kubocd/demo:0.1.0", "QUAY.IO:443/kubocd/", true, demoTag},
		{"trailing dot canonicalized on DNS host", "quay.io./kubocd/demo:0.1.0", quayPrefix, true, demoTag},
		{"trailing dot with port 443 canonicalized", "QUAY.IO.:443/kubocd/demo:0.1.0", quayPrefix, true, demoTag},
		{"invalid empty port does not fold to default", "quay.io:/kubocd/demo:0.1.0", quayPrefix, false, ""},
		{"invalid empty ipv6 port does not fold", "[2001:db8::1]:/kubocd/demo:0.1.0", "[2001:db8::1]/kubocd/", false, ""},
		{"ipv4 trailing dot not folded to ipv4", "127.0.0.1./kubocd/demo:0.1.0", "127.0.0.1/kubocd/", false, ""},
		{"case-sensitive path preserved", "quay.io/KuboCD/demo:0.1.0", quayPrefix, false, ""},
		{"oci scheme stripped on ref", "oci://DOCKER.IO/bitnami/redis:7.2", "docker.io/bitnami/", true, "redis:7.2"},
		{"digest boundary matched", "quay.io/org/app@sha256:deadbeef", "quay.io/org/app", true, "@sha256:deadbeef"},
		{"tag plus digest boundary matched", "quay.io/org/app:1.0@sha256:deadbeef", "quay.io/org/app:1.0", true, "@sha256:deadbeef"},
		{"sibling host rejected", "quay.io.evil.com/org/app:1.0", quayHost, false, ""},
		{"sibling org rejected", "quay.io/org-evil/app:1.0", "quay.io/org", false, ""},
		{"port boundary rejected on host prefix", "quay.io:5000/org/app:1.0", quayHost, false, ""},
		{"unicode kelvin sign does not match ASCII host or shift offset", "\u212auay.io/org/app:1.0", "kuay.io/org/", false, ""},
		{"empty oldPrefix catch-all", "oci://quay.io/org/app:1.0", "", true, "quay.io/org/app:1.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, suffix := MatchOCIRedirectPrefix(tc.ref, tc.oldPrefix)
			if ok != tc.wantMatch || suffix != tc.wantSuffix {
				t.Fatalf("MatchOCIRedirectPrefix(%q, %q) = (%v, %q), want (%v, %q)",
					tc.ref, tc.oldPrefix, ok, suffix, tc.wantMatch, tc.wantSuffix)
			}
		})
	}
}

func TestNormalizePackageSourceRejectsDotSegments(t *testing.T) {
	valid := map[string]string{
		"GHCR.IO/kubocd/":           "ghcr.io/kubocd/",
		"GHCR.IO/":                  "ghcr.io/",
		"Quay.IO:5000/org/app":      "quay.io:5000/org/app",
		"[::1]:5000/kubocd/package": "[::1]:5000/kubocd/package",
	}
	for in, want := range valid {
		got, err := NormalizePackageSource(in)
		if err != nil || got != want {
			t.Fatalf("NormalizePackageSource(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	invalid := []string{
		"ghcr.io/kubocd/./restricted",
		"ghcr.io/kubocd/.",
		"ghcr.io/.",
		"ghcr.io/./",
		"ghcr.io/kubocd/../evil",
	}
	for _, in := range invalid {
		if got, err := NormalizePackageSource(in); err == nil {
			t.Fatalf("NormalizePackageSource(%q) unexpectedly succeeded with %q", in, got)
		}
	}
}

func TestLowercaseAndCanonicalizeOCIHost(t *testing.T) {
	// Emitted URLs must preserve explicit :443 (critical for insecure: true plain HTTP targets).
	if got := LowercaseOCIHost("oci://REG.LOCAL:443/Org/Pkg:1.0"); got != "reg.local:443/Org/Pkg:1.0" {
		t.Fatalf("LowercaseOCIHost stripped port or altered path: got %q", got)
	}
	if got := CanonicalizeOCIHost("oci://REG.LOCAL:443/Org/Pkg:1.0"); got != "reg.local/Org/Pkg:1.0" {
		t.Fatalf("CanonicalizeOCIHost = %q, want reg.local/Org/Pkg:1.0", got)
	}
	if got := CanonicalizeOCIHost("REG.LOCAL.:0443/org/pkg"); got != "reg.local/org/pkg" {
		t.Fatalf("CanonicalizeOCIHost trailing dot + leading-zero port = %q, want reg.local/org/pkg", got)
	}
	if got := canonicalOCIHost(":443"); got != ":443" {
		t.Fatalf("canonicalOCIHost(:443) = %q, want :443 (must not fold empty host)", got)
	}
	// Plain HTTP (insecure=true) strips default port :80 and preserves explicit :443.
	if got := CanonicalizeOCIHostForTransport("REG.LOCAL:443/org/pkg", true); got != "reg.local:443/org/pkg" {
		t.Fatalf("CanonicalizeOCIHostForTransport(:443, insecure=true) = %q, want reg.local:443/org/pkg", got)
	}
	if got := CanonicalizeOCIHostForTransport("REG.LOCAL.:080/org/pkg", true); got != "reg.local/org/pkg" {
		t.Fatalf("CanonicalizeOCIHostForTransport(:080, insecure=true) = %q, want reg.local/org/pkg", got)
	}
	if got := CanonicalizeOCIHostForTransport("REG.LOCAL:80/org/pkg", false); got != "reg.local:80/org/pkg" {
		t.Fatalf("CanonicalizeOCIHostForTransport(:80, insecure=false) = %q, want reg.local:80/org/pkg", got)
	}
	// Transport-aware allowlist matching: reg.local:443/org/ must NOT match plain HTTP reg.local/org/pkg.
	const (
		allow443 = "reg.local:443/org/"
		allow80  = "reg.local:80/org/"
	)
	if MatchAllowedPackageSourceForTransport("reg.local/org/pkg", true, []string{allow443}) {
		t.Fatal("reg.local:443/org/ wrongly matched plain-HTTP reg.local/org/pkg")
	}
	if !MatchAllowedPackageSourceForTransport("reg.local/org/pkg", false, []string{allow443}) {
		t.Fatal("reg.local:443/org/ should match HTTPS reg.local/org/pkg")
	}
	if MatchAllowedPackageSourceForTransport("reg.local/org/pkg", false, []string{allow80}) {
		t.Fatal("reg.local:80/org/ wrongly matched HTTPS reg.local/org/pkg")
	}
	if !MatchAllowedPackageSourceForTransport("reg.local/org/pkg", true, []string{allow80}) {
		t.Fatal("reg.local:80/org/ should match plain-HTTP reg.local/org/pkg")
	}
	if !MatchAllowedPackageSourceForTransport("reg.local:443/org/pkg", true, []string{allow443}) {
		t.Fatal("reg.local:443/org/ should match explicit plain-HTTP reg.local:443/org/pkg")
	}
}

func TestApplyOCIRedirectPrefixAuthorityAndSlashes(t *testing.T) {
	const (
		quayHost      = "quay.io"
		quaySlash     = "quay.io/"
		mirrorHost    = "mirror.corp"
		quayOrgPkgRef = "quay.io/org/pkg:1.0.0"
	)
	cases := []struct {
		name      string
		oldPrefix string
		newPrefix string
		ref       string
		want      string
		wantErr   bool
	}{
		{
			name:      "trailing slash oldPrefix with bare newPrefix prevents host suffix escape",
			oldPrefix: quaySlash,
			newPrefix: mirrorHost,
			ref:       "quay.io/.attacker.example.com/pkg:1.0.0",
			want:      "mirror.corp/.attacker.example.com/pkg:1.0.0",
		},
		{
			name:      "trailing slash oldPrefix with path newPrefix inserts slash",
			oldPrefix: quaySlash,
			newPrefix: "mirror.corp/cache",
			ref:       quayOrgPkgRef,
			want:      "mirror.corp/cache/org/pkg:1.0.0",
		},
		{
			name:      "bare oldPrefix with trailing slash newPrefix avoids double slash",
			oldPrefix: quayHost,
			newPrefix: "mirror.corp/",
			ref:       quayOrgPkgRef,
			want:      "mirror.corp/org/pkg:1.0.0",
		},
		{
			name:      "empty catch-all oldPrefix with bare newPrefix inserts slash",
			oldPrefix: "",
			newPrefix: mirrorHost,
			ref:       quayOrgPkgRef,
			want:      "mirror.corp/quay.io/org/pkg:1.0.0",
		},
		{
			name:      "uppercase newPrefix host is lowercased",
			oldPrefix: quaySlash,
			newPrefix: "MIRROR.CORP:5000",
			ref:       quayOrgPkgRef,
			want:      "mirror.corp:5000/org/pkg:1.0.0",
		},
		{
			name:      "tag suffix onto bare newPrefix host is rejected as authority mutation",
			oldPrefix: "quay.io/org/pkg",
			newPrefix: mirrorHost,
			ref:       quayOrgPkgRef,
			wantErr:   true,
		},
		{
			name:      "double slash input with trailing slash oldPrefix is rejected",
			oldPrefix: quaySlash,
			newPrefix: "mirror.corp/cache",
			ref:       "quay.io//org/pkg:1.0.0",
			wantErr:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, suffix := MatchOCIRedirectPrefix(tc.ref, tc.oldPrefix)
			if !ok {
				t.Fatalf("MatchOCIRedirectPrefix(%q, %q) = false, want true", tc.ref, tc.oldPrefix)
			}
			got, err := ApplyOCIRedirectPrefix(tc.oldPrefix, tc.newPrefix, suffix)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ApplyOCIRedirectPrefix(%q, %q, %q) = %q, want error", tc.oldPrefix, tc.newPrefix, suffix, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ApplyOCIRedirectPrefix(%q, %q, %q) = (%q, %v), want (%q, nil)",
					tc.oldPrefix, tc.newPrefix, suffix, got, err, tc.want)
			}
		})
	}
}
