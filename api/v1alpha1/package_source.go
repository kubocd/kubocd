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
	"fmt"
	"net/netip"
	"strings"
)

// NormalizePackageSource validates an OCI package repository path or prefix
// entry (without scheme, tag, digest, query, or whitespace) and returns it
// with its registry host lowercased and any bracketed IPv6 literal canonicalized
// to RFC 5952 form.
func NormalizePackageSource(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("entry must not be empty")
	}
	if strings.Contains(raw, "://") {
		return "", fmt.Errorf("entry %q must not include a URL scheme", raw)
	}
	if strings.HasPrefix(raw, "/") || strings.Contains(raw, "//") || strings.Contains(raw, "..") {
		return "", fmt.Errorf("entry %q contains an invalid path sequence", raw)
	}
	if strings.Contains(raw, "@") {
		return "", fmt.Errorf("entry %q must not contain '@'", raw)
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c >= 0x7f || c == '\\' || c == '?' || c == '#' {
			return "", fmt.Errorf("entry %q contains invalid characters", raw)
		}
	}
	host, rest, hasSlash := strings.Cut(raw, "/")
	if host == "" {
		return "", fmt.Errorf("entry %q must include a registry host", raw)
	}
	if strings.Contains(rest, ":") {
		return "", fmt.Errorf("entry %q must not include a tag or colon in the repository path", raw)
	}
	if hasSlash {
		trimmed := strings.TrimSuffix(rest, "/")
		if trimmed != "" {
			for _, seg := range strings.Split(trimmed, "/") {
				if seg == "" || seg == "." || seg == ".." {
					return "", fmt.Errorf("entry %q contains an invalid path sequence", raw)
				}
			}
		}
	}
	normHost := normalizeEmittedOCIHost(host)
	if !hasSlash {
		return normHost, nil
	}
	return normHost + "/" + rest, nil
}

// ValidateAllowedPackageSources validates every entry in an allowedPackageSources list.
func ValidateAllowedPackageSources(entries []string) error {
	for i, entry := range entries {
		if _, err := NormalizePackageSource(entry); err != nil {
			return fmt.Errorf("allowedPackageSources[%d]: %w", i, err)
		}
	}
	return nil
}

// ValidateOCITag validates an OCI tag token according to the OCI Distribution
// specification (max 128 ASCII bytes, starting with an alphanumeric or
// underscore character followed by alphanumeric, '.', '_', or '-').
func ValidateOCITag(tag string) error {
	if tag == "" {
		return fmt.Errorf("OCI tag must not be empty")
	}
	if len(tag) > 128 {
		return fmt.Errorf("OCI tag exceeds 128 characters")
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlphaNum && c != '_' {
				return fmt.Errorf("OCI tag %q has invalid leading character", tag)
			}
			continue
		}
		if !isAlphaNum && c != '_' && c != '.' && c != '-' {
			return fmt.Errorf("OCI tag %q contains invalid characters", tag)
		}
	}
	return nil
}

