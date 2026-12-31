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
		{"non-canonical ipv6 canonicalized on ref", "[2001:0db8::2]:0443/kubocd/demo:0.1.0", "[2001:db8::2]/kubocd/", true, demoTag},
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
	const regLocalOrgPkg = "reg.local/org/pkg"
	// Emitted URLs must preserve explicit :443 (critical for insecure: true plain HTTP targets).
	if got := LowercaseOCIHost("oci://REG.LOCAL:443/Org/Pkg:1.0"); got != "reg.local:443/Org/Pkg:1.0" {
		t.Fatalf("LowercaseOCIHost stripped port or altered path: got %q", got)
	}
	if got := CanonicalizeOCIHost("oci://REG.LOCAL:443/Org/Pkg:1.0"); got != "reg.local/Org/Pkg:1.0" {
		t.Fatalf("CanonicalizeOCIHost = %q, want reg.local/Org/Pkg:1.0", got)
	}
	if got := CanonicalizeOCIHost("REG.LOCAL.:0443/org/pkg"); got != regLocalOrgPkg {
		t.Fatalf("CanonicalizeOCIHost trailing dot + leading-zero port = %q, want reg.local/org/pkg", got)
	}
	if got := CanonicalizeOCIHost(":443"); got != ":443" {
		t.Fatalf("CanonicalizeOCIHost(:443) = %q, want :443 (must not fold empty host)", got)
	}
	// Bracketed IPv6 literals are canonicalized to RFC 5952 at normalization and emission.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"[2001:DB8:0:0:2::1]/Org/Pkg", "[2001:db8::2:0:0:1]/Org/Pkg"},
		{"[2001::1:0:0:0:5]:443/corp/pkg", "[2001:0:0:1::5]:443/corp/pkg"},
		{"[2001:DB8::127.0.0.1]/corp/pkg", "[2001:db8::7f00:1]/corp/pkg"},
		// Expanded IPv6 without "::1" must NOT be compressed into "[2001:db8::1]" or "[::1]" (which would trigger Flux HTTP fallback).
		{"[2001:DB8:0:0:0:0:0:1]/mirror/pkg", "[2001:db8:0:0:0:0:0:1]/mirror/pkg"},
		{"[0:0:0:0:0:0:0:1]:5000/mirror/pkg", "[0:0:0:0:0:0:0:1]:5000/mirror/pkg"},
		// Hex IPv4-mapped IPv6 must NOT emit dotted "[::ffff:192.168.1.1]" (rejected by distribution/reference).
		{"[::FFFF:C0A8:0101]/corp/pkg", "[::ffff:c0a8:0101]/corp/pkg"},
	} {
		gotNorm, err := NormalizePackageSource(tc.in)
		if err != nil || gotNorm != tc.want {
			t.Fatalf("NormalizePackageSource(%q) = (%q, %v), want (%q, nil)", tc.in, gotNorm, err, tc.want)
		}
		if gotLower := LowercaseOCIHost("oci://" + tc.in + ":1.0"); gotLower != tc.want+":1.0" {
			t.Fatalf("LowercaseOCIHost(%q) = %q, want %q", tc.in, gotLower, tc.want+":1.0")
		}
	}
	// Plain HTTP (insecure=true) strips default port :80 and preserves explicit :443.
	if got := CanonicalizeOCIHostForTransport("REG.LOCAL:443/org/pkg", true); got != "reg.local:443/org/pkg" {
		t.Fatalf("CanonicalizeOCIHostForTransport(:443, insecure=true) = %q, want reg.local:443/org/pkg", got)
	}
	if got := CanonicalizeOCIHostForTransport("REG.LOCAL.:080/org/pkg", true); got != regLocalOrgPkg {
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
	if MatchAllowedPackageSourceForTransport(regLocalOrgPkg, true, []string{allow443}) {
		t.Fatal("reg.local:443/org/ wrongly matched plain-HTTP reg.local/org/pkg")
	}
	if !MatchAllowedPackageSourceForTransport(regLocalOrgPkg, false, []string{allow443}) {
		t.Fatal("reg.local:443/org/ should match HTTPS reg.local/org/pkg")
	}
	if MatchAllowedPackageSourceForTransport(regLocalOrgPkg, false, []string{allow80}) {
		t.Fatal("reg.local:80/org/ wrongly matched HTTPS reg.local/org/pkg")
	}
	if !MatchAllowedPackageSourceForTransport(regLocalOrgPkg, true, []string{allow80}) {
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

func TestHasImplicitPlainHTTPInFluxAndPort443NonFolding(t *testing.T) {
	implicitHTTP := []string{
		"127.0.0.1:5000/org/pkg",
		"127.0.0.2/org/pkg",
		"pkg.127.0.0.1.attacker.example/evil/pkg",
		"PKG.127.0.0.1.ATTACKER.EXAMPLE:443/evil/pkg",
		"10.96.0.50:8080/evil/pkg",
		"172.16.5.4/org/pkg",
		"192.168.1.10:443/org/pkg",
		"[::1]:5000/org/pkg",
		"[2001:db8::1]/org/pkg",
		"[2001:0db8::1]:443/org/pkg",
		"[2001:db8::100]/org/pkg",
		"[::ffff:10.0.0.1]:5000/org/pkg",
		"[::ffff:c0a8:0101]:5000/org/pkg",
		"localhost/org/pkg",
		"localhost:5001/org/pkg",
		"registry.localhost/org/pkg",
		"REGISTRY.LOCALHOST.:5000/org/pkg",
	}
	for _, ref := range implicitHTTP {
		if !HasImplicitPlainHTTPInFlux(ref) {
			t.Errorf("HasImplicitPlainHTTPInFlux(%q) = false, want true", ref)
		}
	}

	strictHTTPS := []string{
		"quay.io/okdp/sandbox",
		"ghcr.io/kubocd/packages/demo",
		"reg.local/team/pkg",
		"reg.local:443/team/pkg",
		"harbor.corp.internal:8443/team/app",
		"8.8.8.8/org/pkg",
		"[2001:db8::2]/org/pkg",
		"[2001:db8::2]:443/org/pkg",
		"[2001:db8:0:0:0:0:0:1]:443/org/pkg",
	}
	for _, ref := range strictHTTPS {
		if HasImplicitPlainHTTPInFlux(ref) {
			t.Errorf("HasImplicitPlainHTTPInFlux(%q) = true, want false", ref)
		}
	}

	// Explicit :443 on implicit-HTTP hosts must NEVER fold into portless (:80-capable) refs.
	const (
		rfc1918Allow443 = "10.20.30.40:443/corp/"
		ipv6Allow443    = "[2001:db8::1]:443/corp/"
	)
	if MatchAllowedPackageSourceForTransport("10.20.30.40/corp/pkg", false, []string{rfc1918Allow443}) {
		t.Fatal("10.20.30.40:443/corp/ wrongly matched portless 10.20.30.40/corp/pkg")
	}
	if !MatchAllowedPackageSourceForTransport("10.20.30.40:443/corp/pkg", false, []string{rfc1918Allow443}) {
		t.Fatal("10.20.30.40:443/corp/ should match explicit 10.20.30.40:443/corp/pkg")
	}
	if MatchAllowedPackageSourceForTransport("[2001:db8::1]/corp/pkg", false, []string{ipv6Allow443}) {
		t.Fatal("[2001:db8::1]:443/corp/ wrongly matched portless [2001:db8::1]/corp/pkg")
	}
	if !MatchAllowedPackageSourceForTransport("[2001:0db8::1]:0443/corp/pkg", false, []string{ipv6Allow443}) {
		t.Fatal("[2001:db8::1]:443/corp/ should match canonicalized [2001:0db8::1]:0443/corp/pkg")
	}
	if ok, _ := MatchOCIRedirectPrefix("10.20.30.40/corp/pkg:1.0.0", rfc1918Allow443); ok {
		t.Fatal("MatchOCIRedirectPrefix folded :443 on RFC 1918 host into portless reference")
	}
	if ok, _ := MatchOCIRedirectPrefix("10.20.30.40:0443/corp/pkg:1.0.0", rfc1918Allow443); !ok {
		t.Fatal("MatchOCIRedirectPrefix rejected explicit :0443 match on RFC 1918 host")
	}
}

func TestNonCanonicalIPv6TransportParityAcrossNormalizeAndMatchers(t *testing.T) {
	// Raw un-normalized IPv6 spellings carrying "::1" or "127.0.0.1" (whose RFC 5952 form does not)
	// trigger plain-HTTP fallback if stored verbatim in etcd or in an un-normalized image reference,
	// so under insecure=false they must NEVER match strict-HTTPS :443 allowlist or redirect rules.
	const strictIPv6Allow443 = "[2001:db8::2:0:0:1]:443/corp/"
	for _, rawImplicit := range []string{
		"[0:0::1:0:0:0:0]/corp/pkg",
		"[2001:db8:0:0:2::1]/corp/pkg",
		"[2001:db8:0:0:2::1]:443/corp/pkg",
		"[2001:db8::127.0.0.1]/corp/pkg",
	} {
		if !MatchAllowedPackageSourceForTransport(rawImplicit, true, []string{rawImplicit}) {
			t.Fatalf("expected reflexive plain-HTTP allowlist match on %q", rawImplicit)
		}
		if MatchAllowedPackageSourceForTransport(rawImplicit, false, []string{strictIPv6Allow443}) {
			t.Fatalf("raw implicit-HTTP IPv6 %q wrongly matched strict-HTTPS allowlist %q", rawImplicit, strictIPv6Allow443)
		}
		if ok, _ := MatchOCIRedirectPrefix(rawImplicit+":1.0.0", strictIPv6Allow443); ok {
			t.Fatalf("raw implicit-HTTP IPv6 %q wrongly matched strict-HTTPS redirect %q", rawImplicit, strictIPv6Allow443)
		}
	}
	// Once normalized by NormalizePackageSource for OCIRepository emission, RFC 5952 removes "::1"
	// so Flux treats the emitted URL as strict HTTPS and matches strict-HTTPS :443 rules.
	normStrictIPv6, err := NormalizePackageSource("[2001:db8:0:0:2::1]/corp/pkg")
	if err != nil || normStrictIPv6 != "[2001:db8::2:0:0:1]/corp/pkg" {
		t.Fatalf("NormalizePackageSource non-canonical IPv6 = (%q, %v)", normStrictIPv6, err)
	}
	if HasImplicitPlainHTTPInFlux(normStrictIPv6) {
		t.Fatalf("RFC 5952 normalized %q should not be flagged as implicit plain HTTP", normStrictIPv6)
	}
	if !MatchAllowedPackageSourceForTransport(normStrictIPv6, false, []string{strictIPv6Allow443}) {
		t.Fatalf("normalized strict-HTTPS IPv6 %q failed to match %q", normStrictIPv6, strictIPv6Allow443)
	}
	// Admin redirect target written in expanded IPv6 without "::1" stays strict-HTTPS without "::1".
	rewrittenExpanded, err := ApplyOCIRedirectPrefix("quay.io/corp/", "[2001:db8:0:0:0:0:0:1]/mirror/", "app:1.0.0")
	if err != nil || rewrittenExpanded != "[2001:db8:0:0:0:0:0:1]/mirror/app:1.0.0" {
		t.Fatalf("ApplyOCIRedirectPrefix expanded IPv6 = (%q, %v)", rewrittenExpanded, err)
	}
	// Admin oldPrefix written in non-canonical IPv6 with :443 normalizes before redirect matching.
	if ok, suffix := MatchOCIRedirectPrefix(
		"[2001:db8::2:0:0:1]/corp/app:1.0.0",
		"[2001:db8:0:0:2::1]:443/corp/",
	); !ok || suffix != "app:1.0.0" {
		t.Fatalf("MatchOCIRedirectPrefix non-canonical :443 oldPrefix = (%v, %q), want (true, app:1.0.0)", ok, suffix)
	}
	// Anchored strict-HTTPS expanded IPv6 oldPrefix must NOT match a tenant "::1" reference under insecure=false.
	if ok, _ := MatchOCIRedirectPrefix("[2001:db8::1]/corp/app:1.0.0", "[2001:db8:0:0:0:0:0:1]/corp/"); ok {
		t.Fatal("MatchOCIRedirectPrefix folded strict-HTTPS expanded IPv6 oldPrefix into tenant ::1 reference")
	}
	if ok, suffix := MatchOCIRedirectPrefix("[2001:db8:0:0:0:0:0:1]/corp/app:1.0.0", "[2001:db8:0:0:0:0:0:1]/corp/"); !ok || suffix != "app:1.0.0" {
		t.Fatalf("MatchOCIRedirectPrefix rejected matching strict-HTTPS expanded IPv6 reference: (%v, %q)", ok, suffix)
	}
	// All strict-HTTPS alternate spellings of 2001:db8::1 (without "::1") canonicalize identically
	// so none can bypass a strict-HTTPS PackageRedirect / ImageRedirect / allowlist rule.
	for _, altStrict := range []string{
		"[2001:0db8:0:0:0:0:0:1]/corp/app",
		"[2001:db8::0:1]/corp/app",
		"[2001:db8::0001]/corp/app",
	} {
		normAlt, err := NormalizePackageSource(altStrict)
		if err != nil || normAlt != "[2001:db8:0:0:0:0:0:1]/corp/app" {
			t.Fatalf("NormalizePackageSource(%q) = (%q, %v), want [2001:db8:0:0:0:0:0:1]/corp/app", altStrict, normAlt, err)
		}
		if ok, suffix := MatchOCIRedirectPrefix(altStrict+":1.0.0", "[2001:db8:0:0:0:0:0:1]/corp/"); !ok || suffix != "app:1.0.0" {
			t.Fatalf("MatchOCIRedirectPrefix(%q) = (%v, %q), want (true, app:1.0.0)", altStrict, ok, suffix)
		}
		if !MatchAllowedPackageSourceForTransport(altStrict, false, []string{"[2001:db8:0:0:0:0:0:1]/corp/"}) {
			t.Fatalf("MatchAllowedPackageSourceForTransport rejected equivalent strict-HTTPS IPv6 %q", altStrict)
		}
	}
	// Strict-HTTPS public IPv4-mapped IPv6 spellings canonicalize to [::ffff:xxxx:xxxx],
	// while raw implicit-HTTP "[0:0:0:0:0:ffff::1]" stays transport-isolated.
	for _, alt4in6 := range []string{
		"[::ffff:c000:201]/corp/app",
		"[0:0:0:0:0:ffff:c000:0201]/corp/app",
		"[::FFFF:C000:0201]/corp/app",
	} {
		norm4, err := NormalizePackageSource(alt4in6)
		if err != nil || norm4 != "[::ffff:c000:0201]/corp/app" {
			t.Fatalf("NormalizePackageSource(%q) = (%q, %v), want [::ffff:c000:0201]/corp/app", alt4in6, norm4, err)
		}
		if ok, suffix := MatchOCIRedirectPrefix(alt4in6+":1.0.0", "[::ffff:c000:0201]/corp/"); !ok || suffix != "app:1.0.0" {
			t.Fatalf("MatchOCIRedirectPrefix(%q) = (%v, %q), want (true, app:1.0.0)", alt4in6, ok, suffix)
		}
	}
	if ok, _ := MatchOCIRedirectPrefix("[0:0:0:0:0:ffff::1]/corp/app:1.0.0", "[::ffff:0000:0001]/corp/"); ok {
		t.Fatal("raw implicit-HTTP [0:0:0:0:0:ffff::1] wrongly folded into strict-HTTPS [::ffff:0000:0001]")
	}
}

func TestOneWayStrictHTTPSIPv6MatchesRFC5952RulesAndDelimiterSuffixRejection(t *testing.T) {
	const (
		rfcRule        = "[2001:db8::100]/org/"
		rfcRule443     = "[2001:db8::100]:443/org/"
		expandedTarget = "[2001:db8:0:0:0:0:0:100]/org/app"
		altTarget443   = "[2001:db8::0:100]:443/org/app"
	)
	for _, target := range []string{expandedTarget, altTarget443} {
		for _, rule := range []string{rfcRule, rfcRule443} {
			if ok, suffix := MatchOCIRedirectPrefix(target+":1.0", rule); !ok || suffix != "app:1.0" {
				t.Fatalf("MatchOCIRedirectPrefix(%q, %q) = (%v, %q), want (true, app:1.0)", target+":1.0", rule, ok, suffix)
			}
			if !MatchAllowedPackageSourceForTransport(target, false, []string{rule}) {
				t.Fatalf("MatchAllowedPackageSourceForTransport(%q, %q) = false, want true", target, rule)
			}
		}
	}
	// Non-default explicit port :5000 must still NOT match portless :443 rule.
	if ok, _ := MatchOCIRedirectPrefix("[2001:db8:0:0:0:0:0:100]:5000/org/app:1.0", rfcRule); ok {
		t.Fatal("explicit :5000 strict-HTTPS IPv6 wrongly matched portless :443 rule")
	}
	// Reverse (implicit-HTTP candidate "[2001:db8::100]/org/app" vs strict-HTTPS rule) remains blocked.
	if ok, _ := MatchOCIRedirectPrefix("[2001:db8::100]/org/app:1.0", "[2001:db8:0:0:0:0:0:100]/org/"); ok {
		t.Fatal("implicit-HTTP [2001:db8::100] candidate wrongly matched strict-HTTPS expanded rule")
	}

	for _, bad := range [][3]string{
		{"quay.io/org/", "mirror.corp/cache", ":1.0"},
		{"quay.io/org/", "mirror.corp/cache", "@sha256:0123456789abcdef"},
		{"", "mirror.corp/cache", ":1.0"},
		{"quay.io/org/pkg:", "mirror.corp/org/pkg", "/other:1.0"},
		{"quay.io/org/pkg@", "mirror.corp/org/pkg", ":1.0"},
	} {
		if got, err := ApplyOCIRedirectPrefix(bad[0], bad[1], bad[2]); err == nil {
			t.Fatalf("ApplyOCIRedirectPrefix(%q, %q, %q) = %q, want delimiter error", bad[0], bad[1], bad[2], got)
		}
	}

	// Reflexive matching for loopback IPv4-mapped IPv6 ("[::ffff:127.0.0.1]") holds for both raw and
	// normalized candidates, while strict-HTTPS "[::ffff:7f00:0001]" still rejects raw "[::ffff:127.0.0.1]".
	if !MatchAllowedPackageSource("[::ffff:127.0.0.1]:5000/org/app", []string{"[::ffff:127.0.0.1]:5000/org/"}) {
		t.Fatal("reflexive prefix MatchAllowedPackageSource failed on [::ffff:127.0.0.1]:5000")
	}
	if !MatchAllowedPackageSource("[::ffff:127.0.0.1]/org/app", []string{"[::ffff:127.0.0.1]/org/app"}) {
		t.Fatal("reflexive exact MatchAllowedPackageSource failed on [::ffff:127.0.0.1]")
	}
	if !MatchAllowedPackageSource("[::ffff:7f00:0001]:5000/org/app", []string{"[::ffff:127.0.0.1]:5000/org/"}) {
		t.Fatal("normalized [::ffff:7f00:0001]:5000 failed to match [::ffff:127.0.0.1]:5000 rule")
	}
	if MatchAllowedPackageSource("[::ffff:127.0.0.1]:5000/org/app", []string{"[::ffff:7f00:0001]:5000/org/"}) {
		t.Fatal("implicit-HTTP [::ffff:127.0.0.1]:5000 wrongly matched strict-HTTPS [::ffff:7f00:0001]:5000 rule")
	}
	if ok, suffix := MatchOCIRedirectPrefix("[::ffff:127.0.0.1]:5000/org/app:1.0", "[::ffff:127.0.0.1]:5000/org/"); !ok || suffix != "app:1.0" {
		t.Fatalf("reflexive MatchOCIRedirectPrefix on [::ffff:127.0.0.1]:5000 = (%v, %q), want (true, app:1.0)", ok, suffix)
	}
	if ok, _ := MatchOCIRedirectPrefix("[::ffff:127.0.0.1]:5000/org/app:1.0", "[::ffff:7f00:0001]:5000/org/"); ok {
		t.Fatal("implicit-HTTP [::ffff:127.0.0.1]:5000 wrongly matched strict-HTTPS [::ffff:7f00:0001]:5000 redirect")
	}

	// Expanded markerless IPv6 loopback ("[0:0:0:0:0:0:0:1]:5000", "[::0:1]:5000") matches "[::1]:5000" one-way
	// without folding :443 on loopback and without allowing "[::1]:5000" to match "[0:0:0:0:0:0:0:1]:5000".
	for _, loopAlt := range []string{"[0:0:0:0:0:0:0:1]:5000/org/app", "[::0:1]:5000/org/app", "[::0001]:5000/org/app"} {
		if ok, suffix := MatchOCIRedirectPrefix(loopAlt+":1.0", "[::1]:5000/org/"); !ok || suffix != "app:1.0" {
			t.Fatalf("MatchOCIRedirectPrefix(%q, [::1]:5000/org/) = (%v, %q), want (true, app:1.0)", loopAlt, ok, suffix)
		}
		if !MatchAllowedPackageSource(loopAlt, []string{"[::1]:5000/org/"}) {
			t.Fatalf("MatchAllowedPackageSource(%q, [::1]:5000/org/) = false, want true", loopAlt)
		}
	}
	if ok, _ := MatchOCIRedirectPrefix("[::1]:5000/org/app:1.0", "[0:0:0:0:0:0:0:1]:5000/org/"); ok {
		t.Fatal("implicit-HTTP [::1]:5000 wrongly matched markerless [0:0:0:0:0:0:0:1]:5000")
	}
	if ok, _ := MatchOCIRedirectPrefix("[0:0:0:0:0:0:0:1]:443/org/app:1.0", "[::1]/org/"); ok {
		t.Fatal("loopback :443 wrongly folded into portless [::1]")
	}
}
