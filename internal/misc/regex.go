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
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultMaxRegexPatternLen caps regular expression source length in bytes.
	DefaultMaxRegexPatternLen = 4096
	// DefaultMaxRegexProgInst caps compiled NFA program instructions after repetition expansion.
	DefaultMaxRegexProgInst = 600
	// DefaultMaxRegexProgRunes caps cumulative rune-table entries across all compiled NFA
	// instructions to bound regexp.compileOnePass Rune/Next heap amplification.
	DefaultMaxRegexProgRunes = 8192
	// DefaultMaxRegexUnicodeClasses caps unescaped \p/\P Unicode property escapes per pattern
	// to prevent regexp/syntax parseClass range-table amplification.
	DefaultMaxRegexUnicodeClasses = 16
	// DefaultMaxRegexFoldedClassRunes caps cumulative character-class range span under (?i)
	// to prevent regexp/syntax appendFoldedRange SimpleFold CPU amplification.
	DefaultMaxRegexFoldedClassRunes = 2048
	// DefaultMaxRegexClassEscapes caps Perl/POSIX shorthand class escapes per pattern
	// so collapsed classes such as (?i)[\p{Any}\W...] cannot burn CPU during syntax.Parse.
	DefaultMaxRegexClassEscapes = 512
	// DefaultMaxRegexParseCost caps combined pre-simplification regex parse work.
	DefaultMaxRegexParseCost = 65536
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

// EstimateRegexSyntaxRunes bounds cumulative rune-table entries of an unsimplified
// regexp/syntax AST before Simplify() expands repeated character classes such as \p{Cn}{294}.
func EstimateRegexSyntaxRunes(re *syntax.Regexp, limit int) int {
	if re == nil || limit < 0 {
		return limit + 1
	}
	switch re.Op {
	case syntax.OpRepeat:
		child := EstimateRegexSyntaxRunes(re.Sub[0], limit)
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
		if count == 0 || child == 0 {
			return 0
		}
		if count > limit/child {
			return limit + 1
		}
		return count * child
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpCapture:
		return EstimateRegexSyntaxRunes(re.Sub[0], limit)
	case syntax.OpConcat, syntax.OpAlternate:
		total := 0
		for _, sub := range re.Sub {
			c := EstimateRegexSyntaxRunes(sub, limit-total)
			if c > limit-total {
				return limit + 1
			}
			total += c
		}
		return total
	case syntax.OpCharClass, syntax.OpLiteral:
		return len(re.Rune)
	default:
		return 0
	}
}

func countFoldedRunePairs(r0 rune) int {
	n := 2
	for r1 := unicode.SimpleFold(r0); r1 != r0; r1 = unicode.SimpleFold(r1) {
		n += 2
	}
	return n
}

func isOnePassEligible(prog *syntax.Prog) bool {
	if prog == nil || prog.Start == 0 || len(prog.Inst) >= 1000 {
		return false
	}
	start := prog.Inst[prog.Start]
	if start.Op != syntax.InstEmptyWidth || syntax.EmptyOp(start.Arg)&syntax.EmptyBeginText != syntax.EmptyBeginText {
		return false
	}
	hasAlt := false
	for _, inst := range prog.Inst {
		if inst.Op == syntax.InstAlt || inst.Op == syntax.InstAltMatch {
			hasAlt = true
			break
		}
	}
	for _, inst := range prog.Inst {
		opOut := prog.Inst[inst.Out].Op
		switch inst.Op {
		case syntax.InstAlt, syntax.InstAltMatch:
			if opOut == syntax.InstMatch || prog.Inst[inst.Arg].Op == syntax.InstMatch {
				return false
			}
		case syntax.InstEmptyWidth:
			if opOut == syntax.InstMatch && syntax.EmptyOp(inst.Arg)&syntax.EmptyEndText != syntax.EmptyEndText {
				return false
			}
		default:
			if opOut == syntax.InstMatch && hasAlt {
				return false
			}
		}
	}
	return true
}