func hasPrefixFoldASCII(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	return equalFoldASCII(s[:len(prefix)], prefix)
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 0x80 || cb >= 0x80 {
			if ca != cb {
				return false
			}
			continue
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// StripOCIScheme removes an optional leading "oci://" scheme (ASCII case-insensitive).
func StripOCIScheme(raw string) string {
	if hasPrefixFoldASCII(raw, "oci://") {
		return raw[6:]
	}
	return raw
}

func normalizeCanonicalOCIPort(port, defaultPort string) (string, bool) {
	if port == "" {
		return "", false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return port, false
		}
	}
	trimmed := strings.TrimLeft(port, "0")
	if trimmed == "" {
		return "0", false
	}
	if defaultPort != "" && trimmed == defaultPort {
		return "", true
	}
	return trimmed, false
}

func hasFluxIPv6PlainHTTPMarker(lowerBracket string) bool {
	return strings.Contains(lowerBracket, "::1") || strings.Contains(lowerBracket, "127.0.0.1")
}

// canonicalExpandedIPv6 formats an IPv6 address as 8 uncompressed lowercase hex
// hextets ("[x:x:x:x:x:x:x:x]"), providing a unique canonical representation free
// of "::1" and "127.0.0.1" markers for strict-HTTPS IPv6 literals whose RFC 5952
// compressed form would introduce "::1".
func canonicalExpandedIPv6(addr netip.Addr) string {
	b := addr.As16()
	return fmt.Sprintf("[%x:%x:%x:%x:%x:%x:%x:%x]",
		uint16(b[0])<<8|uint16(b[1]),
		uint16(b[2])<<8|uint16(b[3]),
		uint16(b[4])<<8|uint16(b[5]),
		uint16(b[6])<<8|uint16(b[7]),
		uint16(b[8])<<8|uint16(b[9]),
		uint16(b[10])<<8|uint16(b[11]),
		uint16(b[12])<<8|uint16(b[13]),
		uint16(b[14])<<8|uint16(b[15]),
	)
}

// canonicalHex4In6 formats an IPv4-mapped IPv6 address in canonical hex form
// ("[::ffff:xxxx:xxxx]"), which is accepted by OCI distribution/reference and free
// of "::1" and "127.0.0.1" markers.
func canonicalHex4In6(addr netip.Addr) string {
	b := addr.As16()
	return fmt.Sprintf("[::ffff:%02x%02x:%02x%02x]", b[12], b[13], b[14], b[15])
}

// normalizeEmittedOCIHost lowercases an OCI registry host[:port] and rewrites
// zone-less bracketed IPv6 literals to a deterministic canonical form without
// introducing a Flux plain-HTTP marker ("::1" or "127.0.0.1") absent from the raw input.
func normalizeEmittedOCIHost(hostPort string) string {
	h := lowercaseASCII(hostPort)
	if strings.HasPrefix(h, "[") {
		if closeIdx := strings.IndexByte(h, ']'); closeIdx > 1 {
			rawBracket := h[:closeIdx+1]
			if addr, err := netip.ParseAddr(h[1:closeIdx]); err == nil && addr.Is6() && addr.Zone() == "" {
				if addr.Is4In6() {
					return canonicalHex4In6(addr) + h[closeIdx+1:]
				}
				rfc5952 := "[" + addr.String() + "]"
				if hasFluxIPv6PlainHTTPMarker(rawBracket) || !hasFluxIPv6PlainHTTPMarker(rfc5952) {
					return rfc5952 + h[closeIdx+1:]
				}
				return canonicalExpandedIPv6(addr) + h[closeIdx+1:]
			}
		}
	}
	return h
}

// canonicalOCIHostWithOptions lowercases the ASCII registry host, canonicalizes
// zone-less bracketed IPv6 literals while preserving Flux's plain-HTTP marker
// class when preserveTransportClass is true, strips defaultPort when specified
// (e.g. "443" for HTTPS or "80" for plain HTTP, including leading zeros), and
// strips a single trailing DNS root dot on non-IPv4 hostnames.
func canonicalOCIHostWithOptions(hostPort, defaultPort string, preserveTransportClass bool) string {
	h := lowercaseASCII(hostPort)
	if strings.HasPrefix(h, "[") {
		closeIdx := strings.IndexByte(h, ']')
		if closeIdx <= 1 {
			return h
		}
		host := h[:closeIdx+1]
		if addr, err := netip.ParseAddr(h[1:closeIdx]); err == nil && addr.Is6() && addr.Zone() == "" {
			rawMarker := hasFluxIPv6PlainHTTPMarker(host)
			if addr.Is4In6() {
				hexForm := canonicalHex4In6(addr)
				if !preserveTransportClass || rawMarker == hasFluxIPv6PlainHTTPMarker(hexForm) {
					host = hexForm
				}
			} else {
				rfc5952 := "[" + addr.String() + "]"
				rfcMarker := hasFluxIPv6PlainHTTPMarker(rfc5952)
				if !preserveTransportClass || rawMarker == rfcMarker {
					host = rfc5952
				} else if !rawMarker && rfcMarker {
					host = canonicalExpandedIPv6(addr)
				}
			}
		}
		rem := h[closeIdx+1:]
		if !strings.HasPrefix(rem, ":") {
			return host + rem
		}
		port, isDefault := normalizeCanonicalOCIPort(rem[1:], defaultPort)
		if isDefault {
			return host
		}
		return host + ":" + port
	}
	host, port, hasColon := strings.Cut(h, ":")
	if hasColon && host != "" {
		var isDefault bool
		port, isDefault = normalizeCanonicalOCIPort(port, defaultPort)
		if isDefault {
			hasColon = false
		}
	}
	if strings.HasSuffix(host, ".") && len(host) > 1 && !strings.HasSuffix(host, "..") {
		trimmed := host[:len(host)-1]
		if _, err := netip.ParseAddr(trimmed); err != nil {
			host = trimmed
		}
	}
	if hasColon {
		return host + ":" + port
	}
	return host
}

func canonicalizeOCIHostWithOptions(raw, defaultPort string, preserveRawImplicitIPv6 bool) string {
	stripped := StripOCIScheme(raw)
	host, rest, hasSlash := strings.Cut(stripped, "/")
	canonHost := canonicalOCIHostWithOptions(host, defaultPort, preserveRawImplicitIPv6)
	if !hasSlash {
		return canonHost
	}
	return canonHost + "/" + rest
}

// LowercaseOCIHost returns raw (after stripping any leading "oci://") with its
// registry host ASCII-lowercased and any bracketed IPv6 literal canonicalized to
// RFC 5952 form while preserving explicit ports, path, tag, and digest case for
// emitted OCIRepository URLs.
func LowercaseOCIHost(raw string) string {
	stripped := StripOCIScheme(raw)
	host, rest, hasSlash := strings.Cut(stripped, "/")
	normHost := normalizeEmittedOCIHost(host)
	if !hasSlash {
		return normHost
	}
	return normHost + "/" + rest
}

func extractOCIHostOnly(authority string) string {
	if strings.HasPrefix(authority, "[") {
		if closeIdx := strings.IndexByte(authority, ']'); closeIdx > 1 {
			return authority[1:closeIdx]
		}
		return authority
	}
	host, _, _ := strings.Cut(authority, ":")
	return host
}

// HasImplicitPlainHTTPInFlux reports whether raw's registry authority causes
// Flux source-controller (via google/go-containerregistry name.Registry.Scheme)
// to enable implicit plain-HTTP fallback even when OCIRepository.spec.insecure
// is false: RFC 1918 IPv4 literals, loopback addresses, localhost / *.localhost,
// or authorities containing "127.0.0.1" or "::1".
func HasImplicitPlainHTTPInFlux(raw string) bool {
	stripped := StripOCIScheme(raw)
	hostPort, _, _ := strings.Cut(stripped, "/")
	return hasImplicitPlainHTTPInFluxHost(hostPort)
}

func hasImplicitPlainHTTPInFluxHost(hostPort string) bool {
	if hostPort == "" {
		return false
	}
	lower := lowercaseASCII(hostPort)
	if strings.Contains(lower, "127.0.0.1") || strings.Contains(lower, "::1") {
		return true
	}
	hostOnly := extractOCIHostOnly(lower)
	if strings.HasSuffix(hostOnly, ".") && len(hostOnly) > 1 && !strings.HasSuffix(hostOnly, "..") {
		trimmed := hostOnly[:len(hostOnly)-1]
		if _, err := netip.ParseAddr(trimmed); err != nil {
			hostOnly = trimmed
		}
	}
	if hostOnly == "localhost" || strings.HasSuffix(hostOnly, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(hostOnly); err == nil {
		unmapped := addr.Unmap()
		if unmapped.IsLoopback() || (unmapped.Is4() && unmapped.IsPrivate()) {
			return true
		}
	}
	return false
}

// isStrictEligibleIPv6Host reports whether hostPort is a zone-less bracketed
// IPv6 literal whose address is neither loopback nor RFC 1918 IPv4-mapped,
// meaning any implicit-HTTP flag on its RFC 5952 form comes solely from "::1".
func isStrictEligibleIPv6Host(hostPort string) bool {
	lower := lowercaseASCII(hostPort)
	if !strings.HasPrefix(lower, "[") {
		return false
	}
	closeIdx := strings.IndexByte(lower, ']')
	if closeIdx <= 1 {
		return false
	}
	addr, err := netip.ParseAddr(lower[1:closeIdx])
	if err != nil || !addr.Is6() || addr.Zone() != "" {
		return false
	}
	unmapped := addr.Unmap()
	return !unmapped.IsLoopback() && (!unmapped.Is4() || !unmapped.IsPrivate())
}

func isZoneLessIPv6LoopbackHost(hostPort string) bool {
	lower := lowercaseASCII(hostPort)
	if !strings.HasPrefix(lower, "[") {
		return false
	}
	closeIdx := strings.IndexByte(lower, ']')
	if closeIdx <= 1 {
		return false
	}
	addr, err := netip.ParseAddr(lower[1:closeIdx])
	if err != nil || !addr.Is6() || addr.Zone() != "" {
		return false
	}
	return addr.Unmap().IsLoopback()
}

func defaultPortForOCIHost(hostPort string, insecure bool) string {
	if insecure {
		return "80"
	}
	if hasImplicitPlainHTTPInFluxHost(hostPort) {
		return ""
	}
	return "443"
}

// CanonicalizeOCIHost returns raw (after stripping any leading "oci://") with its
// registry host canonicalized for HTTPS policy comparisons (ASCII lowercased, IPv6
// canonicalized when transport-equivalent, default :443 stripped on strict-HTTPS
// hosts, and trailing DNS dot stripped) while preserving path, tag, and digest case.
func CanonicalizeOCIHost(raw string) string {
	return CanonicalizeOCIHostForTransport(raw, false)
}

// CanonicalizeOCIHostForTransport returns raw (after stripping any leading "oci://")
// with its registry host canonicalized for the effective transport: stripping default
// port :80 when insecure (plain HTTP), stripping :443 when secure (HTTPS) on hosts
// that do not trigger implicit plain-HTTP fallback in Flux, and preserving explicit
// :443 and raw non-canonical implicit-HTTP IPv6 spellings so plain-HTTP-capable
// references never fold into strict-HTTPS references.
func CanonicalizeOCIHostForTransport(raw string, insecure bool) string {
	stripped := StripOCIScheme(raw)
	host, _, _ := strings.Cut(stripped, "/")
	return canonicalizeOCIHostWithOptions(raw, defaultPortForOCIHost(host, insecure), !insecure)
}

// StripDefaultOCIPortForTransport lowercases the OCI registry host and strips
// the effective default port for insecure (:80 for plain HTTP, :443 for strict
// HTTPS hosts) and any trailing DNS root dot while preserving the input IPv6
// Flux plain-HTTP marker class (never compressing expanded IPv6 into "::1").
func StripDefaultOCIPortForTransport(raw string, insecure bool) string {
	stripped := StripOCIScheme(raw)
	host, _, _ := strings.Cut(stripped, "/")
	return canonicalizeOCIHostWithOptions(raw, defaultPortForOCIHost(host, insecure), true)
}

// OCIPrefixHasExplicitPort reports whether oldPrefix specifies an explicit
// ":port" on its registry authority segment.
func OCIPrefixHasExplicitPort(oldPrefix string) bool {
	clean := StripOCIScheme(oldPrefix)
	if clean == "" {
		return false
	}
	hostPort, _, _ := strings.Cut(clean, "/")
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.IndexByte(hostPort, ']')
		return closeIdx > 1 && len(hostPort) > closeIdx+2 && hostPort[closeIdx+1] == ':'
	}
	_, port, hasColon := strings.Cut(hostPort, ":")
	return hasColon && port != ""
}

// OCIPrefixRequiresExactCrossTransportPort reports whether oldPrefix requires
// a literal port match when evaluated across transports toward targetInsecure.
// Plain-HTTP redirects (targetInsecure=true) always require an exact match when
// oldPrefix names an explicit port. HTTPS redirects (targetInsecure=false) fold
// default :443 on strict-HTTPS hosts so HTTP callers cannot bypass a :443 policy
// rule into a broader portless HTTPS rule, while requiring exact matching for
// non-443 ports and implicit plain-HTTP hosts.
func OCIPrefixRequiresExactCrossTransportPort(oldPrefix string, targetInsecure bool) bool {
	clean := StripOCIScheme(oldPrefix)
	if clean == "" {
		return false
	}
	hostPort, _, _ := strings.Cut(clean, "/")
	port := ""
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx > 1 && len(hostPort) > closeIdx+2 && hostPort[closeIdx+1] == ':' {
			port = hostPort[closeIdx+2:]
		}
	} else if _, p, hasColon := strings.Cut(hostPort, ":"); hasColon {
		port = p
	}
	if port == "" {
		return false
	}
	if targetInsecure {
		return true
	}
	if defaultPortForOCIHost(hostPort, false) != "443" && !isStrictEligibleIPv6Host(hostPort) {
		return true
	}
	_, isDefault := normalizeCanonicalOCIPort(port, "443")
	return !isDefault
}

