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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kubopackage"
	"kubocd/internal/kuboschema"
	"kubocd/internal/misc"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	schemaKeyProperties  = "properties"
	schemaKeyDefinitions = "definitions"
	schemaKeyDefs        = "$defs"
)

// ClaimPreview says what a claim parameter received when rendered without a cluster binding it.
type ClaimPreview struct {
	Parameter   string `json:"parameter"`
	Claim       string `json:"claim"`
	Contract    string `json:"contract"`
	Connection  string `json:"connection,omitempty"`
	Provisioner string `json:"provisioner,omitempty"`
	// Properties of the contract the provisioner sets for each claim, given a placeholder
	Placeholders []string `json:"placeholders,omitempty"`
}

// ClaimsPreviewResult gives each claim parameter the values it would get once bound.
type ClaimsPreviewResult struct {
	// Inputs of the claims naming a connection, resolved like a connectionRef
	Inputs   []*kubopackage.InputRendered
	Bindings []RefBinding
	// Values of the claims naming a provisioner, by alias, to add to the input model before the bindings apply
	Values   map[string]interface{}
	Previews []ClaimPreview
}

// PreviewClaims resolves the claim parameters without creating any Claim. A claim naming a connection gets
// its values. A claim naming a provisioner gets the values the provisioner announces from a READY Release in
// the same namespace or in trustedNamespaces, the default values of the contract, its requirements of the same
// name as a property, and a placeholder for each other property. The requirements are checked at deploy time only.
func PreviewClaims(ctx context.Context, reader client.Reader, release *kv1alpha1.Release, decls []kuboschema.ClaimDecl,
	parameters map[string]interface{}, inputs []*kubopackage.InputRendered,
	trustedNamespaces ...string) (*ClaimsPreviewResult, error) {
	params, err := claimParameters(release.Name, decls, parameters, inputs)
	if err != nil {
		return nil, err
	}
	if len(params) > MaxWatchedInputConnections-len(inputs) {
		return nil, fmt.Errorf("package inputs and claims exceed the maximum of %d entries", MaxWatchedInputConnections)
	}
	trusted := make(map[string]bool, len(trustedNamespaces))
	for _, ns := range trustedNamespaces {
		if ns != "" {
			trusted[ns] = true
		}
	}
	result := &ClaimsPreviewResult{Values: make(map[string]interface{})}
	for _, param := range params {
		preview := ClaimPreview{Parameter: param.Alias, Claim: param.Name, Contract: param.Contract}
		result.Bindings = append(result.Bindings, RefBinding{Alias: param.Alias, Path: param.Path})
		if param.Target.Connection != "" {
			input := &kubopackage.InputRendered{Contract: param.Contract, Kind: kv1alpha1.KindConnection, Alias: param.Alias}
			input.ConnectionRef.Name = param.Target.Connection
			input.ConnectionRef.Namespace = release.Namespace
			result.Inputs = append(result.Inputs, input)
			preview.Connection = param.Target.Connection
		} else {
			values, placeholders, err := provisionerPreview(ctx, reader, release.Namespace, param, trusted)
			if err != nil {
				return nil, fmt.Errorf("claim '%s': %w", param.Name, err)
			}
			result.Values[param.Alias] = values
			preview.Provisioner = param.Target.Provisioner
			preview.Placeholders = placeholders
		}
		result.Previews = append(result.Previews, preview)
	}
	return result, nil
}

func provisionerPreview(ctx context.Context, reader client.Reader, namespace string, param claimParameter,
	trustedNamespaces map[string]bool) (map[string]interface{}, []string, error) {
	announced, err := announcedValues(ctx, reader, namespace, param.Target.Provisioner, param.Contract, trustedNamespaces)
	if err != nil {
		return nil, nil, err
	}
	contract, err := findContractNamed(ctx, reader, param.Contract)
	if err != nil {
		return nil, nil, err
	}
	if contract == nil {
		return nil, nil, fmt.Errorf("contract '%s' not found", param.Contract)
	}
	defaults, schema, _, err := resolveContract(contract)
	if err != nil {
		return nil, nil, fmt.Errorf("contract '%s' is in error: %w", param.Contract, err)
	}
	if len(announced) > 0 {
		validationValues := misc.MergeMaps(pruneEmptyDefaultLists(clonePlainMap(defaults)), announced)
		if err := validateAnnouncedValues(validationValues, schema, param.Target.Provisioner, param.Contract); err != nil {
			return nil, nil, err
		}
	}
	values := misc.MergeMaps(clonePlainMap(defaults), announced)
	properties, _ := schema["properties"].(map[string]interface{})
	placeholders := make([]string, 0)
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		// The defaulter gives an empty list to every array: that is no value.
		if value, set := values[name]; set && !isEmptyList(value) {
			continue
		}
		if requirement, ok := param.Requirements[name]; ok {
			values[name] = requirement
			continue
		}
		property, _ := properties[name].(map[string]interface{})
		values[name] = placeholder(property, param.Target.Provisioner)
		placeholders = append(placeholders, name)
	}
	return values, placeholders, nil
}

