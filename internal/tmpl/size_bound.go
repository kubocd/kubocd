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
	"math/bits"
	"reflect"
	"unicode/utf8"
)

const (
	saturatedBound  = maxRenderedText + 1
	diagnosticBound = 64
	floatBound      = 1024
	integerBound    = 64 + 3 + diagnosticBound
)

// valueSize summarizes a plain value without stringifying its contents.
type valueSize struct {
	size   int
	leaves int
}

// boundAdd adds nonnegative sizes, saturating before integer overflow.
func boundAdd(a, b int) int {
	if a > maxRenderedText || b > maxRenderedText-a {
		return saturatedBound
	}
	return a + b
}

// boundMultiply multiplies nonnegative sizes, saturating before integer overflow.
func boundMultiply(a, b int) int {
	if a == 0 || b == 0 {
		return 0
	}
	if a > maxRenderedText/b {
		return saturatedBound
	}
	return a * b
}

// sizeWalkState bounds recursive value sizing against cycles, excessive depth, and DAG node blowup.
type sizeWalkState struct {
	ancestors  map[visitKey]bool
	nodes      int
	mapEntries int
}

// plainSize bounds a plain operand, using general bounds for join and verb-aware bounds for printf.
func plainSize(value reflect.Value, d formatDirective) valueSize {
	vs, _, _ := plainSizeWithStats(value, d)
	return vs
}

func plainSizeWithStats(value reflect.Value, d formatDirective) (valueSize, int, int) {
	ws := &sizeWalkState{ancestors: make(map[visitKey]bool)}
	vs := plainSizeWalk(value, d, 0, ws)
	return vs, ws.nodes, ws.mapEntries
}

func plainSizeWalk(value reflect.Value, d formatDirective, depth int, state *sizeWalkState) valueSize {
	if depth > maxTemplateDepth {
		return valueSize{size: saturatedBound, leaves: 1}
	}
	state.nodes++
	if state.nodes > maxTemplateNodes {
		return valueSize{size: saturatedBound, leaves: 1}
	}
	for value.IsValid() && value.Kind() == reflect.Interface {
		if value.IsNil() && !d.general && d.sharp && (d.verb == 'v' || d.verb == 'w') {
			return valueSize{size: boundAdd(len(value.Type().String()), len("(nil)")), leaves: 1}
		}
		value = value.Elem()
	}
	if !value.IsValid() {
		return valueSize{size: nilSize(d), leaves: 1}
	}
	if !d.general && d.verb == 'T' {
		name := value.Type().String()
		return valueSize{size: stringSize(name, formatDirective{verb: 's', width: d.width, precision: d.precision, hasPrecision: d.hasPrecision}), leaves: 1}
	}
	if value.Type().NumMethod() != 0 {
		return valueSize{size: saturatedBound, leaves: 1}
	}
	switch value.Kind() {
	case reflect.String:
		return valueSize{size: stringSize(value.String(), d), leaves: 1}
	case reflect.Bool:
		return valueSize{size: boolSize(value, d), leaves: 1}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return numberSize(value.Kind(), d)
	case reflect.Slice, reflect.Array, reflect.Map:
		return containerSize(value, d, depth, state)
	default:
		return valueSize{size: saturatedBound, leaves: 1}
	}
}

// nilSize counts fmt's nil representation, which ignores precision even for %T.
func nilSize(d formatDirective) int {
	if d.general {
		return len("%!(<nil>)") + utf8.UTFMax
	}
	if d.verb == 'v' || d.verb == 'T' {
		return min(saturatedBound, max(len("<nil>"), d.width))
	}
	// A bad verb on nil prints its diagnostic without padding.
	return len("%!(<nil>)") + utf8.RuneLen(d.verb)
}

// boolSize counts the boolean and any bad-verb envelope, with padding on the value only.
func boolSize(value reflect.Value, d formatDirective) int {
	size := len("false")
	if value.Bool() {
		size = len("true")
	}
	size = min(saturatedBound, max(size, d.width))
	if d.general || d.verb != 't' && d.verb != 'v' {
		verbSize := utf8.RuneLen(d.verb)
		if d.general {
			verbSize = utf8.UTFMax
		}
		envelope := boundAdd(len("%!(=)")+verbSize, len(value.Type().String()))
		size = boundAdd(size, envelope)
	}
	return size
}