func lowercaseASCII(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if b.Cap() == 0 {
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			b.WriteByte(c + ('a' - 'A'))
		} else if b.Cap() > 0 {
			b.WriteByte(c)
		}
	}
	if b.Cap() == 0 {
		return s
	}
	return b.String()
}

// PreparedOCIRedirectTarget holds the precomputed normalized and transport-aware
// canonicalized host forms of an OCI reference so matching it against a table of
// redirect rules runs in O(|oldPrefix|) per entry with zero per-entry re-scanning
// or heap allocation on the target reference.
// +kubebuilder:object:generate=false
type PreparedOCIRedirectTarget struct {
	cleanRef                    string
	refAfterSlash               string
	refSlashSuffix              string
	refHasSlash                 bool
	insecure                    bool
	refImplicitPlainHTTP        bool
	canonRefDefaultPort         string
	canonRefNoDefaultPort       string
	canonRefStrictIPv6          string
	canonRefNoDefaultStrictIPv6 string
	exactPortOnly               bool
}

// PrepareOCIRedirectTarget precomputes host normalization and transport-aware
// canonicalization for ref once before matching multiple redirect prefixes.
func PrepareOCIRedirectTarget(ref string, insecure bool) PreparedOCIRedirectTarget {
	cleanRef := StripOCIScheme(ref)
	refHost, refAfterSlash, refHasSlash := strings.Cut(cleanRef, "/")
	refSlashSuffix := ""
	if refHasSlash {
		refSlashSuffix = cleanRef[len(refHost):]
	}
	defaultPort := "443"
	refImplicit := false
	if insecure {
		defaultPort = "80"
	} else {
		refImplicit = hasImplicitPlainHTTPInFluxHost(refHost)
	}
	canonNoDefault := canonicalOCIHostWithOptions(refHost, "", !insecure)
	canonDefault := canonNoDefault
	canonStrictIPv6 := ""
	canonNoDefaultStrictIPv6 := ""
	if insecure || !refImplicit {
		canonDefault = canonicalOCIHostWithOptions(refHost, defaultPort, !insecure)
	}
	if !insecure && !refImplicit {
		canonStrictIPv6 = canonicalOCIHostWithOptions(refHost, "443", false)
	}
	if !insecure && !hasFluxIPv6PlainHTTPMarker(lowercaseASCII(refHost)) {
		canonNoDefaultStrictIPv6 = canonicalOCIHostWithOptions(refHost, "", false)
	}
	return PreparedOCIRedirectTarget{
		cleanRef:                    cleanRef,
		refAfterSlash:               refAfterSlash,
		refSlashSuffix:              refSlashSuffix,
		refHasSlash:                 refHasSlash,
		insecure:                    insecure,
		refImplicitPlainHTTP:        refImplicit,
		canonRefDefaultPort:         canonDefault,
		canonRefNoDefaultPort:       canonNoDefault,
		canonRefStrictIPv6:          canonStrictIPv6,
		canonRefNoDefaultStrictIPv6: canonNoDefaultStrictIPv6,
	}
}

