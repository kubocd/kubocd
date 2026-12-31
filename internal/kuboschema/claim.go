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

//nolint:goconst // JSON schema keywords read better inline, as in the rest of the package.
package kuboschema

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The claim schema type. A claim parameter carries the target of a Claim: a
// provisioner or an existing connection. The controller creates the Claim,
// then substitutes the values of the bound connection in place.
const TypeClaim = "claim"

// Marker left in the de-sugared (openAPI) schema, with the contract and the requirements.
const MarkerClaim = "x-kubocd-claim"

var claimAllowedProperties = map[string]bool{
	"type":         true,
	"title":        true,
	"description":  true,
	"required":     true,
	"contract":     true,
	"requirements": true,
}

// shapeClaim gives a node carrying the marker the object a claim parameter takes: exactly one of
// provisioner and connection, and the requirements the Release adds to those of the package.
func shapeClaim(node map[string]interface{}) {
	node["type"] = "object"
	node["additionalProperties"] = false
	node["properties"] = map[string]interface{}{
		"provisioner":  map[string]interface{}{"type": "string", "minLength": 1},
		"connection":   map[string]interface{}{"type": "string", "minLength": 1},
		"requirements": map[string]interface{}{"type": "object"},
	}
	node["oneOf"] = []interface{}{
		map[string]interface{}{"required": []interface{}{"provisioner"}},
		map[string]interface{}{"required": []interface{}{"connection"}},
	}
	delete(node, "minProperties")
	delete(node, "maxProperties")
}

// shapeClaims shapes the claim parameters of an openAPI schema, which carry the marker only.
func shapeClaims(node map[string]interface{}) {
	nodes := 0
	shapeClaimsBounded(node, 0, &nodes)
}

func shapeClaimsBounded(node map[string]interface{}, depth int, nodes *int) {
	if node == nil || depth > MaxSchemaDepth || *nodes > MaxSchemaNodes {
		return
	}
	*nodes++
	if _, ok := node[MarkerClaim].(map[string]interface{}); ok {
		shapeClaim(node)
		return
	}
	if _, hasConnRef := node[MarkerConnectionRef]; hasConnRef {
		return
	}
	if properties, ok := node["properties"].(map[string]interface{}); ok {
		for _, k := range slices.Sorted(maps.Keys(properties)) {
			if child, ok := properties[k].(map[string]interface{}); ok {
				shapeClaimsBounded(child, depth+1, nodes)
			}
		}
	}
	if items, ok := node["items"].(map[string]interface{}); ok {
		shapeClaimsBounded(items, depth+1, nodes)
	}
}

func validateClaimNode(path string, node map[string]interface{}, rawMarker interface{}) (contract string, requirements map[string]interface{}, err error) {
	marker, isMap := rawMarker.(map[string]interface{})
	if !isMap {
		return "", nil, fmt.Errorf("node '%s': the %s marker must be an object", path, MarkerClaim)
	}
	if _, hasDef := node["default"]; hasDef {
		return "", nil, fmt.Errorf("node '%s': a %s cannot have a default", path, TypeClaim)
	}
	contract, _ = marker["contract"].(string)
	if contract == "" {
		return "", nil, fmt.Errorf("node '%s': the %s marker names no contract", path, MarkerClaim)
	}
	if rawReq, hasReq := marker["requirements"]; hasReq {
		reqMap, isReqMap := rawReq.(map[string]interface{})
		if !isReqMap {
			return "", nil, fmt.Errorf("node '%s': 'requirements' must be a map", path)
		}
		requirements = reqMap
	}
	return contract, requirements, nil
}

