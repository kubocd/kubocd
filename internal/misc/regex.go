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
	"fmt"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultMaxRegexPatternLen caps regular expression source length in bytes.
	DefaultMaxRegexPatternLen = 4096
	// DefaultMaxRegexProgInst caps compiled NFA program instructions after repetition expansion.
	DefaultMaxRegexProgInst = 600
	// DefaultMaxRegexUnicodeClasses caps unescaped \p/\P Unicode property escapes per pattern
	// to prevent regexp/syntax parseClass range-table amplification.
	DefaultMaxRegexUnicodeClasses = 16
	// DefaultMaxRegexFoldedClassRunes caps cumulative character-class range span under (?i)
	// to prevent regexp/syntax appendFoldedRange SimpleFold CPU amplification.
	DefaultMaxRegexFoldedClassRunes = 2048
)

// ErrRegexLimit indicates that a regular expression exceeded source length or instruction bounds.
var ErrRegexLimit = errors.New("regular expression exceeds complexity limit")

// EstimateRegexSyntaxInst bounds the compiled program size of an unsimplified
// regexp/syntax AST before Simplify() expands bounded repetitions such as a{0,1000}.
func EstimateRegexSyntaxInst(re *syntax.Regexp, limit int) int {
	if re == nil || limit <= 0 {
		return limit + 1
	}
	switch re.Op {
	case syntax.OpRepeat:
		child := EstimateRegexSyntaxInst(re.Sub[0], limit)
		if child > limit {
			return limit + 1
		}
		count := re.Max
		if count < 0 {
			count = re.Min + 1
		}
		if count < re.Min {
			count = re.Min
		}
		if count == 0 {
			return 1
		}
		perCopy := child + 1
		if count > limit/perCopy {
			return limit + 1
		}
		return count * perCopy
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpCapture:
		return 2 + EstimateRegexSyntaxInst(re.Sub[0], limit)
	case syntax.OpConcat, syntax.OpAlternate:
		total := 1
		for _, sub := range re.Sub {
			c := EstimateRegexSyntaxInst(sub, limit-total)
			if c > limit-total {
				return limit + 1
			}
			total += c + 1
		}
		return total
	case syntax.OpLiteral:
		return max(len(re.Rune), 1)
	default:
		return 1
	}
}

func countUnicodePropertyClasses(pattern string) int {
	count := 0
	for i := 0; i+1 < len(pattern); i++ {
		if pattern[i] != '\\' {
			continue
		}
		if pattern[i+1] == 'p' || pattern[i+1] == 'P' {
			count++
		}
		i++ // skip the escaped byte so \\p does not count as \p
	}
	return count
}

var posixClassNames = map[string]bool{
	"alnum": true, "alpha": true, "ascii": true, "blank": true,
	"cntrl": true, "digit": true, "graph": true, "lower": true,
	"print": true, "punct": true, "space": true, "upper": true,
	"word": true, "xdigit": true,
}

func matchPOSIXClass(s string) int {
	if !strings.HasPrefix(s, "[:") {
		return 0
	}
	j := 2
	if j < len(s) && s[j] == '^' {
		j++
	}
	nameStart := j
	for j < len(s) && s[j] >= 'a' && s[j] <= 'z' && j-nameStart <= 8 {
		j++
	}
	if !posixClassNames[s[nameStart:j]] {
		return 0
	}
	if j+2 <= len(s) && s[j] == ':' && s[j+1] == ']' {
		return j + 2
	}
	return 0
}

// hasInlineFoldCase reports a conservative superset of patterns that enable
// inline case-folding (?i). Scanning without context skipping prevents any
// character-class or quoting parser differential from hiding an active (?i).
func hasInlineFoldCase(pattern string) bool {
	for i := 0; i+2 < len(pattern); i++ {
		if pattern[i] != '(' || pattern[i+1] != '?' {
			continue
		}
		negated := false
		for j := i + 2; j < len(pattern); j++ {
			switch pattern[j] {
			case 'i':
				if !negated {
					return true
				}
			case 'm', 's', 'U':
			case '-':
				negated = true
			default:
				j = len(pattern)
			}
		}
	}
	return false
}