// PrepareOCIRedirectTargetExactPort precomputes host normalization for ref
// without eliding any default port (:80 or :443) while preserving IPv6
// transport-class isolation for targetInsecure.
func PrepareOCIRedirectTargetExactPort(ref string, targetInsecure bool) PreparedOCIRedirectTarget {
	cleanRef := StripOCIScheme(ref)
	refHost, refAfterSlash, refHasSlash := strings.Cut(cleanRef, "/")
	refSlashSuffix := ""
	if refHasSlash {
		refSlashSuffix = cleanRef[len(refHost):]
	}
	refImplicit := !targetInsecure && hasImplicitPlainHTTPInFluxHost(refHost)
	canonNoDefault := canonicalOCIHostWithOptions(refHost, "", !targetInsecure)
	canonStrictIPv6 := ""
	canonNoDefaultStrictIPv6 := ""
	if !targetInsecure && !refImplicit {
		canonStrictIPv6 = canonicalOCIHostWithOptions(refHost, "", false)
	}
	if !targetInsecure && !hasFluxIPv6PlainHTTPMarker(lowercaseASCII(refHost)) {
		canonNoDefaultStrictIPv6 = canonicalOCIHostWithOptions(refHost, "", false)
	}
	return PreparedOCIRedirectTarget{
		cleanRef:                    cleanRef,
		refAfterSlash:               refAfterSlash,
		refSlashSuffix:              refSlashSuffix,
		refHasSlash:                 refHasSlash,
		insecure:                    targetInsecure,
		refImplicitPlainHTTP:        refImplicit,
		canonRefDefaultPort:         canonNoDefault,
		canonRefNoDefaultPort:       canonNoDefault,
		canonRefStrictIPv6:          canonStrictIPv6,
		canonRefNoDefaultStrictIPv6: canonNoDefaultStrictIPv6,
		exactPortOnly:               true,
	}
}

