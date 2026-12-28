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
	// MaxSchemaRegexes bounds total regular expressions (pattern and patternProperties) per schema.
	MaxSchemaRegexes = 128
	// maxSchemaJSONBytes caps the marshaled JSON representation of one schema.
	maxSchemaJSONBytes = 4 << 20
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
	compiled *gojsonschema.Schema
	decoded  map[string]interface{}
	weight   int64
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
	return s.compiled.Validate(gojsonschema.NewGoLoader(document))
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
	regexInsts, err := validateDecodedSchemaWithWeight(decodedRoot)
	if err != nil {
		return nil, err
	}
	compiled, err := compileClosedSchema(rawBytes)
	if err != nil {
		return nil, errors.New("invalid JSON schema")
	}
	weight := int64(regexInsts) * 64
	return &Schema{compiled: compiled, decoded: decodedRoot, weight: weight}, nil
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
	_, err := validateDecodedSchemaWithWeight(root)
	return err
}

type schemaRegexBudget struct {
	count int
	insts int
}

func (b *schemaRegexBudget) check(label, pattern string) error {
	if b != nil {
		b.count++
		if b.count > MaxSchemaRegexes {
			return fmt.Errorf("schema exceeds maximum of %d regular expressions", MaxSchemaRegexes)
		}
	}
	insts, err := misc.ValidateBoundedRegex(label, pattern, misc.DefaultMaxRegexPatternLen, misc.DefaultMaxRegexProgInst)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", label, err)
	}
	if b != nil {
		b.insts += insts
	}
	return nil
}

func validateDecodedSchemaWithWeight(root map[string]interface{}) (int, error) {
	nodes := 0
	var regexes schemaRegexBudget
	if err := validateSchemaNode(root, nodeSchemaObject, 0, &nodes, &regexes); err != nil {
		return 0, err
	}
	rootRef, err := gojsonreference.NewJsonReference("#")
	if err != nil {
		return 0, errors.New("invalid root schema reference")
	}
	idNodes := 0
	if err := scanSchemaPoolIDs(root, rootRef, false, false, 0, &idNodes); err != nil {
		return 0, err
	}
	expansions := 0
	expandedNodes := 0
	if err := checkRefGraph(
		root, root, nodeSchemaObject, 0,
		make(map[string]bool), make(map[uintptr]bool),
		&expansions, &expandedNodes, false,
	); err != nil {
		return 0, err
	}
	return regexes.insts, nil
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
		if err := regexes.check("schema pattern", pat); err != nil {
			return err
		}
	}
	if rawPatProps, ok := v[schemaKeyPatternProperties]; ok {
		patMap, isMap := rawPatProps.(map[string]interface{})
		if !isMap {
			return errors.New("schema patternProperties must be an object")
		}
		for _, pat := range slices.Sorted(maps.Keys(patMap)) {
			if err := regexes.check("schema patternProperties", pat); err != nil {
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
	inRefTarget bool,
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
			if inRefTarget {
				if err := validateSchemaObjectKeywords(v, nil); err != nil {
					return err
				}
				if hasKuboCDMarker(v) {
					return errors.New("KuboCD schema markers are not allowed inside $ref targets")
				}
			}
			if rawRef, ok := v["$ref"]; ok {
				if err := expandLocalRef(root, rawRef, depth, activePointers, activeTargets, expansions, expandedNodes); err != nil {
					return err
				}
				childInRef = true
			}
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			child := v[k]
			childKind := nextChildKind(kind, k, child)
			if err := checkRefGraph(
				root, child, childKind, depth+1, activePointers, activeTargets, expansions, expandedNodes, childInRef,
			); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, item := range v {
			if err := checkRefGraph(
				root, item, nodeSchemaObject, depth+1, activePointers, activeTargets, expansions, expandedNodes, inRefTarget,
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
	err = checkRefGraph(root, target, nodeSchemaObject, depth+1, activePointers, activeTargets, expansions, expandedNodes, true)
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
