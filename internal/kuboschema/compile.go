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
	// maxSchemaJSONBytes caps the marshaled JSON representation of one schema.
	maxSchemaJSONBytes = 4 << 20
	// Validation-time regex work caps preventing gojsonschema per-key patternProperties
	// recompilation and pattern NFA CPU exhaustion on large or adversarial documents.
	maxValidatePatternPropChecks = 4096
	maxValidatePatternPropWork   = 512 << 10
	maxValidatePatternWork       = 8 << 20
	maxValidateWalkSteps         = 100000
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
type Schema struct {
	compiled           *gojsonschema.Schema
	decoded            map[string]interface{}
	weight             int64
	regexInsts         map[string]int
	patternPropRegexes map[string]*regexp.Regexp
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
func (s *Schema) Validate(document interface{}) (*gojsonschema.Result, error) {
	if s == nil || s.compiled == nil {
		return nil, errors.New("nil JSON schema")
	}
	if len(s.regexInsts) > 0 {
		if err := s.checkValidateRegexBudget(document); err != nil {
			return nil, err
		}
	}
	return s.compiled.Validate(gojsonschema.NewGoLoader(document))
}

type validateBudgetState struct {
	steps             int
	patternPropChecks int
	patternPropWork   int
	patternWork       int
}

func (b *validateBudgetState) chargeStep() error {
	b.steps++
	if b.steps > maxValidateWalkSteps {
		return errors.New("document exceeds schema validation step budget")
	}
	return nil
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

func (s *Schema) checkValidateRegexBudget(document interface{}) error {
	var state validateBudgetState
	return s.walkValidateSchema(s.decoded, document, 0, &state, make(map[schemaVisitKey]bool))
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

func (s *Schema) walkValidateSchema(
	schemaNode interface{},
	doc interface{},
	depth int,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	sch, ok := schemaNode.(map[string]interface{})
	if !ok || sch == nil {
		return nil
	}
	if depth > MaxSchemaDepth {
		return fmt.Errorf("document exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	if err := state.chargeStep(); err != nil {
		return err
	}
	if rawRef, hasRef := sch["$ref"]; hasRef {
		if refStr, isStr := rawRef.(string); isStr {
			if _, target, err := resolveLocalReference(s.decoded, refStr); err == nil {
				if err := s.walkValidateSchema(target, doc, depth+1, state, ancestors); err != nil {
					return err
				}
			}
		}
	}
	for _, comb := range []string{"allOf", "anyOf", "oneOf"} {
		if subs, isSlice := sch[comb].([]interface{}); isSlice {
			for _, sub := range subs {
				if err := s.walkValidateSchema(sub, doc, depth+1, state, ancestors); err != nil {
					return err
				}
			}
		}
	}
	for _, single := range []string{"not", "if", "then", "else"} {
		if sub, isMap := sch[single].(map[string]interface{}); isMap {
			if err := s.walkValidateSchema(sub, doc, depth+1, state, ancestors); err != nil {
				return err
			}
		}
	}
	if str, isStr := asString(doc); isStr {
		if pat, hasPat := sch["pattern"].(string); hasPat {
			if err := state.chargePatternWork(len(str), s.regexInsts[pat]); err != nil {
				return err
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
		if deps, hasDeps := sch["dependencies"].(map[string]interface{}); hasDeps {
			for _, depKey := range slices.Sorted(maps.Keys(deps)) {
				if _, present := docMap[depKey]; !present {
					continue
				}
				if depSch, isSub := deps[depKey].(map[string]interface{}); isSub {
					if err := s.walkValidateSchema(depSch, docMap, depth+1, state, ancestors); err != nil {
						return err
					}
				}
			}
		}
		ancestors[mapKey] = true
		defer delete(ancestors, mapKey)
		return s.walkValidateObject(sch, docMap, depth, state, ancestors)
	}
	if docSlice, sliceKey, isSlice := asSlice(doc); isSlice {
		if sliceKey.ptr != 0 {
			if ancestors[sliceKey] {
				return errors.New("document contains a cyclic list")
			}
			ancestors[sliceKey] = true
			defer delete(ancestors, sliceKey)
		}
		return s.walkValidateArray(sch, docSlice, depth, state, ancestors)
	}
	return nil
}

func (s *Schema) walkValidateObject(
	sch map[string]interface{},
	doc map[string]interface{},
	depth int,
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	if propNames, isMap := sch["propertyNames"].(map[string]interface{}); isMap {
		for k := range doc {
			if err := s.walkValidateSchema(propNames, k, depth+1, state, ancestors); err != nil {
				return err
			}
		}
	}
	props, _ := sch["properties"].(map[string]interface{})
	for k, v := range doc {
		if sub, ok := props[k]; ok {
			if err := s.walkValidateSchema(sub, v, depth+1, state, ancestors); err != nil {
				return err
			}
		}
	}
	addProps, hasAddProps := sch["additionalProperties"].(map[string]interface{})
	var matchedByPatProp map[string]bool
	if patProps, isMap := sch[schemaKeyPatternProperties].(map[string]interface{}); isMap && len(patProps) > 0 {
		for _, pat := range slices.Sorted(maps.Keys(patProps)) {
			inst := s.regexInsts[pat]
			compileCost := max(inst, len(pat)/16, 1)
			if err := state.chargePatternPropCompile(len(doc), compileCost); err != nil {
				return err
			}
			re := s.patternPropRegexes[pat]
			sub := patProps[pat]
			for k, v := range doc {
				if err := state.chargePatternWork(len(k), inst); err != nil {
					return err
				}
				if re != nil && re.MatchString(k) {
					if hasAddProps {
						if matchedByPatProp == nil {
							matchedByPatProp = make(map[string]bool)
						}
						matchedByPatProp[k] = true
					}
					if err := s.walkValidateSchema(sub, v, depth+1, state, ancestors); err != nil {
						return err
					}
				}
			}
		}
	}
	if hasAddProps {
		for k, v := range doc {
			if _, inProps := props[k]; inProps || matchedByPatProp[k] {
				continue
			}
			if err := s.walkValidateSchema(addProps, v, depth+1, state, ancestors); err != nil {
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
	state *validateBudgetState,
	ancestors map[schemaVisitKey]bool,
) error {
	switch items := sch["items"].(type) {
	case map[string]interface{}:
		for _, elem := range doc {
			if err := s.walkValidateSchema(items, elem, depth+1, state, ancestors); err != nil {
				return err
			}
		}
	case []interface{}:
		for i, elem := range doc {
			if i < len(items) {
				if err := s.walkValidateSchema(items[i], elem, depth+1, state, ancestors); err != nil {
					return err
				}
			} else if addItems, isMap := sch["additionalItems"].(map[string]interface{}); isMap {
				if err := s.walkValidateSchema(addItems, elem, depth+1, state, ancestors); err != nil {
					return err
				}
			}
		}
	}
	if containsSch, isMap := sch["contains"].(map[string]interface{}); isMap {
		for _, elem := range doc {
			if err := s.walkValidateSchema(containsSch, elem, depth+1, state, ancestors); err != nil {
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
	weight := int64(summary.weightInsts) * 64
	return &Schema{
		compiled:           compiled,
		decoded:            decodedRoot,
		weight:             weight,
		regexInsts:         summary.instCache,
		patternPropRegexes: patPropRegexes,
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
)

var mapOfSubschemasKeywords = map[string]bool{
	schemaKeyProperties:        true,
	schemaKeyPatternProperties: true,
	"definitions":              true,
	"$defs":                    true,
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
	weightInsts     int
	instCache       map[string]int
	patternPropKeys map[string]struct{}
}

type schemaRegexBudget struct {
	count            int
	patternPropCount int
	insts            int
	instCache        map[string]int
	patternPropKeys  map[string]struct{}
}

func (b *schemaRegexBudget) check(label, pattern string, isPatternProperty bool) error {
	if b != nil {
		b.count++
		if b.count > MaxSchemaRegexes {
			return fmt.Errorf("schema exceeds maximum of %d regular expressions", MaxSchemaRegexes)
		}
		if isPatternProperty {
			b.patternPropCount++
			if b.patternPropCount > MaxSchemaPatternProperties {
				return fmt.Errorf("schema exceeds maximum of %d patternProperties regular expressions", MaxSchemaPatternProperties)
			}
		}
	}
	var (
		insts int
		ok    bool
	)
	if b != nil && b.instCache != nil {
		insts, ok = b.instCache[pattern]
	}
	if !ok {
		var err error
		insts, err = misc.ValidateBoundedRegex(label, pattern, misc.DefaultMaxRegexPatternLen, misc.DefaultMaxRegexProgInst)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", label, err)
		}
		if b != nil {
			if b.instCache == nil {
				b.instCache = make(map[string]int)
			}
			b.instCache[pattern] = insts
		}
	}
	if b != nil {
		if insts > MaxSchemaRegexTotalInsts-b.insts {
			return fmt.Errorf("schema exceeds maximum total regular expression complexity of %d instructions", MaxSchemaRegexTotalInsts)
		}
		b.insts += insts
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
	patternPropKeys := make(map[string]struct{})
	rawRegexes := schemaRegexBudget{instCache: instCache, patternPropKeys: patternPropKeys}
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
	expandedRegexes := schemaRegexBudget{instCache: instCache, patternPropKeys: patternPropKeys}
	if err := checkRefGraph(
		root, root, nodeSchemaObject, 0,
		make(map[string]bool), make(map[uintptr]bool),
		&expansions, &expandedNodes, &expandedRegexes, false, true,
	); err != nil {
		return schemaRegexSummary{}, err
	}
	return schemaRegexSummary{
		weightInsts:     max(rawRegexes.insts, expandedRegexes.insts),
		instCache:       instCache,
		patternPropKeys: patternPropKeys,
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
				if err := validateSchemaObjectKeywords(v, regexes); err != nil {
					return err
				}
			} else if inRefTarget {
				if err := validateSchemaObjectKeywords(v, nil); err != nil {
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
			if kind == nodeSchemaObject && (k == "definitions" || k == "$defs") {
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

// resolveLocalReference parses refStr with gojsonreference and resolves its
// URL-decoded fragment with gojsonpointer so percent-encoded pointers such as
// "#/definitions/%61" resolve identically to gojsonschema.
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

func validateRefPointerPath(root map[string]interface{}, pointerStr string) error {
	if !strings.HasPrefix(pointerStr, "/") {
		return errors.New("invalid local JSON schema $ref pointer")
	}
	var cur interface{} = root
	curKind := nodeSchemaObject
	for _, rawTok := range strings.Split(pointerStr[1:], "/") {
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
			if err != nil || idx < 0 || idx >= len(node) {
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