func (t PreparedOCIRedirectTarget) matchesPrefixHost(normPrefixHost string) bool {
	if t.exactPortOnly {
		if t.insecure {
			return t.canonRefNoDefaultPort == canonicalOCIHostWithOptions(normPrefixHost, "", false)
		}
		if !t.refImplicitPlainHTTP && isStrictEligibleIPv6Host(normPrefixHost) {
			return t.canonRefStrictIPv6 == canonicalOCIHostWithOptions(normPrefixHost, "", false)
		}
		if t.canonRefNoDefaultStrictIPv6 != "" && isZoneLessIPv6LoopbackHost(normPrefixHost) {
			return t.canonRefNoDefaultStrictIPv6 == canonicalOCIHostWithOptions(normPrefixHost, "", false)
		}
		return t.canonRefNoDefaultPort == canonicalOCIHostWithOptions(normPrefixHost, "", true)
	}
	if t.insecure {
		return t.canonRefDefaultPort == canonicalOCIHostWithOptions(normPrefixHost, "80", false)
	}
	if !t.refImplicitPlainHTTP && isStrictEligibleIPv6Host(normPrefixHost) {
		return t.canonRefStrictIPv6 == canonicalOCIHostWithOptions(normPrefixHost, "443", false)
	}
	if t.canonRefNoDefaultStrictIPv6 != "" && isZoneLessIPv6LoopbackHost(normPrefixHost) {
		return t.canonRefNoDefaultStrictIPv6 == canonicalOCIHostWithOptions(normPrefixHost, "", false)
	}
	if t.refImplicitPlainHTTP || hasImplicitPlainHTTPInFluxHost(normPrefixHost) {
		return t.canonRefNoDefaultPort == canonicalOCIHostWithOptions(normPrefixHost, "", true)
	}
	return t.canonRefDefaultPort == canonicalOCIHostWithOptions(normPrefixHost, "443", true)
}

