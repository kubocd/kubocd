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
	regexWorkTicksDivisor     = 4096
	regexComplexTicksDivisor  = 128
	maxSemverConstraintLen    = 4096
	maxSemverVersionLen       = 256
	maxUniqComplexItems       = 256
)

var (
	sprigIdentityStringFuncs = []string{"camelcase", "lower", "nospace", "title", "trim", "upper"}
	sprigDoubleStringFuncs   = []string{"kebabcase", "snakecase"}
	sprigTrimAffixFuncs      = []string{"trimPrefix", "trimSuffix"}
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
	// Lists (read-only O(1))
	"first", "last",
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
	"imageRedirect": imageRedirect,
	"indent":        indent,
	"join":          join,
	"keys":          keys,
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
	funcs := make(template.FuncMap, len(base))
	for k, v := range base {
		funcs[k] = v
	}
	bindReleaseStringFuncs(base, funcs, state)
	bindReleaseLookupFuncs(base, funcs, state)
	bindReleaseMathFuncs(base, funcs, state)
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
	funcs["toYaml"] = func(v interface{}) (string, error) {
		return toYAMLWithLimit(v, maxReleaseDerivedString, state)
	}
	funcs[fnToJSON] = func(v interface{}) (string, error) {
		return toJSONWithLimit(v, maxReleaseDerivedString, state)
	}
	funcs["keys"] = func(dicts ...map[string]interface{}) ([]string, error) {
		return keysWithLimit(state, dicts...)
	}
	funcs["urlParse"] = func(v string) (map[string]interface{}, error) {
		return urlParseWithLimit(v, maxReleaseDerivedString, state)
	}
	funcs["imageRedirect"] = func(u string, scope map[string]interface{}) (map[string]interface{}, error) {
		return imageRedirectWithLimit(u, scope, maxReleaseDerivedString, state)
	}
	return funcs
}