// numberSize bounds numeric digits, per-component padding and diagnostic punctuation.
func numberSize(kind reflect.Kind, d formatDirective) valueSize {
	base := integerBound
	if kind == reflect.Float32 || kind == reflect.Float64 || kind == reflect.Complex64 || kind == reflect.Complex128 {
		base = floatBound
	}
	size := boundAdd(base, d.width)
	if !d.general && d.hasPrecision && numericPrecision(kind, d.verb) {
		size = boundAdd(size, d.precision)
	}
	if kind == reflect.Complex64 || kind == reflect.Complex128 {
		return valueSize{size: boundAdd(boundMultiply(2, size), len("(i)")+diagnosticBound), leaves: 2}
	}
	return valueSize{size: size, leaves: 1}
}

// numericPrecision identifies numeric representations whose digits can grow with precision.
func numericPrecision(kind reflect.Kind, verb rune) bool {
	switch kind {
	case reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return true
	default:
		return verb != 'c' && verb != 'q'
	}
}

// stringSize counts plain strings exactly and bounds quoting, hexadecimal and diagnostic forms.
func stringSize(value string, d formatDirective) int {
	if d.general {
		return boundAdd(boundMultiply(5, len(value)), diagnosticBound)
	}
	hex := d.verb == 'x' || d.verb == 'X'
	if d.hasPrecision {
		if hex {
			value = value[:min(len(value), d.precision)]
		} else {
			value = stringPrefix(value, d.precision)
		}
	}
	quoted := d.verb == 'q' || d.sharp && (d.verb == 'v' || d.verb == 'w')
	if hex || quoted {
		size := boundAdd(boundMultiply(5, len(value)), diagnosticBound)
		return boundAdd(size, d.width)
	}
	size := boundAdd(len(value), max(0, d.width-utf8.RuneCountInString(value)))
	if d.verb != 's' && d.verb != 'v' {
		size = boundAdd(size, diagnosticBound)
	}
	return size
}

// stringPrefix selects fmt's precision in runes without allocating a substring copy.
func stringPrefix(value string, precision int) string {
	for i := range value {
		if precision == 0 {
			return value[:i]
		}
		precision--
	}
	return value
}

// containerSize sums element bounds without sorting maps or formatting their contents,
// guarding against cyclic graphs, excessive depth, and diamond DAG explosion.
func containerSize(value reflect.Value, d formatDirective, depth int, state *sizeWalkState) valueSize {
	if value.Kind() == reflect.Map && !value.IsNil() {
		key := visitKey{kind: reflect.Map, ptr: value.Pointer()}
		if state.ancestors[key] {
			return valueSize{size: saturatedBound, leaves: 1}
		}
		state.ancestors[key] = true
		defer delete(state.ancestors, key)
	} else if value.Kind() == reflect.Slice && !value.IsNil() && value.Len() > 0 {
		key := visitKey{kind: reflect.Slice, ptr: value.Pointer(), len: value.Len()}
		if state.ancestors[key] {
			return valueSize{size: saturatedBound, leaves: 1}
		}
		state.ancestors[key] = true
		defer delete(state.ancestors, key)
	}
	result := valueSize{size: diagnosticBound}
	add := func(child reflect.Value) {
		size := plainSizeWalk(child, d, depth+1, state)
		result.size = boundAdd(result.size, boundAdd(size.size, 8))
		result.leaves = boundAdd(result.leaves, size.leaves)
	}
	if value.Kind() == reflect.Map {
		var keyBytes uint64
		visitedKeys := 0
		iter := value.MapRange()
		for iter.Next() {
			visitedKeys++
			keyBytes += reflectMapKeyBytes(iter.Key())
			add(iter.Key())
			if result.size > maxRenderedText {
				break
			}
			add(iter.Value())
			if result.size > maxRenderedText {
				break
			}
		}
		state.mapEntries += mapSortUnits(max(visitedKeys, value.Len()), keyBytes)
	} else {
		for i := 0; i < value.Len(); i++ {
			add(value.Index(i))
			if result.size > maxRenderedText {
				break
			}
		}
	}
	if result.leaves == 0 {
		result.leaves = 1
		result.size = boundAdd(result.size, d.width)
	}
	return result
}

