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

	"github.com/xeipuuv/gojsonpointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	schemaKeyProperties  = "properties"
	schemaKeyDefinitions = "definitions"
	schemaKeySchema      = "$schema"
	schemaKeyRef         = "$ref"
	schemaKeyType        = "type"
	schemaKeyAnyOf       = "anyOf"
	schemaKeyOneOf       = "oneOf"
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

// schemaView selects the keywords a rewritten schema keeps, from the instances it is meant for.
type schemaView int

const (
	// viewExact keeps every assertion. The predicates (if, not, propertyNames) need it.
	viewExact schemaView = iota
	// viewPartial drops the completeness keywords: required, minProperties and the property-list dependencies.
	viewPartial
	// viewContainer is viewPartial for an instance known to be an object or an array.
	viewContainer
	// viewScalar is for an instance known to be neither. Completeness keywords have no effect on it.
	viewScalar
)

type schemaRefView struct {
	ref  string
	view schemaView
}

// announcedSchemaRewriter relaxes the schema of a contract for the partial values a provisioner announces.
// Each $ref is rewritten to a definition generated from its target, one per view, so that the result holds
// no pointer into the original schema. The keywords which assert nothing are dropped, with the schemas they hold.
type announcedSchemaRewriter struct {
	root        map[string]interface{}
	names       map[schemaRefView]string
	definitions map[string]interface{}
}

// stripCompleteness returns the schema for partial values. The schema must have been compiled by kuboschema.
func stripCompleteness(schema map[string]interface{}) map[string]interface{} {
	rw := &announcedSchemaRewriter{
		root:        schema,
		names:       make(map[schemaRefView]string),
		definitions: make(map[string]interface{}),
	}
	partial := rw.rewriteNode(schema, viewPartial)
	if draft, ok := schema[schemaKeySchema]; ok {
		partial[schemaKeySchema] = draft
	}
	partial[schemaKeyDefinitions] = rw.definitions
	return partial
}

// rewrite handles a schema, which can be a boolean, or a list of schemas.
func (rw *announcedSchemaRewriter) rewrite(raw interface{}, view schemaView) interface{} {
	switch v := raw.(type) {
	case map[string]interface{}:
		return rw.rewriteNode(v, view)
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			out[i] = rw.rewrite(item, view)
		}
		return out
	default:
		return raw
	}
}

func (rw *announcedSchemaRewriter) rewriteNode(node map[string]interface{}, view schemaView) map[string]interface{} {
	// The validator ignores the siblings of a $ref.
	if ref, ok := node[schemaKeyRef].(string); ok {
		return map[string]interface{}{schemaKeyRef: rw.rewriteRef(ref, view)}
	}
	out := make(map[string]interface{}, len(node))
	for key, value := range node {
		if rewritten, kept := rw.rewriteKeyword(key, value, view); kept {
			out[key] = rewritten
		}
	}
	return out
}

func (rw *announcedSchemaRewriter) rewriteRef(ref string, view schemaView) string {
	key := schemaRefView{ref: ref, view: view}
	name, known := rw.names[key]
	if !known {
		u, err := url.Parse(ref)
		if err != nil {
			return ref
		}
		pointer, err := gojsonpointer.NewJsonPointer(u.Fragment)
		if err != nil {
			return ref
		}
		target, _, err := pointer.Get(rw.root)
		if err != nil {
			return ref
		}
		name = fmt.Sprintf("ref%d", len(rw.names))
		rw.names[key] = name
		rw.definitions[name] = rw.rewrite(target, view)
	}
	return "#/" + schemaKeyDefinitions + "/" + name
}

// rewriteKeyword returns the value of a keyword in the view, and false to drop the keyword.
func (rw *announcedSchemaRewriter) rewriteKeyword(key string, value interface{}, view schemaView) (interface{}, bool) {
	switch key {
	case schemaKeyType, "const", "enum":
		return value, true
	case "allOf", schemaKeyAnyOf, "then", "else":
		return rw.rewrite(value, view), true
	case schemaKeyOneOf:
		return rw.rewriteOneOf(value, view), true
	case "if", "not":
		if view != viewScalar {
			view = viewExact
		}
		return rw.rewrite(value, view), true
	case "pattern", "format", "minLength", "maxLength", "multipleOf",
		"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum":
		return value, view != viewContainer
	}
	if view == viewScalar {
		return nil, false
	}
	// The keywords below apply to objects and arrays, and their schemas to the values these hold.
	if view == viewContainer {
		view = viewPartial
	}
	switch key {
	case "required", "minProperties":
		return value, view == viewExact
	case "maxProperties", "minItems", "maxItems", "uniqueItems":
		return value, true
	case "propertyNames":
		return rw.rewrite(value, viewExact), true
	case "items", "additionalItems", "contains", "additionalProperties":
		return rw.rewrite(value, view), true
	case schemaKeyProperties, "patternProperties", "dependencies":
		schemas, ok := value.(map[string]interface{})
		if !ok {
			return value, true
		}
		out := make(map[string]interface{}, len(schemas))
		for name, sub := range schemas {
			if _, isPropertyList := sub.([]interface{}); !isPropertyList {
				out[name] = rw.rewrite(sub, view)
			} else if view == viewExact {
				out[name] = sub
			}
		}
		return out, true
	}
	return nil, false
}

// rewriteOneOf keeps the exclusivity of the branches where it is decidable. Several branches can accept a partial
// object or array, so one is enough for these, while the branches are as strict as the original ones on a scalar.
// The two alternatives are split by type because the drafts before 07 ignore the if keyword.
func (rw *announcedSchemaRewriter) rewriteOneOf(branches interface{}, view schemaView) interface{} {
	if view != viewPartial && view != viewContainer {
		return rw.rewrite(branches, view)
	}
	alternatives := []interface{}{map[string]interface{}{
		schemaKeyType:  []interface{}{"object", "array"},
		schemaKeyAnyOf: rw.rewrite(branches, viewContainer),
	}}
	if view == viewPartial {
		alternatives = append(alternatives, map[string]interface{}{
			schemaKeyType:  []interface{}{"string", "number", "boolean", "null"},
			schemaKeyOneOf: rw.rewrite(branches, viewScalar),
		})
	}
	return alternatives
}

func validateAnnouncedValues(values, schema map[string]interface{}, provisioner, contract string) error {
	if len(values) == 0 || schema == nil {
		return nil
	}
	// Validate merged default + announced properties against the contract schema
	// without whole-object completeness constraints (required, minProperties,
	// property-list dependencies) that per-claim fields satisfy at bind time.
	partialSchema := stripCompleteness(schema)
	compiled, err := kuboschema.CompileSchema(partialSchema)
	if err != nil {
		return fmt.Errorf("contract '%s' preview schema validation failed: %w", contract, err)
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