// pruneEmptyDefaultLists recursively drops empty array slices synthesized by
// kuboschema.Defaulter (and parent maps that only wrapped synthesized empty slices)
// before partial announcement validation so unannounced array properties with
// minItems do not fail before per-claim provisioning.
func pruneEmptyDefaultLists(m map[string]interface{}) map[string]interface{} {
	if len(m) == 0 {
		return m
	}
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		if isEmptyList(v) {
			continue
		}
		if sub, isMap := v.(map[string]interface{}); isMap {
			pruned := pruneEmptyDefaultLists(sub)
			if len(pruned) == 0 && len(sub) > 0 {
				continue
			}
			out[k] = pruned
			continue
		}
		out[k] = v
	}
	return out
}

const (
	strictRefDefPrefix    = "__kubocd_strict_ref_"
	partialRefDefPrefix   = "__kubocd_partial_ref_"
	schemaKeyAnyOf        = "anyOf"
	schemaKeyOneOf        = "oneOf"
	schemaKeyPatternProps = "patternProperties"
)

type strictPredicateRewriter struct {
	rawRoot       map[string]interface{}
	strictDefs    map[string]interface{}
	byRef         map[string]string
	inProgress    map[string]bool
	partialDefs   map[string]interface{}
	byPartialRef  map[string]string
	partialInProg map[string]bool
	seq           int
	partialRefSeq int
}

func resolveLocalJSONPointer(root map[string]interface{}, ref string) (interface{}, string, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, "", false
	}
	decodedFrag, err := url.PathUnescape(ref[2:])
	if err != nil {
		return nil, "", false
	}
	parts := strings.Split(decodedFrag, "/")
	canonParts := make([]string, 0, len(parts))
	var cur interface{} = root
	for _, rawTok := range parts {
		tok := strings.ReplaceAll(strings.ReplaceAll(rawTok, "~1", "/"), "~0", "~")
		canonParts = append(canonParts, strings.ReplaceAll(strings.ReplaceAll(tok, "~", "~0"), "/", "~1"))
		switch node := cur.(type) {
		case map[string]interface{}:
			next, exists := node[tok]
			if !exists {
				return nil, "", false
			}
			cur = next
		case []interface{}:
			idx, aerr := strconv.Atoi(tok)
			if aerr != nil || idx < 0 || idx >= len(node) {
				return nil, "", false
			}
			cur = node[idx]
		default:
			return nil, "", false
		}
	}
	_, isMap := cur.(map[string]interface{})
	_, isBool := cur.(bool)
	if !isMap && !isBool {
		return nil, "", false
	}
	return cur, "#/" + strings.Join(canonParts, "/"), true
}

func (rw *strictPredicateRewriter) nextDefName(prefix string, seq *int) string {
	existingDefs, _ := rw.rawRoot[schemaKeyDefinitions].(map[string]interface{})
	for {
		candidate := fmt.Sprintf("%s%d", prefix, *seq)
		*seq++
		if _, collision := existingDefs[candidate]; !collision {
			return candidate
		}
	}
}