// MatchPrefix matches oldPrefix against the prepared target reference on OCI
// registry, repository, tag, or digest segment boundaries.
func (t PreparedOCIRedirectTarget) MatchPrefix(oldPrefix string) (matched bool, suffix string) {
	cleanPrefix := StripOCIScheme(oldPrefix)
	if cleanPrefix == "" {
		return true, t.cleanRef
	}
	prefixHost, afterSlash, hasSlash := strings.Cut(cleanPrefix, "/")
	lowerPrefixHost := lowercaseASCII(prefixHost)
	normPrefixHost := normalizeEmittedOCIHost(prefixHost)
	hostMatched := t.matchesPrefixHost(normPrefixHost)
	if !hostMatched && !t.insecure && hasFluxIPv6PlainHTTPMarker(lowerPrefixHost) {
		hostMatched = t.matchesPrefixHost(lowerPrefixHost)
	}
	if !hostMatched {
		return false, ""
	}
	if hasSlash {
		if !t.refHasSlash || !strings.HasPrefix(t.refAfterSlash, afterSlash) {
			return false, ""
		}
		suffix = t.refAfterSlash[len(afterSlash):]
	} else {
		if !t.refHasSlash {
			return true, ""
		}
		suffix = t.refSlashSuffix
	}
	return matchOCIRedirectSuffix(cleanPrefix, afterSlash, suffix, hasSlash)
}

