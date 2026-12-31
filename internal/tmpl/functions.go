/*
Copyright 2025 Kubotal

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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"kubocd/api/v1alpha1"
	"kubocd/internal/misc"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Masterminds/sprig/v3"
	yamlv2 "go.yaml.in/yaml/v2"
	"sigs.k8s.io/yaml"
)

const (
	maxRegexPatternLen        = misc.DefaultMaxRegexPatternLen
	maxRegexProgInst          = misc.DefaultMaxRegexProgInst
	maxRegexWorkUnits         = 48 << 20
	maxComplexRegexWorkUnits  = 2 << 20
	regexSimpleProgInstThresh = 32
	regexSimpleProgRuneThresh = 512
	regexWorkTicksDivisor     = 4096
	regexComplexTicksDivisor  = 128
	maxMathArgs               = 64
	maxSemverConstraintLen    = 4096
	maxSemverVersionLen       = 256
	maxUniqComplexItems       = 256
	maxRedirectPrefixLen      = 4096
	maxImagePullSecrets       = 256
)

var (
	sprigIdentityStringFuncs = []string{"camelcase", "lower", "nospace", "title", "trim", "upper"}
	sprigDoubleStringFuncs   = []string{"kebabcase", "snakecase"}
	sprigTrimAffixFuncs      = []string{"trimPrefix", "trimSuffix"}
	sprigAffixCheckFuncs     = []string{"hasPrefix", "hasSuffix"}
)

const (
	fnToJSON = "toJson"
	fnToYAML = "toYaml"
)

// releaseSprigFunctions lists the scalar and read-only sprig functions allowed
// in Tier 1 Release parameter templates.
var releaseSprigFunctions = []string{
	// Strings
	"camelcase", "contains", "hasPrefix", "hasSuffix", "kebabcase", "lower", "nospace", "snakecase",
	"substr", "title", "trim", "trimPrefix", "trimSuffix", "trunc", "upper",
	// Dictionaries (read-only O(1))
	"get", "hasKey",
	// Logic, defaults and types
	"all", "any", "coalesce", "default", "empty", "kindIs", "kindOf", "ternary",
	// Conversions and math
	"add", "add1", "atoi", "div", "divf", "float64", "int", "int64", "max", "min", "mod", "mul", "mulf", "sub",
	// Encoding
	"sha256sum",
}

// packageExtraSprigFunctions lists additional read-only sprig functions
// available only in Tier 2 package templates.
var packageExtraSprigFunctions = []string{
	"deepEqual", "dig", "has",
}

// releaseKubocdFunctions lists KuboCD-defined functions allowed in both Tier 1
// Release parameters and Tier 2 package templates.
var releaseKubocdFunctions = template.FuncMap{
	"b64dec":        b64dec,
	"b64enc":        b64enc,
	"fail":          fail,
	"first":         safeFirst,
	"imageRedirect": imageRedirect,
	"indent":        indent,
	"join":          join,
	"keys":          keys,
	"last":          safeLast,
	"nindent":       nindent,
	"quote":         quoteValues,
	"repeat":        repeat,
	"replace":       replace,
	"required":      required,
	fnToJSON:        toJSON,
	fnToYAML:        toYAML,
	"trimAll":       trimAllBounded,
	"urlParse":      urlParse,
}

// packageExtraKubocdFunctions lists container, regex, sequence, and parsing
// functions available only in Tier 2 package templates.
var packageExtraKubocdFunctions = template.FuncMap{
	"append":          appendList,
	"compact":         compactList,
	"concat":          concatLists,
	"dict":            makeDict,
	"fromJson":        fromJSON,
	"fromYaml":        fromYAML,
	"list":            makeList,
	"omit":            omitDict,
	"prepend":         prependList,
	"regexMatch":      regexMatchBounded,
	"regexReplaceAll": regexReplaceAll,
	"semverCompare":   semverCompareBounded,
	"seq":             seq,
	"set":             setDict,
	"sortAlpha":       sortAlphaList,
	"split":           splitMap,
	"splitList":       splitListBounded,
	"splitn":          splitnMap,
	"uniq":            uniqList,
	"until":           until,
	"untilStep":       untilStep,
	"without":         without,
}

const (
	fnPrint   = "print"
	fnPrintln = "println"
)

// releaseBuiltinOverrides replace text/template formatting builtins for Tier 1.
var releaseBuiltinOverrides = template.FuncMap{
	fnPrint:   releasePrintText,
	"printf":  releasePrintfText,
	fnPrintln: releasePrintlnText,
}

// packageBuiltinOverrides replace text/template formatting and escaper builtins
// for Tier 2 package templates.
var packageBuiltinOverrides = template.FuncMap{
	fnPrint:    printText,
	"printf":   printf,
	fnPrintln:  printlnText,
	"html":     htmlEscapeBounded,
	"js":       jsEscapeBounded,
	"urlquery": urlQueryEscapeBounded,
}

type templateTier int

const (
	tierInvalid templateTier = iota
	tierRelease
	tierPackage
)

// Functions is a set of functions a template can call. New rejects the zero
// value, which would leave the text/template builtins, printf among them,
// without the KuboCD versions.
type Functions struct {
	funcs    template.FuncMap
	tier     templateTier
	allowDNS bool
}

var errNoFunctions = errors.New("a template needs a function set (tmpl.ReleaseFunctions or tmpl.PackageFunctions)")

var (
	releaseFunctions = Functions{
		funcs: mustBuildFunctions(sprig.TxtFuncMap(), releaseSprigFunctions, releaseKubocdFunctions, releaseBuiltinOverrides),
		tier:  tierRelease,
	}
	packageBaseFuncs = mustBuildFunctions(
		sprig.TxtFuncMap(),
		slices.Concat(releaseSprigFunctions, packageExtraSprigFunctions),
		releaseKubocdFunctions,
		packageExtraKubocdFunctions,
		packageBuiltinOverrides,
	)
	packageFunctions = Functions{
		funcs: withFunction(packageBaseFuncs, "resolveDNS", resolveDNSDisabled),
		tier:  tierPackage,
	}
	packageFunctionsWithDNS = Functions{
		funcs:    withFunction(packageBaseFuncs, "resolveDNS", resolveDNS),
		tier:     tierPackage,
		allowDNS: true,
	}
)

func init() {
	// Verify all Tier 1 and Tier 2 wrapper signatures fail fast at package init.
	_ = releaseFuncs(releaseFunctions.funcs, NewReleaseState(false))
	_ = packageFuncs(packageBaseFuncs, NewPackageState(), false)
}

// ReleaseFunctions returns the container-free, loop-free Tier 1 function set
// available to Release parameter templates and connectionRef defaults.
func ReleaseFunctions() Functions {
	return releaseFunctions
}

// PackageFunctions returns the Tier 2 function set available to Package.yaml
// templates, including resolveDNS. resolveDNS is always defined so packages
// parse identically everywhere, but only resolves when allowDNSLookups is set.
func PackageFunctions(allowDNSLookups bool) Functions {
	if allowDNSLookups {
		return packageFunctionsWithDNS
	}
	return packageFunctions
}

// buildFunctions takes the functions named in names from src, and adds the
// extras. The text/template builtins (and, eq, index, len...) remain available
// unless an extra replaces them or AST validation rejects them.
func buildFunctions(src template.FuncMap, names []string, extras ...template.FuncMap) (template.FuncMap, error) {
	funcs := make(template.FuncMap, len(names))
	for _, name := range names {
		fn, ok := src[name]
		if !ok {
			return nil, fmt.Errorf("template function %q is not provided by sprig", name)
		}
		if _, ok := funcs[name]; ok {
			return nil, fmt.Errorf("template function %q is listed twice", name)
		}
		funcs[name] = fn
	}
	for _, extra := range extras {
		for name, fn := range extra {
			if _, ok := funcs[name]; ok {
				return nil, fmt.Errorf("template function %q is defined twice", name)
			}
			funcs[name] = fn
		}
	}
	return funcs, nil
}

func mustBuildFunctions(src template.FuncMap, names []string, extras ...template.FuncMap) template.FuncMap {
	funcs, err := buildFunctions(src, names, extras...)
	if err != nil {
		panic(err)
	}
	return funcs
}

func withFunction(funcs template.FuncMap, name string, fn interface{}) template.FuncMap {
	out := make(template.FuncMap, len(funcs)+1)
	for k, v := range funcs {
		out[k] = v
	}
	out[name] = fn
	return out
}

func mustFunc[T any](base template.FuncMap, name string) T {
	fn, ok := base[name].(T)
	if !ok {
		panic(fmt.Sprintf("tmpl: unexpected sprig signature for %q", name))
	}
	return fn
}

func checkReleaseScalarArgs(state *ReleaseState, name string, args ...interface{}) error {
	for _, arg := range args {
		if !isScalarValue(arg) {
			return &limitError{msg: name + ": only scalar arguments are allowed"}
		}
		if s, ok := arg.(string); ok {
			if err := state.chargeScan(name, len(s)); err != nil {
				return err
			}
		}
	}
	return nil
}

// releaseFuncs binds Tier 1 string-producing, lookup, math, and conversion
// functions to state, enforcing scalar-only arguments, the 1 MiB derived-string
// cap, and the shared 16 MiB alloc and scan budgets across a Release.
func releaseFuncs(base template.FuncMap, state *ReleaseState) template.FuncMap {
	funcs := make(template.FuncMap, len(base)+1)
	for k, v := range base {
		funcs[k] = v
	}
	funcs[outFuncName] = func(v interface{}) (interface{}, error) {
		if v == nil {
			return nil, nil
		}
		if s, ok := v.(string); ok {
			if len(s) > maxRenderedText {
				return nil, errRenderedTextTooLarge
			}
			return s, nil
		}
		vs, nodes, mapEntries := plainSizeWithStats(reflect.ValueOf(v), formatDirective{verb: 'v'})
		if err := state.chargeScan(outFuncName, max(vs.size, containerFormatTicks(nodes, mapEntries)*2048)); err != nil {
			return nil, err
		}
		if err := state.chargeAlloc(outFuncName, vs.size); err != nil {
			return nil, err
		}
		if vs.size > maxRenderedText {
			return nil, errRenderedTextTooLarge
		}
		return v, nil
	}
	bindReleaseStringFuncs(base, funcs, state)
	bindReleaseLookupFuncs(base, funcs, state)
	bindReleaseMathFuncs(base, funcs, state)
	bindBoundedComparisonAndIndexBuiltins(funcs, func(name string, strBytes, count int) error {
		return state.chargeScan(name, strBytes+count)
	})
	funcs[fnPrint] = func(args ...interface{}) (string, error) {
		return releasePrintBound(state, false, args...)
	}
	funcs[fnPrintln] = func(args ...interface{}) (string, error) {
		return releasePrintBound(state, true, args...)
	}
	funcs["printf"] = func(format string, args ...interface{}) (string, error) {
		return releasePrintfBound(state, format, args...)
	}
	funcs["quote"] = func(args ...interface{}) (string, error) {
		return releaseQuoteBound(state, args...)
	}
	funcs["join"] = func(sep string, value interface{}) (string, error) {
		return releaseJoinBound(state, sep, value)
	}
	funcs["repeat"] = func(count int, s string) (string, error) {
		return repeatWithLimit(count, s, maxReleaseDerivedString, state, nil)
	}
	funcs["replace"] = func(old, repl, source string) (string, error) {
		return replaceWithLimit(old, repl, source, maxReleaseDerivedString, state)
	}
	funcs["indent"] = func(width int, value string) (string, error) {
		return indentWithLimit("indent", width, value, 0, maxReleaseDerivedString, state)
	}
	funcs["nindent"] = func(width int, value string) (string, error) {
		return indentWithLimit("nindent", width, value, 1, maxReleaseDerivedString, state)
	}
	funcs["b64enc"] = func(v string) (string, error) {
		return b64encWithLimit(v, maxReleaseDerivedString, state)
	}
	funcs["b64dec"] = func(v string) (string, error) {
		return b64decWithLimit(v, maxReleaseDerivedString, state)
	}
	funcs[fnToYAML] = func(v interface{}) (string, error) {
		return toYAMLWithLimit(v, maxReleaseDerivedString, state, nil)
	}
	funcs[fnToJSON] = func(v interface{}) (string, error) {
		return toJSONWithLimit(v, maxReleaseDerivedString, state, nil)
	}
	funcs["keys"] = func(dicts ...map[string]interface{}) ([]string, error) {
		return keysWithLimit(state, nil, maxReleaseDerivedString, dicts...)
	}
	funcs["urlParse"] = func(v string) (map[string]interface{}, error) {
		return urlParseWithLimit(v, maxReleaseDerivedString, state)
	}
	funcs["imageRedirect"] = func(u string, scope map[string]interface{}) (map[string]interface{}, error) {
		return imageRedirectWithLimit(u, scope, maxReleaseDerivedString, state, nil)
	}
	return funcs
}

func bindReleaseStringFuncs(base, funcs template.FuncMap, state *ReleaseState) {
	bindStr1 := func(name string, factor int, cloneResult bool) {
		orig := mustFunc[func(string) string](base, name)
		funcs[name] = func(s string) (string, error) {
			est := boundMultiply(len(s), factor)
			if est > maxReleaseDerivedString {
				return "", textResultLimitFor(name, maxReleaseDerivedString)
			}
			if err := state.chargeAlloc(name, est); err != nil {
				return "", err
			}
			res := orig(s)
			if len(res) > maxReleaseDerivedString {
				return "", textResultLimitFor(name, maxReleaseDerivedString)
			}
			if cloneResult {
				res = strings.Clone(res)
			}
			if extra := len(res) - est; extra > 0 {
				if err := state.chargeAlloc(name, extra); err != nil {
					return "", err
				}
			}
			return res, nil
		}
	}
	for _, name := range sprigIdentityStringFuncs {
		bindStr1(name, 1, false)
	}
	for _, name := range sprigDoubleStringFuncs {
		bindStr1(name, 2, true)
	}
	for _, name := range sprigTrimAffixFuncs {
		orig := mustFunc[func(string, string) string](base, name)
		fnName := name
		funcs[fnName] = func(a, s string) (string, error) {
			if len(a) > maxReleaseDerivedString || len(s) > maxReleaseDerivedString {
				return "", textResultLimitFor(fnName, maxReleaseDerivedString)
			}
			if err := state.chargeScan(fnName, min(len(a), len(s))+1); err != nil {
				return "", err
			}
			if err := state.chargeAlloc(fnName, len(s)); err != nil {
				return "", err
			}
			return orig(a, s), nil
		}
	}
	funcs["trimAll"] = func(a, s string) (string, error) {
		if len(a) > maxReleaseDerivedString || len(s) > maxReleaseDerivedString {
			return "", textResultLimitFor("trimAll", maxReleaseDerivedString)
		}
		if err := state.chargeScan("trimAll", len(a)+len(s)); err != nil {
			return "", err
		}
		if err := state.chargeAlloc("trimAll", len(s)); err != nil {
			return "", err
		}
		return trimAllLinear(a, s), nil
	}
	origTrunc := mustFunc[func(int, string) string](base, "trunc")
	funcs["trunc"] = func(c int, s string) (string, error) {
		res := origTrunc(c, s)
		if len(res) > maxReleaseDerivedString {
			return "", textResultLimitFor("trunc", maxReleaseDerivedString)
		}
		if err := state.chargeAlloc("trunc", len(res)); err != nil {
			return "", err
		}
		return res, nil
	}
	funcs["substr"] = func(start, end int, s string) (string, error) {
		res, err := safeSubstr(start, end, s)
		if err != nil {
			return "", err
		}
		if len(res) > maxReleaseDerivedString {
			return "", textResultLimitFor("substr", maxReleaseDerivedString)
		}
		if err := state.chargeAlloc("substr", len(res)); err != nil {
			return "", err
		}
		return res, nil
	}
}

func bindReleaseLookupFuncs(base, funcs template.FuncMap, state *ReleaseState) {
	origSHA := mustFunc[func(string) string](base, "sha256sum")
	funcs["sha256sum"] = func(s string) (string, error) {
		if err := state.chargeScan("sha256sum", len(s)); err != nil {
			return "", err
		}
		if err := state.chargeAlloc("sha256sum", 64); err != nil {
			return "", err
		}
		return origSHA(s), nil
	}
	funcs["contains"] = func(sub, s string) (bool, error) {
		if err := state.chargeScan("contains", len(s)+len(sub)); err != nil {
			return false, err
		}
		return linearContains(s, sub, nil)
	}
	for _, name := range sprigAffixCheckFuncs {
		orig := mustFunc[func(string, string) bool](base, name)
		fnName := name
		funcs[fnName] = func(a, s string) (bool, error) {
			if err := state.chargeScan(fnName, min(len(a), len(s))+1); err != nil {
				return false, err
			}
			return orig(a, s), nil
		}
	}
	origGet := mustFunc[func(map[string]interface{}, string) interface{}](base, "get")
	funcs["get"] = func(d map[string]interface{}, key string) (interface{}, error) {
		if err := state.chargeScan("get", len(key)+1); err != nil {
			return nil, err
		}
		return origGet(d, key), nil
	}
	origHasKey := mustFunc[func(map[string]interface{}, string) bool](base, "hasKey")
	funcs["hasKey"] = func(d map[string]interface{}, key string) (bool, error) {
		if err := state.chargeScan("hasKey", len(key)+1); err != nil {
			return false, err
		}
		return origHasKey(d, key), nil
	}
}

func checkPackageScalarArgs(state *PackageState, name string, args ...interface{}) error {
	if err := state.chargeTicks(1); err != nil {
		return err
	}
	for _, arg := range args {
		if !isScalarValue(arg) {
			return &limitError{msg: fmt.Sprintf("%s: only scalar arguments are allowed", name)}
		}
		if s, ok := arg.(string); ok {
			if len(s) > 1024 {
				return &limitError{msg: fmt.Sprintf("%s: numeric string argument exceeds 1024 bytes", name)}
			}
			if err := state.chargeRetained(name, len(s)); err != nil {
				return err
			}
		}
	}
	return nil
}

func bindReleaseMathFuncs(base, funcs template.FuncMap, state *ReleaseState) {
	bindMathFuncs(base, funcs, func(name string, args ...interface{}) error {
		return checkReleaseScalarArgs(state, name, args...)
	})
}

func bindPackageMathFuncs(base, funcs template.FuncMap, state *PackageState) {
	bindMathFuncs(base, funcs, func(name string, args ...interface{}) error {
		return checkPackageScalarArgs(state, name, args...)
	})
}

func bindMathFuncs(base, funcs template.FuncMap, check func(name string, args ...interface{}) error) {
	origAtoi := mustFunc[func(string) int](base, "atoi")
	funcs["atoi"] = func(s string) (int, error) {
		if err := check("atoi", s); err != nil {
			return 0, err
		}
		return origAtoi(s), nil
	}
	origInt := mustFunc[func(interface{}) int](base, "int")
	funcs["int"] = func(v interface{}) (int, error) {
		if err := check("int", v); err != nil {
			return 0, err
		}
		return origInt(v), nil
	}
	for _, name := range []string{"int64", "add1"} {
		orig := mustFunc[func(interface{}) int64](base, name)
		fnName := name
		funcs[fnName] = func(v interface{}) (int64, error) {
			if err := check(fnName, v); err != nil {
				return 0, err
			}
			return orig(v), nil
		}
	}
	origFloat64 := mustFunc[func(interface{}) float64](base, "float64")
	funcs["float64"] = func(v interface{}) (float64, error) {
		if err := check("float64", v); err != nil {
			return 0, err
		}
		return origFloat64(v), nil
	}
	origAdd := mustFunc[func(...interface{}) int64](base, "add")
	funcs["add"] = func(args ...interface{}) (int64, error) {
		if len(args) > maxMathArgs {
			return 0, &limitError{msg: fmt.Sprintf("add: exceeds the maximum of %d arguments", maxMathArgs)}
		}
		if err := check("add", args...); err != nil {
			return 0, err
		}
		return origAdd(args...), nil
	}
	const fnSub = "sub"
	origSub := mustFunc[func(interface{}, interface{}) int64](base, fnSub)
	funcs[fnSub] = func(a, b interface{}) (int64, error) {
		if err := check(fnSub, a, b); err != nil {
			return 0, err
		}
		return origSub(a, b), nil
	}
	origInt64 := mustFunc[func(interface{}) int64](base, "int64")
	for _, name := range []string{"div", "mod"} {
		orig := mustFunc[func(interface{}, interface{}) int64](base, name)
		fnName := name
		funcs[fnName] = func(a, b interface{}) (int64, error) {
			if err := check(fnName, a, b); err != nil {
				return 0, err
			}
			if origInt64(b) == 0 {
				return 0, fmt.Errorf("%s: division by zero", fnName)
			}
			return orig(a, b), nil
		}
	}
	for _, name := range []string{"mul", "max", "min"} {
		orig := mustFunc[func(interface{}, ...interface{}) int64](base, name)
		fnName := name
		funcs[fnName] = func(a interface{}, rest ...interface{}) (int64, error) {
			if len(rest) >= maxMathArgs {
				return 0, &limitError{msg: fmt.Sprintf("%s: exceeds the maximum of %d arguments", fnName, maxMathArgs)}
			}
			if err := check(fnName, a); err != nil {
				return 0, err
			}
			if err := check(fnName, rest...); err != nil {
				return 0, err
			}
			return orig(a, rest...), nil
		}
	}
	// Evaluate divf and mulf with O(1) bounded floating-point decimal arithmetic
	// (34 significant digits, capped exponent) to preserve Sprig's decimal semantics
	// without shopspring/decimal big.Int exponent blowups, rejecting non-finite results.
	funcs["divf"] = func(a interface{}, rest ...interface{}) (float64, error) {
		if len(rest) >= maxMathArgs {
			return 0, &limitError{msg: fmt.Sprintf("divf: exceeds the maximum of %d arguments", maxMathArgs)}
		}
		if err := check("divf", a); err != nil {
			return 0, err
		}
		if err := check("divf", rest...); err != nil {
			return 0, err
		}
		acc, err := boundedDecimalFromFloat("divf", origFloat64(a))
		if err != nil {
			return 0, err
		}
		for _, x := range rest {
			bx, err := boundedDecimalFromFloat("divf", origFloat64(x))
			if err != nil {
				return 0, err
			}
			acc, err = divBoundedDecimal("divf", acc, bx)
			if err != nil {
				return 0, err
			}
		}
		return acc.toFloat64("divf")
	}
	funcs["mulf"] = func(a interface{}, rest ...interface{}) (float64, error) {
		if len(rest) >= maxMathArgs {
			return 0, &limitError{msg: fmt.Sprintf("mulf: exceeds the maximum of %d arguments", maxMathArgs)}
		}
		if err := check("mulf", a); err != nil {
			return 0, err
		}
		if err := check("mulf", rest...); err != nil {
			return 0, err
		}
		acc, err := boundedDecimalFromFloat("mulf", origFloat64(a))
		if err != nil {
			return 0, err
		}
		for _, x := range rest {
			bx, err := boundedDecimalFromFloat("mulf", origFloat64(x))
			if err != nil {
				return 0, err
			}
			acc, err = mulBoundedDecimal("mulf", acc, bx)
			if err != nil {
				return 0, err
			}
		}
		return acc.toFloat64("mulf")
	}
}

// packageFuncs binds Tier 2 instrumentation hooks (__kcdTick, __kcdOut, __kcdRange),
// deadline-aware resolveDNS when enabled, and the shared retained-bytes
// budget across all allocating Tier 2 functions.
func packageFuncs(base template.FuncMap, state *PackageState, allowDNS bool) template.FuncMap {
	funcs := make(template.FuncMap, len(base)+3)
	for k, v := range base {
		funcs[k] = v
	}
	if allowDNS {
		funcs["resolveDNS"] = func(host string) (string, error) {
			return resolveDNSWithDeadline(host, state)
		}
	}
	funcs[tickFuncName] = func() (string, error) {
		return "", state.tick()
	}
	funcs[outFuncName] = func(v interface{}) (interface{}, error) {
		if err := state.checkDeadline(); err != nil {
			return nil, err
		}
		if v == nil {
			return nil, nil
		}
		if s, ok := v.(string); ok {
			if len(s) > maxRenderedText {
				return nil, errRenderedTextTooLarge
			}
			return s, nil
		}
		vs, nodes, mapEntries := plainSizeWithStats(reflect.ValueOf(v), formatDirective{verb: 'v'})
		if err := state.chargeTicks(containerFormatTicks(nodes, mapEntries)); err != nil {
			return nil, err
		}
		if vs.size > maxRenderedText {
			return nil, errRenderedTextTooLarge
		}
		return v, nil
	}
	funcs[rangeFuncName] = func(v interface{}) (interface{}, error) {
		if err := state.checkDeadline(); err != nil {
			return nil, err
		}
		if v == nil {
			return nil, nil
		}
		rv := reflect.ValueOf(v)
		for depth := 0; depth < maxTemplateDepth && (rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface); depth++ {
			if rv.IsNil() {
				return v, nil
			}
			rv = rv.Elem()
		}
		if rv.Kind() == reflect.Map && rv.Len() > 1 {
			var keyBytes uint64
			seen := 0
			iter := rv.MapRange()
			for iter.Next() {
				seen++
				if seen&63 == 0 {
					if err := state.checkDeadline(); err != nil {
						return nil, err
					}
				}
				keyBytes += reflectMapKeyBytes(iter.Key())
			}
			units := mapSortUnits(rv.Len(), keyBytes)
			if err := state.chargeTicks(max(1, units/4)); err != nil {
				return nil, err
			}
		}
		return v, nil
	}
	bindPackageReadOnlyGuardedFuncs(base, funcs, state)
	bindPackageMathFuncs(base, funcs, state)
	bindBoundedComparisonAndIndexBuiltins(funcs, func(_ string, strBytes, count int) error {
		return state.chargeTicks(max(1, count/16, strBytes/4096))
	})
	if state == nil {
		return funcs
	}
	funcs["set"] = func(d map[string]interface{}, key string, value interface{}) (map[string]interface{}, error) {
		return setDictWithState(state, d, key, value)
	}
	funcs["dict"] = func(v ...interface{}) (map[string]interface{}, error) {
		return makeDictWithState(state, v...)
	}
	funcs["list"] = func(v ...interface{}) ([]interface{}, error) {
		return makeListWithState(state, v...)
	}
	funcs["append"] = func(list, item interface{}) ([]interface{}, error) {
		return appendListWithState(state, list, item)
	}
	funcs["prepend"] = func(list, item interface{}) ([]interface{}, error) {
		return prependListWithState(state, list, item)
	}
	funcs["concat"] = func(lists ...interface{}) (interface{}, error) {
		return concatListsWithState(state, lists...)
	}
	funcs["repeat"] = func(count int, s string) (string, error) {
		return repeatWithLimit(count, s, maxRenderedText, nil, state)
	}
	funcs["uniq"] = func(list interface{}) ([]interface{}, error) {
		return uniqListWithState(state, list)
	}
	bindPackageRetainedSprigStringFuncs(base, funcs, state)
	bindPackageRetainedKubocdFuncs(base, funcs, state)
	return funcs
}

func bindPackageReadOnlyGuardedFuncs(base, funcs template.FuncMap, state *PackageState) {
	funcs["has"] = func(needle, haystack interface{}) (bool, error) {
		return hasWithState(state, needle, haystack)
	}
	funcs["deepEqual"] = func(a, b interface{}) (bool, error) {
		if err := state.checkDeadline(); err != nil {
			return false, err
		}
		b1, n1, m1, err := checkContainerValueFullStats("deepEqual", a, maxRenderedText)
		if err != nil {
			return false, err
		}
		b2, n2, m2, err := checkContainerValueFullStats("deepEqual", b, maxRenderedText)
		if err != nil {
			return false, err
		}
		if err := state.chargeTicks(max(n1+n2, (b1+b2)/4096)); err != nil {
			return false, err
		}
		return deepEqualCheaperFirst(a, b, deepEqualCost(b1, n1, m1), deepEqualCost(b2, n2, m2)), nil
	}
	funcs["dig"] = func(ps ...interface{}) (interface{}, error) {
		strBytes := 0
		for _, p := range ps {
			if s, ok := p.(string); ok {
				strBytes += len(s)
			}
		}
		if err := state.chargeTicks(max(1, len(ps)/16, strBytes/4096)); err != nil {
			return nil, err
		}
		return safeDig(ps...)
	}
	origGet := mustFunc[func(map[string]interface{}, string) interface{}](base, "get")
	funcs["get"] = func(d map[string]interface{}, key string) (interface{}, error) {
		if err := state.chargeTicks(max(1, len(key)/4096)); err != nil {
			return nil, err
		}
		return origGet(d, key), nil
	}
	origHasKey := mustFunc[func(map[string]interface{}, string) bool](base, "hasKey")
	funcs["hasKey"] = func(d map[string]interface{}, key string) (bool, error) {
		if err := state.chargeTicks(max(1, len(key)/4096)); err != nil {
			return false, err
		}
		return origHasKey(d, key), nil
	}
	funcs["semverCompare"] = func(constraint, version string) (bool, error) {
		if err := state.chargeTicks(max(1, (len(constraint)+len(version))/64)); err != nil {
			return false, err
		}
		return semverCompareBounded(constraint, version)
	}
	funcs["regexMatch"] = func(pattern, s string) (bool, error) {
		return regexMatchWithState(state, pattern, s)
	}
	funcs["contains"] = func(sub, s string) (bool, error) {
		if err := state.chargeTicks(max(1, (len(s)+len(sub))/4096)); err != nil {
			return false, err
		}
		return linearContains(s, sub, state)
	}
	for _, name := range sprigAffixCheckFuncs {
		orig := mustFunc[func(string, string) bool](base, name)
		fnName := name
		funcs[fnName] = func(a, s string) (bool, error) {
			if err := state.chargeTicks(max(1, (min(len(a), len(s))+1)/4096)); err != nil {
				return false, err
			}
			return orig(a, s), nil
		}
	}
}

func bindPackageRetainedSprigStringFuncs(base, funcs template.FuncMap, state *PackageState) {
	bindSprig1 := func(name string, factor int, cloneResult bool) {
		orig := mustFunc[func(string) string](base, name)
		funcs[name] = func(s string) (string, error) {
			if boundMultiply(len(s), factor) > maxRenderedText {
				return "", textResultLimit(name)
			}
			if err := state.chargeTicks(max(1, len(s)/4096)); err != nil {
				return "", err
			}
			res := orig(s)
			if len(res) > maxRenderedText {
				return "", textResultLimit(name)
			}
			if cloneResult {
				res = strings.Clone(res)
			}
			return res, state.chargeRetained(name, len(res))
		}
	}
	for _, name := range sprigIdentityStringFuncs {
		bindSprig1(name, 1, false)
	}
	origSHA := mustFunc[func(string) string](base, "sha256sum")
	funcs["sha256sum"] = func(s string) (string, error) {
		if len(s) > maxRenderedText {
			return "", textResultLimit("sha256sum")
		}
		if err := state.chargeTicks(max(1, len(s)/4096)); err != nil {
			return "", err
		}
		res := origSHA(s)
		return res, state.chargeRetained("sha256sum", len(res))
	}
	for _, name := range sprigDoubleStringFuncs {
		bindSprig1(name, 2, true)
	}
	for _, name := range sprigTrimAffixFuncs {
		orig := mustFunc[func(string, string) string](base, name)
		fnName := name
		funcs[fnName] = func(a, s string) (string, error) {
			if len(a) > maxRenderedText || len(s) > maxRenderedText {
				return "", textResultLimit(fnName)
			}
			if err := state.chargeTicks(max(1, (min(len(a), len(s))+1)/4096)); err != nil {
				return "", err
			}
			res := orig(a, s)
			return res, state.chargeRetained(fnName, len(res))
		}
	}
	origTrunc := mustFunc[func(int, string) string](base, "trunc")
	funcs["trunc"] = func(c int, s string) (string, error) {
		if err := state.chargeTicks(1); err != nil {
			return "", err
		}
		res := origTrunc(c, s)
		if len(res) > maxRenderedText {
			return "", textResultLimit("trunc")
		}
		return res, state.chargeRetained("trunc", len(res))
	}
	funcs["substr"] = func(start, end int, s string) (string, error) {
		if err := state.chargeTicks(1); err != nil {
			return "", err
		}
		res, err := safeSubstr(start, end, s)
		if err != nil {
			return "", err
		}
		if len(res) > maxRenderedText {
			return "", textResultLimit("substr")
		}
		return res, state.chargeRetained("substr", len(res))
	}
}

func safeSubstr(start, end int, s string) (string, error) {
	if start < 0 {
		if end < 0 || end > len(s) {
			return "", errors.New("substr: invalid slice bounds")
		}
		return s[:end], nil
	}
	if start > len(s) {
		return "", errors.New("substr: invalid slice bounds")
	}
	if end < 0 || end > len(s) {
		return s[start:], nil
	}
	if start > end {
		return "", errors.New("substr: invalid slice bounds")
	}
	return s[start:end], nil
}

func safeFirst(list interface{}) (interface{}, error) {
	if list == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(list)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, errors.New("first: input must be a list")
	}
	if rv.Len() == 0 {
		return nil, nil
	}
	return rv.Index(0).Interface(), nil
}

func safeLast(list interface{}) (interface{}, error) {
	if list == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(list)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, errors.New("last: input must be a list")
	}
	if rv.Len() == 0 {
		return nil, nil
	}
	return rv.Index(rv.Len() - 1).Interface(), nil
}

func safeDig(ps ...interface{}) (interface{}, error) {
	if len(ps) < 3 {
		return nil, errors.New("dig: needs at least three arguments")
	}
	dict, ok := ps[len(ps)-1].(map[string]interface{})
	if !ok {
		return nil, errors.New("dig: final argument must be a map")
	}
	def := ps[len(ps)-2]
	keys := make([]string, len(ps)-2)
	for i := range keys {
		k, ok := ps[i].(string)
		if !ok {
			return nil, errors.New("dig: key arguments must be strings")
		}
		keys[i] = k
	}
	cur := dict
	for i, k := range keys {
		val, exists := cur[k]
		if !exists {
			return def, nil
		}
		if i == len(keys)-1 {
			return val, nil
		}
		next, ok := val.(map[string]interface{})
		if !ok {
			return nil, errors.New("dig: intermediate value is not a map")
		}
		cur = next
	}
	return def, nil
}

func chargePackageResult(state *PackageState, name string, v interface{}) error {
	switch val := v.(type) {
	case string:
		return state.chargeRetained(name, len(val))
	case []string:
		bytes := len(val) * 16
		for _, item := range val {
			bytes += len(item)
		}
		return state.chargeRetained(name, bytes)
	case []int:
		return state.chargeRetained(name, len(val)*8)
	case map[string]string:
		bytes := len(val) * 48
		for k, item := range val {
			bytes += len(k) + len(item)
		}
		return state.chargeRetained(name, bytes)
	default:
		size, nodes, err := checkContainerValueStats(name, v, 0, 0, maxRenderedText)
		if tickErr := state.chargeTicks(max(1, nodes/64)); tickErr != nil {
			return tickErr
		}
		if err != nil {
			return err
		}
		return state.chargeRetained(name, size+64)
	}
}

func wrapPkg1[A, R any](base, funcs template.FuncMap, state *PackageState, names ...string) {
	for _, name := range names {
		orig, fnName := mustFunc[func(A) (R, error)](base, name), name
		funcs[fnName] = func(a A) (R, error) {
			var zero R
			if err := state.chargeTicks(1); err != nil {
				return zero, err
			}
			res, err := orig(a)
			if err != nil {
				return zero, err
			}
			return res, chargePackageResult(state, fnName, res)
		}
	}
}

func wrapPkg2[A, B, R any](base, funcs template.FuncMap, state *PackageState, names ...string) {
	for _, name := range names {
		orig, fnName := mustFunc[func(A, B) (R, error)](base, name), name
		funcs[fnName] = func(a A, b B) (R, error) {
			var zero R
			if err := state.chargeTicks(1); err != nil {
				return zero, err
			}
			res, err := orig(a, b)
			if err != nil {
				return zero, err
			}
			return res, chargePackageResult(state, fnName, res)
		}
	}
}

func wrapPkg3[A, B, C, R any](base, funcs template.FuncMap, state *PackageState, names ...string) {
	for _, name := range names {
		orig, fnName := mustFunc[func(A, B, C) (R, error)](base, name), name
		funcs[fnName] = func(a A, b B, c C) (R, error) {
			var zero R
			if err := state.chargeTicks(1); err != nil {
				return zero, err
			}
			res, err := orig(a, b, c)
			if err != nil {
				return zero, err
			}
			return res, chargePackageResult(state, fnName, res)
		}
	}
}

func wrapPkgVar[A, R any](base, funcs template.FuncMap, state *PackageState, names ...string) {
	for _, name := range names {
		orig, fnName := mustFunc[func(...A) (R, error)](base, name), name
		funcs[fnName] = func(args ...A) (R, error) {
			var zero R
			if err := state.chargeTicks(max(1, len(args)/16)); err != nil {
				return zero, err
			}
			res, err := orig(args...)
			if err != nil {
				return zero, err
			}
			return res, chargePackageResult(state, fnName, res)
		}
	}
}

func bindPackageRetainedKubocdFuncs(base, funcs template.FuncMap, state *PackageState) {
	funcs["b64enc"] = func(v string) (string, error) {
		if err := state.chargeTicks(max(1, len(v)/2048)); err != nil {
			return "", err
		}
		res, err := b64enc(v)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, "b64enc", res)
	}
	funcs["b64dec"] = func(v string) (string, error) {
		if err := state.chargeTicks(max(1, len(v)/256)); err != nil {
			return "", err
		}
		res, err := b64dec(v)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, "b64dec", res)
	}
	funcs[fnToYAML] = func(v interface{}) (string, error) {
		res, err := toYAMLWithLimit(v, maxRenderedText, nil, state)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, fnToYAML, res)
	}
	funcs[fnToJSON] = func(v interface{}) (string, error) {
		res, err := toJSONWithLimit(v, maxRenderedText, nil, state)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, fnToJSON, res)
	}
	funcs["fromYaml"] = func(str string) (map[string]interface{}, error) {
		res, err := fromYAMLWithState(state, str)
		if err != nil {
			return nil, err
		}
		return res, chargePackageResult(state, "fromYaml", res)
	}
	funcs["fromJson"] = func(str string) (map[string]interface{}, error) {
		res, err := fromJSONWithState(state, str)
		if err != nil {
			return nil, err
		}
		return res, chargePackageResult(state, "fromJson", res)
	}
	funcs["urlParse"] = func(v string) (map[string]interface{}, error) {
		if err := state.chargeTicks(max(1, len(v)/1024)); err != nil {
			return nil, err
		}
		res, err := urlParse(v)
		if err != nil {
			return nil, err
		}
		return res, chargePackageResult(state, "urlParse", res)
	}
	funcs["sortAlpha"] = func(list interface{}) ([]string, error) {
		res, err := sortAlphaListWithState(state, list)
		if err != nil {
			return nil, err
		}
		return res, chargePackageResult(state, "sortAlpha", res)
	}
	wrapPkg1[int, []int](base, funcs, state, "until")
	funcs["compact"] = func(list interface{}) ([]interface{}, error) {
		n, _ := sliceLen(list)
		if err := state.chargeTicks(max(1, n/16)); err != nil {
			return nil, err
		}
		res, err := compactList(list)
		if err != nil {
			return nil, err
		}
		return res, chargePackageResult(state, "compact", res)
	}
	funcs["trimAll"] = func(a, s string) (string, error) {
		if len(a) > maxRenderedText || len(s) > maxRenderedText {
			return "", textResultLimit("trimAll")
		}
		if err := state.chargeTicks(max(1, (len(a)+len(s))/4096)); err != nil {
			return "", err
		}
		res := trimAllLinear(a, s)
		return res, state.chargeRetained("trimAll", len(res))
	}
	wrapPkg2[int, string, string](base, funcs, state, "indent", "nindent")
	funcs["join"] = func(sep string, value interface{}) (string, error) {
		res, err := joinWithState(state, sep, value)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, "join", res)
	}
	funcs["imageRedirect"] = func(u string, scope map[string]interface{}) (map[string]interface{}, error) {
		res, err := imageRedirectWithLimit(u, scope, maxRenderedText, nil, state)
		if err != nil {
			return nil, err
		}
		return res, chargePackageResult(state, "imageRedirect", res)
	}
	funcs["split"] = func(sep, orig string) (map[string]string, error) {
		parts, err := linearSplit("split", sep, orig, -1, state)
		if err != nil {
			return nil, err
		}
		res := splitPartsToMap(parts)
		return res, chargePackageResult(state, "split", res)
	}
	funcs["splitList"] = func(sep, orig string) ([]string, error) {
		parts, err := linearSplit("splitList", sep, orig, -1, state)
		if err != nil {
			return nil, err
		}
		return parts, chargePackageResult(state, "splitList", parts)
	}
	funcs["replace"] = func(old, repl, source string) (string, error) {
		return linearReplaceAll(old, repl, source, maxRenderedText, nil, state)
	}
	funcs["regexReplaceAll"] = func(pattern, source, replacement string) (string, error) {
		return regexReplaceAllWithState(state, pattern, source, replacement)
	}
	funcs["splitn"] = func(sep string, n int, orig string) (map[string]string, error) {
		parts, err := linearSplit("splitn", sep, orig, n, state)
		if err != nil {
			return nil, err
		}
		res := splitPartsToMap(parts)
		return res, chargePackageResult(state, "splitn", res)
	}
	bindPackageFilterAndFormatFuncs(base, funcs, state)
}

func bindPackageFilterAndFormatFuncs(base, funcs template.FuncMap, state *PackageState) {
	wrapPkg3[int, int, int, []int](base, funcs, state, "untilStep")
	wrapPkgVar[int, string](base, funcs, state, "seq")
	funcs[fnPrint] = func(args ...interface{}) (string, error) {
		res, err := printTextWithState(state, false, args...)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, fnPrint, res)
	}
	funcs[fnPrintln] = func(args ...interface{}) (string, error) {
		res, err := printTextWithState(state, true, args...)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, fnPrintln, res)
	}
	funcs["quote"] = func(args ...interface{}) (string, error) {
		res, err := quoteValuesWithState(state, args...)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, "quote", res)
	}
	funcs["html"] = func(args ...interface{}) (string, error) {
		res, err := escapeBuiltinWithState(state, "html", template.HTMLEscaper, args...)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, "html", res)
	}
	funcs["js"] = func(args ...interface{}) (string, error) {
		res, err := escapeBuiltinWithState(state, "js", template.JSEscaper, args...)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, "js", res)
	}
	funcs["urlquery"] = func(args ...interface{}) (string, error) {
		res, err := escapeBuiltinWithState(state, "urlquery", template.URLQueryEscaper, args...)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, "urlquery", res)
	}
	funcs["keys"] = func(dicts ...map[string]interface{}) ([]string, error) {
		return keysWithLimit(nil, state, maxRenderedText, dicts...)
	}
	funcs["printf"] = func(format string, args ...interface{}) (string, error) {
		res, err := printfWithState(state, format, args...)
		if err != nil {
			return "", err
		}
		return res, chargePackageResult(state, "printf", res)
	}
	funcs["omit"] = func(d map[string]interface{}, keys ...string) (map[string]interface{}, error) {
		strBytes := 0
		for _, k := range keys {
			strBytes += len(k)
		}
		for k := range d {
			strBytes += len(k)
		}
		if err := state.chargeTicks(max(1, (len(d)+len(keys))/16, strBytes/4096)); err != nil {
			return nil, err
		}
		res, err := omitDict(d, keys...)
		if err != nil {
			return nil, err
		}
		return res, chargePackageResult(state, "omit", res)
	}
	funcs["without"] = func(list interface{}, omit ...interface{}) ([]interface{}, error) {
		n, strBytes := sliceStringStats(list)
		for _, item := range omit {
			if s, ok := item.(string); ok {
				strBytes += len(s)
			}
		}
		if err := state.chargeTicks(max(1, (n+len(omit))/16, strBytes/4096)); err != nil {
			return nil, err
		}
		res, err := without(list, omit...)
		if err != nil {
			return nil, err
		}
		return res, chargePackageResult(state, "without", res)
	}
}

// shownError is an error message that render errors keep as written: a
// message of a KuboCD function, which holds no template data.
type shownError struct {
	msg string
}

func (e *shownError) Error() string {
	return e.msg
}

func shownf(format string, args ...interface{}) error {
	return &shownError{msg: fmt.Sprintf(format, args...)}
}

// userFailError is an error authored inside a template with fail or required.
// Package templates keep it (capped in length), while untrusted Release
// parameter leaves withhold it when debug dumps are disabled.
type userFailError struct {
	msg string
}

func (e *userFailError) Error() string {
	return e.msg
}

// fail is the sprig function: it stops the render with msg.
func fail(msg string) (string, error) {
	return "", &userFailError{msg: msg}
}

// required returns val, or an error carrying msg when val is nil or an empty
// string.
func required(msg string, val interface{}) (interface{}, error) {
	if val == nil {
		return val, &userFailError{msg: msg}
	}
	if s, ok := val.(string); ok && s == "" {
		return val, &userFailError{msg: msg}
	}
	return val, nil
}

// Tier 1 scalar-only formatting builtins.

func releasePrintText(args ...interface{}) (string, error) {
	return releasePrintBound(nil, false, args...)
}

func releasePrintlnText(args ...interface{}) (string, error) {
	return releasePrintBound(nil, true, args...)
}

func releasePrintfText(format string, args ...interface{}) (string, error) {
	return releasePrintfBound(nil, format, args...)
}

func releasePrintBound(state *ReleaseState, newline bool, args ...interface{}) (string, error) {
	name := fnPrint
	if newline {
		name = fnPrintln
	}
	for _, arg := range args {
		if !isScalarValue(arg) {
			return "", &limitError{msg: name + ": only scalar arguments are allowed"}
		}
	}
	size := boundedArgsSize(args, newline)
	if size > maxReleaseDerivedString {
		return "", textBoundLimitFor(name, maxReleaseDerivedString)
	}
	if err := state.chargeAlloc(name, size); err != nil {
		return "", err
	}
	if newline {
		return fmt.Sprintln(args...), nil
	}
	return fmt.Sprint(args...), nil
}

func releasePrintfBound(state *ReleaseState, format string, args ...interface{}) (string, error) {
	size, err := releasePrintfSize(format, args)
	if err != nil {
		return "", err
	}
	if err := state.chargeAlloc("printf", size); err != nil {
		return "", err
	}
	return fmt.Sprintf(format, args...), nil
}

func releaseQuoteBound(state *ReleaseState, args ...interface{}) (string, error) {
	for _, arg := range args {
		if !isScalarValue(arg) {
			return "", &limitError{msg: "quote: only scalar arguments are allowed"}
		}
	}
	total := 0
	walkState := &sizeWalkState{ancestors: make(map[visitKey]bool)}
	for i, arg := range args {
		if arg == nil {
			continue
		}
		if i > 0 {
			total = boundAdd(total, 1)
		}
		vs := plainSizeWalk(reflect.ValueOf(arg), formatDirective{verb: 'q'}, 0, walkState)
		total = boundAdd(total, vs.size)
		if total > maxReleaseDerivedString {
			return "", textBoundLimitFor("quote", maxReleaseDerivedString)
		}
	}
	if err := state.chargeAlloc("quote", total); err != nil {
		return "", err
	}
	return sprigQuote(args...), nil
}

func releaseJoinBound(state *ReleaseState, separator string, value interface{}) (string, error) {
	if value != nil {
		v := reflect.ValueOf(value)
		if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
			if v.Len() > maxContainerEntries {
				return "", &limitError{msg: fmt.Sprintf("join: exceeds the maximum of %d items", maxContainerEntries)}
			}
			for i := 0; i < v.Len(); i++ {
				if !isScalarValue(v.Index(i).Interface()) {
					return "", &limitError{msg: "join: list items must be scalars"}
				}
			}
		} else if !isScalarValue(value) {
			return "", &limitError{msg: "join: input must be a scalar or list of scalars"}
		}
	}
	size := joinSize(separator, value)
	if size > maxReleaseDerivedString {
		return "", textBoundLimitFor("join", maxReleaseDerivedString)
	}
	if err := state.chargeAlloc("join", size); err != nil {
		return "", err
	}
	return sprigJoin(separator, value), nil
}

// Tier 2 formatting and escaper builtins.

func containerFormatTicks(nodes, mapEntries int) int {
	return nodes/8 + mapEntries/4
}

// printf is fmt.Sprintf, like the text/template builtin, except that it
// refuses the %p verb and results whose bound exceeds maxRenderedText.
func printf(format string, args ...interface{}) (string, error) {
	return printfWithState(nil, format, args...)
}

func printfWithState(state *PackageState, format string, args ...interface{}) (string, error) {
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	size, nodes, mapEntries, pointer, badIndex := printfSizeCheckedWithStats(format, args)
	if err := state.chargeTicks(max(1, len(format)/1024, len(args)/16, containerFormatTicks(nodes, mapEntries))); err != nil {
		return "", err
	}
	if pointer {
		return "", shownf("printf: the %%p verb is not allowed")
	}
	if badIndex {
		return "", &limitError{msg: "printf: unclosed or oversized positional argument index"}
	}
	if size > maxRenderedText {
		return "", textBoundLimit("printf")
	}
	return fmt.Sprintf(format, args...), nil
}

// printText replaces the text/template print builtin with bounded size, depth, and cycle checks.
func printText(args ...interface{}) (string, error) {
	return printTextWithState(nil, false, args...)
}

// printlnText replaces the text/template println builtin with bounded size, depth, and cycle checks.
func printlnText(args ...interface{}) (string, error) {
	return printTextWithState(nil, true, args...)
}

func printTextWithState(state *PackageState, newline bool, args ...interface{}) (string, error) {
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	name := fnPrint
	if newline {
		name = fnPrintln
	}
	size, nodes, mapEntries := boundedArgsStats(args, newline)
	if err := state.chargeTicks(max(1, len(args)/16, containerFormatTicks(nodes, mapEntries))); err != nil {
		return "", err
	}
	if size > maxRenderedText {
		return "", textBoundLimit(name)
	}
	if newline {
		return fmt.Sprintln(args...), nil
	}
	return fmt.Sprint(args...), nil
}

func htmlEscapeBounded(args ...interface{}) (string, error) {
	return escapeBuiltinWithState(nil, "html", template.HTMLEscaper, args...)
}

func jsEscapeBounded(args ...interface{}) (string, error) {
	return escapeBuiltinWithState(nil, "js", template.JSEscaper, args...)
}

func urlQueryEscapeBounded(args ...interface{}) (string, error) {
	return escapeBuiltinWithState(nil, "urlquery", template.URLQueryEscaper, args...)
}

func escapeBuiltinWithState(state *PackageState, name string, fn func(...interface{}) string, args ...interface{}) (string, error) {
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	size, nodes, mapEntries := boundedArgsStats(args, false)
	if err := state.chargeTicks(max(1, len(args)/16, size/4096, containerFormatTicks(nodes, mapEntries))); err != nil {
		return "", err
	}
	if size > maxRenderedText {
		return "", textBoundLimit(name)
	}
	if size > maxRenderedText/6 && exceedsEscapedTextBound(name, args, size) {
		return "", textResultLimit(name)
	}
	res := fn(args...)
	if len(res) > maxRenderedText {
		return "", textResultLimit(name)
	}
	return res, nil
}

func isURLQuerySafeByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') ||
		b == '-' || b == '_' || b == '.' || b == '~' || b == ' '
}

func stringEscapedDelta(name, s string, limit int, extra *int) bool {
	if name == "js" {
		for i := 0; i < len(s); {
			b := s[i]
			if b < 0x80 {
				switch {
				case b == '\\' || b == '\'' || b == '"':
					*extra++
				case b < 0x20 || b == '<' || b == '>' || b == '&' || b == '=':
					*extra += 5
				}
				i++
			} else {
				r, width := utf8.DecodeRuneInString(s[i:])
				if r == utf8.RuneError && width == 1 {
					// Invalid UTF-8 byte is replaced by \uFFFD (6 ASCII bytes).
					*extra += 5
				} else if !unicode.IsPrint(r) {
					escLen := 6
					if r >= 0x10000 {
						escLen = 10
					}
					if escLen > width {
						*extra += escLen - width
					}
				}
				i += width
			}
			if *extra > limit {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if name == "html" {
			switch b {
			case '&', '\'', '"':
				*extra += 4
			case '<', '>':
				*extra += 3
			case 0:
				*extra += 2
			}
		} else if name == "urlquery" && !isURLQuerySafeByte(b) {
			*extra += 2
		}
		if *extra > limit {
			return true
		}
	}
	return false
}

func walkEscapedValueBound(name string, v interface{}, depth int, nodes *int, limit int, extra *int) bool {
	if v == nil || depth > maxTemplateDepth {
		return false
	}
	*nodes++
	if *nodes > maxTemplateNodes {
		return true
	}
	switch x := v.(type) {
	case string:
		return stringEscapedDelta(name, x, limit, extra)
	case []string:
		for _, item := range x {
			if stringEscapedDelta(name, item, limit, extra) {
				return true
			}
		}
		return false
	case []interface{}:
		for _, item := range x {
			if walkEscapedValueBound(name, item, depth+1, nodes, limit, extra) {
				return true
			}
		}
		return false
	case map[string]interface{}:
		for k, val := range x {
			if stringEscapedDelta(name, k, limit, extra) ||
				walkEscapedValueBound(name, val, depth+1, nodes, limit, extra) {
				return true
			}
		}
		return false
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Interface || rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return false
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.String:
		return stringEscapedDelta(name, rv.String(), limit, extra)
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return false
		}
		for i := 0; i < rv.Len(); i++ {
			if walkEscapedValueBound(name, rv.Index(i).Interface(), depth+1, nodes, limit, extra) {
				return true
			}
		}
	case reflect.Map:
		iter := rv.MapRange()
		for iter.Next() {
			if walkEscapedValueBound(name, iter.Key().Interface(), depth+1, nodes, limit, extra) ||
				walkEscapedValueBound(name, iter.Value().Interface(), depth+1, nodes, limit, extra) {
				return true
			}
		}
	}
	return false
}

func exceedsEscapedTextBound(name string, args []interface{}, baseSize int) bool {
	extra := 0
	nodes := 0
	limit := maxRenderedText - baseSize
	for _, arg := range args {
		if walkEscapedValueBound(name, arg, 0, &nodes, limit, &extra) {
			return true
		}
	}
	return false
}

func boundedArgsSize(args []interface{}, addNewline bool) int {
	size, _, _ := boundedArgsStats(args, addNewline)
	return size
}

func boundedArgsStats(args []interface{}, addNewline bool) (total int, nodes int, mapEntries int) {
	if addNewline {
		total = 1
	}
	state := &sizeWalkState{ancestors: make(map[visitKey]bool)}
	for i, arg := range args {
		if i > 0 {
			total = boundAdd(total, 1)
		}
		vs := plainSizeWalk(reflect.ValueOf(arg), formatDirective{verb: 'v'}, 0, state)
		total = boundAdd(total, vs.size)
		if total > maxRenderedText {
			return saturatedBound, state.nodes, state.mapEntries
		}
	}
	return total, state.nodes, state.mapEntries
}

var (
	sprigJoin          = sprig.TxtFuncMap()["join"].(func(string, interface{}) string)
	sprigIndent        = sprig.TxtFuncMap()["indent"].(func(int, string) string)
	sprigNindent       = sprig.TxtFuncMap()["nindent"].(func(int, string) string)
	sprigDict          = sprig.TxtFuncMap()["dict"].(func(...interface{}) map[string]interface{})
	sprigList          = sprig.TxtFuncMap()["list"].(func(...interface{}) []interface{})
	sprigQuote         = sprig.TxtFuncMap()["quote"].(func(...interface{}) string)
	sprigB64dec        = sprig.TxtFuncMap()["b64dec"].(func(string) string)
	sprigSortAlpha     = sprig.TxtFuncMap()["sortAlpha"].(func(interface{}) []string)
	sprigCompact       = sprig.TxtFuncMap()["compact"].(func(interface{}) []interface{})
	sprigOmit          = sprig.TxtFuncMap()["omit"].(func(map[string]interface{}, ...string) map[string]interface{})
	sprigSemverCompare = sprig.TxtFuncMap()["semverCompare"].(func(string, string) (bool, error))
)

// checkContainerValue verifies that v has no cycles and stays within
// maxTemplateDepth, maxTemplateNodes, and maxRenderedText.
func checkContainerValue(name string, v interface{}) error {
	_, err := checkContainerValueSize(name, v, maxRenderedText)
	return err
}

func checkContainerValueSize(name string, v interface{}, maxBytes int) (int, error) {
	bytes, _, err := checkContainerValueStats(name, v, 0, 0, maxBytes)
	return bytes, err
}

func checkContainerValueFullStats(name string, v interface{}, maxBytes int) (int, int, int, error) {
	state := &serializeBoundState{
		ancestors: make(map[visitKey]bool),
		maxBytes:  maxBytes,
		maxNodes:  maxTemplateNodes,
		maxDepth:  maxTemplateDepth,
	}
	if err := state.walk(name, reflect.ValueOf(v), 0); err != nil {
		return 0, state.nodes, state.mapEntries, err
	}
	return state.bytes, state.nodes, state.mapEntries, nil
}

func checkContainerValueStats(name string, v interface{}, startDepth int, targetMapPtr uintptr, maxBytes int) (int, int, error) {
	state := &serializeBoundState{
		ancestors: make(map[visitKey]bool),
		maxBytes:  maxBytes,
		maxNodes:  maxTemplateNodes,
		maxDepth:  maxTemplateDepth,
		forbidPtr: targetMapPtr,
	}
	if err := state.walk(name, reflect.ValueOf(v), startDepth); err != nil {
		return 0, state.nodes, err
	}
	return state.bytes, state.nodes, nil
}

type serializeBoundState struct {
	ancestors  map[visitKey]bool
	nodes      int
	mapEntries int
	bytes      int
	maxBytes   int
	maxNodes   int
	maxDepth   int
	forbidPtr  uintptr
}

func (s *serializeBoundState) addBytes(name string, n int) error {
	if n > s.maxBytes-s.bytes {
		return textBoundLimitFor(name, s.maxBytes)
	}
	s.bytes += n
	return nil
}

func (s *serializeBoundState) walk(name string, v reflect.Value, depth int) error {
	if depth > s.maxDepth {
		return &limitError{msg: fmt.Sprintf("%s: value exceeds the maximum nesting depth of %d", name, s.maxDepth)}
	}
	s.nodes++
	if s.nodes > s.maxNodes {
		return &limitError{msg: fmt.Sprintf("%s: value exceeds the maximum node count of %d", name, s.maxNodes)}
	}
	for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
		if v.IsNil() {
			return s.addBytes(name, 4)
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		return s.addBytes(name, 4)
	}
	switch v.Kind() {
	case reflect.String:
		return s.addBytes(name, v.Len()+2)
	case reflect.Bool:
		return s.addBytes(name, 5)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return s.addBytes(name, 24)
	case reflect.Map:
		return s.walkMap(name, v, depth)
	case reflect.Slice, reflect.Array:
		return s.walkSeq(name, v, depth)
	default:
		return s.addBytes(name, 32)
	}
}

func (s *serializeBoundState) walkMap(name string, v reflect.Value, depth int) error {
	if v.IsNil() {
		return s.addBytes(name, 4)
	}
	ptr := v.Pointer()
	if s.forbidPtr != 0 && ptr == s.forbidPtr {
		return &limitError{msg: fmt.Sprintf("%s: cyclic data structure is not allowed", name)}
	}
	key := visitKey{kind: reflect.Map, ptr: ptr}
	if s.ancestors[key] {
		return &limitError{msg: fmt.Sprintf("%s: cyclic data structure is not allowed", name)}
	}
	s.ancestors[key] = true
	defer delete(s.ancestors, key)
	if err := s.addBytes(name, 2); err != nil {
		return err
	}
	var keyBytes uint64
	visitedKeys := 0
	defer func() {
		s.mapEntries += mapSortUnits(max(visitedKeys, v.Len()), keyBytes)
	}()
	iter := v.MapRange()
	for iter.Next() {
		visitedKeys++
		keyBytes += reflectMapKeyBytes(iter.Key())
		if err := s.walk(name, iter.Key(), depth+1); err != nil {
			return err
		}
		if err := s.addBytes(name, 2); err != nil {
			return err
		}
		if err := s.walk(name, iter.Value(), depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (s *serializeBoundState) walkSeq(name string, v reflect.Value, depth int) error {
	if v.Kind() == reflect.Slice && v.IsNil() {
		return s.addBytes(name, 4)
	}
	if v.Kind() == reflect.Slice && v.Len() > 0 {
		key := visitKey{kind: reflect.Slice, ptr: v.Pointer(), len: v.Len()}
		if s.ancestors[key] {
			return &limitError{msg: fmt.Sprintf("%s: cyclic data structure is not allowed", name)}
		}
		s.ancestors[key] = true
		defer delete(s.ancestors, key)
	}
	if err := s.addBytes(name, 2); err != nil {
		return err
	}
	for i := 0; i < v.Len(); i++ {
		if err := s.walk(name, v.Index(i), depth+1); err != nil {
			return err
		}
		if err := s.addBytes(name, 1); err != nil {
			return err
		}
	}
	return nil
}

func makeDict(v ...interface{}) (map[string]interface{}, error) {
	return makeDictWithState(nil, v...)
}

func makeDictWithState(pkg *PackageState, v ...interface{}) (map[string]interface{}, error) {
	if err := pkg.checkDeadline(); err != nil {
		return nil, err
	}
	pairs := (len(v) + 1) / 2
	if pairs > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("dict: exceeds the maximum of %d entries", maxContainerEntries)}
	}
	state := &serializeBoundState{
		ancestors: make(map[visitKey]bool),
		maxBytes:  maxRenderedText,
		maxNodes:  maxTemplateNodes,
		maxDepth:  maxTemplateDepth,
	}
	keyBytes, keyNodes, keyMapEntries := 0, 0, 0
	for i := 0; i < len(v); i += 2 {
		ks, kn, km := plainSizeWithStats(reflect.ValueOf(v[i]), formatDirective{verb: 'v'})
		keyNodes += kn
		keyMapEntries += km
		if ks.size > maxRenderedText {
			if err := pkg.chargeTicks(max(1, state.nodes/64, containerFormatTicks(keyNodes, keyMapEntries))); err != nil {
				return nil, err
			}
			return nil, textResultLimit("dict")
		}
		keyBytes = boundAdd(keyBytes, ks.size)
		if keyBytes > maxRenderedText {
			if err := pkg.chargeTicks(max(1, state.nodes/64, containerFormatTicks(keyNodes, keyMapEntries))); err != nil {
				return nil, err
			}
			return nil, textResultLimit("dict")
		}
		if i+1 < len(v) {
			if err := state.walk("dict", reflect.ValueOf(v[i+1]), 1); err != nil {
				return nil, err
			}
		}
	}
	if err := pkg.chargeTicks(max(1, state.nodes/64, containerFormatTicks(keyNodes, keyMapEntries))); err != nil {
		return nil, err
	}
	if err := pkg.chargeRetained("dict", pairs*64+keyBytes+state.bytes); err != nil {
		return nil, err
	}
	return sprigDict(v...), nil
}

func makeList(v ...interface{}) ([]interface{}, error) {
	return makeListWithState(nil, v...)
}

func makeListWithState(pkg *PackageState, v ...interface{}) ([]interface{}, error) {
	if len(v) > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("list: exceeds the maximum of %d items", maxContainerEntries)}
	}
	state := &serializeBoundState{
		ancestors: make(map[visitKey]bool),
		maxBytes:  maxRenderedText,
		maxNodes:  maxTemplateNodes,
		maxDepth:  maxTemplateDepth,
	}
	for _, item := range v {
		if err := state.walk("list", reflect.ValueOf(item), 1); err != nil {
			return nil, err
		}
	}
	if err := pkg.chargeTicks(max(1, state.nodes/64)); err != nil {
		return nil, err
	}
	if err := pkg.chargeRetained("list", len(v)*32+state.bytes); err != nil {
		return nil, err
	}
	return sprigList(v...), nil
}

func setDict(d map[string]interface{}, key string, value interface{}) (map[string]interface{}, error) {
	return setDictWithState(nil, d, key, value)
}

func setDictWithState(
	pkg *PackageState, d map[string]interface{}, key string, value interface{},
) (map[string]interface{}, error) {
	if d == nil {
		return nil, shownf("set: target dictionary is nil")
	}
	if len(key) > maxRenderedText {
		return nil, textResultLimit("set")
	}
	if _, exists := d[key]; !exists && len(d) >= maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("set: exceeds the maximum of %d entries", maxContainerEntries)}
	}
	ptr := reflect.ValueOf(d).Pointer()
	valBytes, valNodes, err := checkContainerValueStats("set", value, 1, ptr, maxRenderedText)
	if err != nil {
		return nil, err
	}
	if err := pkg.chargeTicks(max(1, valNodes/64, len(key)/4096)); err != nil {
		return nil, err
	}
	if err := pkg.chargeRetained("set", 64+len(key)+valBytes); err != nil {
		return nil, err
	}
	d[key] = value
	return d, nil
}

func sliceLen(v interface{}) (int, bool) {
	if v == nil {
		return 0, true
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		return rv.Len(), true
	}
	return 0, false
}

func sliceStringStats(v interface{}) (int, int) {
	if v == nil {
		return 0, 0
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return 0, 0
	}
	n := rv.Len()
	strBytes := 0
	limit := min(n, maxContainerEntries+1)
	for i := 0; i < limit; i++ {
		if s, ok := rv.Index(i).Interface().(string); ok {
			strBytes += len(s)
		}
	}
	return n, strBytes
}

func copySliceItems(v interface{}, extra int) []interface{} {
	if v == nil {
		return make([]interface{}, 0, extra)
	}
	rv := reflect.ValueOf(v)
	out := make([]interface{}, rv.Len(), rv.Len()+extra)
	for i := 0; i < rv.Len(); i++ {
		out[i] = rv.Index(i).Interface()
	}
	return out
}

func appendList(list interface{}, item interface{}) ([]interface{}, error) {
	return appendListWithState(nil, list, item)
}

func appendListWithState(pkg *PackageState, list interface{}, item interface{}) ([]interface{}, error) {
	n, ok := sliceLen(list)
	if !ok {
		return nil, shownf("append: input must be a list")
	}
	if n+1 > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("append: exceeds the maximum of %d items", maxContainerEntries)}
	}
	itemBytes, itemNodes, err := checkContainerValueStats("append", item, 1, 0, maxRenderedText)
	if err != nil {
		return nil, err
	}
	_, listNodes, err := checkContainerValueStats("append", list, 0, 0, maxRenderedText)
	if err != nil {
		return nil, err
	}
	if err := pkg.chargeTicks(max(1, (listNodes+itemNodes)/64)); err != nil {
		return nil, err
	}
	if err := pkg.chargeRetained("append", (n+1)*32+itemBytes); err != nil {
		return nil, err
	}
	out := copySliceItems(list, 1)
	return append(out, item), nil
}

func prependList(list interface{}, item interface{}) ([]interface{}, error) {
	return prependListWithState(nil, list, item)
}

func prependListWithState(pkg *PackageState, list interface{}, item interface{}) ([]interface{}, error) {
	n, ok := sliceLen(list)
	if !ok {
		return nil, shownf("prepend: input must be a list")
	}
	if n+1 > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("prepend: exceeds the maximum of %d items", maxContainerEntries)}
	}
	itemBytes, itemNodes, err := checkContainerValueStats("prepend", item, 1, 0, maxRenderedText)
	if err != nil {
		return nil, err
	}
	_, listNodes, err := checkContainerValueStats("prepend", list, 0, 0, maxRenderedText)
	if err != nil {
		return nil, err
	}
	if err := pkg.chargeTicks(max(1, (listNodes+itemNodes)/64)); err != nil {
		return nil, err
	}
	if err := pkg.chargeRetained("prepend", (n+1)*32+itemBytes); err != nil {
		return nil, err
	}
	out := make([]interface{}, 0, n+1)
	out = append(out, item)
	if list != nil {
		rv := reflect.ValueOf(list)
		for i := 0; i < rv.Len(); i++ {
			out = append(out, rv.Index(i).Interface())
		}
	}
	return out, nil
}

func concatLists(lists ...interface{}) (interface{}, error) {
	return concatListsWithState(nil, lists...)
}

func concatListsWithState(pkg *PackageState, lists ...interface{}) (interface{}, error) {
	total := 0
	state := &serializeBoundState{
		ancestors: make(map[visitKey]bool),
		maxBytes:  maxRenderedText,
		maxNodes:  maxTemplateNodes,
		maxDepth:  maxTemplateDepth,
	}
	for _, l := range lists {
		if l == nil {
			continue
		}
		rv := reflect.ValueOf(l)
		if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
			if rv.Len() > maxContainerEntries-total {
				return nil, &limitError{msg: fmt.Sprintf("concat: exceeds the maximum of %d items", maxContainerEntries)}
			}
			total += rv.Len()
		}
		if err := state.walk("concat", rv, 0); err != nil {
			return nil, err
		}
	}
	if err := pkg.chargeTicks(max(1, state.nodes/64)); err != nil {
		return nil, err
	}
	if err := pkg.chargeRetained("concat", total*32+state.bytes); err != nil {
		return nil, err
	}
	res := make([]interface{}, 0, total)
	for _, l := range lists {
		if l == nil {
			continue
		}
		rv := reflect.ValueOf(l)
		if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
			continue
		}
		for i := 0; i < rv.Len(); i++ {
			res = append(res, rv.Index(i).Interface())
		}
	}
	return res, nil
}

func compactList(list interface{}) ([]interface{}, error) {
	if list == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(list)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, errors.New("compact: input must be a list")
	}
	if rv.Len() > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("compact: exceeds the maximum of %d items", maxContainerEntries)}
	}
	return sprigCompact(list), nil
}

func trimAllLinear(cutset, s string) string {
	if s == "" || cutset == "" {
		return s
	}
	for i := 0; i < len(cutset); i++ {
		if cutset[i] >= utf8.RuneSelf {
			set := make(map[rune]struct{}, 16)
			for _, r := range cutset {
				set[r] = struct{}{}
			}
			return strings.TrimFunc(s, func(r rune) bool {
				_, ok := set[r]
				return ok
			})
		}
	}
	return strings.Trim(s, cutset)
}

func trimAllBounded(a, s string) (string, error) {
	if len(a) > maxRenderedText || len(s) > maxRenderedText {
		return "", textResultLimit("trimAll")
	}
	return trimAllLinear(a, s), nil
}

func uniqList(list interface{}) ([]interface{}, error) {
	return uniqListWithState(nil, list)
}

func deepEqualCost(bytes, nodes, mapEntries int) int {
	return max(1, nodes/4+mapEntries/2+bytes/4096)
}

// deepEqualCheaperFirst passes the lower-cost operand as v1 to reflect.DeepEqual
// so recursive map iteration and SwissTable key hashing are bounded by min(costA, costB).
func deepEqualCheaperFirst(a, b interface{}, costA, costB int) bool {
	if costB < costA {
		return reflect.DeepEqual(b, a)
	}
	return reflect.DeepEqual(a, b)
}

func hasWithState(state *PackageState, needle, haystack interface{}) (bool, error) {
	if err := state.checkDeadline(); err != nil {
		return false, err
	}
	b1, n1, m1, err := checkContainerValueFullStats("has", needle, maxRenderedText)
	if err != nil {
		return false, err
	}
	b2, n2, err := checkContainerValueStats("has", haystack, 0, 0, maxRenderedText)
	if err != nil {
		return false, err
	}
	if err := state.chargeTicks(max(n1+n2, (b1+b2)/4096)); err != nil {
		return false, err
	}
	if haystack == nil {
		return false, nil
	}
	hv := reflect.ValueOf(haystack)
	if hv.Kind() != reflect.Slice && hv.Kind() != reflect.Array {
		return false, errors.New("has: haystack must be a list")
	}
	needleScalar := withoutScalar(needle)
	needleCost := deepEqualCost(b1, n1, m1)
	for i := 0; i < hv.Len(); i++ {
		if i&255 == 0 {
			if err := state.checkDeadline(); err != nil {
				return false, err
			}
		}
		item := hv.Index(i).Interface()
		if needleScalar || withoutScalar(item) {
			if needleScalar && withoutScalar(item) && needle == item {
				return true, nil
			}
			continue
		}
		if err := state.checkDeadline(); err != nil {
			return false, err
		}
		ib, in, im, err := checkContainerValueFullStats("has", item, maxRenderedText)
		if err != nil {
			return false, err
		}
		itemCost := deepEqualCost(ib, in, im)
		if err := state.chargeTicks(min(needleCost, itemCost)); err != nil {
			return false, err
		}
		if deepEqualCheaperFirst(needle, item, needleCost, itemCost) {
			return true, nil
		}
	}
	return false, nil
}

func uniqListWithState(pkg *PackageState, list interface{}) ([]interface{}, error) {
	if err := pkg.checkDeadline(); err != nil {
		return nil, err
	}
	if list == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(list)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, shownf("uniq: the input must be a list")
	}
	if rv.Len() > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("uniq: exceeds the maximum of %d items", maxContainerEntries)}
	}
	inBytes, inNodes, err := checkContainerValueStats("uniq", list, 0, 0, maxRenderedText)
	if err != nil {
		return nil, err
	}
	if err := pkg.chargeTicks(max(1, inNodes/4, inBytes/4096)); err != nil {
		return nil, err
	}
	seen := make(map[interface{}]struct{})
	var complexSeen []interface{}
	var complexCosts []int
	out := make([]interface{}, 0, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		if i&255 == 0 {
			if err := pkg.checkDeadline(); err != nil {
				return nil, err
			}
		}
		item := rv.Index(i).Interface()
		iv := reflect.ValueOf(item)
		if item == nil || (iv.IsValid() && iv.Comparable()) {
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
			continue
		}
		if err := pkg.checkDeadline(); err != nil {
			return nil, err
		}
		itemBytes, itemNodes, itemMapEntries, err := checkContainerValueFullStats("uniq", item, maxRenderedText)
		if err != nil {
			return nil, err
		}
		itemCost := deepEqualCost(itemBytes, itemNodes, itemMapEntries)
		found := false
		for j, prev := range complexSeen {
			if err := pkg.checkDeadline(); err != nil {
				return nil, err
			}
			if err := pkg.chargeTicks(min(itemCost, complexCosts[j])); err != nil {
				return nil, err
			}
			if deepEqualCheaperFirst(item, prev, itemCost, complexCosts[j]) {
				found = true
				break
			}
		}
		if found {
			continue
		}
		if len(complexSeen) >= maxUniqComplexItems {
			return nil, &limitError{msg: fmt.Sprintf("uniq: exceeds the maximum of %d non-comparable items", maxUniqComplexItems)}
		}
		complexSeen = append(complexSeen, item)
		complexCosts = append(complexCosts, itemCost)
		out = append(out, item)
	}
	valBytes, err := checkContainerValueSize("uniq", out, maxRenderedText)
	if err != nil {
		return nil, err
	}
	if err := pkg.chargeRetained("uniq", len(out)*32+valBytes); err != nil {
		return nil, err
	}
	return out, nil
}

func omitDict(d map[string]interface{}, keys ...string) (map[string]interface{}, error) {
	if len(d) > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("omit: exceeds the maximum of %d entries", maxContainerEntries)}
	}
	return sprigOmit(d, keys...), nil
}

func quoteValues(str ...interface{}) (string, error) {
	return quoteValuesWithState(nil, str...)
}

func quoteValuesWithState(pkg *PackageState, str ...interface{}) (string, error) {
	if err := pkg.checkDeadline(); err != nil {
		return "", err
	}
	total := 0
	state := &sizeWalkState{ancestors: make(map[visitKey]bool)}
	for i, arg := range str {
		if arg == nil {
			continue
		}
		if i > 0 {
			total = boundAdd(total, 1)
		}
		vs := plainSizeWalk(reflect.ValueOf(arg), formatDirective{verb: 'q'}, 0, state)
		total = boundAdd(total, vs.size)
		if total > maxRenderedText {
			if err := pkg.chargeTicks(max(1, len(str)/16, containerFormatTicks(state.nodes, state.mapEntries))); err != nil {
				return "", err
			}
			return "", textBoundLimit("quote")
		}
	}
	if err := pkg.chargeTicks(max(1, len(str)/16, containerFormatTicks(state.nodes, state.mapEntries))); err != nil {
		return "", err
	}
	return sprigQuote(str...), nil
}

func b64enc(v string) (string, error) {
	return b64encWithLimit(v, maxRenderedText, nil)
}

func b64encWithLimit(v string, limit int, state *ReleaseState) (string, error) {
	n := base64.StdEncoding.EncodedLen(len(v))
	if n > limit {
		return "", textResultLimitFor("b64enc", limit)
	}
	if err := state.chargeAlloc("b64enc", n); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString([]byte(v)), nil
}

func b64dec(v string) (string, error) {
	return b64decWithLimit(v, maxRenderedText, nil)
}

func b64decWithLimit(v string, limit int, state *ReleaseState) (string, error) {
	decLen := base64.StdEncoding.DecodedLen(len(v))
	if len(v) > limit || decLen > limit {
		return "", textResultLimitFor("b64dec", limit)
	}
	if err := state.chargeAlloc("b64dec", decLen); err != nil {
		return "", err
	}
	return sprigB64dec(v), nil
}

func sortAlphaList(list interface{}) ([]string, error) {
	return sortAlphaListWithState(nil, list)
}

func sortAlphaListWithState(pkg *PackageState, list interface{}) ([]string, error) {
	if err := pkg.checkDeadline(); err != nil {
		return nil, err
	}
	if list == nil {
		return nil, nil
	}
	total, items, nodes, mapEntries := 0, 0, 0, 0
	rv := reflect.ValueOf(list)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		items = rv.Len()
		if items > maxContainerEntries {
			return nil, &limitError{msg: fmt.Sprintf("sortAlpha: exceeds the maximum of %d items", maxContainerEntries)}
		}
		state := &sizeWalkState{ancestors: make(map[visitKey]bool)}
		for i := 0; i < items; i++ {
			vs := plainSizeWalk(rv.Index(i), formatDirective{verb: 'v'}, 0, state)
			total = boundAdd(total, vs.size)
			if total > maxRenderedText {
				if err := pkg.chargeTicks(max(1, items/16, containerFormatTicks(state.nodes, state.mapEntries))); err != nil {
					return nil, err
				}
				return nil, textBoundLimit("sortAlpha")
			}
		}
		nodes, mapEntries = state.nodes, state.mapEntries
	} else {
		vs, n, m := plainSizeWithStats(rv, formatDirective{verb: 'v'})
		total, nodes, mapEntries = vs.size, n, m
		if total > maxRenderedText {
			if err := pkg.chargeTicks(max(1, containerFormatTicks(nodes, mapEntries))); err != nil {
				return nil, err
			}
			return nil, textBoundLimit("sortAlpha")
		}
	}
	if err := pkg.chargeTicks(max(1, items/16, containerFormatTicks(nodes, mapEntries))); err != nil {
		return nil, err
	}
	if s, ok := list.([]string); ok {
		cloned := slices.Clone(s)
		slices.Sort(cloned)
		return cloned, nil
	}
	return sprigSortAlpha(list), nil
}

func splitMap(sep, orig string) (map[string]string, error) {
	parts, err := linearSplit("split", sep, orig, -1, nil)
	if err != nil {
		return nil, err
	}
	return splitPartsToMap(parts), nil
}

func splitListBounded(sep, orig string) ([]string, error) {
	return linearSplit("splitList", sep, orig, -1, nil)
}

func splitnMap(sep string, n int, orig string) (map[string]string, error) {
	parts, err := linearSplit("splitn", sep, orig, n, nil)
	if err != nil {
		return nil, err
	}
	return splitPartsToMap(parts), nil
}

// textBoundLimit reports a potentially oversized result without template data.
func textBoundLimit(name string) error {
	return textBoundLimitFor(name, maxRenderedText)
}

func textBoundLimitFor(name string, limit int) error {
	return &limitError{msg: fmt.Sprintf("%s: the result can exceed %d bytes", name, limit)}
}

// textResultLimit reports an oversized function result without template data.
func textResultLimit(name string) error {
	return textResultLimitFor(name, maxRenderedText)
}

func textResultLimitFor(name string, limit int) error {
	return &limitError{msg: fmt.Sprintf("%s: the result is larger than %d bytes", name, limit)}
}

// join is the sprig function, except that it refuses results whose bound exceeds maxRenderedText.
func join(separator string, value interface{}) (string, error) {
	return joinWithState(nil, separator, value)
}

func joinWithState(pkg *PackageState, separator string, value interface{}) (string, error) {
	if err := pkg.checkDeadline(); err != nil {
		return "", err
	}
	n, _ := sliceLen(value)
	size, nodes, mapEntries := joinSizeStats(separator, value)
	if err := pkg.chargeTicks(max(1, n/16, len(separator)/4096, containerFormatTicks(nodes, mapEntries))); err != nil {
		return "", err
	}
	if size > maxRenderedText {
		return "", textBoundLimit("join")
	}
	return sprigJoin(separator, value), nil
}

// compileBoundedRegexMetrics parses and validates pattern with regexp/syntax
// before compiling, enforcing source length, compiled instruction, and rune-table caps.
func compileBoundedRegexMetrics(name, pattern string) (*regexp.Regexp, misc.RegexMetrics, error) {
	re, metrics, err := misc.CompileBoundedRegexMetrics(name, pattern, maxRegexPatternLen, maxRegexProgInst)
	if err != nil {
		if errors.Is(err, misc.ErrRegexLimit) {
			return nil, misc.RegexMetrics{}, &limitError{
				msg: strings.TrimPrefix(err.Error(), misc.ErrRegexLimit.Error()+": "),
			}
		}
		return nil, misc.RegexMetrics{}, err
	}
	return re, metrics, nil
}

func regexBudgetParams(metrics misc.RegexMetrics) (workLimit, tickDivisor int) {
	if metrics.Insts > regexSimpleProgInstThresh ||
		metrics.Runes > regexSimpleProgRuneThresh ||
		metrics.ParseCost > regexSimpleProgRuneThresh ||
		metrics.HasUnboundedRestartRisk {
		return maxComplexRegexWorkUnits, regexComplexTicksDivisor
	}
	return maxRegexWorkUnits, regexWorkTicksDivisor
}

func effectiveRegexPasses(metrics misc.RegexMetrics, passes int) int {
	if passes > 1 && metrics.HasUnboundedRestartRisk {
		return passes
	}
	return 1
}

func checkRegexWorkBudget(name string, patternLen, subjectLen int, metrics misc.RegexMetrics, passes int, state *PackageState) error {
	workLimit, tickDivisor := regexBudgetParams(metrics)
	effPasses := effectiveRegexPasses(metrics, passes)
	if metrics.Insts > 0 && subjectLen > (workLimit/effPasses)/metrics.Insts {
		return &limitError{msg: fmt.Sprintf("%s: input and pattern complexity exceed execution limit", name)}
	}
	if state != nil {
		work := subjectLen * metrics.Insts
		compileWork := max(patternLen*8, metrics.Insts*16, metrics.Runes*4, metrics.ParseCost*16)
		ticks := max(1, (compileWork+work*passes)/tickDivisor)
		if err := state.chargeTicks(ticks); err != nil {
			return err
		}
	}
	return nil
}

func regexMatchBounded(pattern, s string) (bool, error) {
	return regexMatchWithState(nil, pattern, s)
}

func regexMatchWithState(state *PackageState, pattern, s string) (bool, error) {
	if err := state.checkDeadline(); err != nil {
		return false, err
	}
	re, metrics, err := compileBoundedRegexMetrics("regexMatch", pattern)
	if err != nil {
		return false, err
	}
	if err := checkRegexWorkBudget("regexMatch", len(pattern), len(s), metrics, 1, state); err != nil {
		return false, err
	}
	return re.MatchString(s), nil
}

// regexReplaceAll is the sprig function, except that it enforces bounded regex
// compilation and refuses results whose bound exceeds maxRenderedText.
func regexReplaceAll(pattern, source, replacement string) (string, error) {
	return regexReplaceAllWithState(nil, pattern, source, replacement)
}

type regexAbortError struct {
	err error
}

const errRegexReplaceComplexity = "regexReplaceAll: input and pattern complexity exceed execution limit"

func chargeRegexReplaceMatchWork(
	state *PackageState,
	metrics misc.RegexMetrics,
	remaining, passes, dollars, costPerDollar, workLimit, tickDivisor int,
	workUsed, pendingTickWork *int,
) error {
	addedWork := 0
	if metrics.HasUnboundedRestartRisk {
		if metrics.Insts > 0 && remaining > ((workLimit-*workUsed)/passes)/metrics.Insts {
			return &limitError{msg: errRegexReplaceComplexity}
		}
		addedWork += remaining * metrics.Insts * passes
	} else if metrics.HasBranchOrOptional {
		stepWork := metrics.Insts * metrics.Insts
		if stepWork > (workLimit-*workUsed)/passes {
			return &limitError{msg: errRegexReplaceComplexity}
		}
		addedWork += stepWork * passes
	}
	*workUsed += addedWork
	if dollars > 0 {
		if dollars > (workLimit-*workUsed)/costPerDollar {
			return &limitError{msg: errRegexReplaceComplexity}
		}
		expandWork := dollars * costPerDollar
		*workUsed += expandWork
		addedWork += expandWork
	}
	if addedWork > 0 && state != nil {
		*pendingTickWork += addedWork
		if *pendingTickWork >= tickDivisor {
			ticks := *pendingTickWork / tickDivisor
			*pendingTickWork %= tickDivisor
			if err := state.chargeTicks(ticks); err != nil {
				return err
			}
		}
	}
	return nil
}

func regexSubexpCostPerDollar(re *regexp.Regexp) int {
	subexpNameBytes := 0
	for _, name := range re.SubexpNames() {
		subexpNameBytes += len(name)
	}
	return re.NumSubexp() + 1 + subexpNameBytes
}

func regexReplaceAllWithState(state *PackageState, pattern, source, replacement string) (res string, err error) {
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	re, metrics, err := compileBoundedRegexMetrics("regexReplaceAll", pattern)
	if err != nil {
		return "", err
	}
	if err := state.chargeTicks(len(replacement) / 4096); err != nil {
		return "", err
	}
	dollars := strings.Count(replacement, "$")
	passes := 1
	if dollars > 0 {
		passes = 2
	}
	if err := checkRegexWorkBudget("regexReplaceAll", len(pattern), len(source), metrics, passes, state); err != nil {
		return "", err
	}
	workLimit, tickDivisor := regexBudgetParams(metrics)
	workUsed := len(source) * metrics.Insts * effectiveRegexPasses(metrics, passes)
	pendingTickWork := 0
	costPerDollar := regexSubexpCostPerDollar(re)
	expansion, matched, matches := 0, 0, 0
	defer func() {
		if r := recover(); r != nil {
			if abort, ok := r.(regexAbortError); ok {
				res = ""
				err = abort.err
				return
			}
			panic(r)
		}
	}()
	firstPass := re.ReplaceAllStringFunc(source, func(match string) string {
		matches++
		if matches == 1 {
			if dlErr := state.checkDeadline(); dlErr != nil {
				panic(regexAbortError{err: dlErr})
			}
		} else if matches&15 == 0 {
			if tickErr := state.chargeTicks(1); tickErr != nil {
				panic(regexAbortError{err: tickErr})
			}
		}
		remaining := max(1, len(source)-matched)
		if workErr := chargeRegexReplaceMatchWork(
			state, metrics, remaining, passes, dollars, costPerDollar, workLimit, tickDivisor, &workUsed, &pendingTickWork,
		); workErr != nil {
			panic(regexAbortError{err: workErr})
		}
		expansion = boundAdd(expansion, boundAdd(len(replacement), boundMultiply(dollars, len(match))))
		matched += len(match)
		if expansion > maxRenderedText {
			panic(regexAbortError{err: textBoundLimit("regexReplaceAll")})
		}
		if dollars == 0 {
			return replacement
		}
		return ""
	})
	if pendingTickWork > 0 && state != nil {
		if err := state.chargeTicks(1); err != nil {
			return "", err
		}
	}
	// Literal replacement bytes already cover $$, even for an empty match.
	total := boundAdd(expansion, len(source)-matched)
	if total > maxRenderedText {
		return "", textBoundLimit("regexReplaceAll")
	}
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	switch {
	case matches == 0:
		res = source
	case dollars == 0:
		res = firstPass
	default:
		res = re.ReplaceAllString(source, replacement)
	}
	if state != nil {
		if err := chargePackageResult(state, "regexReplaceAll", res); err != nil {
			return "", err
		}
	}
	return res, nil
}

func semverCompareBounded(constraint, version string) (bool, error) {
	if len(constraint) > maxSemverConstraintLen {
		return false, &limitError{msg: fmt.Sprintf("semverCompare: constraint exceeds the maximum length of %d bytes", maxSemverConstraintLen)}
	}
	if len(version) > maxSemverVersionLen {
		return false, &limitError{msg: fmt.Sprintf("semverCompare: version exceeds the maximum length of %d bytes", maxSemverVersionLen)}
	}
	return sprigSemverCompare(constraint, version)
}

// checkIndentation checks whether indentation is valid within limit and returns exact result size.
func checkIndentation(name string, width int, value string, leadingNewline, limit int) (int, error) {
	if width < 0 {
		return 0, &limitError{msg: name + ": the indentation must not be negative"}
	}
	remaining := limit - leadingNewline
	lines := strings.Count(value, "\n") + 1
	if len(value) > remaining || width > (remaining-len(value))/lines {
		return 0, textResultLimitFor(name, limit)
	}
	return leadingNewline + len(value) + width*lines, nil
}

func indentWithLimit(name string, width int, value string, leadingNewline, limit int, state *ReleaseState) (string, error) {
	size, err := checkIndentation(name, width, value, leadingNewline, limit)
	if err != nil {
		return "", err
	}
	if err := state.chargeAlloc(name, size); err != nil {
		return "", err
	}
	if leadingNewline == 1 {
		return sprigNindent(width, value), nil
	}
	return sprigIndent(width, value), nil
}

// indent is the sprig function, except that it refuses negative widths and results beyond maxRenderedText.
func indent(width int, value string) (string, error) {
	return indentWithLimit("indent", width, value, 0, maxRenderedText, nil)
}

// nindent is the sprig function, except that it refuses negative widths and results beyond maxRenderedText.
func nindent(width int, value string) (string, error) {
	return indentWithLimit("nindent", width, value, 1, maxRenderedText, nil)
}

// replace is the sprig function, except that it refuses results beyond maxRenderedText.
func replace(old, replacement, source string) (string, error) {
	return replaceWithLimit(old, replacement, source, maxRenderedText, nil)
}

func replaceWithLimit(old, replacement, source string, limit int, state *ReleaseState) (string, error) {
	return linearReplaceAll(old, replacement, source, limit, state, nil)
}

// repeat checks the result size before repeating the string.
func repeat(count int, s string) (string, error) {
	return repeatWithLimit(count, s, maxRenderedText, nil, nil)
}

func repeatWithLimit(count int, s string, limit int, rel *ReleaseState, pkg *PackageState) (string, error) {
	if count < 0 {
		return "", &limitError{msg: "repeat: the count must not be negative"}
	}
	if len(s) > 0 && count > limit/len(s) {
		return "", textResultLimitFor("repeat", limit)
	}
	total := count * len(s)
	if err := rel.chargeAlloc("repeat", total); err != nil {
		return "", err
	}
	if err := pkg.chargeRetained("repeat", total); err != nil {
		return "", err
	}
	return strings.Repeat(s, count), nil
}

// maxUntil is the most items that until, untilStep and seq build, either way.
const maxUntil = 10000

var sprigUntil = sprig.TxtFuncMap()["until"].(func(int) []int)

// until is the sprig function, except that it refuses a count beyond
// maxUntil either way, as it allocates the whole list.
func until(count int) ([]int, error) {
	if count > maxUntil || count < -maxUntil {
		return nil, &limitError{msg: fmt.Sprintf("until: the count is beyond the limit of %d", maxUntil)}
	}
	return sprigUntil(count), nil
}

// sequenceCount counts an exclusive or inclusive range, saturating at maxUntil+1.
// Unsigned subtraction holds the full distance between any two ints, and the
// magnitude of a negative step, including MinInt, without signed overflow.
func sequenceCount(start, stop, step int, inclusive bool) int {
	if step == 0 || step > 0 && start > stop || step < 0 && start < stop {
		return 0
	}
	distance, stride := uint(stop)-uint(start), uint(step)
	if step < 0 {
		distance, stride = uint(start)-uint(stop), 0-uint(step)
	}
	if !inclusive {
		if distance == 0 {
			return 0
		}
		distance--
	}
	quotient := distance / stride
	if quotient >= maxUntil {
		return maxUntil + 1
	}
	return int(quotient) + 1
}

// untilStep keeps Sprig's exclusive stop and direction rules, with a bounded count.
func untilStep(start, stop, step int) ([]int, error) {
	count := sequenceCount(start, stop, step, false)
	if count > maxUntil {
		return nil, &limitError{msg: "untilStep: the count is beyond the limit of 10000"}
	}
	result := make([]int, count)
	for i := range result {
		result[i] = start
		if i+1 < count {
			start += step
		}
	}
	return result, nil
}

// seq keeps Sprig's inclusive end without computing end+1 or end-1.
func seq(params ...int) (string, error) {
	start, stop, step := 1, 0, 1
	switch len(params) {
	case 1:
		stop = params[0]
	case 2:
		start, stop = params[0], params[1]
	case 3:
		start, step, stop = params[0], params[1], params[2]
	default:
		return "", nil
	}
	if len(params) < 3 && stop < start {
		step = -1
	}
	// Sprig rejects a negative step when the end equals the start.
	if start == stop && step < 0 {
		return "", nil
	}
	count := sequenceCount(start, stop, step, true)
	if count > maxUntil {
		return "", &limitError{msg: "seq: the count is beyond the limit of 10000"}
	}
	var result strings.Builder
	for i := 0; i < count; i++ {
		if i > 0 {
			result.WriteByte(' ')
		}
		result.WriteString(strconv.Itoa(start))
		if i+1 < count {
			start += step
		}
	}
	return result.String(), nil
}

// without accepts only scalars, so its fresh list cannot share nested containers.
func without(list interface{}, omit ...interface{}) ([]interface{}, error) {
	value := reflect.ValueOf(list)
	if !value.IsValid() || value.Kind() != reflect.Slice && value.Kind() != reflect.Array {
		return nil, shownf("without: the input must be a list")
	}
	if value.Len() > maxContainerEntries || len(omit) > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("without: exceeds the maximum of %d items", maxContainerEntries)}
	}
	omitSet := make(map[interface{}]struct{}, len(omit))
	var omitFallback []interface{}
	for _, item := range omit {
		if !withoutScalar(item) {
			return nil, &limitError{msg: "without: the list items must be strings, numbers, booleans or null"}
		}
		if item == nil || reflect.TypeOf(item).Comparable() {
			omitSet[item] = struct{}{}
		} else {
			omitFallback = append(omitFallback, item)
		}
	}
	for i := 0; i < value.Len(); i++ {
		if !withoutScalar(value.Index(i).Interface()) {
			return nil, &limitError{msg: "without: the list items must be strings, numbers, booleans or null"}
		}
	}
	result := make([]interface{}, 0, value.Len())
	for i := 0; i < value.Len(); i++ {
		item := value.Index(i).Interface()
		if item == nil || reflect.TypeOf(item).Comparable() {
			if _, drop := omitSet[item]; drop {
				continue
			}
		} else if slices.ContainsFunc(omitFallback, func(other interface{}) bool { return reflect.DeepEqual(item, other) }) {
			continue
		}
		result = append(result, item)
	}
	return result, nil
}

func withoutScalar(value interface{}) bool {
	if value == nil {
		return true
	}
	switch reflect.TypeOf(value).Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return true
	default:
		return false
	}
}

var sprigURLParse = sprig.TxtFuncMap()["urlParse"].(func(string) map[string]interface{})

// urlParse is the sprig function, except that an invalid URL is an error
// without the URL, which can hold credentials.
func urlParse(v string) (map[string]interface{}, error) {
	return urlParseWithLimit(v, maxRenderedText, nil)
}

func urlParseWithLimit(v string, limit int, state *ReleaseState) (map[string]interface{}, error) {
	if len(v) > limit {
		return nil, textResultLimitFor("urlParse", limit)
	}
	if _, err := url.Parse(v); err != nil {
		return nil, shownf("urlParse: invalid URL")
	}
	if err := state.chargeAlloc("urlParse", len(v)+256); err != nil {
		return nil, err
	}
	return sprigURLParse(v), nil
}

// keys returns the keys of the given dicts, sorted. A key present in several
// dicts appears once per dict.
func keys(dicts ...map[string]interface{}) ([]string, error) {
	return keysWithLimit(nil, nil, maxRenderedText, dicts...)
}

func keysWithLimit(rel *ReleaseState, pkg *PackageState, limit int, dicts ...map[string]interface{}) ([]string, error) {
	total := 0
	totalBytes := 0
	for _, dict := range dicts {
		if len(dict) > maxContainerEntries-total {
			return nil, &limitError{msg: fmt.Sprintf("keys: exceeds the maximum of %d items", maxContainerEntries)}
		}
		total += len(dict)
		for key := range dict {
			entryBytes := len(key) + 32
			if entryBytes > limit-totalBytes {
				return nil, textResultLimitFor("keys", limit)
			}
			totalBytes += entryBytes
		}
	}
	if err := rel.chargeScan("keys", totalBytes); err != nil {
		return nil, err
	}
	if err := rel.chargeAlloc("keys", totalBytes); err != nil {
		return nil, err
	}
	if err := pkg.chargeTicks(max(1, totalBytes/4096)); err != nil {
		return nil, err
	}
	if err := pkg.chargeRetained("keys", totalBytes); err != nil {
		return nil, err
	}
	k := make([]string, 0, total)
	for _, dict := range dicts {
		for key := range dict {
			k = append(k, key)
		}
	}
	slices.Sort(k)
	return k, nil
}

const maxDNSCallTimeout = 3 * time.Second

var (
	errDNSLookupsDisabled = shownf("resolveDNS is disabled by platform policy")
	lookupIPAddr          = net.DefaultResolver.LookupIPAddr
)

func resolveDNSDisabled(string) (string, error) {
	return "", errDNSLookupsDisabled
}

// resolveDNS returns the first address of a host name within maxDNSCallTimeout.
func resolveDNS(host string) (string, error) {
	return resolveDNSWithDeadline(host, nil)
}

func validateDNSHost(host string) error {
	if host == "" || len(host) > 253 {
		return shownf("resolveDNS: invalid host name")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" || len(trimmed) > 253 || net.ParseIP(trimmed) != nil {
		return shownf("resolveDNS: invalid host name")
	}
	for _, label := range strings.Split(trimmed, ".") {
		if len(label) == 0 || len(label) > 63 {
			return shownf("resolveDNS: invalid host name")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			if isAlphaNum {
				continue
			}
			if c == '-' && i > 0 && i+1 < len(label) {
				continue
			}
			return shownf("resolveDNS: invalid host name")
		}
	}
	return nil
}

func resolveDNSWithDeadline(host string, state *PackageState) (string, error) {
	if err := state.chargeDNSLookup(); err != nil {
		return "", err
	}
	if err := validateDNSHost(host); err != nil {
		return "", err
	}
	timeout := maxDNSCallTimeout
	if state != nil && !state.deadline.IsZero() {
		rem := time.Until(state.deadline)
		if rem <= 0 {
			return "", &timeoutError{msg: "template execution exceeded deadline"}
		}
		if rem < timeout {
			timeout = rem
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	addrs, err := lookupIPAddr(ctx, host)
	if err != nil {
		if state != nil {
			if derr := state.checkDeadline(); derr != nil {
				return "", &timeoutError{msg: derr.Error(), dns: true}
			}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "", &timeoutError{msg: "resolveDNS: lookup timed out", dns: true}
		}
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			if dnsErr.Timeout() {
				return "", &timeoutError{msg: "resolveDNS: lookup timed out", dns: true}
			}
			// The message of a DNSError quotes the host name, which can be data
			return "", shownf("resolveDNS: %s", dnsErr.Err)
		}
		return "", shownf("resolveDNS: lookup failed")
	}
	if state != nil {
		if derr := state.checkDeadline(); derr != nil {
			return "", &timeoutError{msg: derr.Error(), dns: true}
		}
	}
	if len(addrs) == 0 {
		return "", shownf("resolveDNS: no address")
	}
	sorted := slices.Clone(addrs)
	slices.SortFunc(sorted, compareIPAddr)
	return sorted[0].IP.String(), nil
}

// compareIPAddr orders IPv4 addresses before IPv6 addresses and compares
// addresses byte-wise within each family so resolveDNS returns a deterministic
// address regardless of DNS response rotation.
func compareIPAddr(a, b net.IPAddr) int {
	a4, b4 := a.IP.To4(), b.IP.To4()
	switch {
	case a4 != nil && b4 == nil:
		return -1
	case a4 == nil && b4 != nil:
		return 1
	}
	if c := bytes.Compare(a.IP.To16(), b.IP.To16()); c != 0 {
		return c
	}
	return strings.Compare(a.Zone, b.Zone)
}

// toYAML, fromYAML, toJSON and fromJSON come from Helm (pkg/engine/funcs.go),
// Copyright The Helm Authors, Apache License 2.0.

// toYAML takes a value, validates its cycle/depth/DAG/size bounds, marshals it to YAML,
// and returns an error on failure without leaking raw values.
func toYAML(v interface{}) (string, error) {
	return toYAMLWithLimit(v, maxRenderedText, nil, nil)
}

func toYAMLWithLimit(v interface{}, limit int, state *ReleaseState, pkg *PackageState) (string, error) {
	if err := pkg.checkDeadline(); err != nil {
		return "", err
	}
	size, nodes, mapEntries, err := checkContainerValueFullStats(fnToYAML, v, limit)
	if tickErr := pkg.chargeTicks(max(1, containerFormatTicks(nodes, mapEntries)*2, size/2048)); tickErr != nil {
		return "", tickErr
	}
	if err != nil {
		return "", err
	}
	if err := state.chargeScan(fnToYAML, max(size, containerFormatTicks(nodes, mapEntries)*4096)); err != nil {
		return "", err
	}
	if err := state.chargeAlloc(fnToYAML, size); err != nil {
		return "", err
	}
	jsonW := &limitedBytesWriter{limit: limit*2 + 4096 + 1, reportLimit: limit, name: fnToYAML}
	jsonEnc := json.NewEncoder(jsonW)
	jsonEnc.SetEscapeHTML(false)
	if err := jsonEnc.Encode(v); err != nil {
		if jsonW.err != nil {
			return "", jsonW.err
		}
		if errors.Is(err, ErrLimit) {
			return "", err
		}
		return "", shownf("toYaml: unable to marshal value")
	}
	yamlObj, err := decodeJSONValueForYAML(jsonW.buf.Bytes())
	if err != nil {
		return "", shownf("toYaml: unable to marshal value")
	}
	jsonW = nil
	yamlW := &limitedBytesWriter{limit: limit + 1, reportLimit: limit, name: fnToYAML}
	yamlEnc := yamlv2.NewEncoder(yamlW)
	if err := yamlEnc.Encode(yamlObj); err != nil {
		if yamlW.err != nil {
			return "", yamlW.err
		}
		return "", shownf("toYaml: unable to marshal value")
	}
	if err := yamlEnc.Close(); err != nil {
		if yamlW.err != nil {
			return "", yamlW.err
		}
		return "", shownf("toYaml: unable to marshal value")
	}
	out := strings.TrimSuffix(yamlW.buf.String(), "\n")
	if len(out) > limit {
		return "", textResultLimitFor(fnToYAML, limit)
	}
	if extra := len(out) - size; extra > 0 {
		if err := state.chargeAlloc(fnToYAML, extra); err != nil {
			return "", err
		}
	}
	return out, nil
}

func decodeJSONValueForYAML(data []byte) (interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return readJSONTokenForYAML(dec, 0)
}

func readJSONTokenForYAML(dec *json.Decoder, depth int) (interface{}, error) {
	if depth > maxTemplateDepth+2 {
		return nil, &limitError{msg: fmt.Sprintf("toYaml: value exceeds the maximum nesting depth of %d", maxTemplateDepth)}
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			m := make(map[string]interface{})
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := kt.(string)
				if !ok {
					return nil, errors.New("non-string JSON object key")
				}
				val, err := readJSONTokenForYAML(dec, depth+1)
				if err != nil {
					return nil, err
				}
				m[key] = val
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return m, nil
		case '[':
			items := []interface{}{}
			for dec.More() {
				item, err := readJSONTokenForYAML(dec, depth+1)
				if err != nil {
					return nil, err
				}
				items = append(items, item)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return items, nil
		default:
			return nil, errors.New("unexpected JSON delimiter")
		}
	case json.Number:
		if iv, err := v.Int64(); err == nil {
			return iv, nil
		}
		if uv, err := strconv.ParseUint(v.String(), 10, 64); err == nil {
			return uv, nil
		}
		return v.Float64()
	default:
		return v, nil
	}
}

// fromYAML converts a YAML document into a map[string]interface{}.
// Oversized inputs, colliding keys, invalid yaml.v3 documents, and overly deep
// or large YAML graphs are rejected before yaml.v2 runs.
func fromYAML(str string) (map[string]interface{}, error) {
	return fromYAMLWithState(nil, str)
}

func fromYAMLWithState(state *PackageState, str string) (map[string]interface{}, error) {
	if len(str) > maxRenderedText {
		return nil, textResultLimit("fromYaml")
	}
	if err := state.chargeTicks(max(1, len(str)/512)); err != nil {
		return nil, err
	}
	m := map[string]interface{}{}
	stats, err := misc.CheckYAMLKeysWithLimit([]byte(str), maxRenderedText)
	if tickErr := state.chargeTicks(max(1, stats.Nodes/2, stats.DecodedBytes/4096)); tickErr != nil {
		return nil, tickErr
	}
	if retErr := state.chargeRetained("fromYaml", stats.DecodedBytes); retErr != nil {
		return nil, retErr
	}
	switch {
	case errors.Is(err, misc.ErrYAMLTooDeep), errors.Is(err, misc.ErrYAMLTooManyNodes):
		return nil, &limitError{msg: fmt.Sprintf("fromYaml: the document %v", err)}
	case errors.Is(err, misc.ErrYAMLKeysCollide):
		return nil, shownf("fromYaml: the document %v", err)
	case errors.Is(err, misc.ErrYAMLKeyUnsupported):
		m["Error"] = fmt.Sprintf("fromYaml: the document %v", err)
		return m, nil
	case err != nil:
		m["Error"] = fmt.Sprintf("error converting YAML to JSON: %v", err)
		return m, nil
	}
	if stats.RootIsEmpty {
		return m, nil
	}
	if !stats.RootIsMapping {
		if stats.RootIsSequence {
			m["Error"] = "error unmarshaling JSON: while decoding JSON: json: cannot unmarshal array into Go value of type map[string]interface {}"
		} else {
			m["Error"] = "error unmarshaling JSON: while decoding JSON: json: cannot unmarshal non-object into Go value of type map[string]interface {}"
		}
		return m, nil
	}
	if err := yaml.Unmarshal([]byte(str), &m); err != nil {
		m["Error"] = err.Error()
		return m, nil
	}
	if m == nil {
		m = map[string]interface{}{}
	}
	if err := checkContainerValue("fromYaml", m); err != nil {
		return nil, err
	}
	return m, nil
}

type limitedBytesWriter struct {
	buf         bytes.Buffer
	limit       int
	reportLimit int
	name        string
	err         error
}

func (w *limitedBytesWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buf.Len() {
		report := w.reportLimit
		if report <= 0 {
			report = w.limit - 1
		}
		w.err = textResultLimitFor(w.name, report)
		return 0, w.err
	}
	return w.buf.Write(p)
}

// toJSON takes a value, validates its cycle/depth/DAG/size bounds, marshals it to JSON
// into a bounded writer, and returns an error on failure without leaking raw values.
func toJSON(v interface{}) (string, error) {
	return toJSONWithLimit(v, maxRenderedText, nil, nil)
}

func toJSONWithLimit(v interface{}, limit int, state *ReleaseState, pkg *PackageState) (string, error) {
	if err := pkg.checkDeadline(); err != nil {
		return "", err
	}
	size, nodes, mapEntries, err := checkContainerValueFullStats(fnToJSON, v, limit)
	if tickErr := pkg.chargeTicks(max(1, containerFormatTicks(nodes, mapEntries), size/4096)); tickErr != nil {
		return "", tickErr
	}
	if err != nil {
		return "", err
	}
	if err := state.chargeScan(fnToJSON, max(size, containerFormatTicks(nodes, mapEntries)*2048)); err != nil {
		return "", err
	}
	if err := state.chargeAlloc(fnToJSON, size); err != nil {
		return "", err
	}
	w := &limitedBytesWriter{limit: limit + 1, name: fnToJSON}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		if errors.Is(err, ErrLimit) {
			return "", err
		}
		return "", shownf("%s: unable to marshal value", fnToJSON)
	}
	out := strings.TrimSuffix(w.buf.String(), "\n")
	if len(out) > limit {
		return "", textResultLimitFor(fnToJSON, limit)
	}
	if extra := len(out) - size; extra > 0 {
		if err := state.chargeAlloc(fnToJSON, extra); err != nil {
			return "", err
		}
	}
	return out, nil
}

type boundedJSONDecoder struct {
	dec   *json.Decoder
	nodes int
}

func (d *boundedJSONDecoder) chargeNode() error {
	d.nodes++
	if d.nodes > maxTemplateNodes {
		return &limitError{msg: fmt.Sprintf("fromJson: value exceeds the maximum of %d elements", maxTemplateNodes)}
	}
	return nil
}

func (d *boundedJSONDecoder) readValue(depth int) (interface{}, error) {
	if depth > maxTemplateDepth {
		return nil, &limitError{msg: fmt.Sprintf("fromJson: value exceeds the maximum nesting depth of %d", maxTemplateDepth)}
	}
	if err := d.chargeNode(); err != nil {
		return nil, err
	}
	tok, err := d.dec.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		m := make(map[string]interface{})
		for d.dec.More() {
			kt, err := d.dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := kt.(string)
			if !ok {
				return nil, errors.New("non-string JSON object key")
			}
			val, err := d.readValue(depth + 1)
			if err != nil {
				return nil, err
			}
			m[key] = val
		}
		if _, err := d.dec.Token(); err != nil {
			return nil, err
		}
		return m, nil
	case '[':
		items := []interface{}{}
		for d.dec.More() {
			item, err := d.readValue(depth + 1)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		if _, err := d.dec.Token(); err != nil {
			return nil, err
		}
		return items, nil
	default:
		return nil, errors.New("unexpected JSON delimiter")
	}
}

const jsonErrorKey = "Error"

// fromJSON converts a JSON document into a map[string]interface{} while enforcing
// depth, node, and size bounds during streaming decode so hostile JSON cannot
// allocate millions of maps before rejection.
func fromJSON(str string) (map[string]interface{}, error) {
	return fromJSONWithState(nil, str)
}

func fromJSONWithState(state *PackageState, str string) (map[string]interface{}, error) {
	if len(str) > maxRenderedText {
		return nil, textResultLimit("fromJson")
	}
	if err := state.chargeTicks(max(1, len(str)/512)); err != nil {
		return nil, err
	}
	d := boundedJSONDecoder{dec: json.NewDecoder(strings.NewReader(str))}
	val, err := d.readValue(0)
	if tickErr := state.chargeTicks(max(1, d.nodes/4)); tickErr != nil {
		return nil, tickErr
	}
	if err != nil {
		if errors.Is(err, ErrLimit) {
			return nil, err
		}
		return map[string]interface{}{jsonErrorKey: err.Error()}, nil
	}
	if _, err := d.dec.Token(); !errors.Is(err, io.EOF) {
		msg := "invalid character after top-level value"
		if err != nil {
			msg = err.Error()
		}
		return map[string]interface{}{jsonErrorKey: msg}, nil
	}
	if val == nil {
		return map[string]interface{}{}, nil
	}
	m, ok := val.(map[string]interface{})
	if !ok {
		return map[string]interface{}{jsonErrorKey: "json: cannot unmarshal non-object into map[string]interface{}"}, nil
	}
	if err := checkContainerValue("fromJson", m); err != nil {
		return nil, err
	}
	return m, nil
}

// ImageRedirectsKey is the entry of the template model holding the image
// redirect table.
const ImageRedirectsKey = "ImageRedirects"

// ImageRedirectTable turns image redirects into the plain data imageRedirect
// reads from the template model.
func ImageRedirectTable(redirects []*v1alpha1.ImageRedirectSpec) []interface{} {
	table := make([]interface{}, 0, len(redirects))
	for _, r := range redirects {
		table = append(table, map[string]interface{}{
			"oldPrefix":        r.OldPrefix,
			"newPrefix":        r.NewPrefix,
			"imagePullPolicy":  r.ImagePullPolicy,
			"imagePullSecrets": slices.Clone(r.ImagePullSecrets),
		})
	}
	return table
}

// imageRedirect applies to url the first entry of the image redirect table of
// scope whose oldPrefix matches, and splits the resulting image reference. An
// empty newPrefix keeps the URL.
func imageRedirect(url string, scope map[string]interface{}) (map[string]interface{}, error) {
	return imageRedirectWithLimit(url, scope, maxRenderedText, nil, nil)
}

func applyMatchedImageRedirect(
	idx int,
	redirect map[string]interface{},
	origURL, cleanURL, oldPrefix, suffix string,
	limit, prefixLimit int,
	rel *ReleaseState,
	pkg *PackageState,
) (newURL, imagePullPolicy string, imagePullSecrets []string, err error) {
	newURL = cleanURL
	newPrefix, err := optionalString(redirect, "newPrefix")
	if err != nil {
		return "", "", nil, shownf("imageRedirect: entry %d of the image redirect table: %v", idx, err)
	}
	if len(newPrefix) > prefixLimit {
		return "", "", nil, &limitError{
			msg: fmt.Sprintf("imageRedirect: entry %d newPrefix exceeds the maximum length of %d bytes", idx, prefixLimit),
		}
	}
	if err := rel.chargeScan("imageRedirect", len(newPrefix)); err != nil {
		return "", "", nil, err
	}
	if err := pkg.chargeTicks(len(newPrefix) / 1024); err != nil {
		return "", "", nil, err
	}
	if newPrefix != "" {
		if len(newPrefix)+len(suffix) > limit {
			return "", "", nil, textResultLimitFor("imageRedirect", limit)
		}
		rewritten, applyErr := v1alpha1.ApplyOCIRedirectPrefix(oldPrefix, newPrefix, suffix)
		if applyErr != nil {
			return "", "", nil, shownf("imageRedirect: the redirected image reference is invalid, check the newPrefix of the matching redirect")
		}
		newURL = rewritten
		if len(newURL) > limit {
			return "", "", nil, textResultLimitFor("imageRedirect", limit)
		}
		if extra := len(newURL) - len(origURL); extra > 0 {
			if err := rel.chargeAlloc("imageRedirect", extra); err != nil {
				return "", "", nil, err
			}
		}
	}
	if imagePullPolicy, err = optionalString(redirect, "imagePullPolicy"); err != nil {
		return "", "", nil, shownf("imageRedirect: entry %d of the image redirect table: %v", idx, err)
	}
	if len(imagePullPolicy) > prefixLimit {
		return "", "", nil, &limitError{
			msg: fmt.Sprintf("imageRedirect: entry %d imagePullPolicy exceeds the maximum length of %d bytes", idx, prefixLimit),
		}
	}
	if err := rel.chargeScan("imageRedirect", len(imagePullPolicy)); err != nil {
		return "", "", nil, err
	}
	if err := rel.chargeAlloc("imageRedirect", len(imagePullPolicy)); err != nil {
		return "", "", nil, err
	}
	if err := pkg.chargeTicks(len(imagePullPolicy) / 1024); err != nil {
		return "", "", nil, err
	}
	imagePullSecrets, err = optionalBoundedStringList(redirect, "imagePullSecrets", maxImagePullSecrets, limit, rel, pkg)
	if err != nil {
		if errors.Is(err, ErrLimit) {
			return "", "", nil, err
		}
		return "", "", nil, shownf("imageRedirect: entry %d of the image redirect table: %v", idx, err)
	}
	return newURL, imagePullPolicy, imagePullSecrets, nil
}

func imageRedirectWithLimit(
	url string, scope map[string]interface{}, limit int, rel *ReleaseState, pkg *PackageState,
) (map[string]interface{}, error) {
	if err := pkg.checkDeadline(); err != nil {
		return nil, err
	}
	if len(url) > limit {
		return nil, textResultLimitFor("imageRedirect", limit)
	}
	if err := rel.chargeScan("imageRedirect", len(url)); err != nil {
		return nil, err
	}
	if err := rel.chargeAlloc("imageRedirect", len(url)*2+256); err != nil {
		return nil, err
	}
	table, ok := scope[ImageRedirectsKey].([]interface{})
	if !ok {
		return nil, shownf("imageRedirect: the scope has no image redirect table, pass the root context ('.' or '$')")
	}
	if len(table) > maxContainerEntries {
		return nil, &limitError{msg: fmt.Sprintf("imageRedirect: redirect table exceeds the maximum of %d entries", maxContainerEntries)}
	}
	if err := pkg.chargeTicks(max(1, len(url)/1024)); err != nil {
		return nil, err
	}
	cleanURL := v1alpha1.LowercaseOCIHost(url)
	if _, _, _, err := misc.DecodeOCIReference(cleanURL); err != nil {
		return nil, shownf("imageRedirect: the image reference is invalid")
	}
	preparedURL := v1alpha1.PrepareOCIRedirectTarget(cleanURL, false)
	newURL := cleanURL
	var imagePullSecrets []string
	imagePullPolicy := ""
	prefixLimit := min(limit, maxRedirectPrefixLen)
	scannedBytes := 0
	for idx, entry := range table {
		redirect, ok := entry.(map[string]interface{})
		if !ok {
			return nil, shownf("imageRedirect: entry %d of the image redirect table is not a map", idx)
		}
		oldPrefix, ok := redirect["oldPrefix"].(string)
		if !ok {
			return nil, shownf("imageRedirect: entry %d of the image redirect table has no oldPrefix", idx)
		}
		if len(oldPrefix) > prefixLimit {
			return nil, &limitError{msg: fmt.Sprintf("imageRedirect: entry %d oldPrefix exceeds the maximum length of %d bytes", idx, prefixLimit)}
		}
		stepBytes := len(oldPrefix) + 64
		scannedBytes += stepBytes
		if err := rel.chargeScan("imageRedirect", stepBytes); err != nil {
			return nil, err
		}
		if scannedBytes >= 1024 || idx&15 == 15 {
			if err := pkg.chargeTicks(max(1, scannedBytes/1024)); err != nil {
				return nil, err
			}
			scannedBytes = 0
		}
		matched, suffix := preparedURL.MatchPrefix(oldPrefix)
		if !matched {
			continue
		}
		var err error
		newURL, imagePullPolicy, imagePullSecrets, err = applyMatchedImageRedirect(
			idx, redirect, url, cleanURL, oldPrefix, suffix, limit, prefixLimit, rel, pkg,
		)
		if err != nil {
			return nil, err
		}
		break
	}
	repo, parsedTag, digest, err := misc.DecodeOCIReference(newURL)
	if err != nil {
		if newURL != cleanURL {
			return nil, shownf("imageRedirect: the redirected image reference is invalid, check the newPrefix of the matching redirect")
		}
		return nil, shownf("imageRedirect: the image reference is invalid")
	}
	sa := strings.Split(repo, "/")
	registry := sa[0]
	baseRepository := strings.Join(sa[1:], "/")

	outRepo, outTag := repo, parsedTag
	if digest != "" {
		if parsedTag != "" {
			outTag = parsedTag + "@" + digest
		} else {
			alg, hex, _ := strings.Cut(digest, ":")
			outRepo = repo + "@" + alg
			outTag = hex
		}
	}

	return map[string]interface{}{
		"url":              newURL,
		"imagePullPolicy":  imagePullPolicy,
		"imagePullSecrets": imagePullSecrets,
		"repository":       outRepo,
		"tag":              outTag,
		"registry":         registry,
		"baseRepository":   baseRepository,
	}, nil
}

func optionalString(m map[string]interface{}, key string) (string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s is not a string", key)
	}
	return s, nil
}

func optionalBoundedStringList(
	m map[string]interface{}, key string, maxItems, maxBytes int, rel *ReleaseState, pkg *PackageState,
) ([]string, error) {
	switch v := m[key].(type) {
	case nil:
		return nil, nil
	case []string:
		if len(v) > maxItems {
			return nil, &limitError{msg: fmt.Sprintf("imageRedirect: %s exceeds the maximum of %d entries", key, maxItems)}
		}
		totalBytes := len(v) * 16
		for _, s := range v {
			if len(s) > maxBytes-totalBytes {
				return nil, textResultLimitFor("imageRedirect", maxBytes)
			}
			totalBytes += len(s)
		}
		if err := pkg.chargeTicks(max(1, len(v)/16, totalBytes/4096)); err != nil {
			return nil, err
		}
		if err := rel.chargeScan("imageRedirect", totalBytes); err != nil {
			return nil, err
		}
		if err := rel.chargeAlloc("imageRedirect", totalBytes); err != nil {
			return nil, err
		}
		return slices.Clone(v), nil
	case []interface{}:
		if len(v) > maxItems {
			return nil, &limitError{msg: fmt.Sprintf("imageRedirect: %s exceeds the maximum of %d entries", key, maxItems)}
		}
		totalBytes := len(v) * 16
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s is not a list of strings", key)
			}
			if len(s) > maxBytes-totalBytes {
				return nil, textResultLimitFor("imageRedirect", maxBytes)
			}
			totalBytes += len(s)
		}
		if err := pkg.chargeTicks(max(1, len(v)/16, totalBytes/4096)); err != nil {
			return nil, err
		}
		if err := rel.chargeScan("imageRedirect", totalBytes); err != nil {
			return nil, err
		}
		if err := rel.chargeAlloc("imageRedirect", totalBytes); err != nil {
			return nil, err
		}
		list := make([]string, 0, len(v))
		for _, item := range v {
			list = append(list, item.(string))
		}
		return list, nil
	default:
		return nil, fmt.Errorf("%s is not a list of strings", key)
	}
}