func (rw *strictPredicateRewriter) cloneStrictNode(
	node interface{}, inNameLevelMap bool, depth int,
) interface{} {
	if depth > kuboschema.MaxSchemaDepth {
		return node
	}
	switch v := node.(type) {
	case map[string]interface{}:
		if inNameLevelMap {
			cloned := make(map[string]interface{}, len(v))
			for k, child := range v {
				cloned[k] = rw.cloneStrictNode(child, false, depth+1)
			}
			return cloned
		}
		var rewrittenRef string
		if ref, ok := v["$ref"].(string); ok {
			if target, canonRef, resolved := resolveLocalJSONPointer(rw.rawRoot, ref); resolved && !rw.inProgress[canonRef] {
				defName, exists := rw.byRef[canonRef]
				if !exists {
					defName = rw.nextDefName(strictRefDefPrefix, &rw.seq)
					rw.byRef[canonRef] = defName
					rw.inProgress[canonRef] = true
					rw.strictDefs[defName] = rw.cloneStrictNode(target, false, depth+1)
					delete(rw.inProgress, canonRef)
				}
				rewrittenRef = "#/definitions/" + defName
			}
		}
		cloned := make(map[string]interface{}, len(v))
		for k, child := range v {
			if k == "$ref" && rewrittenRef != "" {
				cloned[k] = rewrittenRef
				continue
			}
			if k == "default" || k == "examples" || k == "const" || k == "enum" {
				cloned[k] = child
				continue
			}
			isNameMap := k == schemaKeyProperties || k == schemaKeyPatternProps || k == "dependencies" ||
				k == schemaKeyDefinitions || k == schemaKeyDefs
			cloned[k] = rw.cloneStrictNode(child, isNameMap, depth+1)
		}
		return cloned
	case []interface{}:
		cloned := make([]interface{}, len(v))
		for i, item := range v {
			cloned[i] = rw.cloneStrictNode(item, false, depth+1)
		}
		return cloned
	default:
		return node
	}
}

func stripCompletenessMapMap(raw interface{}, depth int, rw *strictPredicateRewriter) interface{} {
	m, ok := raw.(map[string]interface{})
	if !ok {
		return raw
	}
	cloned := make(map[string]interface{}, len(m))
	for k, v := range m {
		if sub, isMap := v.(map[string]interface{}); isMap {
			cloned[k] = stripCompletenessNode(sub, depth+1, rw)
		} else {
			cloned[k] = v
		}
	}
	return cloned
}

func stripCompletenessSlice(raw interface{}, depth int, rw *strictPredicateRewriter) interface{} {
	list, ok := raw.([]interface{})
	if !ok {
		return raw
	}
	cloned := make([]interface{}, len(list))
	for i, item := range list {
		if sub, isMap := item.(map[string]interface{}); isMap {
			cloned[i] = stripCompletenessNode(sub, depth+1, rw)
		} else {
			cloned[i] = item
		}
	}
	return cloned
}

func stripCompleteness(schema map[string]interface{}, depth int) map[string]interface{} {
	rw := &strictPredicateRewriter{
		rawRoot:       schema,
		strictDefs:    make(map[string]interface{}),
		byRef:         make(map[string]string),
		inProgress:    make(map[string]bool),
		partialDefs:   make(map[string]interface{}),
		byPartialRef:  make(map[string]string),
		partialInProg: make(map[string]bool),
	}
	partial := stripCompletenessNode(schema, depth, rw)
	if len(rw.strictDefs) > 0 || len(rw.partialDefs) > 0 {
		defsMap, ok := partial[schemaKeyDefinitions].(map[string]interface{})
		if !ok {
			defsMap = make(map[string]interface{}, len(rw.strictDefs)+len(rw.partialDefs))
		} else {
			defsMap = maps.Clone(defsMap)
		}
		for k, v := range rw.partialDefs {
			defsMap[k] = v
		}
		for k, v := range rw.strictDefs {
			defsMap[k] = v
		}
		partial[schemaKeyDefinitions] = defsMap
	}
	return partial
}

func decodeJSONPointerToken(raw string) string {
	return strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
}

func refNeedsPartialCopy(rawRoot map[string]interface{}, canonRef string) bool {
	if canonRef == "#" {
		return false
	}
	segs := strings.Split(strings.TrimPrefix(canonRef, "#/"), "/")
	var cur interface{} = rawRoot
	for i := 0; i < len(segs); i++ {
		obj, ok := cur.(map[string]interface{})
		if !ok {
			return true
		}
		seg := decodeJSONPointerToken(segs[i])
		switch seg {
		case schemaKeyProperties, schemaKeyPatternProps, schemaKeyDefinitions, schemaKeyDefs:
			if i+1 >= len(segs) {
				return true
			}
			nameMap, ok := obj[seg].(map[string]interface{})
			if !ok {
				return true
			}
			i++
			cur = nameMap[decodeJSONPointerToken(segs[i])]
		case "dependencies":
			if i+1 >= len(segs) {
				return true
			}
			depMap, ok := obj[seg].(map[string]interface{})
			if !ok {
				return true
			}
			i++
			depVal := depMap[decodeJSONPointerToken(segs[i])]
			if _, isMap := depVal.(map[string]interface{}); !isMap {
				return true
			}
			cur = depVal
		case "additionalProperties", "additionalItems", "contains", "then", "else":
			cur = obj[seg]
		case "items":
			itemsVal := obj[seg]
			if itemsSlice, isSlice := itemsVal.([]interface{}); isSlice {
				if i+1 >= len(segs) {
					return true
				}
				i++
				idx, err := strconv.Atoi(decodeJSONPointerToken(segs[i]))
				if err != nil || idx < 0 || idx >= len(itemsSlice) {
					return true
				}
				cur = itemsSlice[idx]
			} else {
				cur = itemsVal
			}
		case "allOf":
			if i+1 >= len(segs) {
				return true
			}
			allSlice, ok := obj[seg].([]interface{})
			if !ok {
				return true
			}
			i++
			idx, err := strconv.Atoi(decodeJSONPointerToken(segs[i]))
			if err != nil || idx < 0 || idx >= len(allSlice) {
				return true
			}
			cur = allSlice[idx]
		default:
			return true
		}
	}
	return false
}