func matchOCIRedirectSuffix(cleanPrefix, afterSlash, suffix string, hasSlash bool) (bool, string) {
	if suffix == "" {
		return true, ""
	}
	if strings.HasSuffix(cleanPrefix, "/") {
		if strings.ContainsAny(afterSlash, ":@") {
			return false, ""
		}
		return true, suffix
	}
	if strings.HasSuffix(cleanPrefix, ":") {
		if !hasSlash || strings.ContainsAny(afterSlash[:len(afterSlash)-1], ":@") {
			return false, ""
		}
		return true, suffix
	}
	if strings.HasSuffix(cleanPrefix, "@") {
		if !hasSlash || strings.Contains(afterSlash[:len(afterSlash)-1], "@") {
			return false, ""
		}
		return true, suffix
	}
	next := suffix[0]
	if hasSlash && strings.Contains(afterSlash, "@") {
		return false, ""
	}
	if hasSlash && strings.Contains(afterSlash, ":") {
		if next == '@' {
			return true, suffix
		}
		return false, ""
	}
	if next == '/' || (hasSlash && (next == ':' || next == '@')) {
		return true, suffix
	}
	return false, ""
}

// MatchOCIRedirectPrefix matches oldPrefix against ref on OCI registry,
// repository, tag, or digest segment boundaries using HTTPS default port (:443)
// canonicalization. When matched, suffix is the unconsumed remainder of the
// scheme-stripped ref.
func MatchOCIRedirectPrefix(ref, oldPrefix string) (matched bool, suffix string) {
	return MatchOCIRedirectPrefixForTransport(ref, oldPrefix, false)
}

// MatchOCIRedirectPrefixForTransport matches oldPrefix against ref on OCI registry,
// repository, tag, or digest segment boundaries, canonicalizing the registry host
// for the effective transport (default port :80 when insecure, :443 otherwise).
func MatchOCIRedirectPrefixForTransport(ref, oldPrefix string, insecure bool) (matched bool, suffix string) {
	return PrepareOCIRedirectTarget(ref, insecure).MatchPrefix(oldPrefix)
}

func hasLeadingOCIRedirectDelimiter(s string) bool {
	return len(s) > 0 && (s[0] == '/' || s[0] == ':' || s[0] == '@')
}

// ApplyOCIRedirectPrefix joins a scheme-stripped newPrefix and the suffix returned
// by MatchOCIRedirectPrefix or MatchOCIRedirectPrefixForTransport while normalizing
// slash boundaries and asserting that the rewritten registry authority stays equal
// to newPrefix's registry host.
func ApplyOCIRedirectPrefix(oldPrefix, newPrefix, suffix string) (string, error) {
	cleanOld := StripOCIScheme(oldPrefix)
	cleanNew := StripOCIScheme(newPrefix)
	if cleanNew == "" {
		return "", fmt.Errorf("redirect newPrefix must not be empty")
	}
	newHost, _, _ := strings.Cut(cleanNew, "/")
	if newHost == "" {
		return "", fmt.Errorf("redirect newPrefix %q must include a registry host", newPrefix)
	}
	oldEndsWithDelim := cleanOld == "" ||
		strings.HasSuffix(cleanOld, "/") ||
		strings.HasSuffix(cleanOld, ":") ||
		strings.HasSuffix(cleanOld, "@")
	var joined string
	switch {
	case suffix == "":
		joined = cleanNew
	case oldEndsWithDelim && hasLeadingOCIRedirectDelimiter(suffix):
		return "", fmt.Errorf("redirected OCI reference contains an empty path or selector segment")
	case strings.HasPrefix(suffix, "/"):
		if strings.HasSuffix(cleanNew, "/") {
			joined = strings.TrimSuffix(cleanNew, "/") + suffix
		} else {
			joined = cleanNew + suffix
		}
	case strings.HasPrefix(suffix, ":") || strings.HasPrefix(suffix, "@"):
		joined = cleanNew + suffix
	case cleanOld == "" || strings.HasSuffix(cleanOld, "/"):
		if strings.HasSuffix(cleanNew, "/") {
			joined = cleanNew + suffix
		} else {
			joined = cleanNew + "/" + suffix
		}
	default:
		joined = cleanNew + suffix
	}
	out := LowercaseOCIHost(joined)
	outHost, _, _ := strings.Cut(out, "/")
	expectedHost := normalizeEmittedOCIHost(newHost)
	if outHost != expectedHost {
		return "", fmt.Errorf("redirected OCI reference changed registry host from %q to %q", expectedHost, outHost)
	}
	return out, nil
}

