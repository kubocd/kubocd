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

package tmpl

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// kmpThreshold stays at or below Go's internal/bytealg.MaxLen (31 on non-AVX2
// amd64, 32 on arm64) so needles that would trigger stdlib Rabin-Karp (vulnerable
// to deterministic Thue-Morse hash collisions) always use worst-case O(N+M) KMP.
const (
	kmpThreshold         = 31
	searchDeadlineStride = 65536
)

func buildKMP(needle string) []int32 {
	lps := make([]int32, len(needle))
	j := int32(0)
	for i := 1; i < len(needle); i++ {
		for j > 0 && needle[i] != needle[j] {
			j = lps[j-1]
		}
		if needle[i] == needle[j] {
			j++
			lps[i] = j
		}
	}
	return lps
}

func linearContains(s, substr string, pkg *PackageState) (bool, error) {
	if len(substr) == 0 {
		return true, nil
	}
	if len(substr) > len(s) {
		return false, nil
	}
	if len(substr) <= kmpThreshold {
		return strings.Contains(s, substr), nil
	}
	if err := pkg.checkDeadline(); err != nil {
		return false, err
	}
	lps := buildKMP(substr)
	j := int32(0)
	for i := 0; i < len(s); i++ {
		if pkg != nil && i&(searchDeadlineStride-1) == 0 {
			if err := pkg.checkDeadline(); err != nil {
				return false, err
			}
		}
		for j > 0 && s[i] != substr[j] {
			j = lps[j-1]
		}
		if s[i] == substr[j] {
			j++
			if int(j) == len(substr) {
				return true, nil
			}
		}
	}
	return false, nil
}

// linearFindMatches returns non-overlapping byte start offsets of sep in s in
// guaranteed O(len(s)+len(sep)) time. If maxMatches > 0, scanning stops once
// maxMatches offsets have been collected (and capped reports whether scanning
// stopped early at maxMatches).
func linearFindMatches(s, sep string, maxMatches int, pkg *PackageState) (offsets []int, capped bool, err error) {
	if len(sep) == 0 || len(sep) > len(s) {
		return nil, false, nil
	}
	if len(sep) <= kmpThreshold {
		pos := 0
		for pos <= len(s)-len(sep) {
			if pkg != nil && len(offsets)&0xff == 0 {
				if err := pkg.checkDeadline(); err != nil {
					return nil, false, err
				}
			}
			idx := strings.Index(s[pos:], sep)
			if idx < 0 {
				break
			}
			offsets = append(offsets, pos+idx)
			if maxMatches > 0 && len(offsets) >= maxMatches {
				return offsets, true, nil
			}
			pos += idx + len(sep)
		}
		return offsets, false, nil
	}
	if err := pkg.checkDeadline(); err != nil {
		return nil, false, err
	}
	lps := buildKMP(sep)
	j := int32(0)
	for i := 0; i < len(s); i++ {
		if pkg != nil && i&(searchDeadlineStride-1) == 0 {
			if err := pkg.checkDeadline(); err != nil {
				return nil, false, err
			}
		}
		for j > 0 && s[i] != sep[j] {
			j = lps[j-1]
		}
		if s[i] == sep[j] {
			j++
			if int(j) == len(sep) {
				offsets = append(offsets, i-len(sep)+1)
				if maxMatches > 0 && len(offsets) >= maxMatches {
					return offsets, true, nil
				}
				j = 0 // non-overlapping matches, matching strings.Replace/Split
			}
		}
	}
	return offsets, false, nil
}

func kmpCount(s, sep string, lps []int32, pkg *PackageState) (int, error) {
	if err := pkg.checkDeadline(); err != nil {
		return 0, err
	}
	count := 0
	j := int32(0)
	for i := 0; i < len(s); i++ {
		if pkg != nil && i&(searchDeadlineStride-1) == 0 {
			if err := pkg.checkDeadline(); err != nil {
				return 0, err
			}
		}
		for j > 0 && s[i] != sep[j] {
			j = lps[j-1]
		}
		if s[i] == sep[j] {
			j++
			if int(j) == len(sep) {
				count++
				j = 0
			}
		}
	}
	return count, nil
}