func parseRegexClassAtom(pattern string, i int) (rune, int, bool) {
	if i >= len(pattern) {
		return 0, i, false
	}
	if pattern[i] != '\\' {
		r, sz := utf8.DecodeRuneInString(pattern[i:])
		return r, i + sz, true
	}
	if i+1 >= len(pattern) {
		return 0, len(pattern), false
	}
	switch pattern[i+1] {
	case 'd', 'D', 's', 'S', 'w', 'W':
		return 0, i + 2, false
	case 'p', 'P':
		if i+2 < len(pattern) && pattern[i+2] == '{' {
			if end := strings.IndexByte(pattern[i+3:], '}'); end >= 0 {
				return 0, i + 3 + end + 1, false
			}
		}
		if i+2 < len(pattern) {
			return 0, i + 3, false
		}
		return 0, i + 2, false
	case 'a':
		return '\a', i + 2, true
	case 'f':
		return '\f', i + 2, true
	case 'n':
		return '\n', i + 2, true
	case 'r':
		return '\r', i + 2, true
	case 't':
		return '\t', i + 2, true
	case 'v':
		return '\v', i + 2, true
	case 'x':
		if i+2 < len(pattern) && pattern[i+2] == '{' {
			if end := strings.IndexByte(pattern[i+3:], '}'); end >= 0 {
				hexStr := strings.TrimLeft(pattern[i+3:i+3+end], "0")
				if hexStr == "" {
					return 0, i + 3 + end + 1, true
				}
				if v, err := strconv.ParseUint(hexStr, 16, 32); err == nil && v <= utf8.MaxRune {
					return rune(v), i + 3 + end + 1, true
				}
			}
			return 0, i + 2, false
		}
		if i+4 <= len(pattern) {
			if v, err := strconv.ParseUint(pattern[i+2:i+4], 16, 32); err == nil {
				return rune(v), i + 4, true
			}
		}
		return 0, i + 2, false
	case '0', '1', '2', '3', '4', '5', '6', '7':
		val := rune(0)
		j := i + 1
		for n := 0; n < 3 && j < len(pattern) && pattern[j] >= '0' && pattern[j] <= '7'; n, j = n+1, j+1 {
			val = val*8 + rune(pattern[j]-'0')
		}
		return val, j, true
	default:
		r, sz := utf8.DecodeRuneInString(pattern[i+1:])
		return r, i + 1 + sz, true
	}
}

func checkBoundedFoldedClassRanges(name, pattern string, maxRunes int) error {
	if !hasInlineFoldCase(pattern) {
		return nil
	}
	total := 0
	for i := 0; i < len(pattern); {
		if pattern[i] == '\\' {
			if i+1 < len(pattern) && pattern[i+1] == 'Q' {
				end := strings.Index(pattern[i+2:], `\E`)
				if end < 0 {
					return nil
				}
				i += 2 + end + 2
				continue
			}
			i += 2
			continue
		}
		if pattern[i] != '[' {
			i++
			continue
		}
		i++
		if i < len(pattern) && pattern[i] == '^' {
			i++
		}
		first := true
		for i < len(pattern) {
			if !first && pattern[i] == ']' {
				i++
				break
			}
			first = false
			if n := matchPOSIXClass(pattern[i:]); n > 0 {
				i += n
				continue
			}
			lo, nextIdx, ok := parseRegexClassAtom(pattern, i)
			i = nextIdx
			if ok && i+1 < len(pattern) && pattern[i] == '-' && pattern[i+1] != ']' {
				hi, afterHi, hiOK := parseRegexClassAtom(pattern, i+1)
				if hiOK {
					i = afterHi
					if hi >= lo && hi >= 0x0041 {
						span := int(hi-lo) + 1
						if span > maxRunes-total {
							return fmt.Errorf("%w: %s: case-folded character class range exceeds the maximum of %d runes", ErrRegexLimit, name, maxRunes)
						}
						total += span
					}
				} else {
					i++
				}
			}
		}
	}
	return nil
}

// ValidateBoundedRegex parses and validates pattern with regexp/syntax,
// enforcing source length, Unicode property class count, case-folded range
// span, and compiled NFA instruction caps and returning the compiled
// instruction count.
func ValidateBoundedRegex(name, pattern string, maxLen, maxInst int) (int, error) {
	if len(pattern) > maxLen {
		return 0, fmt.Errorf("%w: %s: pattern exceeds the maximum length of %d bytes", ErrRegexLimit, name, maxLen)
	}
	if countUnicodePropertyClasses(pattern) > DefaultMaxRegexUnicodeClasses {
		return 0, fmt.Errorf("%w: %s: pattern exceeds the maximum of %d Unicode property classes", ErrRegexLimit, name, DefaultMaxRegexUnicodeClasses)
	}
	if err := checkBoundedFoldedClassRanges(name, pattern, DefaultMaxRegexFoldedClassRunes); err != nil {
		return 0, err
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		var synErr *syntax.Error
		if errors.As(err, &synErr) && synErr.Code == syntax.ErrLarge {
			return 0, fmt.Errorf("%w: %s: compiled pattern exceeds the maximum of %d instructions", ErrRegexLimit, name, maxInst)
		}
		return 0, err
	}
	if EstimateRegexSyntaxInst(parsed, maxInst) > maxInst {
		return 0, fmt.Errorf("%w: %s: compiled pattern exceeds the maximum of %d instructions", ErrRegexLimit, name, maxInst)
	}
	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return 0, err
	}
	if len(prog.Inst) > maxInst {
		return 0, fmt.Errorf("%w: %s: compiled pattern exceeds the maximum of %d instructions", ErrRegexLimit, name, maxInst)
	}
	return len(prog.Inst), nil
}

// CompileBoundedRegexWithInsts validates pattern within maxLen bytes and maxInst
// instructions before compiling it with stdlib regexp, returning the compiled
// NFA instruction count alongside the regexp.
func CompileBoundedRegexWithInsts(name, pattern string, maxLen, maxInst int) (*regexp.Regexp, int, error) {
	insts, err := ValidateBoundedRegex(name, pattern, maxLen, maxInst)
	if err != nil {
		return nil, 0, err
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, 0, err
	}
	return re, insts, nil
}