// joinSize follows Sprig's item selection without constructing its string slice.
func joinSize(separator string, value interface{}) int {
	size, _, _ := joinSizeStats(separator, value)
	return size
}

func joinSizeStats(separator string, value interface{}) (total int, nodes int, mapEntries int) {
	if value == nil {
		return 0, 0, 0
	}
	count := 0
	add := func(item reflect.Value) {
		for item.IsValid() && item.Kind() == reflect.Interface {
			item = item.Elem()
		}
		if !item.IsValid() {
			return
		}
		if count > 0 {
			total = boundAdd(total, len(separator))
		}
		count++
		nodes++
		if item.Kind() == reflect.String && item.Type().NumMethod() == 0 {
			total = boundAdd(total, item.Len())
		} else {
			vs, n, m := plainSizeWithStats(item, formatDirective{general: true})
			nodes += n
			mapEntries += m
			total = boundAdd(total, vs.size)
		}
	}
	v := reflect.ValueOf(value)
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
		for i := 0; i < v.Len(); i++ {
			add(v.Index(i))
			if total > maxRenderedText {
				break
			}
		}
	} else {
		add(v)
	}
	return total, nodes, mapEntries
}

const (
	// maxReleaseDerivedString caps any single string produced by a Tier 1 Release parameter function.
	maxReleaseDerivedString = 1 << 20
	maxReleasePrintfDigits  = 3
)

// isScalarValue reports whether value is nil or a plain scalar (no maps, slices, structs, or methods).
func isScalarValue(value interface{}) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	for v.IsValid() && v.Kind() == reflect.Interface {
		if v.IsNil() {
			return true
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		return true
	}
	if v.Type().NumMethod() != 0 {
		return false
	}
	switch v.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return true
	default:
		return false
	}
}

// releasePrintfSize validates and bounds a Tier 1 printf call. It rejects %p,
// positional indexes ('['), dynamic width/precision ('*'), widths or precisions
// over 3 digits, non-scalar arguments, and derived strings over maxReleaseDerivedString.
func releasePrintfSize(format string, args []interface{}) (int, error) {
	if len(format) > maxReleaseDerivedString {
		return 0, textBoundLimitFor("printf", maxReleaseDerivedString)
	}
	if _, pointer, badIndex := printfSizeChecked(format, nil); pointer {
		return 0, shownf("printf: the %%p verb is not allowed")
	} else if badIndex {
		return 0, &limitError{msg: "printf: unclosed or oversized positional argument index"}
	}
	for _, arg := range args {
		if !isScalarValue(arg) {
			return 0, &limitError{msg: "printf: only scalar arguments are allowed"}
		}
	}
	total := 0
	nextArg := 0
	for i := 0; i < len(format); {
		start := i
		for i < len(format) && format[i] != '%' {
			i++
		}
		total = boundAdd(total, i-start)
		if total > maxReleaseDerivedString {
			return 0, textBoundLimitFor("printf", maxReleaseDerivedString)
		}
		if i >= len(format) {
			break
		}
		i++ // skip '%'
		d, consumed, argUsed, err := parseReleaseDirective(format, i, args, nextArg)
		if err != nil {
			return 0, err
		}
		i = consumed
		if argUsed {
			nextArg++
		}
		total = boundAdd(total, d)
		if total > maxReleaseDerivedString {
			return 0, textBoundLimitFor("printf", maxReleaseDerivedString)
		}
	}
	if nextArg < len(args) {
		total = boundAdd(total, len("%!(EXTRA ")+1)
		for idx, arg := range args[nextArg:] {
			if idx > 0 {
				total = boundAdd(total, 2)
			}
			if arg == nil {
				total = boundAdd(total, len("<nil>"))
			} else {
				total = boundAdd(total, len(reflect.TypeOf(arg).String())+1)
				total = boundAdd(total, plainSize(reflect.ValueOf(arg), formatDirective{verb: 'v'}).size)
			}
			if total > maxReleaseDerivedString {
				return 0, textBoundLimitFor("printf", maxReleaseDerivedString)
			}
		}
	}
	return total, nil
}