func stripCompletenessNode(schema map[string]interface{}, depth int, rw *strictPredicateRewriter) map[string]interface{} {
	partial := maps.Clone(schema)
	if ref, ok := partial["$ref"].(string); ok && rw != nil {
		if target, canonRef, resolved := resolveLocalJSONPointer(rw.rawRoot, ref); resolved &&
			refNeedsPartialCopy(rw.rawRoot, canonRef) && !rw.partialInProg[canonRef] {
			defName, exists := rw.byPartialRef[canonRef]
			if !exists {
				defName = rw.nextDefName(partialRefDefPrefix, &rw.partialRefSeq)
				rw.byPartialRef[canonRef] = defName
				rw.partialInProg[canonRef] = true
				if targetMap, isMap := target.(map[string]interface{}); isMap {
					rw.partialDefs[defName] = stripCompletenessNode(targetMap, depth+1, rw)
				} else {
					rw.partialDefs[defName] = target
				}
				delete(rw.partialInProg, canonRef)
			}
			partial["$ref"] = "#/definitions/" + defName
		}
	}
	delete(partial, "required")
	delete(partial, "minProperties")
	if deps, ok := partial["dependencies"].(map[string]interface{}); ok {
		kept := make(map[string]interface{}, len(deps))
		for k, v := range deps {
			if _, isPropList := v.([]interface{}); !isPropList {
				if sub, isMap := v.(map[string]interface{}); isMap && depth < kuboschema.MaxSchemaDepth {
					kept[k] = stripCompletenessNode(sub, depth+1, rw)
				} else {
					kept[k] = v
				}
			}
		}
		if len(kept) == 0 {
			delete(partial, "dependencies")
		} else {
			partial["dependencies"] = kept
		}
	}
	if depth >= kuboschema.MaxSchemaDepth {
		return partial
	}
	for _, predKey := range []string{"if", "not", "propertyNames"} {
		if predSub, isMap := partial[predKey].(map[string]interface{}); isMap {
			partial[predKey] = rw.cloneStrictNode(predSub, false, depth+1)
		}
	}
	for _, mapKey := range []string{schemaKeyProperties, schemaKeyPatternProps, schemaKeyDefinitions, schemaKeyDefs} {
		if _, exists := partial[mapKey]; exists {
			partial[mapKey] = stripCompletenessMapMap(partial[mapKey], depth, rw)
		}
	}
	for _, subKey := range []string{"additionalProperties", "additionalItems", "contains", "then", "else"} {
		if sub, isMap := partial[subKey].(map[string]interface{}); isMap {
			partial[subKey] = stripCompletenessNode(sub, depth+1, rw)
		}
	}
	if itemsSub, isMap := partial["items"].(map[string]interface{}); isMap {
		partial["items"] = stripCompletenessNode(itemsSub, depth+1, rw)
	} else if _, isSlice := partial["items"].([]interface{}); isSlice {
		partial["items"] = stripCompletenessSlice(partial["items"], depth, rw)
	}
	if _, isSlice := partial["allOf"].([]interface{}); isSlice {
		partial["allOf"] = stripCompletenessSlice(partial["allOf"], depth, rw)
	}
	if _, isSlice := partial[schemaKeyAnyOf].([]interface{}); isSlice {
		partial[schemaKeyAnyOf] = stripCompletenessSlice(partial[schemaKeyAnyOf], depth, rw)
	}
	// On partial announcements, oneOf exclusivity across incomplete branches is undecidable
	// once unannounced required fields are omitted, so relax oneOf to anyOf (preserving branch
	// type/const/enum validation while avoiding false multi-branch rejections).
	if oneList, isSlice := partial[schemaKeyOneOf].([]interface{}); isSlice {
		delete(partial, schemaKeyOneOf)
		strippedOne := stripCompletenessSlice(oneList, depth, rw)
		if existingAny, hasAny := partial[schemaKeyAnyOf].([]interface{}); hasAny {
			partial["allOf"] = append(
				sliceOrNil(partial["allOf"]),
				map[string]interface{}{schemaKeyAnyOf: existingAny},
				map[string]interface{}{schemaKeyAnyOf: strippedOne},
			)
			delete(partial, schemaKeyAnyOf)
		} else {
			partial[schemaKeyAnyOf] = strippedOne
		}
	}
	return partial
}

