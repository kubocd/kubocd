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

package kuboschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"kubocd/internal/misc"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/xeipuuv/gojsonpointer"
	"github.com/xeipuuv/gojsonreference"
	"github.com/xeipuuv/gojsonschema"
)

const (
	// MaxSchemaDepth bounds JSON Schema recursion depth across AST checks, conversion, and defaulting.
	MaxSchemaDepth = 64
	// MaxSchemaNodes bounds total JSON Schema nodes visited during AST checks, conversion, defaulting, and $ref expansion.
	MaxSchemaNodes = 10000
	// MaxRefExpansions bounds total local $ref traversals to prevent diamond $ref fanout bombs.
	MaxRefExpansions = 1024
	// MaxSchemaRegexes bounds total regular expressions (pattern and patternProperties) per schema, including $ref expansions.
	MaxSchemaRegexes = 128
	// MaxSchemaPatternProperties bounds total patternProperties regexes per schema, including $ref expansions.
	MaxSchemaPatternProperties = 16
	// MaxSchemaRegexTotalInsts bounds cumulative compiled NFA instructions across all schema regexes, including $ref expansions.
	MaxSchemaRegexTotalInsts = 8192
	// MaxSchemaRegexTotalRunes bounds cumulative compiled NFA rune-table entries across all schema regexes, including $ref expansions.
	MaxSchemaRegexTotalRunes = 32768
	// MaxSchemaRegexTotalParseCost bounds cumulative regexp/syntax parse cost across all schema regexes, including $ref expansions.
	MaxSchemaRegexTotalParseCost = 4 * misc.DefaultMaxRegexParseCost
	// maxSchemaJSONBytes caps the marshaled JSON representation of one schema.
	maxSchemaJSONBytes = 4 << 20
	// Validation-time work caps preventing gojsonschema per-key patternProperties
	// recompilation, pattern NFA CPU exhaustion, and error/marshal memory blowups
	// on large or adversarial documents.
	maxValidatePatternPropChecks = 4096
	maxValidatePatternPropWork   = 512 << 10
	maxValidatePatternWork       = 8 << 20
	maxValidateWalkSteps         = 100000
	maxValidateWorkBytes         = 16 << 20
	maxValidateJSONNumberLen     = 64
	// Compile-time caps bounding gojsonschema O(N^2 * L) linear deduplication
	// on required and enum arrays.
	maxSchemaUniqueListItems = 1024
	maxSchemaUniqueListWork  = 16 << 20
)

var (
	errExternalSchemaRef = errors.New("external JSON schema references are not allowed")
	errCyclicSchemaRef   = errors.New("cyclic JSON schema $ref is not allowed")
)

var allowedMetaSchemas = map[string]bool{
	"http://json-schema.org/schema#":           true,
	"https://json-schema.org/schema#":          true,
	"http://json-schema.org/draft-04/schema#":  true,
	"https://json-schema.org/draft-04/schema#": true,
	"http://json-schema.org/draft-06/schema#":  true,
	"https://json-schema.org/draft-06/schema#": true,
	"http://json-schema.org/draft-07/schema#":  true,
	"https://json-schema.org/draft-07/schema#": true,
}

// Schema wraps a validated, closed-loader gojsonschema.Schema together with
// the exact JSON-decoded map tree passed to gojsonschema. Callers read
// Decoded() for defaulting and KuboCD marker discovery so every consumer sees
// the exact same JSON representation as validation.
type schemaNodeWork struct {
	enumConstBytes int
	requiredBytes  int
	patternBytes   int
	formatBytes    int
	propsKeyBytes  int
	assertionCount int
	uniqueListWork int
	depListBytes   map[string]int
}

var scalarAssertionKeywords = strings.Fields(
	"type minimum maximum exclusiveMinimum exclusiveMaximum multipleOf " +
		"minLength maxLength pattern format minItems maxItems minProperties maxProperties",
)

func (nw schemaNodeWork) literalPayloadBytes() int {
	total := nw.enumConstBytes + nw.requiredBytes
	for _, n := range nw.depListBytes {
		total += n
	}
	return total
}

const maxSchemaWorkMulCap = max(maxValidateWorkBytes, maxSchemaUniqueListWork) + 1

func boundSchemaWorkMul(a, b int) int {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > maxSchemaWorkMulCap/b {
		return maxSchemaWorkMulCap
	}
	return a * b
}

type Schema struct {
	compiled           *gojsonschema.Schema
	decoded            map[string]interface{}
	weight             int64
	regexInsts         map[string]int
	regexRunes         map[string]int
	regexParseCost     map[string]int
	patternPropRegexes map[string]*regexp.Regexp
	nodeWork           map[uintptr]schemaNodeWork
	refTargets         map[string]interface{}
}

// Decoded returns the JSON-decoded schema map tree validated by CompileSchema.
func (s *Schema) Decoded() map[string]interface{} {
	if s == nil {
		return nil
	}
	return s.decoded
}

// Weight returns the estimated compiled regex NFA byte expansion beyond the raw schema text.
func (s *Schema) Weight() int64 {
	if s == nil {
		return 0
	}
	return s.weight
}

// Validate validates document against the compiled schema.
func (s *Schema) Validate(document interface{}) (res *gojsonschema.Result, err error) {
	if s == nil || s.compiled == nil {
		return nil, errors.New("nil JSON schema")
	}
	if err := s.checkValidateBudget(document); err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			res = nil
			err = errors.New("JSON schema validation failed: internal validator panic")
		}
	}()
	return s.compiled.Validate(gojsonschema.NewGoLoader(document))
}

type validateBudgetState struct {
	steps             int
	workBytes         int
	patternPropChecks int
	patternPropWork   int
	patternWork       int
}

func (b *validateBudgetState) chargeStep() error {
	return b.chargeSteps(1)
}

func (b *validateBudgetState) chargeSteps(n int) error {
	if n <= 0 {
		return nil
	}
	if n > maxValidateWalkSteps-b.steps {
		return errors.New("document exceeds schema validation step budget")
	}
	b.steps += n
	return nil
}

func (b *validateBudgetState) chargeWorkBytes(n int) error {
	if n <= 0 {
		return nil
	}
	if n > maxValidateWorkBytes-b.workBytes {
		return errors.New("document exceeds schema validation memory budget")
	}
	b.workBytes += n
	return nil
}

func approxDocBytes(doc interface{}, remaining int) (int, error) {
	if remaining < 0 {
		return 1, nil
	}
	return approxDocBytesWalk(doc, remaining, 0)
}

func approxDocBytesWalk(doc interface{}, remaining, depth int) (int, error) {
	if remaining < 0 || depth > MaxSchemaDepth {
		return remaining + 1, nil
	}
	switch v := doc.(type) {
	case nil:
		return 4, nil
	case bool:
		return 5, nil
	case string:
		return len(v) + 2, nil
	case json.Number:
		if !misc.IsBoundedJSONNumber(string(v)) {
			return 0, fmt.Errorf("numeric value exceeds safe validation bounds (%d bytes max)", maxValidateJSONNumberLen)
		}
		return len(v), nil
	case float64, float32, int, int64, int32, uint, uint64, uint32:
		return 16, nil
	case map[string]interface{}:
		total := 2
		for k, val := range v {
			total += len(k) + 4
			if total > remaining {
				return remaining + 1, nil
			}
			childBytes, err := approxDocBytesWalk(val, remaining-total, depth+1)
			if err != nil {
				return 0, err
			}
			total += childBytes
			if total > remaining {
				return remaining + 1, nil
			}
		}
		return total, nil
	case []interface{}:
		total := 2
		for _, elem := range v {
			total++
			if total > remaining {
				return remaining + 1, nil
			}
			childBytes, err := approxDocBytesWalk(elem, remaining-total, depth+1)
			if err != nil {
				return 0, err
			}
			total += childBytes
			if total > remaining {
				return remaining + 1, nil
			}
		}
		return total, nil
	default:
		rv := reflect.ValueOf(doc)
		if !rv.IsValid() {
			return 4, nil
		}
		switch rv.Kind() {
		case reflect.String:
			return rv.Len() + 2, nil
		case reflect.Slice:
			total := 2
			for i := 0; i < rv.Len(); i++ {
				childBytes, err := approxDocBytesWalk(rv.Index(i).Interface(), remaining-total, depth+1)
				if err != nil {
					return 0, err
				}
				total += 1 + childBytes
				if total > remaining {
					return remaining + 1, nil
				}
			}
			return total, nil
		case reflect.Map:
			total := 2
			iter := rv.MapRange()
			for iter.Next() {
				childBytes, err := approxDocBytesWalk(iter.Value().Interface(), remaining-total, depth+1)
				if err != nil {
					return 0, err
				}
				total += len(iter.Key().String()) + 4 + childBytes
				if total > remaining {
					return remaining + 1, nil
				}
			}
			return total, nil
		default:
			return 16, nil
		}
	}
}

func (b *validateBudgetState) chargePatternWork(subjectLen, insts int) error {
	if insts <= 0 || subjectLen <= 0 {
		return nil
	}
	if subjectLen > (maxValidatePatternWork-b.patternWork)/insts {
		return errors.New("document exceeds schema pattern validation budget")
	}
	b.patternWork += subjectLen * insts
	return nil
}