func kmpReplace(s, sep, replacement string, lps []int32, outLen int, pkg *PackageState) (string, error) {
	var b strings.Builder
	b.Grow(outLen)
	prev := 0
	j := int32(0)
	for i := 0; i < len(s); i++ {
		if pkg != nil && i&(searchDeadlineStride-1) == 0 {
			if err := pkg.checkDeadline(); err != nil {
				return "", err
			}
		}
		for j > 0 && s[i] != sep[j] {
			j = lps[j-1]
		}
		if s[i] == sep[j] {
			j++
			if int(j) == len(sep) {
				start := i - len(sep) + 1
				b.WriteString(s[prev:start])
				b.WriteString(replacement)
				prev = i + 1
				j = 0
			}
		}
	}
	b.WriteString(s[prev:])
	return b.String(), nil
}

func linearReplaceAll(old, replacement, source string, limit int, rel *ReleaseState, pkg *PackageState) (string, error) {
	if err := rel.chargeScan("replace", len(source)+len(old)); err != nil {
		return "", err
	}
	if err := pkg.chargeTicks(max(1, (len(source)+len(old))/4096)); err != nil {
		return "", err
	}
	if old == "" {
		if len(source) > limit {
			return "", textResultLimitFor("replace", limit)
		}
		count := utf8.RuneCountInString(source) + 1
		if count > 0 && len(replacement) > (limit-len(source))/count {
			return "", textResultLimitFor("replace", limit)
		}
		outLen := len(source) + count*len(replacement)
		if err := rel.chargeAlloc("replace", outLen); err != nil {
			return "", err
		}
		if err := pkg.chargeRetained("replace", outLen); err != nil {
			return "", err
		}
		return strings.ReplaceAll(source, "", replacement), nil
	}
	var (
		count int
		lps   []int32
		err   error
	)
	if len(old) <= kmpThreshold {
		if err := pkg.checkDeadline(); err != nil {
			return "", err
		}
		count = strings.Count(source, old)
	} else {
		lps = buildKMP(old)
		count, err = kmpCount(source, old, lps, pkg)
		if err != nil {
			return "", err
		}
	}
	remainingSource := len(source) - count*len(old)
	if remainingSource > limit || count > 0 && len(replacement) > (limit-remainingSource)/count {
		return "", textResultLimitFor("replace", limit)
	}
	outLen := remainingSource + count*len(replacement)
	if err := rel.chargeAlloc("replace", outLen); err != nil {
		return "", err
	}
	if err := pkg.chargeRetained("replace", outLen); err != nil {
		return "", err
	}
	if count == 0 {
		return source, nil
	}
	if len(old) <= kmpThreshold {
		return strings.ReplaceAll(source, old, replacement), nil
	}
	return kmpReplace(source, old, replacement, lps, outLen, pkg)
}

func linearSplit(name, sep, orig string, n int, pkg *PackageState) ([]string, error) {
	if err := pkg.chargeTicks(max(1, (len(orig)+len(sep))/4096)); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if sep == "" {
		return linearSplitEmptySep(name, orig, n)
	}
	if n == 1 {
		return []string{orig}, nil
	}
	maxMatches := maxContainerEntries
	if n > 0 && n-1 < maxMatches {
		maxMatches = n - 1
	}
	offsets, capped, err := linearFindMatches(orig, sep, maxMatches, pkg)
	if err != nil {
		return nil, err
	}
	if capped && (n < 0 || n > maxContainerEntries) {
		return nil, &limitError{msg: fmt.Sprintf("%s: exceeds the maximum of %d items", name, maxContainerEntries)}
	}
	parts := make([]string, 0, len(offsets)+1)
	prev := 0
	for _, start := range offsets {
		parts = append(parts, orig[prev:start])
		prev = start + len(sep)
	}
	parts = append(parts, orig[prev:])
	return parts, nil
}

func linearSplitEmptySep(name, orig string, n int) ([]string, error) {
	count := utf8.RuneCountInString(orig)
	if n > 0 && count > n {
		count = n
	}
	if count > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("%s: exceeds the maximum of %d items", name, maxContainerEntries)}
	}
	return strings.SplitN(orig, "", n), nil
}

func splitPartsToMap(parts []string) map[string]string {
	res := make(map[string]string, len(parts))
	for i, v := range parts {
		res["_"+strconv.Itoa(i)] = v
	}
	return res
}
