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
)

const (
	// DefaultMaxRegexPatternLen caps regular expression source length in bytes.
	DefaultMaxRegexPatternLen = 4096
	// DefaultMaxRegexProgInst caps compiled NFA program instructions after repetition expansion.
	DefaultMaxRegexProgInst = 2048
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

// ValidateBoundedRegex parses and validates pattern with regexp/syntax,
// enforcing source length and compiled NFA instruction caps and returning the
// compiled instruction count.
func ValidateBoundedRegex(name, pattern string, maxLen, maxInst int) (int, error) {
	if len(pattern) > maxLen {
		return 0, fmt.Errorf("%w: %s: pattern exceeds the maximum length of %d bytes", ErrRegexLimit, name, maxLen)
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

// CompileBoundedRegex validates pattern within maxLen bytes and maxInst
// instructions before compiling it with stdlib regexp.
func CompileBoundedRegex(name, pattern string, maxLen, maxInst int) (*regexp.Regexp, error) {
	if _, err := ValidateBoundedRegex(name, pattern, maxLen, maxInst); err != nil {
		return nil, err
	}
	return regexp.Compile(pattern)
}