// onePassCopyInsts mirrors stdlib regexp/onepass.go onePassCopy InstAlt
// rewrites (A:BC + B:DA => A:BC + B:DC and A:BC + B:DC => A:DC + B:DC) before
// estimating makeOnePass rune-table propagation.
func onePassCopyInsts(orig []syntax.Inst) []syntax.Inst {
	insts := slices.Clone(orig)
	for pc := range insts {
		switch insts[pc].Op {
		default:
			continue
		case syntax.InstAlt, syntax.InstAltMatch:
			pAOther := &insts[pc].Out
			pAAlt := &insts[pc].Arg
			instAlt := insts[*pAAlt]
			if instAlt.Op != syntax.InstAlt && instAlt.Op != syntax.InstAltMatch {
				pAAlt, pAOther = pAOther, pAAlt
				instAlt = insts[*pAAlt]
				if instAlt.Op != syntax.InstAlt && instAlt.Op != syntax.InstAltMatch {
					continue
				}
			}
			instOther := insts[*pAOther]
			if instOther.Op == syntax.InstAlt || instOther.Op == syntax.InstAltMatch {
				continue
			}
			pBAlt := &insts[*pAAlt].Out
			pBOther := &insts[*pAAlt].Arg
			patch := false
			if instAlt.Out == uint32(pc) {
				patch = true
			} else if instAlt.Arg == uint32(pc) {
				patch = true
				pBAlt, pBOther = pBOther, pBAlt
			}
			if patch {
				*pBAlt = *pAOther
			}
			if *pAOther == *pBAlt {
				*pAAlt = *pBOther
			}
		}
	}
	return insts
}

// estimateOnePassProgRunes mirrors stdlib regexp/onepass.go onePassCopy + makeOnePass
// rune-table propagation across InstEmptyWidth, InstCapture, InstNop, and InstAlt so
// patterns like ^^^^^[\p{Lu}...]$ or ^((((...(?:a??)?[\p{Lu}\p{Cn}]...))))$ cannot
// amplify retained memory past limit.
func estimateOnePassProgRunes(prog *syntax.Prog, limit int) int {
	if !isOnePassEligible(prog) {
		return 0
	}
	insts := onePassCopyInsts(prog.Inst)
	n := len(insts)
	queued := make([]bool, n)
	queue := make([]uint32, 0, n)
	enqueue := func(pc uint32) {
		if int(pc) < n && !queued[pc] {
			queued[pc] = true
			queue = append(queue, pc)
		}
	}
	visited := make([]int, n)
	effCount := make([]int, n)
	effFirst := make([]rune, n)
	leafDone := make([]bool, n)
	total := 0
	gen := 0

	var check func(pc uint32) (int, rune, bool)
	check = func(pc uint32) (int, rune, bool) {
		if int(pc) >= n || total > limit {
			return 0, 0, false
		}
		if visited[pc] == gen {
			return effCount[pc], effFirst[pc], true
		}
		visited[pc] = gen
		inst := insts[pc]
		switch inst.Op {
		case syntax.InstRune:
			if leafDone[pc] {
				return effCount[pc], effFirst[pc], true
			}
			leafDone[pc] = true
			enqueue(inst.Out)
			cnt := len(inst.Rune)
			var first rune
			if cnt > 0 {
				first = inst.Rune[0]
				if cnt == 1 && syntax.Flags(inst.Arg)&syntax.FoldCase != 0 {
					cnt = countFoldedRunePairs(inst.Rune[0])
				}
			}
			effCount[pc], effFirst[pc] = cnt, first
			total += cnt
			return cnt, first, total <= limit
		case syntax.InstRune1:
			if leafDone[pc] {
				return effCount[pc], effFirst[pc], true
			}
			leafDone[pc] = true
			enqueue(inst.Out)
			cnt := 2
			if syntax.Flags(inst.Arg)&syntax.FoldCase != 0 {
				cnt = countFoldedRunePairs(inst.Rune[0])
			}
			effCount[pc], effFirst[pc] = cnt, inst.Rune[0]
			total += cnt
			return cnt, inst.Rune[0], total <= limit
		case syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			if leafDone[pc] {
				return effCount[pc], effFirst[pc], true
			}
			leafDone[pc] = true
			enqueue(inst.Out)
			cnt := 2
			if inst.Op == syntax.InstRuneAnyNotNL {
				cnt = 4
			}
			effCount[pc], effFirst[pc] = cnt, 0
			total += cnt
			return cnt, 0, total <= limit
		case syntax.InstCapture, syntax.InstNop, syntax.InstEmptyWidth:
			c, f, ok := check(inst.Out)
			if !ok {
				return 0, 0, false
			}
			effCount[pc], effFirst[pc] = c, f
			total += c
			return c, f, total <= limit
		case syntax.InstAlt, syntax.InstAltMatch:
			c1, f1, ok1 := check(inst.Out)
			if !ok1 {
				return 0, 0, false
			}
			c2, f2, ok2 := check(inst.Arg)
			if !ok2 {
				return 0, 0, false
			}
			// Overlapping branches abort makeOnePass on mergeFailed without propagating upward.
			if c1 > 0 && c2 > 0 && f1 == f2 {
				return 0, 0, false
			}
			c := c1 + c2
			f := f1
			if c1 == 0 {
				f = f2
			}
			effCount[pc], effFirst[pc] = c, f
			total += c
			return c, f, total <= limit
		default:
			return 0, 0, true
		}
	}

	enqueue(uint32(prog.Start))
	for head := 0; head < len(queue); head++ {
		gen++
		if _, _, ok := check(queue[head]); !ok {
			if total > limit {
				return limit + 1
			}
			break
		}
	}
	return total
}

