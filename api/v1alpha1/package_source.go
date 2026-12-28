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
// with its registry host lowercased.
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
	lowerHost := lowercaseASCII(host)
	if !hasSlash {
		return lowerHost, nil
	}
	return lowerHost + "/" + rest, nil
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

func normalizeCanonicalOCIPort(port string) (string, bool) {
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
	if trimmed == "443" {
		return "", true
	}
	return trimmed, false
}

// canonicalOCIHost lowercases the ASCII registry host, canonicalizes bracketed IPv6
// literals, strips an explicit default HTTPS port (:443 or leading-zero :0443), and
// strips a single trailing DNS root dot on non-IPv4 hostnames so host aliases like
// "GHCR.IO:443", "ghcr.io.", and "[2001:0db8::1]" match their canonical form.
func canonicalOCIHost(hostPort string) string {
	h := lowercaseASCII(hostPort)
	if strings.HasPrefix(h, "[") {
		closeIdx := strings.IndexByte(h, ']')
		if closeIdx <= 1 {
			return h
		}
		host := h[:closeIdx+1]
		if addr, err := netip.ParseAddr(h[1:closeIdx]); err == nil && addr.Is6() && addr.Zone() == "" {
			host = "[" + addr.String() + "]"
		}
		rem := h[closeIdx+1:]
		if !strings.HasPrefix(rem, ":") {
			return host + rem
		}
		port, isDefault := normalizeCanonicalOCIPort(rem[1:])
		if isDefault {
			return host
		}
		return host + ":" + port
	}
	host, port, hasColon := strings.Cut(h, ":")
	if hasColon && host != "" {
		var isDefault bool
		port, isDefault = normalizeCanonicalOCIPort(port)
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

// LowercaseOCIHost returns raw (after stripping any leading "oci://") with its
// registry host ASCII-lowercased while preserving explicit ports, path, tag, and
// digest case for emitted OCIRepository URLs.
func LowercaseOCIHost(raw string) string {
	stripped := StripOCIScheme(raw)
	host, rest, hasSlash := strings.Cut(stripped, "/")
	lowerHost := lowercaseASCII(host)
	if !hasSlash {
		return lowerHost
	}
	return lowerHost + "/" + rest
}

// CanonicalizeOCIHost returns raw (after stripping any leading "oci://") with its
// registry host canonicalized for policy comparisons (ASCII lowercased, IPv6
// canonicalized, default :443 and trailing DNS dot stripped) while preserving
// path, tag, and digest case.
func CanonicalizeOCIHost(raw string) string {
	stripped := StripOCIScheme(raw)
	host, rest, hasSlash := strings.Cut(stripped, "/")
	canonHost := canonicalOCIHost(host)
	if !hasSlash {
		return canonHost
	}
	return canonHost + "/" + rest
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

// MatchOCIRedirectPrefix matches oldPrefix against ref on OCI registry,
// repository, tag, or digest segment boundaries, comparing the registry host
// ASCII case-insensitively and stripping any leading "oci://" scheme. When matched,
// suffix is the unconsumed remainder of the scheme-stripped ref.
func MatchOCIRedirectPrefix(ref, oldPrefix string) (matched bool, suffix string) {
	cleanRef := StripOCIScheme(ref)
	cleanPrefix := StripOCIScheme(oldPrefix)
	if cleanPrefix == "" {
		return true, cleanRef
	}
	prefixHost, afterSlash, hasSlash := strings.Cut(cleanPrefix, "/")
	refHost, refAfterSlash, refHasSlash := strings.Cut(cleanRef, "/")
	if canonicalOCIHost(refHost) != canonicalOCIHost(prefixHost) {
		return false, ""
	}
	if hasSlash {
		if !refHasSlash || !strings.HasPrefix(refAfterSlash, afterSlash) {
			return false, ""
		}
		suffix = refAfterSlash[len(afterSlash):]
	} else {
		if !refHasSlash {
			return true, ""
		}
		suffix = "/" + refAfterSlash
	}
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

// MatchAllowedPackageSource reports whether repository (without "oci://") is
// permitted by allowed. An empty allowlist denies all repositories (fail-closed).
// Entries ending with "/" match by prefix, and all other entries require an
// exact match after canonicalizing the registry host.
func MatchAllowedPackageSource(repository string, allowed []string) bool {
	if len(allowed) == 0 {
		return false
	}
	normRepo, err := NormalizePackageSource(repository)
	if err != nil {
		return false
	}
	canonRepo := CanonicalizeOCIHost(normRepo)
	for _, entry := range allowed {
		normEntry, err := NormalizePackageSource(entry)
		if err != nil {
			continue
		}
		canonEntry := CanonicalizeOCIHost(normEntry)
		if strings.HasSuffix(canonEntry, "/") {
			if strings.HasPrefix(canonRepo, canonEntry) {
				return true
			}
		} else if canonRepo == canonEntry {
			return true
		}
	}
	return false
}