func bindReleaseStringFuncs(base, funcs template.FuncMap, state *ReleaseState) {
	bindStr1 := func(name string, factor int) {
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
			if extra := len(res) - est; extra > 0 {
				if err := state.chargeAlloc(name, extra); err != nil {
					return "", err
				}
			}
			return res, nil
		}
	}
	for _, name := range sprigIdentityStringFuncs {
		bindStr1(name, 1)
	}
	for _, name := range sprigDoubleStringFuncs {
		bindStr1(name, 2)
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
		n := len(s)
		if c >= 0 && c < n {
			n = c
		}
		if n > maxReleaseDerivedString {
			return "", textResultLimitFor("trunc", maxReleaseDerivedString)
		}
		if err := state.chargeAlloc("trunc", n); err != nil {
			return "", err
		}
		return origTrunc(c, s), nil
	}
	origSubstr := mustFunc[func(int, int, string) string](base, "substr")
	funcs["substr"] = func(start, end int, s string) (string, error) {
		n := len(s)
		if start >= 0 && end > start && end <= n {
			n = end - start
		}
		if n > maxReleaseDerivedString {
			return "", textResultLimitFor("substr", maxReleaseDerivedString)
		}
		if err := state.chargeAlloc("substr", n); err != nil {
			return "", err
		}
		res := origSubstr(start, end, s)
		if len(res) > maxReleaseDerivedString {
			return "", textResultLimitFor("substr", maxReleaseDerivedString)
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
	origContains := mustFunc[func(string, string) bool](base, "contains")
	funcs["contains"] = func(sub, s string) (bool, error) {
		if err := state.chargeScan("contains", len(s)+len(sub)); err != nil {
			return false, err
		}
		return origContains(sub, s), nil
	}
	for _, name := range []string{"hasPrefix", "hasSuffix"} {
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
	if err := state.checkDeadline(); err != nil {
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
		if err := check("add", args...); err != nil {
			return 0, err
		}
		return origAdd(args...), nil
	}
	for _, name := range []string{"sub", "div", "mod"} {
		orig := mustFunc[func(interface{}, interface{}) int64](base, name)
		fnName := name
		funcs[fnName] = func(a, b interface{}) (int64, error) {
			if err := check(fnName, a, b); err != nil {
				return 0, err
			}
			return orig(a, b), nil
		}
	}
	for _, name := range []string{"mul", "max", "min"} {
		orig := mustFunc[func(interface{}, ...interface{}) int64](base, name)
		fnName := name
		funcs[fnName] = func(a interface{}, rest ...interface{}) (int64, error) {
			if err := check(fnName, a); err != nil {
				return 0, err
			}
			if err := check(fnName, rest...); err != nil {
				return 0, err
			}
			return orig(a, rest...), nil
		}
	}
	for _, name := range []string{"divf", "mulf"} {
		orig := mustFunc[func(interface{}, ...interface{}) float64](base, name)
		fnName := name
		funcs[fnName] = func(a interface{}, rest ...interface{}) (float64, error) {
			if err := check(fnName, a); err != nil {
				return 0, err
			}
			if err := check(fnName, rest...); err != nil {
				return 0, err
			}
			return orig(a, rest...), nil
		}
	}
}

// packageFuncs binds Tier 2 instrumentation hooks (__kcdTick, __kcdOut),
// deadline-aware resolveDNS when enabled, and the shared retained-bytes
// budget across all allocating Tier 2 functions.
func packageFuncs(base template.FuncMap, state *PackageState, allowDNS bool) template.FuncMap {
	funcs := make(template.FuncMap, len(base)+2)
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
		if plainSize(reflect.ValueOf(v), formatDirective{verb: 'v'}).size > maxRenderedText {
			return nil, errRenderedTextTooLarge
		}
		return v, nil
	}
	bindPackageReadOnlyGuardedFuncs(base, funcs, state)
	bindPackageMathFuncs(base, funcs, state)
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
	origHas := mustFunc[func(interface{}, interface{}) bool](base, "has")
	funcs["has"] = func(needle, haystack interface{}) (bool, error) {
		if err := state.checkDeadline(); err != nil {
			return false, err
		}
		_, n1, err := checkContainerValueStats("has", needle, 0, 0, maxRenderedText)
		if err != nil {
			return false, err
		}
		_, n2, err := checkContainerValueStats("has", haystack, 0, 0, maxRenderedText)
		if err != nil {
			return false, err
		}
		if err := state.chargeTicks(n1 + n2); err != nil {
			return false, err
		}
		return origHas(needle, haystack), nil
	}
	origDeepEqual := mustFunc[func(interface{}, interface{}) bool](base, "deepEqual")
	funcs["deepEqual"] = func(a, b interface{}) (bool, error) {
		if err := state.checkDeadline(); err != nil {
			return false, err
		}
		_, n1, err := checkContainerValueStats("deepEqual", a, 0, 0, maxRenderedText)
		if err != nil {
			return false, err
		}
		_, n2, err := checkContainerValueStats("deepEqual", b, 0, 0, maxRenderedText)
		if err != nil {
			return false, err
		}
		if err := state.chargeTicks(n1 + n2); err != nil {
			return false, err
		}
		return origDeepEqual(a, b), nil
	}
	origDig := mustFunc[func(...interface{}) (interface{}, error)](base, "dig")
	funcs["dig"] = func(ps ...interface{}) (interface{}, error) {
		if err := state.checkDeadline(); err != nil {
			return nil, err
		}
		return origDig(ps...)
	}
	funcs["regexMatch"] = func(pattern, s string) (bool, error) {
		return regexMatchWithState(state, pattern, s)
	}
}

func bindPackageRetainedSprigStringFuncs(base, funcs template.FuncMap, state *PackageState) {
	bindSprig1 := func(name string, factor int) {
		orig := mustFunc[func(string) string](base, name)
		funcs[name] = func(s string) (string, error) {
			if err := state.checkDeadline(); err != nil {
				return "", err
			}
			if boundMultiply(len(s), factor) > maxRenderedText {
				return "", textResultLimit(name)
			}
			res := orig(s)
			if len(res) > maxRenderedText {
				return "", textResultLimit(name)
			}
			return res, state.chargeRetained(name, len(res))
		}
	}
	for _, name := range sprigIdentityStringFuncs {
		bindSprig1(name, 1)
	}
	bindSprig1("sha256sum", 1)
	for _, name := range sprigDoubleStringFuncs {
		bindSprig1(name, 2)
	}
	for _, name := range sprigTrimAffixFuncs {
		orig := mustFunc[func(string, string) string](base, name)
		fnName := name
		funcs[fnName] = func(a, s string) (string, error) {
			if err := state.checkDeadline(); err != nil {
				return "", err
			}
			if len(a) > maxRenderedText || len(s) > maxRenderedText {
				return "", textResultLimit(fnName)
			}
			res := orig(a, s)
			return res, state.chargeRetained(fnName, len(res))
		}
	}
	origTrunc := mustFunc[func(int, string) string](base, "trunc")
	funcs["trunc"] = func(c int, s string) (string, error) {
		if err := state.checkDeadline(); err != nil {
			return "", err
		}
		n := len(s)
		if c >= 0 && c < n {
			n = c
		}
		if n > maxRenderedText {
			return "", textResultLimit("trunc")
		}
		res := origTrunc(c, s)
		return res, state.chargeRetained("trunc", len(res))
	}
	origSubstr := mustFunc[func(int, int, string) string](base, "substr")
	funcs["substr"] = func(start, end int, s string) (string, error) {
		if err := state.checkDeadline(); err != nil {
			return "", err
		}
		n := len(s)
		if start >= 0 && end > start && end <= n {
			n = end - start
		}
		if n > maxRenderedText {
			return "", textResultLimit("substr")
		}
		res := origSubstr(start, end, s)
		if len(res) > maxRenderedText {
			return "", textResultLimit("substr")
		}
		return res, state.chargeRetained("substr", len(res))
	}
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
		size, err := checkContainerValueSize(name, v, 0, 0, maxRenderedText)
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
			if err := state.checkDeadline(); err != nil {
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
			if err := state.checkDeadline(); err != nil {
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
			if err := state.checkDeadline(); err != nil {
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
			if err := state.checkDeadline(); err != nil {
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

func wrapPkgLeadVar[A, B, R any](base, funcs template.FuncMap, state *PackageState, names ...string) {
	for _, name := range names {
		orig, fnName := mustFunc[func(A, ...B) (R, error)](base, name), name
		funcs[fnName] = func(first A, rest ...B) (R, error) {
			var zero R
			if err := state.checkDeadline(); err != nil {
				return zero, err
			}
			res, err := orig(first, rest...)
			if err != nil {
				return zero, err
			}
			return res, chargePackageResult(state, fnName, res)
		}
	}
}

func bindPackageRetainedKubocdFuncs(base, funcs template.FuncMap, state *PackageState) {
	wrapPkg1[string, string](base, funcs, state, "b64enc", "b64dec")
	wrapPkg1[interface{}, string](base, funcs, state, "toYaml", fnToJSON)
	wrapPkg1[string, map[string]interface{}](base, funcs, state, "fromYaml", "fromJson", "urlParse")
	wrapPkg1[interface{}, []string](base, funcs, state, "sortAlpha")
	wrapPkg1[int, []int](base, funcs, state, "until")
	wrapPkg1[interface{}, []interface{}](base, funcs, state, "compact")
	wrapPkg2[string, string, string](base, funcs, state, "trimAll")
	wrapPkg2[int, string, string](base, funcs, state, "indent", "nindent")
	wrapPkg2[string, interface{}, string](base, funcs, state, "join")
	wrapPkg2[string, map[string]interface{}, map[string]interface{}](base, funcs, state, "imageRedirect")
	wrapPkg2[string, string, map[string]string](base, funcs, state, "split")
	wrapPkg2[string, string, []string](base, funcs, state, "splitList")
	wrapPkg3[string, string, string, string](base, funcs, state, "replace")
	funcs["regexReplaceAll"] = func(pattern, source, replacement string) (string, error) {
		return regexReplaceAllWithState(state, pattern, source, replacement)
	}
	wrapPkg3[string, int, string, map[string]string](base, funcs, state, "splitn")
	wrapPkg3[int, int, int, []int](base, funcs, state, "untilStep")
	wrapPkgVar[interface{}, string](base, funcs, state, fnPrint, fnPrintln, "quote", "html", "js", "urlquery")
	wrapPkgVar[int, string](base, funcs, state, "seq")
	wrapPkgVar[map[string]interface{}, []string](base, funcs, state, "keys")
	wrapPkgLeadVar[string, interface{}, string](base, funcs, state, "printf")
	wrapPkgLeadVar[map[string]interface{}, string, map[string]interface{}](base, funcs, state, "omit")
	wrapPkgLeadVar[interface{}, interface{}, []interface{}](base, funcs, state, "without")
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

// printf is fmt.Sprintf, like the text/template builtin, except that it
// refuses the %p verb and results whose bound exceeds maxRenderedText.
func printf(format string, args ...interface{}) (string, error) {
	size, pointer := printfSize(format, args)
	if pointer {
		return "", shownf("printf: the %%p verb is not allowed")
	}
	if size > maxRenderedText {
		return "", textBoundLimit("printf")
	}
	return fmt.Sprintf(format, args...), nil
}

// printText replaces the text/template print builtin with bounded size, depth, and cycle checks.
func printText(args ...interface{}) (string, error) {
	if boundedArgsSize(args, false) > maxRenderedText {
		return "", textBoundLimit(fnPrint)
	}
	return fmt.Sprint(args...), nil
}

// printlnText replaces the text/template println builtin with bounded size, depth, and cycle checks.
func printlnText(args ...interface{}) (string, error) {
	if boundedArgsSize(args, true) > maxRenderedText {
		return "", textBoundLimit(fnPrintln)
	}
	return fmt.Sprintln(args...), nil
}

func htmlEscapeBounded(args ...interface{}) (string, error) {
	return escapeBuiltin("html", template.HTMLEscaper, args...)
}

func jsEscapeBounded(args ...interface{}) (string, error) {
	return escapeBuiltin("js", template.JSEscaper, args...)
}

func urlQueryEscapeBounded(args ...interface{}) (string, error) {
	return escapeBuiltin("urlquery", template.URLQueryEscaper, args...)
}

func escapeBuiltin(name string, fn func(...interface{}) string, args ...interface{}) (string, error) {
	if boundedArgsSize(args, false) > maxRenderedText {
		return "", textBoundLimit(name)
	}
	res := fn(args...)
	if len(res) > maxRenderedText {
		return "", textResultLimit(name)
	}
	return res, nil
}

func boundedArgsSize(args []interface{}, addNewline bool) int {
	total := 0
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
			return saturatedBound
		}
	}
	return total
}

var (
	sprigJoin          = sprig.TxtFuncMap()["join"].(func(string, interface{}) string)
	sprigIndent        = sprig.TxtFuncMap()["indent"].(func(int, string) string)
	sprigNindent       = sprig.TxtFuncMap()["nindent"].(func(int, string) string)
	sprigReplace       = sprig.TxtFuncMap()["replace"].(func(string, string, string) string)
	sprigDict          = sprig.TxtFuncMap()["dict"].(func(...interface{}) map[string]interface{})
	sprigList          = sprig.TxtFuncMap()["list"].(func(...interface{}) []interface{})
	sprigQuote         = sprig.TxtFuncMap()["quote"].(func(...interface{}) string)
	sprigB64dec        = sprig.TxtFuncMap()["b64dec"].(func(string) string)
	sprigSortAlpha     = sprig.TxtFuncMap()["sortAlpha"].(func(interface{}) []string)
	sprigSplit         = sprig.TxtFuncMap()["split"].(func(string, string) map[string]string)
	sprigSplitList     = sprig.TxtFuncMap()["splitList"].(func(string, string) []string)
	sprigSplitn        = sprig.TxtFuncMap()["splitn"].(func(string, int, string) map[string]string)
	sprigCompact       = sprig.TxtFuncMap()["compact"].(func(interface{}) []interface{})
	sprigOmit          = sprig.TxtFuncMap()["omit"].(func(map[string]interface{}, ...string) map[string]interface{})
	sprigSemverCompare = sprig.TxtFuncMap()["semverCompare"].(func(string, string) (bool, error))
)

// checkContainerValue verifies that v has no cycles and stays within
// maxTemplateDepth, maxTemplateNodes, and maxRenderedText.
func checkContainerValue(name string, v interface{}) error {
	_, err := checkContainerValueSize(name, v, 0, 0, maxRenderedText)
	return err
}

func checkContainerValueSize(name string, v interface{}, startDepth int, targetMapPtr uintptr, maxBytes int) (int, error) {
	bytes, _, err := checkContainerValueStats(name, v, startDepth, targetMapPtr, maxBytes)
	return bytes, err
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
	ancestors map[visitKey]bool
	nodes     int
	bytes     int
	maxBytes  int
	maxNodes  int
	maxDepth  int
	forbidPtr uintptr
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
	iter := v.MapRange()
	for iter.Next() {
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
	keyBytes := 0
	for i := 0; i < len(v); i += 2 {
		ks := plainSize(reflect.ValueOf(v[i]), formatDirective{verb: 'v'}).size
		if ks > maxRenderedText {
			return nil, textResultLimit("dict")
		}
		keyBytes = boundAdd(keyBytes, ks)
		if keyBytes > maxRenderedText {
			return nil, textResultLimit("dict")
		}
		if i+1 < len(v) {
			if err := state.walk("dict", reflect.ValueOf(v[i+1]), 1); err != nil {
				return nil, err
			}
		}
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
	valBytes, err := checkContainerValueSize("set", value, 1, ptr, maxRenderedText)
	if err != nil {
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
	itemBytes, err := checkContainerValueSize("append", item, 1, 0, maxRenderedText)
	if err != nil {
		return nil, err
	}
	if err := checkContainerValue("append", list); err != nil {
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
	itemBytes, err := checkContainerValueSize("prepend", item, 1, 0, maxRenderedText)
	if err != nil {
		return nil, err
	}
	if err := checkContainerValue("prepend", list); err != nil {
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
	if n, ok := sliceLen(list); ok && n > maxContainerEntries {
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
	if _, err := checkContainerValueSize("uniq", list, 0, 0, maxRenderedText); err != nil {
		return nil, err
	}
	seen := make(map[interface{}]struct{})
	var complexSeen []interface{}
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
		found := false
		for _, prev := range complexSeen {
			if reflect.DeepEqual(item, prev) {
				found = true
				break
			}
			if err := pkg.checkDeadline(); err != nil {
				return nil, err
			}
		}
		if found {
			continue
		}
		if len(complexSeen) >= maxUniqComplexItems {
			return nil, &limitError{msg: fmt.Sprintf("uniq: exceeds the maximum of %d non-comparable items", maxUniqComplexItems)}
		}
		complexSeen = append(complexSeen, item)
		out = append(out, item)
	}
	valBytes, err := checkContainerValueSize("uniq", out, 0, 0, maxRenderedText)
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
			return "", textBoundLimit("quote")
		}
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
	if list == nil {
		return nil, nil
	}
	total := 0
	rv := reflect.ValueOf(list)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		if rv.Len() > maxContainerEntries {
			return nil, &limitError{msg: fmt.Sprintf("sortAlpha: exceeds the maximum of %d items", maxContainerEntries)}
		}
		state := &sizeWalkState{ancestors: make(map[visitKey]bool)}
		for i := 0; i < rv.Len(); i++ {
			vs := plainSizeWalk(rv.Index(i), formatDirective{verb: 'v'}, 0, state)
			total = boundAdd(total, vs.size)
			if total > maxRenderedText {
				return nil, textBoundLimit("sortAlpha")
			}
		}
	} else {
		total = plainSize(rv, formatDirective{verb: 'v'}).size
		if total > maxRenderedText {
			return nil, textBoundLimit("sortAlpha")
		}
	}
	if s, ok := list.([]string); ok {
		cloned := slices.Clone(s)
		slices.Sort(cloned)
		return cloned, nil
	}
	return sprigSortAlpha(list), nil
}

func checkSplitLimit(name, sep, orig string, n int) error {
	if n == 0 {
		return nil
	}
	var count int
	if sep == "" {
		count = utf8.RuneCountInString(orig)
	} else {
		count = strings.Count(orig, sep) + 1
	}
	if n > 0 && count > n {
		count = n
	}
	if count > maxContainerEntries {
		return &limitError{msg: fmt.Sprintf("%s: exceeds the maximum of %d items", name, maxContainerEntries)}
	}
	return nil
}

func splitMap(sep, orig string) (map[string]string, error) {
	if err := checkSplitLimit("split", sep, orig, -1); err != nil {
		return nil, err
	}
	return sprigSplit(sep, orig), nil
}

func splitListBounded(sep, orig string) ([]string, error) {
	if err := checkSplitLimit("splitList", sep, orig, -1); err != nil {
		return nil, err
	}
	return sprigSplitList(sep, orig), nil
}

func splitnMap(sep string, n int, orig string) (map[string]string, error) {
	if err := checkSplitLimit("splitn", sep, orig, n); err != nil {
		return nil, err
	}
	return sprigSplitn(sep, n, orig), nil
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
	if joinSize(separator, value) > maxRenderedText {
		return "", textBoundLimit("join")
	}
	return sprigJoin(separator, value), nil
}

// compileBoundedRegexWithInsts parses and validates pattern with regexp/syntax
// before compiling, enforcing source length and compiled instruction caps.
func compileBoundedRegexWithInsts(name, pattern string) (*regexp.Regexp, int, error) {
	re, insts, err := misc.CompileBoundedRegexWithInsts(name, pattern, maxRegexPatternLen, maxRegexProgInst)
	if err != nil {
		if errors.Is(err, misc.ErrRegexLimit) {
			return nil, 0, &limitError{
				msg: strings.TrimPrefix(err.Error(), misc.ErrRegexLimit.Error()+": "),
			}
		}
		return nil, 0, err
	}
	return re, insts, nil
}

func checkRegexWorkBudget(name string, patternLen, subjectLen, insts, passes int, state *PackageState) error {
	workLimit := maxRegexWorkUnits
	tickDivisor := regexWorkTicksDivisor
	if insts > regexSimpleProgInstThresh {
		workLimit = maxComplexRegexWorkUnits
		tickDivisor = regexComplexTicksDivisor
	}
	if insts > 0 && subjectLen > workLimit/insts {
		return &limitError{msg: fmt.Sprintf("%s: input and pattern complexity exceed execution limit", name)}
	}
	if state != nil {
		work := subjectLen * insts
		compileWork := max(patternLen*8, insts*16)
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
	re, insts, err := compileBoundedRegexWithInsts("regexMatch", pattern)
	if err != nil {
		return false, err
	}
	if err := checkRegexWorkBudget("regexMatch", len(pattern), len(s), insts, 1, state); err != nil {
		return false, err
	}
	return re.MatchString(s), nil
}

// regexReplaceAll is the sprig function, except that it enforces bounded regex
// compilation and refuses results whose bound exceeds maxRenderedText.
func regexReplaceAll(pattern, source, replacement string) (string, error) {
	return regexReplaceAllWithState(nil, pattern, source, replacement)
}

func regexReplaceAllWithState(state *PackageState, pattern, source, replacement string) (string, error) {
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	re, insts, err := compileBoundedRegexWithInsts("regexReplaceAll", pattern)
	if err != nil {
		return "", err
	}
	if err := checkRegexWorkBudget("regexReplaceAll", len(pattern), len(source), insts, 2, state); err != nil {
		return "", err
	}
	dollars := strings.Count(replacement, "$")
	expansion, matched := 0, 0
	re.ReplaceAllStringFunc(source, func(match string) string {
		if expansion <= maxRenderedText {
			expansion = boundAdd(expansion, boundAdd(len(replacement), boundMultiply(dollars, len(match))))
			matched += len(match)
		}
		return ""
	})
	// Literal replacement bytes already cover $$, even for an empty match.
	total := boundAdd(expansion, len(source)-matched)
	if total > maxRenderedText {
		return "", textBoundLimit("regexReplaceAll")
	}
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	res := re.ReplaceAllString(source, replacement)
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
	remainingSource := len(source)
	var count int
	if old == "" {
		if remainingSource > limit {
			return "", textResultLimitFor("replace", limit)
		}
		// An empty search inserts at UTF-8 boundaries, including both ends.
		count = utf8.RuneCountInString(source) + 1
	} else {
		count = strings.Count(source, old)
		// Nonoverlapping matches occupy at most len(source) bytes.
		remainingSource -= count * len(old)
	}
	if remainingSource > limit || count > 0 && len(replacement) > (limit-remainingSource)/count {
		return "", textResultLimitFor("replace", limit)
	}
	if err := state.chargeAlloc("replace", remainingSource+count*len(replacement)); err != nil {
		return "", err
	}
	return sprigReplace(old, replacement, source), nil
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
	return keysWithLimit(nil, dicts...)
}

func keysWithLimit(state *ReleaseState, dicts ...map[string]interface{}) ([]string, error) {
	total := 0
	for _, dict := range dicts {
		if len(dict) > maxContainerEntries-total {
			return nil, &limitError{msg: fmt.Sprintf("keys: exceeds the maximum of %d items", maxContainerEntries)}
		}
		total += len(dict)
	}
	if err := state.chargeAlloc("keys", total*32); err != nil {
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
				return "", derr
			}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "", &timeoutError{msg: "resolveDNS: lookup timed out"}
		}
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			if dnsErr.Timeout() {
				return "", &timeoutError{msg: "resolveDNS: lookup timed out"}
			}
			// The message of a DNSError quotes the host name, which can be data
			return "", shownf("resolveDNS: %s", dnsErr.Err)
		}
		return "", shownf("resolveDNS: lookup failed")
	}
	if state != nil {
		if derr := state.checkDeadline(); derr != nil {
			return "", derr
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
	return toYAMLWithLimit(v, maxRenderedText, nil)
}

func toYAMLWithLimit(v interface{}, limit int, state *ReleaseState) (string, error) {
	size, err := checkContainerValueSize(fnToYAML, v, 0, 0, limit)
	if err != nil {
		return "", err
	}
	if err := state.chargeScan(fnToYAML, size); err != nil {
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
	if len(str) > maxRenderedText {
		return nil, textResultLimit("fromYaml")
	}
	m := map[string]interface{}{}
	switch err := misc.CheckYAMLKeys([]byte(str)); {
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
	return toJSONWithLimit(v, maxRenderedText, nil)
}

func toJSONWithLimit(v interface{}, limit int, state *ReleaseState) (string, error) {
	size, err := checkContainerValueSize(fnToJSON, v, 0, 0, limit)
	if err != nil {
		return "", err
	}
	if err := state.chargeScan(fnToJSON, size); err != nil {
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

// fromJSON converts a JSON document into a map[string]interface{} within size and node bounds.
func fromJSON(str string) (map[string]interface{}, error) {
	if len(str) > maxRenderedText {
		return nil, textResultLimit("fromJson")
	}
	m := make(map[string]interface{})
	if err := json.Unmarshal([]byte(str), &m); err != nil {
		m["Error"] = err.Error()
		return m, nil
	}
	if m == nil {
		m = map[string]interface{}{}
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
	return imageRedirectWithLimit(url, scope, maxRenderedText, nil)
}

func imageRedirectWithLimit(url string, scope map[string]interface{}, limit int, state *ReleaseState) (map[string]interface{}, error) {
	if len(url) > limit {
		return nil, textResultLimitFor("imageRedirect", limit)
	}
	if err := state.chargeAlloc("imageRedirect", len(url)+256); err != nil {
		return nil, err
	}
	table, ok := scope[ImageRedirectsKey].([]interface{})
	if !ok {
		return nil, shownf("imageRedirect: the scope has no image redirect table, pass the root context ('.' or '$')")
	}
	cleanURL := v1alpha1.StripOCIScheme(url)
	newURL := cleanURL
	var imagePullSecrets []string
	imagePullPolicy := ""
	for idx, entry := range table {
		redirect, ok := entry.(map[string]interface{})
		if !ok {
			return nil, shownf("imageRedirect: entry %d of the image redirect table is not a map", idx)
		}
		oldPrefix, ok := redirect["oldPrefix"].(string)
		if !ok {
			return nil, shownf("imageRedirect: entry %d of the image redirect table has no oldPrefix", idx)
		}
		matched, suffix := v1alpha1.MatchOCIRedirectPrefix(cleanURL, oldPrefix)
		if !matched {
			continue
		}
		newPrefix, err := optionalString(redirect, "newPrefix")
		if err != nil {
			return nil, shownf("imageRedirect: entry %d of the image redirect table: %v", idx, err)
		}
		if newPrefix != "" {
			newURL = v1alpha1.StripOCIScheme(newPrefix) + suffix
			if len(newURL) > limit {
				return nil, textResultLimitFor("imageRedirect", limit)
			}
			if extra := len(newURL) - len(url); extra > 0 {
				if err := state.chargeAlloc("imageRedirect", extra); err != nil {
					return nil, err
				}
			}
		}
		if imagePullPolicy, err = optionalString(redirect, "imagePullPolicy"); err != nil {
			return nil, shownf("imageRedirect: entry %d of the image redirect table: %v", idx, err)
		}
		if imagePullSecrets, err = optionalStringList(redirect, "imagePullSecrets"); err != nil {
			return nil, shownf("imageRedirect: entry %d of the image redirect table: %v", idx, err)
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

func optionalStringList(m map[string]interface{}, key string) ([]string, error) {
	switch v := m[key].(type) {
	case nil:
		return nil, nil
	case []string:
		return slices.Clone(v), nil
	case []interface{}:
		list := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s is not a list of strings", key)
			}
			list = append(list, s)
		}
		return list, nil
	default:
		return nil, fmt.Errorf("%s is not a list of strings", key)
	}
}