// MatchAllowedPackageSource reports whether repository (without "oci://") is
// permitted by allowed over HTTPS. An empty allowlist denies all repositories (fail-closed).
// Entries ending with "/" match by prefix, and all other entries require an
// exact match after canonicalizing the registry host.
func MatchAllowedPackageSource(repository string, allowed []string) bool {
	return MatchAllowedPackageSourceForTransport(repository, false, allowed)
}

// MatchAllowedPackageSourceForTransport reports whether repository (without "oci://")
// is permitted by allowed for the effective transport (insecure=true for plain HTTP
// where default port is 80, insecure=false for HTTPS where default port is 443).
func MatchAllowedPackageSourceForTransport(repository string, insecure bool, allowed []string) bool {
	if len(allowed) == 0 {
		return false
	}
	if _, err := NormalizePackageSource(repository); err != nil {
		return false
	}
	repoHost, _, _ := strings.Cut(StripOCIScheme(repository), "/")
	repoImplicit := !insecure && HasImplicitPlainHTTPInFlux(repository)
	canonRepo := CanonicalizeOCIHostForTransport(repository, insecure)
	canonRepoStrict := ""
	canonRepoNoDefaultStrict := ""
	if !insecure && !repoImplicit {
		canonRepoStrict = canonicalizeOCIHostWithOptions(repository, "443", false)
	}
	if !insecure && !hasFluxIPv6PlainHTTPMarker(lowercaseASCII(repoHost)) {
		canonRepoNoDefaultStrict = canonicalizeOCIHostWithOptions(repository, "", false)
	}
	for _, entry := range allowed {
		normEntry, err := NormalizePackageSource(entry)
		if err != nil {
			continue
		}
		entryHost, _, _ := strings.Cut(normEntry, "/")
		targetRepo := canonRepo
		canonEntry := CanonicalizeOCIHostForTransport(normEntry, insecure)
		if !insecure && !repoImplicit && isStrictEligibleIPv6Host(entryHost) {
			targetRepo = canonRepoStrict
			canonEntry = canonicalizeOCIHostWithOptions(normEntry, "443", false)
		} else if canonRepoNoDefaultStrict != "" && isZoneLessIPv6LoopbackHost(entryHost) {
			targetRepo = canonRepoNoDefaultStrict
			canonEntry = canonicalizeOCIHostWithOptions(normEntry, "", false)
		}
		if matchAllowedCanonicalEntry(targetRepo, canonEntry) {
			return true
		}
		if !insecure {
			rawEntryStripped := StripOCIScheme(entry)
			rawEntryHost, _, _ := strings.Cut(rawEntryStripped, "/")
			if hasFluxIPv6PlainHTTPMarker(lowercaseASCII(rawEntryHost)) {
				canonRawEntry := CanonicalizeOCIHostForTransport(rawEntryStripped, false)
				if matchAllowedCanonicalEntry(canonRepo, canonRawEntry) {
					return true
				}
			}
		}
	}
	return false
}

func matchAllowedCanonicalEntry(targetRepo, canonEntry string) bool {
	if strings.HasSuffix(canonEntry, "/") {
		return strings.HasPrefix(targetRepo, canonEntry)
	}
	return targetRepo == canonEntry
}