func parseReleaseDirective(format string, i int, args []interface{}, nextArg int) (int, int, bool, error) {
	d := formatDirective{}
	for i < len(format) && isFlag(format[i]) {
		d.sharp = d.sharp || format[i] == '#'
		i++
	}
	if i < len(format) && (format[i] == '[' || format[i] == '*') {
		return 0, i, false, releaseDirectiveFeatureErr(format[i])
	}
	width, digits, next := parseBoundedDigits(format, i, maxReleasePrintfDigits)
	if digits > maxReleasePrintfDigits {
		return 0, next, false, &limitError{msg: "printf: width exceeds 3 digits"}
	}
	d.width = width
	i = next
	if i+1 < len(format) && format[i] == '.' {
		i++
		d.hasPrecision = true
		if i < len(format) && (format[i] == '[' || format[i] == '*') {
			return 0, i, false, releaseDirectiveFeatureErr(format[i])
		}
		prec, pDigits, pNext := parseBoundedDigits(format, i, maxReleasePrintfDigits)
		if pDigits > maxReleasePrintfDigits {
			return 0, pNext, false, &limitError{msg: "printf: precision exceeds 3 digits"}
		}
		d.precision = prec
		i = pNext
	}
	if i < len(format) && (format[i] == '[' || format[i] == '*') {
		return 0, i, false, releaseDirectiveFeatureErr(format[i])
	}
	if i >= len(format) {
		return len("%!(NOVERB)"), i, false, nil
	}
	verb, rSize := utf8.DecodeRuneInString(format[i:])
	if verb == 'p' {
		return 0, i + rSize, false, shownf("printf: the %%p verb is not allowed")
	}
	d.verb = verb
	if verb == '%' {
		return 1, i + rSize, false, nil
	}
	if nextArg >= len(args) {
		return diagnosticBound, i + rSize, false, nil
	}
	valSize := plainSize(reflect.ValueOf(args[nextArg]), d).size
	return valSize, i + rSize, true, nil
}

func releaseDirectiveFeatureErr(ch byte) error {
	if ch == '[' {
		return &limitError{msg: "printf: positional argument indexes are not allowed"}
	}
	return &limitError{msg: "printf: dynamic width or precision is not allowed"}
}

func parseBoundedDigits(s string, start, maxDigits int) (val, digits, next int) {
	next = start
	for next < len(s) && s[next] >= '0' && s[next] <= '9' {
		digits++
		if digits <= maxDigits {
			val = val*10 + int(s[next]-'0')
		}
		next++
	}
	return val, digits, next
}

// reflectMapKeyBytes returns the byte weight of a map key for sort-work
// accounting, unwrapping interface{} keys used by map[any]any maps.
func reflectMapKeyBytes(k reflect.Value) uint64 {
	for depth := 0; depth < maxTemplateDepth && k.IsValid() && k.Kind() == reflect.Interface; depth++ {
		if k.IsNil() {
			return 16
		}
		k = k.Elem()
	}
	if k.IsValid() && k.Kind() == reflect.String {
		return uint64(k.Len()) + 16
	}
	return 16
}

// mapSortUnits returns a mapEntries-equivalent weight reflecting O(K log K * avgKeyLen)
// key-comparison work performed by fmtsort.Sort, json.Marshal, and yaml.Marshal.
// Because containerFormatTicks divides mapEntries by 4, dividing (keyBytes * logFactor)
// by 1024 charges (keyBytes * logFactor) / 4096 ticks while preserving n/4 for small keys.
func mapSortUnits(n int, keyBytes uint64) int {
	if n <= 1 {
		return n
	}
	logFactor := uint64(max(1, bits.Len(uint(n))))
	const maxUnits = uint64(maxPackageTicks+1) * 4
	if keyBytes > maxUnits*1024/logFactor {
		return int(maxUnits)
	}
	extra := (keyBytes * logFactor) / 1024
	units := uint64(n) + extra
	if units > maxUnits {
		return int(maxUnits)
	}
	return int(units)
}