func sliceOrNil(raw interface{}) []interface{} {
	if s, ok := raw.([]interface{}); ok {
		return slices.Clone(s)
	}
	return nil
}

func validateAnnouncedValues(values, schema map[string]interface{}, provisioner, contract string) error {
	if len(values) == 0 || schema == nil {
		return nil
	}
	// Validate merged default + announced properties against the contract schema
	// without whole-object completeness constraints (required, minProperties,
	// property-list dependencies) that per-claim fields satisfy at bind time.
	partialSchema := stripCompleteness(schema, 0)
	compiled, err := kuboschema.CompileSchema(partialSchema)
	if err != nil {
		return fmt.Errorf("contract '%s' schema validation failed: %w", contract, err)
	}
	res, err := compiled.Validate(values)
	if err != nil {
		return fmt.Errorf("announced values of provisioner '%s' do not match contract '%s': %w", provisioner, contract, err)
	}
	if !res.Valid() {
		return fmt.Errorf("announced values of provisioner '%s' do not match contract '%s'", provisioner, contract)
	}
	return nil
}

// announcedValues reads the values a trusted READY provisioner of the contract serving the namespace announces.
func announcedValues(ctx context.Context, reader client.Reader, namespace, provisioner, contract string,
	trustedNamespaces map[string]bool) (map[string]interface{}, error) {
	nsSet := make(map[string]struct{}, len(trustedNamespaces)+1)
	if namespace != "" {
		nsSet[namespace] = struct{}{}
	}
	for ns, ok := range trustedNamespaces {
		if ok && ns != "" {
			nsSet[ns] = struct{}{}
		}
	}
	var matched map[string]interface{}
	matchCount := 0
	for _, ns := range slices.Sorted(maps.Keys(nsSet)) {
		releases := &kv1alpha1.ReleaseList{}
		if err := reader.List(ctx, releases, client.InNamespace(ns)); err != nil {
			return nil, fmt.Errorf("could not list the releases: %s", apiError(err))
		}
		for i := range releases.Items {
			r := &releases.Items[i]
			if r.Namespace != ns {
				continue
			}
			if !r.DeletionTimestamp.IsZero() || r.Spec.Suspended ||
				r.Status.Phase != kv1alpha1.ReleasePhaseReady || r.Status.ObservedGeneration != r.Generation {
				continue
			}
			for _, p := range r.Status.Provisioners {
				if p.Name != provisioner || p.Contract != contract || !slices.Contains(p.Namespaces, namespace) {
					continue
				}
				values := make(map[string]interface{})
				if p.Values != nil {
					if err := json.Unmarshal(p.Values.Raw, &values); err != nil {
						return nil, fmt.Errorf("the values of provisioner '%s' are not a map", provisioner)
					}
				}
				matchCount++
				if matchCount > 1 {
					return nil, fmt.Errorf("multiple provisioners named '%s' of contract '%s' serve namespace '%s'", provisioner, contract, namespace)
				}
				matched = values
			}
		}
	}
	if matchCount == 0 {
		return nil, fmt.Errorf("no provisioner '%s' of contract '%s' serves namespace '%s'", provisioner, contract, namespace)
	}
	return matched, nil
}

// placeholder is a value of the type of the property, saying that the provisioner sets it.
func placeholder(property map[string]interface{}, provisioner string) interface{} {
	text := fmt.Sprintf("<set by provisioner %s>", provisioner)
	switch property["type"] {
	case "array":
		return []interface{}{text}
	case "boolean":
		return false
	case "integer", "number":
		return 0
	case "object":
		return map[string]interface{}{}
	}
	return text
}

func isEmptyList(value interface{}) bool {
	list, ok := value.([]interface{})
	return ok && len(list) == 0
}