// chargeErrorFanout accounts for gojsonschema Result.addInternalError retaining
// two copies of context.String() (field + context) per emitted ResultError on
// multi-error keywords evaluated at the same JsonContext.
func (b *validateBudgetState) chargeErrorFanout(count, pathBytes int) error {
	if count <= 0 {
		return nil
	}
	perErr := 2*pathBytes + 512
	if perErr <= 0 || count > (maxValidateWorkBytes-b.workBytes)/perErr {
		return fmt.Errorf("schema validation exceeds maximum work budget of %d bytes", maxValidateWorkBytes)
	}
	return b.chargeWorkBytes(count * perErr)
}

func (b *validateBudgetState) chargePatternPropCompile(nKeys, compileCost int) error {
	if nKeys <= 0 {
		return nil
	}
	if nKeys > maxValidatePatternPropChecks-b.patternPropChecks {
		return errors.New("document exceeds schema patternProperties validation budget")
	}
	b.patternPropChecks += nKeys
	if compileCost > 0 {
		if nKeys > (maxValidatePatternPropWork-b.patternPropWork)/compileCost {
			return errors.New("document exceeds schema patternProperties validation budget")
		}
		b.patternPropWork += nKeys * compileCost
	}
	return nil
}

func (s *Schema) checkValidateBudget(document interface{}) error {
	var state validateBudgetState
	return s.walkValidateSchema(s.decoded, document, 0, 0, &state, make(map[schemaVisitKey]bool))
}

func asString(doc interface{}) (string, bool) {
	if s, ok := doc.(string); ok {
		return s, true
	}
	rv := reflect.ValueOf(doc)
	if rv.IsValid() && rv.Kind() == reflect.String {
		return rv.String(), true
	}
	return "", false
}

func asStringMap(doc interface{}) (map[string]interface{}, schemaVisitKey, bool) {
	if m, ok := doc.(map[string]interface{}); ok {
		if m == nil {
			return nil, schemaVisitKey{}, false
		}
		return m, schemaVisitKey{kind: reflect.Map, ptr: reflect.ValueOf(m).Pointer()}, true
	}
	rv := reflect.ValueOf(doc)
	if !rv.IsValid() || rv.Kind() != reflect.Map || rv.IsNil() || rv.Type().Key().Kind() != reflect.String {
		return nil, schemaVisitKey{}, false
	}
	out := make(map[string]interface{}, rv.Len())
	iter := rv.MapRange()
	for iter.Next() {
		out[iter.Key().String()] = iter.Value().Interface()
	}
	return out, schemaVisitKey{kind: reflect.Map, ptr: rv.Pointer()}, true
}