// desugarClaim turns a claim node into the claim object, carrying the marker.
func desugarClaim(path string, node map[string]interface{}) (map[string]interface{}, bool, error) {
	contract, err := contractOf(path, node)
	if err != nil {
		return nil, false, err
	}
	marker := map[string]interface{}{"contract": contract}
	if requirements, ok := node["requirements"]; ok {
		if _, isMap := requirements.(map[string]interface{}); !isMap {
			return nil, false, fmt.Errorf("node '%s': 'requirements' must be a map", path)
		}
		marker["requirements"] = requirements
	}
	required, err := handleRequired(node)
	if err != nil {
		return nil, false, fmt.Errorf("node '%s': %w", path, err)
	}
	object := map[string]interface{}{MarkerClaim: marker}
	shapeClaim(object)
	for _, key := range []string{"title", "description"} {
		if value, ok := node[key]; ok {
			object[key] = value
		}
	}
	return object, required, nil
}

// ClaimDecl is one claim declaration found in a de-sugared schema.
type ClaimDecl struct {
	// Path segments from the schema root
	Path         []string
	Contract     string
	Required     bool
	Requirements map[string]interface{}
}

// CollectClaimDecls walks a de-sugared schema and returns the claim
// declarations, sorted by path. A claim is refused in schema.context, as each
// Release makes its own claims, and inside array items.
func CollectClaimDecls(schema map[string]interface{}, isContext bool) ([]ClaimDecl, error) {
	if len(schema) > 0 {
		if err := validateMarkerAncestorDefaults(schema); err != nil {
			return nil, err
		}
	}
	decls := make([]ClaimDecl, 0)
	nodes := 0
	if err := collectClaimDecls(schema, nil, false, false, isContext, &decls, 0, &nodes); err != nil {
		return nil, err
	}
	slices.SortFunc(decls, func(a, b ClaimDecl) int {
		return slices.Compare(a.Path, b.Path)
	})
	return decls, nil
}

func collectClaimDecls(node map[string]interface{}, path []refPathSegment, required bool, inArray bool, isContext bool, decls *[]ClaimDecl, depth int, nodes *int) error {
	if depth > MaxSchemaDepth {
		return fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	*nodes++
	if *nodes > MaxSchemaNodes {
		return fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	if rawMarker, ok := node[MarkerClaim]; ok {
		pathNames := refPathNames(path)
		pathStr := strings.Join(pathNames, ".")
		if _, hasConnRef := node[MarkerConnectionRef]; hasConnRef {
			return fmt.Errorf("node '%s': cannot declare both %s and %s", pathStr, MarkerConnectionRef, MarkerClaim)
		}
		if isContext {
			return fmt.Errorf("node '%s': a %s is not allowed in schema.context", pathStr, TypeClaim)
		}
		if inArray {
			return fmt.Errorf("node '%s': a %s is not allowed inside array items", pathStr, TypeClaim)
		}
		contract, requirements, err := validateClaimNode(pathStr, node, rawMarker)
		if err != nil {
			return err
		}
		if err := checkRefPathSegments(path); err != nil {
			return err
		}
		*decls = append(*decls, ClaimDecl{Path: pathNames, Contract: contract, Required: required,
			Requirements: requirements})
		return nil
	}
	if _, hasConnRef := node[MarkerConnectionRef]; hasConnRef {
		return nil
	}
	if properties, ok := node["properties"].(map[string]interface{}); ok {
		requiredSet := requiredProperties(node)
		for _, k := range slices.Sorted(maps.Keys(properties)) {
			child, ok := properties[k].(map[string]interface{})
			if !ok {
				continue
			}
			nextPath := append(path[:len(path):len(path)], refPathSegment{name: k})
			if err := collectClaimDecls(child, nextPath, requiredSet[k], inArray, isContext, decls, depth+1, nodes); err != nil {
				return err
			}
		}
	}
	if items, ok := node["items"].(map[string]interface{}); ok {
		nextPath := append(path[:len(path):len(path)], refPathSegment{name: "[]", isArray: true})
		if err := collectClaimDecls(items, nextPath, false, true, isContext, decls, depth+1, nodes); err != nil {
			return err
		}
	}
	return nil
}
