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

package misc

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateBoundedRegexScopedFoldCaseFlags(t *testing.T) {
	// Scoped (?i:...) must not leak fold-case onto subsequent non-folded ranges.
	allowed := []string{
		`(?i:api)[一-龥]`,
		`(?i)a(?-i)[一-龥]`,
		`(?i:a(?-i:[一-龥]))`,
		`((?i)a)[一-龥]`,
		`[(?i)][一-龥]`,
		`\Q(?i)\E[一-龥]`,
		`(?i-i)[一-龥]`,
	}
	for _, pat := range allowed {
		if _, err := ValidateBoundedRegexMetrics("test", pat, DefaultMaxRegexPatternLen, DefaultMaxRegexProgInst); err != nil {
			t.Errorf("ValidateBoundedRegexMetrics(%q) unexpectedly failed: %v", pat, err)
		}
	}

	// Active fold-case ranges exceeding DefaultMaxRegexFoldedClassRunes must remain rejected.
	rejected := []string{
		`(?i)[一-龥]`,
		`(?i:[一-龥])`,
		`(?i:a(?-i:b)[一-龥])`,
		`(?i)(a(?-i)b)[一-龥]`,
		`(?im)[一-龥]`,
	}
	for _, pat := range rejected {
		if _, err := ValidateBoundedRegexMetrics("test", pat, DefaultMaxRegexPatternLen, DefaultMaxRegexProgInst); !errors.Is(err, ErrRegexLimit) {
			t.Errorf("ValidateBoundedRegexMetrics(%q) = %v, want ErrRegexLimit", pat, err)
		}
	}
}

func TestValidateSafePathSegmentUnified(t *testing.T) {
	for _, ok := range []string{"demo", "app-1", "1.0.0", "1.2.3-rc.1+build.4", "a_b"} {
		if err := ValidateSafePathSegment(ok); err != nil {
			t.Errorf("ValidateSafePathSegment(%q) failed: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", ".", "..", ".hidden", "-demo", "a..b", "a/b", `a\b`, "a:b", "a b", "a\nb",
		"nonascii-\u00e9", strings.Repeat("a", MaxSafePathSegmentLen+1),
	} {
		if err := ValidateSafePathSegment(bad); err == nil {
			t.Errorf("ValidateSafePathSegment(%q) unexpectedly succeeded", bad)
		}
	}

	outDir := t.TempDir()
	for _, bad := range []string{"other/sub", ".git", "-rf", "pkg\x1b]2;x\x07"} {
		if _, _, err := PrepareOutput(outDir, bad); err == nil || !strings.Contains(err.Error(), "trusted parent") {
			t.Errorf("PrepareOutput(%q) = %v, want trusted parent error", bad, err)
		}
	}
	dir, _, err := PrepareOutput(outDir, "demo")
	if err != nil {
		t.Fatalf("PrepareOutput(demo) failed: %v", err)
	}
	_ = dir.Root.Close()

	// Valid Kubernetes Release/Package names up to 253 bytes are allowed as output directories,
	// while names exceeding 253 bytes are rejected.
	longValid := strings.Repeat("a", 200)
	longDir, _, err := PrepareOutput(outDir, longValid)
	if err != nil {
		t.Fatalf("PrepareOutput(200-char valid name) failed: %v", err)
	}
	_ = longDir.Root.Close()
	if _, _, err := PrepareOutput(outDir, strings.Repeat("a", MaxSafeOutputDirNameLen+1)); err == nil ||
		!strings.Contains(err.Error(), "trusted parent") {
		t.Fatalf("PrepareOutput(254-char name) = %v, want trusted parent error", err)
	}
}

func TestAnalyzeRegexRestartRiskClasses(t *testing.T) {
	for _, risky := range []string{
		`x(?:..)+?y`,
		`x(?:aa)+?y`,
		`x((..))+?y`,
		`x(?:..){1,}?y`,
		`x(?:..)*?y`,
		`(?:x.+?y)+`,
		`(?:x.+?y){1,2}`,
	} {
		m, err := ValidateBoundedRegexMetrics("test", risky, DefaultMaxRegexPatternLen, DefaultMaxRegexProgInst)
		if err != nil {
			t.Fatalf("ValidateBoundedRegexMetrics(%q) failed: %v", risky, err)
		}
		if !m.HasUnboundedRestartRisk || !m.HasBranchOrOptional {
			t.Errorf("ValidateBoundedRegexMetrics(%q) = %+v, want HasUnboundedRestartRisk && HasBranchOrOptional", risky, m)
		}
	}

	for _, simple := range []string{
		` `,
		`\s+`,
		`[0-9]+`,
		`([a-z]+)`,
		`(\w+) *= *(\w+)`,
		`\s*,\s*`,
		`(?s)^.*$`,
		`^[0-9a-f]{128}$`,
	} {
		m, err := ValidateBoundedRegexMetrics("test", simple, DefaultMaxRegexPatternLen, DefaultMaxRegexProgInst)
		if err != nil {
			t.Fatalf("ValidateBoundedRegexMetrics(%q) failed: %v", simple, err)
		}
		if m.HasUnboundedRestartRisk {
			t.Errorf("ValidateBoundedRegexMetrics(%q) unexpectedly flagged HasUnboundedRestartRisk: %+v", simple, m)
		}
	}
}

func TestValidateBoundedRegexMetricsIgnoresQuotedLiteralUnicodeEscapes(t *testing.T) {
	quoted := `\Q` + strings.Repeat(`\p{L}`, 20) + `\E^[a-z]+$`
	if _, err := ValidateBoundedRegexMetrics("test", quoted, DefaultMaxRegexPatternLen, DefaultMaxRegexProgInst); err != nil {
		t.Fatalf("quoted literal \\p{L} inside \\Q...\\E was falsely rejected: %v", err)
	}
	unquoted := `\Q\p{L}\E` + strings.Repeat(`\p{L}`, 17)
	if _, err := ValidateBoundedRegexMetrics("test", unquoted, DefaultMaxRegexPatternLen, DefaultMaxRegexProgInst); !errors.Is(err, ErrRegexLimit) ||
		!strings.Contains(err.Error(), "Unicode property classes") {
		t.Fatalf("expected unquoted Unicode classes after \\E to be rejected, got %v", err)
	}
}
