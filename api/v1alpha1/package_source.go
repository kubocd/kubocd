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
	lowerHost := strings.ToLower(host)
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

// MatchAllowedPackageSource reports whether repository (without "oci://") is
// permitted by allowed. An empty allowlist denies all repositories (fail-closed).
// Entries ending with "/" match by prefix, and all other entries require an
// exact match after lowercasing the registry host.
func MatchAllowedPackageSource(repository string, allowed []string) bool {
	if len(allowed) == 0 {
		return false
	}
	normRepo, err := NormalizePackageSource(repository)
	if err != nil {
		return false
	}
	for _, entry := range allowed {
		normEntry, err := NormalizePackageSource(entry)
		if err != nil {
			continue
		}
		if strings.HasSuffix(normEntry, "/") {
			if strings.HasPrefix(normRepo, normEntry) {
				return true
			}
		} else if normRepo == normEntry {
			return true
		}
	}
	return false
}