func asSlice(doc interface{}) ([]interface{}, schemaVisitKey, bool) {
	if sl, ok := doc.([]interface{}); ok {
		var key schemaVisitKey
		if len(sl) > 0 {
			key = schemaVisitKey{kind: reflect.Slice, ptr: reflect.ValueOf(sl).Pointer(), len: len(sl)}
		}
		return sl, key, true
	}
	rv := reflect.ValueOf(doc)
	if !rv.IsValid() || rv.Kind() != reflect.Slice {
		return nil, schemaVisitKey{}, false
	}
	out := make([]interface{}, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		out[i] = rv.Index(i).Interface()
	}
	var key schemaVisitKey
	if rv.Len() > 0 {
		key = schemaVisitKey{kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
	}
	return out, key, true
}

func (s *Schema) walkValidateCombinators(
	sch map[string]interface{},
	doc interface{},
	depth int,
	pathBytes int,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	if rawRef, hasRef := sch["$ref"]; hasRef {
		if refStr, isStr := rawRef.(string); isStr {
			if target, ok := s.refTargets[refStr]; ok {
				if err := s.walkValidateSchema(target, doc, depth+1, pathBytes, state, ancestors); err != nil {
					return err
				}
			}
		}
	}
	for _, comb := range markerCombinatorKeys {
		if subs, isSlice := sch[comb].([]interface{}); isSlice {
			for _, sub := range subs {
				if err := s.walkValidateSchema(sub, doc, depth+1, pathBytes, state, ancestors); err != nil {
					return err
				}
			}
		}
	}
	if sub, exists := sch["not"]; exists {
		if err := s.walkValidateSchema(sub, doc, depth+1, pathBytes, state, ancestors); err != nil {
			return err
		}
	}
	if ifSub, hasIf := sch["if"]; hasIf {
		if err := s.walkValidateSchema(ifSub, doc, depth+1, pathBytes, state, ancestors); err != nil {
			return err
		}
		evalThen, evalElse := true, true
		if cond, isConst := s.staticBoolCondition(ifSub); isConst {
			evalThen = cond
			evalElse = !cond
		}
		if evalThen {
			if sub, exists := sch["then"]; exists {
				if err := s.walkValidateSchema(sub, doc, depth+1, pathBytes, state, ancestors); err != nil {
					return err
				}
			}
		}
		if evalElse {
			if sub, exists := sch["else"]; exists {
				if err := s.walkValidateSchema(sub, doc, depth+1, pathBytes, state, ancestors); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Schema) staticBoolCondition(node interface{}) (bool, bool) {
	for range MaxSchemaDepth + 1 {
		if b, isBool := node.(bool); isBool {
			return b, true
		}
		m, isMap := node.(map[string]interface{})
		if !isMap || len(m) != 1 {
			return false, false
		}
		refStr, isStr := m["$ref"].(string)
		if !isStr {
			return false, false
		}
		target, found := s.refTargets[refStr]
		if !found {
			return false, false
		}
		node = target
	}
	return false, false
}

func (s *Schema) walkValidateDependencies(
	sch map[string]interface{},
	nw schemaNodeWork,
	docMap map[string]interface{},
	depth int,
	pathBytes int,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	deps, hasDeps := sch["dependencies"].(map[string]interface{})
	if !hasDeps || len(deps) == 0 || len(docMap) == 0 {
		return nil
	}
	if err := state.chargeSteps(len(docMap)); err != nil {
		return err
	}
	var matched []string
	for k := range docMap {
		if _, ok := deps[k]; ok {
			matched = append(matched, k)
		}
	}
	if len(matched) == 0 {
		return nil
	}
	slices.Sort(matched)
	for _, depKey := range matched {
		depVal := deps[depKey]
		if propList, isPropList := depVal.([]interface{}); isPropList {
			if err := state.chargeSteps(len(propList)); err != nil {
				return err
			}
			if err := state.chargeWorkBytes(nw.depListBytes[depKey]); err != nil {
				return err
			}
			missing := 0
			for _, rawProp := range propList {
				if prop, ok := rawProp.(string); ok {
					if _, exists := docMap[prop]; !exists {
						missing++
					}
				}
			}
			if err := state.chargeErrorFanout(missing, pathBytes); err != nil {
				return err
			}
			continue
		}
		if err := s.walkValidateSchema(depVal, docMap, depth+1, pathBytes, state, ancestors); err != nil {
			return err
		}
	}
	return nil
}

func (s *Schema) walkValidateSchema(
	schemaNode interface{},
	doc interface{},
	depth int,
	pathBytes int,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	if depth > MaxSchemaDepth {
		return fmt.Errorf("document exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	if err := state.chargeStep(); err != nil {
		return err
	}
	if err := state.chargeWorkBytes(pathBytes + 64); err != nil {
		return err
	}
	if num, isNum := doc.(json.Number); isNum && !misc.IsBoundedJSONNumber(string(num)) {
		return fmt.Errorf("numeric value exceeds safe validation bounds (%d bytes max)", maxValidateJSONNumberLen)
	}
	sch, ok := schemaNode.(map[string]interface{})
	if !ok || sch == nil {
		return nil
	}
	nw := s.nodeWork[reflect.ValueOf(sch).Pointer()]
	if nw.assertionCount > 0 {
		if err := state.chargeErrorFanout(nw.assertionCount, pathBytes); err != nil {
			return err
		}
	}
	if err := s.chargeEnumConstBudget(sch, nw, doc, state); err != nil {
		return err
	}
	if err := s.walkValidateCombinators(sch, doc, depth, pathBytes, state, ancestors); err != nil {
		return err
	}
	if str, isStr := asString(doc); isStr {
		if pat, hasPat := sch["pattern"].(string); hasPat {
			if err := state.chargePatternWork(len(str), s.regexInsts[pat]); err != nil {
				return err
			}
			if err := state.chargeWorkBytes(nw.patternBytes); err != nil {
				return err
			}
		}
		if sch["minLength"] != nil || sch["maxLength"] != nil || sch["format"] != nil {
			if err := state.chargeWorkBytes(len(str) + nw.formatBytes); err != nil {
				return err
			}
			if fmtName, isFmt := sch["format"].(string); isFmt {
				switch fmtName {
				case "hostname", "uri-template", "json-pointer", "relative-json-pointer":
					if err := state.chargePatternWork(len(str), 256); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if docMap, mapKey, isMap := asStringMap(doc); isMap {
		if ancestors[mapKey] {
			return errors.New("document contains a cyclic object")
		}
		// Schema-valued dependencies evaluate against the same object node (like allOf),
		// so run them before marking mapKey in ancestors for child property traversal.
		if err := s.walkValidateDependencies(sch, nw, docMap, depth, pathBytes, state, ancestors); err != nil {
			return err
		}
		ancestors[mapKey] = true
		defer delete(ancestors, mapKey)
		return s.walkValidateObject(sch, nw, docMap, depth, pathBytes, state, ancestors)
	}
	if docSlice, sliceKey, isSlice := asSlice(doc); isSlice {
		if sliceKey.ptr != 0 {
			if ancestors[sliceKey] {
				return errors.New("document contains a cyclic list")
			}
			ancestors[sliceKey] = true
			defer delete(ancestors, sliceKey)
		}
		return s.walkValidateArray(sch, docSlice, depth, pathBytes, state, ancestors)
	}
	return nil
}

func (s *Schema) chargeEnumConstBudget(sch map[string]interface{}, nw schemaNodeWork, doc interface{}, state *validateBudgetState) error {
	_, hasConst := sch["const"]
	enumSlice, hasEnum := sch[schemaKeyEnum].([]interface{})
	if !hasConst && !hasEnum {
		return nil
	}
	if hasEnum {
		if err := state.chargeSteps(max(1, len(enumSlice))); err != nil {
			return err
		}
	}
	if err := state.chargeWorkBytes(nw.enumConstBytes); err != nil {
		return err
	}
	docBytes, err := approxDocBytes(doc, maxValidateWorkBytes-state.workBytes)
	if err != nil {
		return err
	}
	return state.chargeWorkBytes(docBytes)
}

func (s *Schema) walkValidatePatternProperties(
	sch map[string]interface{},
	doc map[string]interface{},
	depth int,
	pathBytes int,
	hasAddProps bool,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) (map[string]bool, error) {
	patProps, isMap := sch[schemaKeyPatternProperties].(map[string]interface{})
	if !isMap || len(patProps) == 0 || len(doc) == 0 {
		return nil, nil
	}
	var matched map[string]bool
	for _, pat := range slices.Sorted(maps.Keys(patProps)) {
		inst := s.regexInsts[pat]
		runes := s.regexRunes[pat]
		parseCost := s.regexParseCost[pat]
		compileCost := max(inst, runes/2, parseCost, len(pat)/16, 1)
		if err := state.chargePatternPropCompile(len(doc), compileCost); err != nil {
			return nil, err
		}
		re := s.patternPropRegexes[pat]
		sub := patProps[pat]
		for k, v := range doc {
			if err := state.chargePatternWork(len(k), inst); err != nil {
				return nil, err
			}
			if re != nil && re.MatchString(k) {
				if hasAddProps {
					if matched == nil {
						matched = make(map[string]bool)
					}
					matched[k] = true
				}
				if err := s.walkValidateSchema(sub, v, depth+1, pathBytes+len(k)+1, state, ancestors); err != nil {
					return nil, err
				}
			}
		}
	}
	return matched, nil
}

func (s *Schema) walkValidateObject(
	sch map[string]interface{},
	nw schemaNodeWork,
	doc map[string]interface{},
	depth int,
	pathBytes int,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	if req, hasReq := sch["required"].([]interface{}); hasReq {
		if err := state.chargeSteps(len(req)); err != nil {
			return err
		}
		if err := state.chargeWorkBytes(nw.requiredBytes); err != nil {
			return err
		}
		missing := 0
		for _, rawReq := range req {
			if key, ok := rawReq.(string); ok {
				if _, exists := doc[key]; !exists {
					missing++
				}
			}
		}
		if err := state.chargeErrorFanout(missing, pathBytes); err != nil {
			return err
		}
	}
	if propNames, exists := sch["propertyNames"]; exists {
		for k := range doc {
			if err := state.chargeWorkBytes(len(k) + 64); err != nil {
				return err
			}
			if err := s.walkValidateSchema(propNames, k, depth+1, pathBytes+len(k)+1, state, ancestors); err != nil {
				return err
			}
		}
	}
	props, _ := sch["properties"].(map[string]interface{})
	if err := s.walkValidateObjectProperties(props, nw, doc, depth, pathBytes, state, ancestors); err != nil {
		return err
	}
	addProps, hasAddProps := sch["additionalProperties"]
	matchedByPatProp, err := s.walkValidatePatternProperties(sch, doc, depth, pathBytes, hasAddProps, state, ancestors)
	if err != nil {
		return err
	}
	if hasAddProps {
		for k, v := range doc {
			if _, inProps := props[k]; inProps || matchedByPatProp[k] {
				continue
			}
			if err := state.chargeWorkBytes(len(k) + 64); err != nil {
				return err
			}
			if err := s.walkValidateSchema(addProps, v, depth+1, pathBytes+len(k)+1, state, ancestors); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Schema) walkValidateObjectProperties(
	props map[string]interface{},
	nw schemaNodeWork,
	doc map[string]interface{},
	depth int,
	pathBytes int,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	// gojsonschema unconditionally iterates every key of doc and looks up value[pk]
	// inside validateObject even when properties/patternProperties are absent.
	if err := state.chargeSteps(len(doc)); err != nil {
		return err
	}
	docKeyBytes := 0
	if len(doc) > 0 {
		for k := range doc {
			docKeyBytes += len(k)
		}
		if err := state.chargeWorkBytes(docKeyBytes); err != nil {
			return err
		}
	}
	if len(props) == 0 {
		return nil
	}
	// gojsonschema scans propertiesChildren once per object (even empty {})
	// and linearly for each object key during additionalProperties lookup.
	if err := state.chargeSteps(((len(doc)+1)*len(props) + 63) / 64); err != nil {
		return err
	}
	if len(doc) > 0 && nw.propsKeyBytes > 0 && docKeyBytes > 0 {
		left := boundSchemaWorkMul(len(doc), nw.propsKeyBytes)
		right := boundSchemaWorkMul(len(props), docKeyBytes)
		if err := state.chargeWorkBytes(min(left, right)); err != nil {
			return err
		}
	}
	for k, v := range doc {
		if sub, ok := props[k]; ok {
			if err := s.walkValidateSchema(sub, v, depth+1, pathBytes+len(k)+1, state, ancestors); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Schema) walkValidateArray(
	sch map[string]interface{},
	doc []interface{},
	depth int,
	pathBytes int,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	elemPath := pathBytes + 4
	switch items := sch["items"].(type) {
	case map[string]interface{}, bool:
		for _, elem := range doc {
			if err := s.walkValidateSchema(items, elem, depth+1, elemPath, state, ancestors); err != nil {
				return err
			}
		}
	case []interface{}:
		addItems, hasAddItems := sch["additionalItems"]
		if len(items) > 0 || hasAddItems {
			limit := len(doc)
			if !hasAddItems && len(items) < limit {
				limit = len(items)
			}
			for i := 0; i < limit; i++ {
				elem := doc[i]
				if i < len(items) {
					if err := s.walkValidateSchema(items[i], elem, depth+1, elemPath, state, ancestors); err != nil {
						return err
					}
				} else if hasAddItems {
					if err := s.walkValidateSchema(addItems, elem, depth+1, elemPath, state, ancestors); err != nil {
						return err
					}
				}
			}
		}
	}
	if unique, isUnique := sch["uniqueItems"].(bool); isUnique && unique {
		if err := state.chargeSteps(len(doc)); err != nil {
			return err
		}
		docBytes, err := approxDocBytes(doc, maxValidateWorkBytes-state.workBytes)
		if err != nil {
			return err
		}
		if err := state.chargeWorkBytes(docBytes); err != nil {
			return err
		}
		if len(doc) > 1 {
			if err := state.chargeErrorFanout(len(doc)-1, pathBytes); err != nil {
				return err
			}
		}
	}
	if containsSch, exists := sch["contains"]; exists {
		for _, elem := range doc {
			if err := s.walkValidateSchema(containsSch, elem, depth+1, elemPath, state, ancestors); err != nil {
				return err
			}
		}
	}
	return nil
}

type schemaVisitKey struct {
	kind reflect.Kind
	ptr  uintptr
	len  int
}

type closedBytesLoader struct {
	gojsonschema.JSONLoader
}

func newClosedBytesLoader(raw []byte) gojsonschema.JSONLoader {
	return closedBytesLoader{JSONLoader: gojsonschema.NewBytesLoader(raw)}
}

func (closedBytesLoader) LoaderFactory() gojsonschema.JSONLoaderFactory {
	return closedJSONLoaderFactory{}
}

type closedJSONLoaderFactory struct{}

func (closedJSONLoaderFactory) New(_ string) gojsonschema.JSONLoader {
	return closedErrorLoader{JSONLoader: gojsonschema.NewGoLoader(nil)}
}

type closedErrorLoader struct {
	gojsonschema.JSONLoader
}

func (closedErrorLoader) LoadJSON() (interface{}, error) {
	return nil, errExternalSchemaRef
}

func (closedErrorLoader) LoaderFactory() gojsonschema.JSONLoaderFactory {
	return closedJSONLoaderFactory{}
}

// CompileSchema marshals schema once to JSON, unmarshals into a single decoded
// root tree, validates AST limits, $id/$ref hijack rules, and zero-differential
// local $ref resolution, and compiles the exact marshaled bytes through a closed
// gojsonschema loader that blocks all network and file I/O.
func CompileSchema(rawSchema map[string]interface{}) (*Schema, error) {
	if rawSchema == nil {
		return nil, errors.New("invalid JSON schema")
	}
	preNodes := 0
	if err := checkRawGoShape(rawSchema, 0, &preNodes, make(map[schemaVisitKey]bool)); err != nil {
		return nil, err
	}
	rawBytes, err := json.Marshal(rawSchema)
	if err != nil {
		return nil, errors.New("invalid JSON schema")
	}
	if len(rawBytes) > maxSchemaJSONBytes {
		return nil, fmt.Errorf("schema exceeds maximum size of %d bytes", maxSchemaJSONBytes)
	}
	var decodedRoot map[string]interface{}
	if err := json.Unmarshal(rawBytes, &decodedRoot); err != nil || decodedRoot == nil {
		return nil, errors.New("invalid JSON schema")
	}
	summary, err := validateDecodedSchemaWithBudget(decodedRoot)
	if err != nil {
		return nil, err
	}
	var patPropRegexes map[string]*regexp.Regexp
	if len(summary.patternPropKeys) > 0 {
		patPropRegexes = make(map[string]*regexp.Regexp, len(summary.patternPropKeys))
		for pat := range summary.patternPropKeys {
			re, err := regexp.Compile(pat)
			if err != nil {
				return nil, fmt.Errorf("invalid schema patternProperties: %w", err)
			}
			patPropRegexes[pat] = re
		}
	}
	compiled, err := compileClosedSchema(rawBytes)
	if err != nil {
		return nil, errors.New("invalid JSON schema")
	}
	weight := int64(len(rawBytes)) + int64(summary.nodes)*64 +
		int64(summary.weightInsts)*64 + int64(summary.weightRunes)*16 + int64(summary.expandedLiteralBytes)
	return &Schema{
		compiled:           compiled,
		decoded:            decodedRoot,
		weight:             weight,
		regexInsts:         summary.instCache,
		regexRunes:         summary.runeCache,
		regexParseCost:     summary.parseCostCache,
		patternPropRegexes: patPropRegexes,
		nodeWork:           summary.nodeWork,
		refTargets:         summary.refTargets,
	}, nil
}

func compileClosedSchema(rawBytes []byte) (compiled *gojsonschema.Schema, err error) {
	defer func() {
		if recover() != nil {
			compiled = nil
			err = errors.New("invalid JSON schema")
		}
	}()
	return gojsonschema.NewSchema(newClosedBytesLoader(rawBytes))
}

func checkRawGoShape(node interface{}, depth int, nodes *int, ancestors map[schemaVisitKey]bool) error {
	if depth > MaxSchemaDepth {
		return fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	*nodes++
	if *nodes > MaxSchemaNodes {
		return fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	if num, isNum := node.(json.Number); isNum {
		if !misc.IsBoundedJSONNumber(string(num)) {
			return errors.New("schema contains a numeric value outside supported finite JSON bounds")
		}
		return nil
	}
	rv := reflect.ValueOf(node)
	if !rv.IsValid() {
		return nil
	}
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		key := schemaVisitKey{kind: reflect.Map, ptr: rv.Pointer()}
		if ancestors[key] {
			return errors.New("schema contains a cyclic object")
		}
		ancestors[key] = true
		defer delete(ancestors, key)
		iter := rv.MapRange()
		for iter.Next() {
			if err := checkRawGoShape(iter.Value().Interface(), depth+1, nodes, ancestors); err != nil {
				return err
			}
		}
	case reflect.Slice:
		if rv.Len() > 0 {
			key := schemaVisitKey{kind: reflect.Slice, ptr: rv.Pointer(), len: rv.Len()}
			if ancestors[key] {
				return errors.New("schema contains a cyclic list")
			}
			ancestors[key] = true
			defer delete(ancestors, key)
		}
		for i := 0; i < rv.Len(); i++ {
			if err := checkRawGoShape(rv.Index(i).Interface(), depth+1, nodes, ancestors); err != nil {
				return err
			}
		}
	}
	return nil
}

type schemaNodeKind uint8

const (
	nodeSchemaObject schemaNodeKind = iota
	nodeSchemaMap
	nodeDependencyMap
	nodeLiteralData
)

var literalSchemaKeywords = func() map[string]bool {
	words := strings.Fields(
		"default const enum examples required type title description format pattern " +
			"minLength maxLength minimum maximum exclusiveMinimum exclusiveMaximum multipleOf " +
			"minItems maxItems uniqueItems minProperties maxProperties readOnly writeOnly " +
			"$comment contentEncoding contentMediaType " + MarkerClaim + " " + MarkerConnectionRef,
	)
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}()

const (
	schemaKeyProperties        = "properties"
	schemaKeyPatternProperties = "patternProperties"
	schemaKeyDependencies      = "dependencies"
	schemaKeyEnum              = "enum"
	schemaKeyDefault           = "default"
	schemaKeyDefs              = "$defs"
)

var mapOfSubschemasKeywords = map[string]bool{
	schemaKeyProperties:        true,
	schemaKeyPatternProperties: true,
	"definitions":              true,
	schemaKeyDefs:              true,
}

func childKindForSchemaKey(key string) schemaNodeKind {
	if literalSchemaKeywords[key] {
		return nodeLiteralData
	}
	if key == schemaKeyDependencies {
		return nodeDependencyMap
	}
	if mapOfSubschemasKeywords[key] {
		return nodeSchemaMap
	}
	return nodeSchemaObject
}

func isStringSlice(items []interface{}) bool {
	for _, item := range items {
		if _, ok := item.(string); !ok {
			return false
		}
	}
	return true
}

// ValidateSchemaAST validates root via JSON round-trip and enforces all AST,
// $id/$ref hijack, cycle, expansion, and KuboCD marker rules.
func ValidateSchemaAST(root map[string]interface{}) error {
	if root == nil {
		return nil
	}
	preNodes := 0
	if err := checkRawGoShape(root, 0, &preNodes, make(map[schemaVisitKey]bool)); err != nil {
		return err
	}
	rawBytes, err := json.Marshal(root)
	if err != nil {
		return errors.New("invalid JSON schema")
	}
	if len(rawBytes) > maxSchemaJSONBytes {
		return fmt.Errorf("schema exceeds maximum size of %d bytes", maxSchemaJSONBytes)
	}
	var decodedRoot map[string]interface{}
	if err := json.Unmarshal(rawBytes, &decodedRoot); err != nil || decodedRoot == nil {
		return errors.New("invalid JSON schema")
	}
	return validateDecodedSchema(decodedRoot)
}

func validateDecodedSchema(root map[string]interface{}) error {
	_, err := validateDecodedSchemaWithBudget(root)
	return err
}

type schemaRegexSummary struct {
	nodes                int
	weightInsts          int
	weightRunes          int
	expandedLiteralBytes int
	instCache            map[string]int
	runeCache            map[string]int
	parseCostCache       map[string]int
	patternPropKeys      map[string]struct{}
	nodeWork             map[uintptr]schemaNodeWork
	refTargets           map[string]interface{}
}

type schemaRegexBudget struct {
	count            int
	patternPropCount int
	insts            int
	runes            int
	parseCost        int
	literalBytes     int
	uniqueListWork   int
	poolNodes        int
	instCache        map[string]int
	runeCache        map[string]int
	parseCostCache   map[string]int
	patternPropKeys  map[string]struct{}
	nodeWork         map[uintptr]schemaNodeWork
	refTargets       map[string]interface{}
	compiledPool     *schemaRegexBudget
	seenCompiledRefs map[string]bool
}

func (b *schemaRegexBudget) check(label, pattern string, isPatternProperty bool) error {
	if b != nil {
		b.count++
		if b.count > MaxSchemaRegexes {
			return fmt.Errorf("%w: schema exceeds maximum of %d regular expressions", misc.ErrRegexLimit, MaxSchemaRegexes)
		}
		if isPatternProperty {
			b.patternPropCount++
			if b.patternPropCount > MaxSchemaPatternProperties {
				return fmt.Errorf("%w: schema exceeds maximum of %d patternProperties regular expressions",
					misc.ErrRegexLimit, MaxSchemaPatternProperties)
			}
		}
	}
	var (
		insts     int
		runes     int
		parseCost int
		ok        bool
	)
	if b != nil && b.instCache != nil {
		insts, ok = b.instCache[pattern]
		if ok && b.runeCache != nil {
			runes = b.runeCache[pattern]
		}
		if ok && b.parseCostCache != nil {
			parseCost = b.parseCostCache[pattern]
		}
	}
	if !ok {
		metrics, err := misc.ValidateBoundedRegexMetrics(label, pattern, misc.DefaultMaxRegexPatternLen, misc.DefaultMaxRegexProgInst)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", label, err)
		}
		insts = metrics.Insts
		runes = metrics.Runes
		parseCost = metrics.ParseCost
		if b != nil {
			if b.instCache == nil {
				b.instCache = make(map[string]int)
			}
			if b.runeCache == nil {
				b.runeCache = make(map[string]int)
			}
			if b.parseCostCache == nil {
				b.parseCostCache = make(map[string]int)
			}
			b.instCache[pattern] = insts
			b.runeCache[pattern] = runes
			b.parseCostCache[pattern] = parseCost
		}
	}
	if b != nil {
		if insts > MaxSchemaRegexTotalInsts-b.insts {
			return fmt.Errorf("%w: schema exceeds maximum total regular expression complexity of %d instructions",
				misc.ErrRegexLimit, MaxSchemaRegexTotalInsts)
		}
		if runes > MaxSchemaRegexTotalRunes-b.runes {
			return fmt.Errorf("%w: schema exceeds maximum total regular expression complexity of %d rune-table entries",
				misc.ErrRegexLimit, MaxSchemaRegexTotalRunes)
		}
		if parseCost > MaxSchemaRegexTotalParseCost-b.parseCost {
			return fmt.Errorf("%w: schema exceeds maximum total regular expression parse cost of %d",
				misc.ErrRegexLimit, MaxSchemaRegexTotalParseCost)
		}
		b.insts += insts
		b.runes += runes
		b.parseCost += parseCost
		if isPatternProperty {
			if b.patternPropKeys == nil {
				b.patternPropKeys = make(map[string]struct{})
			}
			b.patternPropKeys[pattern] = struct{}{}
		}
	}
	return nil
}

func validateDecodedSchemaWithBudget(root map[string]interface{}) (schemaRegexSummary, error) {
	nodes := 0
	instCache := make(map[string]int)
	runeCache := make(map[string]int)
	parseCostCache := make(map[string]int)
	patternPropKeys := make(map[string]struct{})
	nodeWork := make(map[uintptr]schemaNodeWork)
	rawRegexes := schemaRegexBudget{
		instCache:       instCache,
		runeCache:       runeCache,
		parseCostCache:  parseCostCache,
		patternPropKeys: patternPropKeys,
		nodeWork:        nodeWork,
	}
	if err := validateSchemaNode(root, nodeSchemaObject, 0, &nodes, &rawRegexes); err != nil {
		return schemaRegexSummary{}, err
	}
	rootRef, err := gojsonreference.NewJsonReference("#")
	if err != nil {
		return schemaRegexSummary{}, errors.New("invalid root schema reference")
	}
	idNodes := 0
	if err := scanSchemaPoolIDs(root, rootRef, false, false, 0, &idNodes); err != nil {
		return schemaRegexSummary{}, err
	}
	expansions := 0
	expandedNodes := 0
	refTargets := make(map[string]interface{})
	compiledPool := &schemaRegexBudget{
		instCache:       instCache,
		runeCache:       runeCache,
		parseCostCache:  parseCostCache,
		patternPropKeys: patternPropKeys,
		nodeWork:        nodeWork,
	}
	expandedRegexes := schemaRegexBudget{
		instCache:        instCache,
		runeCache:        runeCache,
		parseCostCache:   parseCostCache,
		patternPropKeys:  patternPropKeys,
		nodeWork:         nodeWork,
		refTargets:       refTargets,
		compiledPool:     compiledPool,
		seenCompiledRefs: make(map[string]bool),
	}
	if err := checkRefGraph(
		root, root, nodeSchemaObject, 0,
		make(map[string]bool), make(map[uintptr]bool),
		&expansions, &expandedNodes, &expandedRegexes, false, true,
	); err != nil {
		return schemaRegexSummary{}, err
	}
	if err := validateMarkerAncestorDefaults(root); err != nil {
		return schemaRegexSummary{}, err
	}
	return schemaRegexSummary{
		nodes:                max(nodes, expandedNodes, nodes+compiledPool.poolNodes),
		weightInsts:          max(rawRegexes.insts+compiledPool.insts, expandedRegexes.insts),
		weightRunes:          max(rawRegexes.runes+compiledPool.runes, expandedRegexes.runes),
		expandedLiteralBytes: max(expandedRegexes.literalBytes, compiledPool.literalBytes),
		instCache:            instCache,
		runeCache:            runeCache,
		parseCostCache:       parseCostCache,
		patternPropKeys:      patternPropKeys,
		nodeWork:             nodeWork,
		refTargets:           refTargets,
	}, nil
}

func validateSchemaNode(node interface{}, kind schemaNodeKind, depth int, nodes *int, regexes *schemaRegexBudget) error {
	if depth > MaxSchemaDepth {
		return fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	*nodes++
	if *nodes > MaxSchemaNodes {
		return fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	switch v := node.(type) {
	case map[string]interface{}:
		if kind == nodeSchemaObject {
			if err := validateSchemaObjectKeywords(v, regexes); err != nil {
				return err
			}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			child := v[k]
			childKind := nextChildKind(kind, k, child)
			if err := validateSchemaNode(child, childKind, depth+1, nodes, regexes); err != nil {
				return err
			}
		}
	case []interface{}:
		itemKind := nodeSchemaObject
		if kind == nodeLiteralData {
			itemKind = nodeLiteralData
		}
		for _, item := range v {
			if err := validateSchemaNode(item, itemKind, depth+1, nodes, regexes); err != nil {
				return err
			}
		}
	}
	return nil
}

func nextChildKind(parentKind schemaNodeKind, key string, child interface{}) schemaNodeKind {
	switch parentKind {
	case nodeLiteralData:
		return nodeLiteralData
	case nodeDependencyMap:
		if items, isSlice := child.([]interface{}); isSlice && isStringSlice(items) {
			return nodeLiteralData
		}
		return nodeSchemaObject
	case nodeSchemaMap:
		return nodeSchemaObject
	default:
		return childKindForSchemaKey(key)
	}
}

func hasKuboCDMarker(v map[string]interface{}) bool {
	for k := range v {
		if k == MarkerConnectionRef || k == MarkerClaim || strings.HasPrefix(k, "x-kubocd-") {
			return true
		}
	}
	return false
}

func sumStringSliceWorkBytes(items []interface{}) int {
	total := 0
	for _, item := range items {
		if s, ok := item.(string); ok {
			total += len(s) + 64
		}
	}
	return total
}

func sumUniqueStringListBytes(items []interface{}) int {
	total := 0
	for _, item := range items {
		if s, ok := item.(string); ok {
			total += len(s) + 8
		}
	}
	return total
}

func recordSchemaLiteralWorkBytes(v map[string]interface{}, regexes *schemaRegexBudget) error {
	if regexes == nil || regexes.nodeWork == nil {
		return nil
	}
	var nw schemaNodeWork
	for _, kw := range scalarAssertionKeywords {
		if _, exists := v[kw]; exists {
			nw.assertionCount++
		}
	}
	if rawConst, hasConst := v["const"]; hasConst {
		if encoded, err := json.Marshal(rawConst); err == nil {
			nw.enumConstBytes += 2*len(encoded) + 128
		}
	}
	if rawEnum, hasEnum := v[schemaKeyEnum]; hasEnum {
		if encoded, err := json.Marshal(rawEnum); err == nil {
			nw.enumConstBytes += 2*len(encoded) + 128
			if enumSlice, isSlice := rawEnum.([]interface{}); isSlice && len(enumSlice) > 1 {
				nw.uniqueListWork += boundSchemaWorkMul(len(enumSlice), len(encoded))
			}
		}
	}
	if req, hasReq := v["required"].([]interface{}); hasReq {
		nw.requiredBytes = sumStringSliceWorkBytes(req)
		if len(req) > 1 {
			nw.uniqueListWork += boundSchemaWorkMul(len(req), sumUniqueStringListBytes(req))
		}
	}
	if pat, hasPat := v["pattern"].(string); hasPat {
		nw.patternBytes = len(pat) + 64
	}
	if fmtStr, hasFmt := v["format"].(string); hasFmt {
		nw.formatBytes = len(fmtStr) + 64
	}
	if props, hasProps := v[schemaKeyProperties].(map[string]interface{}); hasProps {
		for k := range props {
			nw.propsKeyBytes += len(k)
		}
	}
	if deps, hasDeps := v[schemaKeyDependencies].(map[string]interface{}); hasDeps {
		for depKey, depVal := range deps {
			if propList, isList := depVal.([]interface{}); isList {
				if nw.depListBytes == nil {
					nw.depListBytes = make(map[string]int)
				}
				nw.depListBytes[depKey] = sumStringSliceWorkBytes(propList)
			}
		}
	}
	if nw.assertionCount > 0 || nw.enumConstBytes > 0 || nw.requiredBytes > 0 || nw.patternBytes > 0 ||
		nw.formatBytes > 0 || nw.propsKeyBytes > 0 || nw.uniqueListWork > 0 || len(nw.depListBytes) > 0 {
		regexes.nodeWork[reflect.ValueOf(v).Pointer()] = nw
	}
	return chargeRawUniqueListWork(nw.uniqueListWork, regexes)
}

func chargeRawUniqueListWork(work int, regexes *schemaRegexBudget) error {
	if work <= 0 {
		return nil
	}
	if work > maxSchemaUniqueListWork-regexes.uniqueListWork {
		return errors.New("schema exceeds compile-time uniqueness budget")
	}
	regexes.uniqueListWork += work
	return nil
}

func validateSchemaUniqueListBudgets(v map[string]interface{}) error {
	if req, hasReq := v["required"].([]interface{}); hasReq {
		if len(req) > maxSchemaUniqueListItems {
			return fmt.Errorf("schema required exceeds maximum of %d items", maxSchemaUniqueListItems)
		}
		totalBytes := sumUniqueStringListBytes(req)
		if len(req) > 1 && totalBytes > 0 && len(req) > maxSchemaUniqueListWork/totalBytes {
			return errors.New("schema required exceeds compile-time uniqueness budget")
		}
	}
	if enumSlice, hasEnum := v[schemaKeyEnum].([]interface{}); hasEnum {
		if len(enumSlice) > maxSchemaUniqueListItems {
			return fmt.Errorf("schema enum exceeds maximum of %d items", maxSchemaUniqueListItems)
		}
		if len(enumSlice) > 1 {
			if encoded, err := json.Marshal(enumSlice); err == nil && len(encoded) > 0 &&
				len(enumSlice) > maxSchemaUniqueListWork/len(encoded) {
				return errors.New("schema enum exceeds compile-time uniqueness budget")
			}
		}
	}
	return nil
}

func validateSchemaObjectKeywords(v map[string]interface{}, regexes *schemaRegexBudget) error {
	if rawSchema, ok := v["$schema"]; ok {
		uri, isStr := rawSchema.(string)
		if !isStr || !allowedMetaSchemas[uri] {
			return errors.New("unsupported $schema URI")
		}
	}
	if _, ok := v["$recursiveRef"]; ok {
		return errors.New("$recursiveRef is not allowed")
	}
	if _, ok := v["$dynamicRef"]; ok {
		return errors.New("$dynamicRef is not allowed")
	}
	for _, idKey := range []string{"$id", "id"} {
		if _, ok := v[idKey]; ok {
			return fmt.Errorf("schema %s is not allowed", idKey)
		}
	}
	if rawDefs, ok := v["definitions"]; ok {
		if _, isMap := rawDefs.(map[string]interface{}); !isMap {
			return errors.New("schema definitions must be an object")
		}
	}
	if rawPat, ok := v["pattern"]; ok {
		pat, isStr := rawPat.(string)
		if !isStr {
			return errors.New("schema pattern must be a string")
		}
		if err := regexes.check("schema pattern", pat, false); err != nil {
			return err
		}
	}
	if rawPatProps, ok := v[schemaKeyPatternProperties]; ok {
		patMap, isMap := rawPatProps.(map[string]interface{})
		if !isMap {
			return errors.New("schema patternProperties must be an object")
		}
		for _, pat := range slices.Sorted(maps.Keys(patMap)) {
			if err := regexes.check("schema patternProperties", pat, true); err != nil {
				return err
			}
		}
	}
	if err := validateSchemaUniqueListBudgets(v); err != nil {
		return err
	}
	if err := recordSchemaLiteralWorkBytes(v, regexes); err != nil {
		return err
	}
	if rawFmt, ok := v["format"]; ok {
		fmtStr, isStr := rawFmt.(string)
		if !isStr {
			return errors.New("schema format must be a string")
		}
		if fmtStr == "regex" {
			return errors.New("schema format \"regex\" is not allowed")
		}
	}
	if rawType, ok := v["type"]; ok {
		switch t := rawType.(type) {
		case string:
		case []interface{}:
			if !isStringSlice(t) {
				return errors.New("schema type array elements must be strings")
			}
		default:
			return errors.New("schema type must be a string or array of strings")
		}
	}
	if rawRef, ok := v["$ref"]; ok {
		refStr, isStr := rawRef.(string)
		if !isStr || !strings.HasPrefix(refStr, "#/") {
			return errExternalSchemaRef
		}
		if hasKuboCDMarker(v) {
			return errors.New("KuboCD schema markers are not allowed alongside $ref")
		}
	}
	return validateKuboCDMarkers(v)
}

func validateKuboCDMarkers(v map[string]interface{}) error {
	rawConnRef, hasConnRef := v[MarkerConnectionRef]
	rawClaim, hasClaim := v[MarkerClaim]
	if hasConnRef && hasClaim {
		return fmt.Errorf("a schema node cannot declare both %s and %s", MarkerConnectionRef, MarkerClaim)
	}
	if hasConnRef {
		if _, _, _, err := validateConnectionRefNode("schema", v, rawConnRef); err != nil {
			return err
		}
	}
	if hasClaim {
		if _, _, err := validateClaimNode("schema", v, rawClaim); err != nil {
			return err
		}
	}
	return nil
}

func validateMarkerAncestorDefaults(root map[string]interface{}) error {
	markerNodes := make(map[uintptr]bool)
	scanNodes := 0
	hasAny, err := markSchemaSubtreesWithMarkers(root, 0, &scanNodes, markerNodes)
	if err != nil || !hasAny {
		return err
	}
	nodes := 0
	return walkMarkerAncestorDefaults(root, nil, nil, false, 0, &nodes, markerNodes)
}

var (
	markerSubschemaKeys  = [...]string{"additionalProperties", "additionalItems", "if", "then", "else", "not"}
	markerMapMapKeys     = [...]string{schemaKeyPatternProperties, "dependencies"}
	markerCombinatorKeys = [...]string{"allOf", "anyOf", "oneOf"}
)

func markSchemaSubtreesWithMarkers(
	node map[string]interface{}, depth int, nodes *int, out map[uintptr]bool,
) (bool, error) {
	if depth > MaxSchemaDepth {
		return false, fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	*nodes++
	if *nodes > MaxSchemaNodes {
		return false, fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	ptr := reflect.ValueOf(node).Pointer()
	if _, hasClaim := node[MarkerClaim]; hasClaim {
		out[ptr] = true
		return true, nil
	}
	if _, hasConnRef := node[MarkerConnectionRef]; hasConnRef {
		out[ptr] = true
		return true, nil
	}
	found, err := markSchemaChildrenWithMarkers(node, depth, nodes, out)
	if err != nil {
		return false, err
	}
	if found {
		out[ptr] = true
	}
	return found, nil
}

func markSchemaChildrenWithMarkers(
	node map[string]interface{}, depth int, nodes *int, out map[uintptr]bool,
) (bool, error) {
	found := false
	visit := func(raw interface{}) error {
		if child, isMap := raw.(map[string]interface{}); isMap {
			childHas, err := markSchemaSubtreesWithMarkers(child, depth+1, nodes, out)
			if err != nil {
				return err
			}
			found = found || childHas
		}
		return nil
	}
	if props, ok := node[schemaKeyProperties].(map[string]interface{}); ok {
		for _, rawChild := range props {
			if err := visit(rawChild); err != nil {
				return false, err
			}
		}
	}
	if itemsMap, ok := node["items"].(map[string]interface{}); ok {
		if err := visit(itemsMap); err != nil {
			return false, err
		}
	} else if itemsList, ok := node["items"].([]interface{}); ok {
		for _, rawItem := range itemsList {
			if err := visit(rawItem); err != nil {
				return false, err
			}
		}
	}
	for _, subKey := range markerSubschemaKeys {
		if err := visit(node[subKey]); err != nil {
			return false, err
		}
	}
	for _, mapKey := range markerMapMapKeys {
		if m, isMap := node[mapKey].(map[string]interface{}); isMap {
			for _, rawSub := range m {
				if err := visit(rawSub); err != nil {
					return false, err
				}
			}
		}
	}
	for _, sliceKey := range markerCombinatorKeys {
		if list, isSlice := node[sliceKey].([]interface{}); isSlice {
			for _, rawItem := range list {
				if err := visit(rawItem); err != nil {
					return false, err
				}
			}
		}
	}
	return found, nil
}

func isEmptyInterfaceSlice(v interface{}) bool {
	s, ok := v.([]interface{})
	return ok && len(s) == 0
}

func projectPropertyDefaults(activeDefaults []interface{}, prop string) []interface{} {
	if len(activeDefaults) == 0 {
		return nil
	}
	var out []interface{}
	for _, def := range activeDefaults {
		if defMap, isMap := def.(map[string]interface{}); isMap {
			if childVal, exists := defMap[prop]; exists {
				out = append(out, childVal)
			}
		} else if def != nil {
			out = append(out, def)
		}
	}
	return out
}

func walkMarkerAncestorDefaults(
	node map[string]interface{},
	path []string,
	activeDefaults []interface{},
	hasAncestorDefault bool,
	depth int,
	nodes *int,
	markerNodes map[uintptr]bool,
) error {
	if !markerNodes[reflect.ValueOf(node).Pointer()] {
		return nil
	}
	if depth > MaxSchemaDepth {
		return fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	*nodes++
	if *nodes > MaxSchemaNodes {
		return fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	pathStr := strings.Join(path, ".")
	if pathStr == "" {
		pathStr = "schema"
	}
	if _, hasClaim := node[MarkerClaim]; hasClaim {
		if len(activeDefaults) > 0 {
			return fmt.Errorf("node '%s': a %s cannot have a default", pathStr, TypeClaim)
		}
		return nil
	}
	if _, hasConnRef := node[MarkerConnectionRef]; hasConnRef {
		if len(activeDefaults) > 0 {
			return fmt.Errorf("node '%s': a %s cannot have an ancestor default", pathStr, TypeConnectionRef)
		}
		if _, hasOwnDef := node[schemaKeyDefault]; hasOwnDef && hasAncestorDefault {
			return fmt.Errorf("node '%s': ancestor 'default' cannot shadow a %s default", pathStr, TypeConnectionRef)
		}
		return nil
	}
	// Preserve every outer active default (Defaulter is outermost-wins when outer object is omitted)
	// AND append ownDef (which Defaulter applies when the user supplies an empty outer object).
	if ownDef, hasOwn := node[schemaKeyDefault]; hasOwn {
		activeDefaults = append(slices.Clone(activeDefaults), ownDef)
		hasAncestorDefault = true
	}
	if props, ok := node[schemaKeyProperties].(map[string]interface{}); ok {
		for _, k := range slices.Sorted(maps.Keys(props)) {
			child, isMap := props[k].(map[string]interface{})
			if !isMap || !markerNodes[reflect.ValueOf(child).Pointer()] {
				continue
			}
			nextPath := append(path[:len(path):len(path)], k)
			childDefaults := projectPropertyDefaults(activeDefaults, k)
			if err := walkMarkerAncestorDefaults(
				child, nextPath, childDefaults, hasAncestorDefault, depth+1, nodes, markerNodes,
			); err != nil {
				return err
			}
		}
	}
	if err := walkMarkerArrayItemsDefaults(
		node, path, activeDefaults, hasAncestorDefault, depth, nodes, markerNodes,
	); err != nil {
		return err
	}
	return walkMarkerSubschemaDefaults(
		node, path, activeDefaults, hasAncestorDefault, depth, nodes, markerNodes,
	)
}

func walkMarkerArrayItemsDefaults(
	node map[string]interface{},
	path []string,
	activeDefaults []interface{},
	hasAncestorDefault bool,
	depth int,
	nodes *int,
	markerNodes map[uintptr]bool,
) error {
	if itemsMap, ok := node["items"].(map[string]interface{}); ok {
		if !markerNodes[reflect.ValueOf(itemsMap).Pointer()] {
			return nil
		}
		nextPath := append(path[:len(path):len(path)], "[]")
		var childDefaults []interface{}
		for _, def := range activeDefaults {
			if defSlice, isSlice := def.([]interface{}); isSlice {
				childDefaults = append(childDefaults, defSlice...)
			} else if def != nil && !isEmptyInterfaceSlice(def) {
				childDefaults = append(childDefaults, def)
			}
		}
		return walkMarkerAncestorDefaults(
			itemsMap, nextPath, childDefaults, hasAncestorDefault, depth+1, nodes, markerNodes,
		)
	}
	if itemsList, ok := node["items"].([]interface{}); ok {
		nextPath := append(path[:len(path):len(path)], "[]")
		for i, rawItem := range itemsList {
			itemMap, isMap := rawItem.(map[string]interface{})
			if !isMap || !markerNodes[reflect.ValueOf(itemMap).Pointer()] {
				continue
			}
			var elemDefaults []interface{}
			for _, def := range activeDefaults {
				if defSlice, isSlice := def.([]interface{}); isSlice {
					if i < len(defSlice) {
						elemDefaults = append(elemDefaults, defSlice[i])
					}
				} else if def != nil {
					elemDefaults = append(elemDefaults, def)
				}
			}
			if err := walkMarkerAncestorDefaults(
				itemMap, nextPath, elemDefaults, hasAncestorDefault, depth+1, nodes, markerNodes,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func walkMarkerSubschemaDefaults(
	node map[string]interface{},
	path []string,
	activeDefaults []interface{},
	hasAncestorDefault bool,
	depth int,
	nodes *int,
	markerNodes map[uintptr]bool,
) error {
	for _, subKey := range markerSubschemaKeys {
		if sub, isMap := node[subKey].(map[string]interface{}); isMap && markerNodes[reflect.ValueOf(sub).Pointer()] {
			if err := walkMarkerAncestorDefaults(
				sub, path, activeDefaults, hasAncestorDefault, depth+1, nodes, markerNodes,
			); err != nil {
				return err
			}
		}
	}
	for _, mapKey := range markerMapMapKeys {
		if m, isMap := node[mapKey].(map[string]interface{}); isMap {
			for _, k := range slices.Sorted(maps.Keys(m)) {
				if sub, subIsMap := m[k].(map[string]interface{}); subIsMap && markerNodes[reflect.ValueOf(sub).Pointer()] {
					if err := walkMarkerAncestorDefaults(
						sub, path, activeDefaults, hasAncestorDefault, depth+1, nodes, markerNodes,
					); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, sliceKey := range markerCombinatorKeys {
		if list, isSlice := node[sliceKey].([]interface{}); isSlice {
			for _, item := range list {
				if sub, isMap := item.(map[string]interface{}); isMap && markerNodes[reflect.ValueOf(sub).Pointer()] {
					if err := walkMarkerAncestorDefaults(
						sub, path, activeDefaults, hasAncestorDefault, depth+1, nodes, markerNodes,
					); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// scanSchemaPoolIDs mirrors gojsonschema/schemaPool.go parseReferencesRecursive
// to block $id/id fragment re-anchoring anywhere gojsonschema registers ids.
// It scans every map except const/enum and the name-level map of properties,
// patternProperties, and dependencies. Outside default/examples any string
// "$id"/"id" is rejected, and inside default/examples any string "$id"/"id"
// carrying '#', ':', leading "//", or resolving through currentRef.Inherits
// to a scheme/host/fragment/root reference is rejected.
func scanSchemaPoolIDs(
	node interface{},
	currentRef gojsonreference.JsonReference,
	inDefaultOrExamples bool,
	skipNameLevelMap bool,
	depth int,
	nodes *int,
) error {
	if depth > MaxSchemaDepth {
		return fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	*nodes++
	if *nodes > MaxSchemaNodes {
		return fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	switch v := node.(type) {
	case map[string]interface{}:
		childRef := currentRef
		if !skipNameLevelMap {
			var err error
			childRef, err = checkSchemaPoolMapIDs(v, currentRef, inDefaultOrExamples)
			if err != nil {
				return err
			}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			child := v[k]
			if !inDefaultOrExamples && !skipNameLevelMap {
				switch k {
				case "const", schemaKeyEnum:
					continue
				case schemaKeyProperties, schemaKeyPatternProperties, schemaKeyDependencies:
					if err := scanSchemaPoolIDs(child, childRef, false, true, depth+1, nodes); err != nil {
						return err
					}
					continue
				case schemaKeyDefault, "examples", MarkerClaim:
					if err := scanSchemaPoolIDs(child, childRef, true, false, depth+1, nodes); err != nil {
						return err
					}
					continue
				}
			}
			if err := scanSchemaPoolIDs(child, childRef, inDefaultOrExamples, false, depth+1, nodes); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, item := range v {
			if err := scanSchemaPoolIDs(item, currentRef, inDefaultOrExamples, false, depth+1, nodes); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkSchemaPoolMapIDs(
	v map[string]interface{}, currentRef gojsonreference.JsonReference, inDefaultOrExamples bool,
) (gojsonreference.JsonReference, error) {
	childRef := currentRef
	// Validate both "$id" and "id", updating childRef in the same precedence order as schemaPool.go ("id" over "$id").
	for _, idKey := range []string{"$id", "id"} {
		rawID, ok := v[idKey]
		if !ok {
			continue
		}
		idStr, isStr := rawID.(string)
		if !isStr {
			continue
		}
		if !inDefaultOrExamples {
			return childRef, fmt.Errorf("schema %s is not allowed", idKey)
		}
		if strings.Contains(idStr, "#") || strings.Contains(idStr, ":") || strings.HasPrefix(idStr, "//") {
			return childRef, fmt.Errorf("schema %s URI or fragment is not allowed in default/examples", idKey)
		}
		jsonRef, err := gojsonreference.NewJsonReference(idStr)
		if err != nil {
			continue
		}
		nextRef, err := currentRef.Inherits(jsonRef)
		if err != nil || nextRef == nil {
			continue
		}
		u := nextRef.GetUrl()
		if u == nil || u.Scheme != "" || u.Host != "" || u.Fragment != "" || nextRef.String() == "" || nextRef.String() == "#" {
			return childRef, fmt.Errorf("schema %s URI or fragment is not allowed in default/examples", idKey)
		}
		childRef = *nextRef
	}
	return childRef, nil
}

func chargeExpandedSchemaBudgets(v map[string]interface{}, regexes *schemaRegexBudget, chargeUniqueList bool) error {
	if regexes == nil {
		return nil
	}
	if rawPat, ok := v["pattern"]; ok {
		if pat, isStr := rawPat.(string); isStr {
			if err := regexes.check("schema pattern", pat, false); err != nil {
				return err
			}
		}
	}
	if rawPatProps, ok := v[schemaKeyPatternProperties]; ok {
		if patMap, isMap := rawPatProps.(map[string]interface{}); isMap {
			for _, pat := range slices.Sorted(maps.Keys(patMap)) {
				if err := regexes.check("schema patternProperties", pat, true); err != nil {
					return err
				}
			}
		}
	}
	if regexes.nodeWork != nil {
		nw := regexes.nodeWork[reflect.ValueOf(v).Pointer()]
		if lit := nw.literalPayloadBytes(); lit > 0 {
			if lit > maxSchemaJSONBytes-regexes.literalBytes {
				return fmt.Errorf("schema reference expansion exceeds maximum expanded literal size of %d bytes", maxSchemaJSONBytes)
			}
			regexes.literalBytes += lit
		}
		if chargeUniqueList && nw.uniqueListWork > 0 {
			if nw.uniqueListWork > maxSchemaUniqueListWork-regexes.uniqueListWork {
				return errors.New("schema reference expansion exceeds compile-time uniqueness budget")
			}
			regexes.uniqueListWork += nw.uniqueListWork
		}
	}
	return nil
}

func chargeCompiledRefSubtree(node interface{}, kind schemaNodeKind, depth int, pool *schemaRegexBudget) error {
	if pool == nil || kind == nodeLiteralData {
		return nil
	}
	if depth > MaxSchemaDepth {
		return fmt.Errorf("schema reference expansion exceeds maximum depth of %d", MaxSchemaDepth)
	}
	pool.poolNodes++
	if pool.poolNodes > MaxSchemaNodes {
		return fmt.Errorf("schema reference expansion exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	switch v := node.(type) {
	case map[string]interface{}:
		if kind == nodeSchemaObject {
			if err := chargeExpandedSchemaBudgets(v, pool, true); err != nil {
				return err
			}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			if kind == nodeSchemaObject && k == schemaKeyDefs {
				// gojsonschema Draft-07 only parses "definitions" eagerly; "$defs" entries
				// are compiled only when directly targeted by their own $ref.
				continue
			}
			child := v[k]
			childKind := nextChildKind(kind, k, child)
			if err := chargeCompiledRefSubtree(child, childKind, depth+1, pool); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, item := range v {
			if err := chargeCompiledRefSubtree(item, nodeSchemaObject, depth+1, pool); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkRefGraph(
	root map[string]interface{},
	node interface{},
	kind schemaNodeKind,
	depth int,
	activePointers map[string]bool,
	activeTargets map[uintptr]bool,
	expansions *int,
	expandedNodes *int,
	regexes *schemaRegexBudget,
	inRefTarget bool,
	trackBudget bool,
) error {
	if kind == nodeLiteralData {
		return nil
	}
	if depth > MaxSchemaDepth {
		return fmt.Errorf("schema reference expansion exceeds maximum depth of %d", MaxSchemaDepth)
	}
	*expandedNodes++
	if *expandedNodes > MaxSchemaNodes {
		return fmt.Errorf("schema reference expansion exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	switch v := node.(type) {
	case map[string]interface{}:
		childInRef := inRefTarget
		if kind == nodeSchemaObject {
			if trackBudget {
				if err := chargeExpandedSchemaBudgets(v, regexes, false); err != nil {
					return err
				}
			}
			if inRefTarget && hasKuboCDMarker(v) {
				return errors.New("KuboCD schema markers are not allowed inside $ref targets")
			}
			if rawRef, ok := v["$ref"]; ok {
				if err := expandLocalRef(root, rawRef, depth, activePointers, activeTargets, expansions, expandedNodes, regexes, trackBudget); err != nil {
					return err
				}
				childInRef = true
			}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			child := v[k]
			childKind := nextChildKind(kind, k, child)
			childTrack := trackBudget
			if kind == nodeSchemaObject && (k == "definitions" || k == schemaKeyDefs) {
				childTrack = false
			}
			if err := checkRefGraph(
				root, child, childKind, depth+1, activePointers, activeTargets, expansions, expandedNodes, regexes, childInRef, childTrack,
			); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, item := range v {
			if err := checkRefGraph(
				root, item, nodeSchemaObject, depth+1, activePointers, activeTargets, expansions, expandedNodes, regexes, inRefTarget, trackBudget,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func expandLocalRef(
	root map[string]interface{},
	rawRef interface{},
	depth int,
	activePointers map[string]bool,
	activeTargets map[uintptr]bool,
	expansions *int,
	expandedNodes *int,
	regexes *schemaRegexBudget,
	trackBudget bool,
) error {
	refStr, isStr := rawRef.(string)
	if !isStr || !strings.HasPrefix(refStr, "#/") {
		return errExternalSchemaRef
	}
	canonicalPtr, target, err := resolveLocalReference(root, refStr)
	if err != nil {
		return err
	}
	if regexes != nil && regexes.refTargets != nil {
		regexes.refTargets[refStr] = target
	}
	if activePointers[canonicalPtr] {
		return errCyclicSchemaRef
	}
	var targetPtr uintptr
	if targetMap, ok := target.(map[string]interface{}); ok {
		targetPtr = reflect.ValueOf(targetMap).Pointer()
		if targetPtr != 0 && activeTargets[targetPtr] {
			return errCyclicSchemaRef
		}
	}
	*expansions++
	if *expansions > MaxRefExpansions {
		return fmt.Errorf("schema $ref expansion exceeds maximum limit of %d", MaxRefExpansions)
	}
	if regexes != nil && regexes.compiledPool != nil && !regexes.seenCompiledRefs[canonicalPtr] {
		regexes.seenCompiledRefs[canonicalPtr] = true
		if err := chargeCompiledRefSubtree(target, nodeSchemaObject, 0, regexes.compiledPool); err != nil {
			return err
		}
	}
	activePointers[canonicalPtr] = true
	if targetPtr != 0 {
		activeTargets[targetPtr] = true
	}
	err = checkRefGraph(root, target, nodeSchemaObject, depth+1, activePointers, activeTargets, expansions, expandedNodes, regexes, true, trackBudget)
	delete(activePointers, canonicalPtr)
	if targetPtr != 0 {
		delete(activeTargets, targetPtr)
	}
	return err
}

// resolveLocalReference parses refStr with gojsonreference and enforces strict
// canonical RFC 6901 + RFC 3986 local pointer syntax so every target maps 1:1
// onto gojsonschema's referencePool cache key.
func resolveLocalReference(root map[string]interface{}, refStr string) (string, interface{}, error) {
	if !strings.HasPrefix(refStr, "#/") {
		return "", nil, errExternalSchemaRef
	}
	ref, err := gojsonreference.NewJsonReference(refStr)
	if err != nil {
		return "", nil, errExternalSchemaRef
	}
	u := ref.GetUrl()
	if u == nil || u.Scheme != "" || u.Host != "" || u.Path != "" || u.RawQuery != "" || !strings.HasPrefix(u.Fragment, "/") {
		return "", nil, errExternalSchemaRef
	}
	ptr, err := gojsonpointer.NewJsonPointer(u.Fragment)
	if err != nil {
		return "", nil, errors.New("invalid local JSON schema $ref pointer")
	}
	if canonical := (&url.URL{Fragment: ptr.String()}).String(); refStr != canonical {
		return "", nil, errors.New("non-canonical local JSON schema $ref pointer is not allowed")
	}
	target, _, err := ptr.Get(root)
	if err != nil {
		return "", nil, errors.New("unresolved local JSON schema $ref")
	}
	if err := validateRefPointerPath(root, ptr.String()); err != nil {
		return "", nil, err
	}
	switch target.(type) {
	case map[string]interface{}, bool:
		return ptr.String(), target, nil
	default:
		return "", nil, errors.New("local JSON schema $ref target must be an object or boolean")
	}
}

func hasValidRFC6901Tildes(rawTok string) bool {
	for i := 0; i < len(rawTok); i++ {
		if rawTok[i] != '~' {
			continue
		}
		if i+1 >= len(rawTok) || (rawTok[i+1] != '0' && rawTok[i+1] != '1') {
			return false
		}
		i++
	}
	return true
}

func validateRefPointerPath(root map[string]interface{}, pointerStr string) error {
	if !strings.HasPrefix(pointerStr, "/") {
		return errors.New("invalid local JSON schema $ref pointer")
	}
	var cur interface{} = root
	curKind := nodeSchemaObject
	for _, rawTok := range strings.Split(pointerStr[1:], "/") {
		if !hasValidRFC6901Tildes(rawTok) {
			return errors.New("non-canonical local JSON schema $ref pointer is not allowed")
		}
		switch node := cur.(type) {
		case map[string]interface{}:
			tok := strings.ReplaceAll(strings.ReplaceAll(rawTok, "~1", "/"), "~0", "~")
			next, ok := node[tok]
			if !ok {
				return errors.New("unresolved local JSON schema $ref")
			}
			curKind = nextChildKind(curKind, tok, next)
			if curKind == nodeLiteralData {
				return errors.New("local JSON schema $ref cannot point into literal schema data")
			}
			cur = next
		case []interface{}:
			idx, err := strconv.Atoi(rawTok)
			if err != nil || idx < 0 || idx >= len(node) || rawTok != strconv.Itoa(idx) {
				return errors.New("unresolved local JSON schema $ref")
			}
			if curKind == nodeLiteralData {
				return errors.New("local JSON schema $ref cannot point into literal schema data")
			}
			curKind = nodeSchemaObject
			cur = node[idx]
		default:
			return errors.New("unresolved local JSON schema $ref")
		}
	}
	if curKind != nodeSchemaObject {
		return errors.New("local JSON schema $ref must target a schema object")
	}
	return nil
}