func countRegexProgRunes(prog *syntax.Prog, limit int) int {
	if prog == nil {
		return 0
	}
	raw := 0
	for i := range prog.Inst {
		raw += len(prog.Inst[i].Rune)
		if raw > limit {
			return limit + 1
		}
	}
	return max(raw, estimateOnePassProgRunes(prog, limit))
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

// parseInlineGroupOpen inspects an opening '(' at index i outside character classes
// and returns the next scan index, whether to push a group scope onto flagStack,
// the active FoldCase flag for the pushed or updated scope, and whether the directive
// updates the current scope in place (e.g. (?i) or (?-i)).
func parseInlineGroupOpen(pattern string, i int, currentFolded bool) (nextIdx int, push bool, newFolded bool, updateTop bool) {
	if i+1 >= len(pattern) || pattern[i+1] != '?' {
		return i + 1, true, currentFolded, false
	}
	setI, clearI, negated, sawFlag := false, false, false, false
	for j := i + 2; j < len(pattern); j++ {
		switch pattern[j] {
		case 'i':
			sawFlag = true
			if !negated {
				setI, clearI = true, false
			} else {
				clearI, setI = true, false
			}
		case 'm', 's', 'U':
			sawFlag = true
		case '-':
			if negated {
				return i + 1, true, currentFolded || setI, false
			}
			negated = true
		case ')':
			if !sawFlag {
				return i + 1, true, currentFolded, false
			}
			next := currentFolded
			if setI {
				next = true
			} else if clearI {
				next = false
			}
			return j + 1, false, next, true
		case ':':
			child := currentFolded
			if setI {
				child = true
			} else if clearI {
				child = false
			}
			return j + 1, true, child, false
		default:
			return i + 1, true, currentFolded || setI, false
		}
	}
	return i + 1, true, currentFolded || setI, false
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

// RegexMetrics reports compiled and pre-simplification complexity metrics for a
// validated regular expression.
type RegexMetrics struct {
	Insts                   int
	Runes                   int
	ParseCost               int
	HasBranchOrOptional     bool
	HasUnboundedRestartRisk bool
}

func isSimpleRegexAtom(re *syntax.Regexp) bool {
	if re == nil {
		return true
	}
	switch re.Op {
	case syntax.OpLiteral:
		return len(re.Rune) <= 1
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpCapture:
		return len(re.Sub) == 1 && isSimpleRegexAtom(re.Sub[0])
	default:
		return false
	}
}

// analyzeRegexRestartRisk inspects the unsimplified AST for alternation,
// optional/repetition back-edges, multi-step quantifier bodies, or multiple
// unbounded quantifiers that can cause repeated ReplaceAll leftmost-first
// restarts to scan O(N^2).
func analyzeRegexRestartRisk(re *syntax.Regexp, inBranchOrOpt bool) (hasBranchOrOpt, hasUnboundedRisk bool) {
	b, u, unboundedCount := walkRegexRestartRisk(re, inBranchOrOpt)
	if unboundedCount >= 2 {
		b = true
		u = true
	}
	return b, u
}

func walkRegexRestartRisk(re *syntax.Regexp, inBranchOrOpt bool) (hasBranchOrOpt, hasUnboundedRisk bool, unboundedCount int) {
	if re == nil {
		return false, false, 0
	}
	nextBranch := inBranchOrOpt
	nonSimpleSub := len(re.Sub) > 0 && !isSimpleRegexAtom(re.Sub[0])
	switch re.Op {
	case syntax.OpAlternate, syntax.OpQuest:
		hasBranchOrOpt = true
		nextBranch = true
	case syntax.OpRepeat:
		if re.Min == 0 || re.Max < 0 || re.Max > re.Min {
			nextBranch = true
		}
		if re.Min == 0 || re.Max > re.Min || nonSimpleSub {
			hasBranchOrOpt = true
		}
		if re.Max < 0 {
			unboundedCount++
			if inBranchOrOpt || nonSimpleSub {
				hasBranchOrOpt = true
				hasUnboundedRisk = true
			}
		}
	case syntax.OpStar, syntax.OpPlus:
		unboundedCount++
		nextBranch = true
		if re.Op == syntax.OpStar || nonSimpleSub {
			hasBranchOrOpt = true
		}
		if inBranchOrOpt || nonSimpleSub {
			hasBranchOrOpt = true
			hasUnboundedRisk = true
		}
	}
	for _, sub := range re.Sub {
		b, u, c := walkRegexRestartRisk(sub, nextBranch)
		hasBranchOrOpt = hasBranchOrOpt || b
		hasUnboundedRisk = hasUnboundedRisk || u
		unboundedCount += c
	}
	return hasBranchOrOpt, hasUnboundedRisk, unboundedCount
}

func isPerlClassEscape(b byte) bool {
	return b == 'd' || b == 'D' || b == 's' || b == 'S' || b == 'w' || b == 'W'
}

type regexClassScan struct {
	foldedRunes        int
	classEscapes       int
	foldedClassEscapes int
	foldedUnicodeClass int
}

func (res *regexClassScan) recordClassEscape(folded bool) {
	if folded {
		res.foldedClassEscapes++
	} else {
		res.classEscapes++
	}
}

func (res *regexClassScan) recordBackslashToken(b byte, folded bool) {
	if isPerlClassEscape(b) {
		res.recordClassEscape(folded)
	} else if folded && (b == 'p' || b == 'P') {
		res.foldedUnicodeClass++
	}
}

func scanRegexBracketClass(name, pattern string, start int, folded bool, maxRunes int, res *regexClassScan) (int, error) {
	i := start + 1
	if i < len(pattern) && pattern[i] == '^' {
		i++
	}
	first := true
	for i < len(pattern) {
		if !first && pattern[i] == ']' {
			return i + 1, nil
		}
		first = false
		if n := matchPOSIXClass(pattern[i:]); n > 0 {
			res.recordClassEscape(folded)
			i += n
			continue
		}
		if pattern[i] == '\\' && i+1 < len(pattern) {
			res.recordBackslashToken(pattern[i+1], folded)
		}
		lo, nextIdx, ok := parseRegexClassAtom(pattern, i)
		i = nextIdx
		if !ok || i+1 >= len(pattern) || pattern[i] != '-' || pattern[i+1] == ']' {
			continue
		}
		hi, afterHi, hiOK := parseRegexClassAtom(pattern, i+1)
		if !hiOK {
			i++
			continue
		}
		i = afterHi
		if folded && hi >= lo && hi >= 0x0041 {
			span := int(hi-lo) + 1
			if span > maxRunes-res.foldedRunes {
				return i, fmt.Errorf(
					"%w: %s: case-folded character class range exceeds the maximum of %d runes",
					ErrRegexLimit, name, maxRunes,
				)
			}
			res.foldedRunes += span
		}
	}
	return i, nil
}

// scanRegexClassParseCost validates case-folded character-class range spans and
// counts pre-simplification class expansion work (explicit folded ranges plus
// Perl/POSIX/Unicode class escapes) while tracking scoped (?i:...) / (?i) / (?-i)
// group flags according to Go regexp/syntax Perl scoping rules.
func scanRegexClassParseCost(name, pattern string, maxRunes int) (regexClassScan, error) {
	var res regexClassScan
	flagStack := []bool{false}
	for i := 0; i < len(pattern); {
		folded := flagStack[len(flagStack)-1]
		switch pattern[i] {
		case '\\':
			if i+1 < len(pattern) && pattern[i+1] == 'Q' {
				end := strings.Index(pattern[i+2:], `\E`)
				if end < 0 {
					return res, nil
				}
				i += 2 + end + 2
				continue
			}
			if i+1 < len(pattern) {
				res.recordBackslashToken(pattern[i+1], folded)
			}
			i += 2
		case '(':
			nextIdx, push, newFolded, updateTop := parseInlineGroupOpen(pattern, i, folded)
			if updateTop {
				flagStack[len(flagStack)-1] = newFolded
			} else if push {
				flagStack = append(flagStack, newFolded)
			}
			i = nextIdx
		case ')':
			if len(flagStack) > 1 {
				flagStack = flagStack[:len(flagStack)-1]
			}
			i++
		case '[':
			var err error
			i, err = scanRegexBracketClass(name, pattern, i, folded, maxRunes, &res)
			if err != nil {
				return regexClassScan{}, err
			}
		default:
			i++
		}
	}
	return res, nil
}

// ValidateBoundedRegexMetrics parses and validates pattern with regexp/syntax,
// enforcing source length, Unicode property class count, case-folded range
// span, compiled NFA instruction cap, and cumulative rune-table cap. It returns
// compiled instruction count, rune-table count, and pre-simplification parse cost.
func ValidateBoundedRegexMetrics(name, pattern string, maxLen, maxInst int) (RegexMetrics, error) {
	if len(pattern) > maxLen {
		return RegexMetrics{}, fmt.Errorf("%w: %s: pattern exceeds the maximum length of %d bytes", ErrRegexLimit, name, maxLen)
	}
	unicodeClasses := countUnicodePropertyClasses(pattern)
	if unicodeClasses > DefaultMaxRegexUnicodeClasses {
		return RegexMetrics{}, fmt.Errorf("%w: %s: pattern exceeds the maximum of %d Unicode property classes", ErrRegexLimit, name, DefaultMaxRegexUnicodeClasses)
	}
	scan, err := scanRegexClassParseCost(name, pattern, DefaultMaxRegexFoldedClassRunes)
	if err != nil {
		return RegexMetrics{}, err
	}
	totalClassEscapes := scan.classEscapes + scan.foldedClassEscapes
	if totalClassEscapes > DefaultMaxRegexClassEscapes {
		return RegexMetrics{}, fmt.Errorf(
			"%w: %s: pattern exceeds the maximum of %d character-class escapes",
			ErrRegexLimit, name, DefaultMaxRegexClassEscapes,
		)
	}
	foldedUnicode := min(scan.foldedUnicodeClass, unicodeClasses)
	unfoldedUnicode := unicodeClasses - foldedUnicode
	parseCost := unfoldedUnicode*1024 + foldedUnicode*2048 +
		scan.foldedRunes + scan.classEscapes*8 + scan.foldedClassEscapes*64 + len(pattern)/4
	if parseCost > DefaultMaxRegexParseCost {
		return RegexMetrics{}, fmt.Errorf(
			"%w: %s: pattern exceeds the maximum parse complexity of %d",
			ErrRegexLimit, name, DefaultMaxRegexParseCost,
		)
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		var synErr *syntax.Error
		if errors.As(err, &synErr) && synErr.Code == syntax.ErrLarge {
			return RegexMetrics{}, fmt.Errorf("%w: %s: compiled pattern exceeds the maximum of %d instructions", ErrRegexLimit, name, maxInst)
		}
		return RegexMetrics{}, err
	}
	if EstimateRegexSyntaxInst(parsed, maxInst) > maxInst {
		return RegexMetrics{}, fmt.Errorf("%w: %s: compiled pattern exceeds the maximum of %d instructions", ErrRegexLimit, name, maxInst)
	}
	if EstimateRegexSyntaxRunes(parsed, DefaultMaxRegexProgRunes) > DefaultMaxRegexProgRunes {
		return RegexMetrics{}, fmt.Errorf("%w: %s: compiled pattern exceeds the maximum of %d rune-table entries", ErrRegexLimit, name, DefaultMaxRegexProgRunes)
	}
	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil {
		return RegexMetrics{}, err
	}
	if len(prog.Inst) > maxInst {
		return RegexMetrics{}, fmt.Errorf("%w: %s: compiled pattern exceeds the maximum of %d instructions", ErrRegexLimit, name, maxInst)
	}
	runes := countRegexProgRunes(prog, DefaultMaxRegexProgRunes)
	if runes > DefaultMaxRegexProgRunes {
		return RegexMetrics{}, fmt.Errorf("%w: %s: compiled pattern exceeds the maximum of %d rune-table entries", ErrRegexLimit, name, DefaultMaxRegexProgRunes)
	}
	hasBranchOrOpt, hasUnboundedRisk := analyzeRegexRestartRisk(parsed, false)
	return RegexMetrics{
		Insts:                   len(prog.Inst),
		Runes:                   runes,
		ParseCost:               parseCost,
		HasBranchOrOptional:     hasBranchOrOpt,
		HasUnboundedRestartRisk: hasUnboundedRisk,
	}, nil
}

// ValidateBoundedRegex parses and validates pattern with regexp/syntax,
// returning the compiled instruction count and cumulative rune-table entry count.
func ValidateBoundedRegex(name, pattern string, maxLen, maxInst int) (int, int, error) {
	m, err := ValidateBoundedRegexMetrics(name, pattern, maxLen, maxInst)
	return m.Insts, m.Runes, err
}

// CompileBoundedRegexMetrics validates pattern within maxLen bytes, maxInst
// instructions, and DefaultMaxRegexProgRunes rune-table entries before compiling
// it with stdlib regexp, returning the compiled regex and complexity metrics.
func CompileBoundedRegexMetrics(name, pattern string, maxLen, maxInst int) (*regexp.Regexp, RegexMetrics, error) {
	metrics, err := ValidateBoundedRegexMetrics(name, pattern, maxLen, maxInst)
	if err != nil {
		return nil, RegexMetrics{}, err
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, RegexMetrics{}, err
	}
	return re, metrics, nil
}

// CompileBoundedRegexWithInsts validates pattern within maxLen bytes, maxInst
// instructions, and DefaultMaxRegexProgRunes rune-table entries before compiling
// it with stdlib regexp, returning the compiled NFA instruction and rune-table counts.
func CompileBoundedRegexWithInsts(name, pattern string, maxLen, maxInst int) (*regexp.Regexp, int, int, error) {
	re, m, err := CompileBoundedRegexMetrics(name, pattern, maxLen, maxInst)
	return re, m.Insts, m.Runes, err
}
