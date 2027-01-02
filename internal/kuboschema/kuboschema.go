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

package kuboschema

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

type KuboSchema map[string]interface{}

func Kubo2openAPI(schema KuboSchema, additionalProperties bool) (map[string]interface{}, error) {
	compiled, err := Kubo2openAPISchema(schema, additionalProperties)
	if err != nil || compiled == nil {
		return nil, err
	}
	return compiled.Decoded(), nil
}

// Kubo2openAPISchema converts a KuboCD or JSON Schema definition into a
// validated, compiled *Schema in a single compilation pass.
func Kubo2openAPISchema(schema KuboSchema, additionalProperties bool) (*Schema, error) {
	if len(schema) == 0 {
		return nil, nil
	}
	_, ok := schema["$schema"]
	if ok {
		// It is already an openAPI schema: shape claims first, then compile through
		// the single Schema facade so every consumer sees the validated decoded tree.
		shapeClaims(schema)
		return CompileSchema(schema)
	}
	nodes := 0
	var path []string
	node, _, err := handleNode(path, schema, additionalProperties, 0, &nodes)
	if err != nil {
		return nil, err
	}
	node["$schema"] = "http://json-schema.org/schema#"
	return CompileSchema(node)
}

func formatKuboPath(path []string) string {
	if len(path) == 0 {
		return ""
	}
	return "." + strings.Join(path, ".")
}

func handleNode(path []string, node2 map[string]interface{}, additionalProperties bool, depth int, nodes *int) (openAPI map[string]interface{}, required bool, err error) {
	if depth > MaxSchemaDepth {
		return nil, false, fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	*nodes++
	if *nodes > MaxSchemaNodes {
		return nil, false, fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	node := maps.Clone(node2)
	// Lookup type
	t, ok := node["type"]
	if !ok {
		_, ok = node["properties"]
		if ok {
			t = "object"
		} else {
			_, ok = node["items"]
			if ok {
				t = "array"
			}
		}
	}
	if t == nil {
		return nil, false, fmt.Errorf("missing type for node '%s'", formatKuboPath(path))
	}
	typ, ok := t.(string)
	if !ok {
		return nil, false, fmt.Errorf("expected 'type' to be a string (was %T)", t)
	}
	if typ == "" {
		return nil, false, fmt.Errorf("missing type for node '%s'", formatKuboPath(path))
	}

	allowedProperties, ok := allowedPropertiesByTypes[typ]
	if !ok {
		return nil, false, fmt.Errorf("unknown type '%s' for node '%s'", typ, formatKuboPath(path))
	}
	for _, prop := range slices.Sorted(maps.Keys(node)) {
		_, allowed := allowedProperties[prop]
		if !allowed {
			return nil, false, fmt.Errorf("unknown property '%s' for node '%s'", prop, formatKuboPath(path))
		}
	}
	switch typ {
	case TypeConnectionRef:
		return desugarConnectionRef(formatKuboPath(path), node)
	case TypeClaim:
		return desugarClaim(formatKuboPath(path), node)
	case "string", "integer", "number", "boolean":
		// It is a scalar type. Can use the openAPI directly, except 'required'
		required, err := handleRequired(node)
		if err != nil {
			return nil, false, fmt.Errorf("node '%s': %w", formatKuboPath(path), err)
		}
		return node, required, nil
	case "object":
		return handleObjectNode(path, node, additionalProperties, depth, nodes)
	case "array":
		required, err := handleRequired(node)
		if err != nil {
			return nil, false, fmt.Errorf("node '%s': %w", formatKuboPath(path), err)
		}
		items, ok := node["items"]
		if !ok {
			return nil, false, fmt.Errorf("node '%s'.type is 'array', but there is no 'items' property", formatKuboPath(path))
		}
		itemsMap, ok := items.(map[string]interface{})
		if !ok {
			return nil, false, fmt.Errorf("node '%s'.type is 'array', but 'items' property is not a map", formatKuboPath(path))
		}
		n, _, err := handleNode(append(path, "[]"), itemsMap, additionalProperties, depth+1, nodes)
		if err != nil {
			return nil, false, err
		}
		object := node //make(map[string]interface{})
		object["type"] = "array"
		object["items"] = n
		return object, required, nil
	default:
		return nil, false, fmt.Errorf("%s: unknown type '%s'", formatKuboPath(path), typ)
	}
}

func handleObjectNode(
	path []string, node map[string]interface{}, additionalProperties bool, depth int, nodes *int,
) (map[string]interface{}, bool, error) {
	required, err := handleRequired(node)
	if err != nil {
		return nil, false, fmt.Errorf("node '%s': %w", formatKuboPath(path), err)
	}
	openApiProperties := make(map[string]interface{})
	openApiRequired := make([]string, 0)
	kuboProperties, ok := node["properties"]
	if !ok {
		return nil, false, fmt.Errorf("missing 'properties' attribute for node '%s'", formatKuboPath(path))
	}
	if addProps, hasAdd := node["additionalProperties"]; hasAdd {
		addBool, isBool := addProps.(bool)
		if !isBool {
			return nil, false, fmt.Errorf("invalud 'additionalProperties' attribute for node '%s' (type is not a boolean)", formatKuboPath(path))
		}
		additionalProperties = addBool
	}
	kuboPropertiesMap, ok := kuboProperties.(map[string]interface{})
	if !ok {
		return nil, false, fmt.Errorf("invalid 'properties' attribute for node '%s' (type is not a map)", formatKuboPath(path))
	}
	for _, k := range slices.Sorted(maps.Keys(kuboPropertiesMap)) {
		v := kuboPropertiesMap[k]
		vMap, ok := v.(map[string]interface{})
		if !ok {
			return nil, false, fmt.Errorf("invalid 'properties.%s' value for node '%s' (type is not a map)", k, formatKuboPath(path))
		}
		path = append(path, k)
		openApiProperty, propReq, err := handleNode(path, vMap, additionalProperties, depth+1, nodes)
		path = path[:len(path)-1]
		if err != nil {
			return nil, false, err
		}
		if propReq {
			openApiRequired = append(openApiRequired, k)
		}
		openApiProperties[k] = openApiProperty
	}
	node["type"] = "object"
	node["additionalProperties"] = additionalProperties
	node["required"] = openApiRequired
	node["properties"] = openApiProperties
	return node, required, nil
}

func handleRequired(node map[string]interface{}) (bool, error) {
	req, ok := node["required"]
	if !ok {
		return false, nil
	}
	b, ok := req.(bool)
	if !ok {
		return false, fmt.Errorf("property 'required' is not a boolean")
	}
	delete(node, "required")
	return b, nil
}

var allowedPropertiesByTypes = map[string]map[string]bool{
	TypeConnectionRef: connectionRefAllowedProperties,
	TypeClaim:         claimAllowedProperties,
	"string": {
		"type":        true,
		"title":       true,
		"description": true,
		"enum":        true,
		"required":    true,
		"default":     true,
		"minLength":   true,
		"maxLength":   true,
		"pattern":     true,
	},
	"integer": {
		"type":             true,
		"title":            true,
		"description":      true,
		"enum":             true,
		"required":         true,
		"default":          true,
		"minimum":          true,
		"maximum":          true,
		"exclusiveMinimum": true,
		"exclusiveMaximum": true,
		"multipleOf":       true,
	},
	"number": {
		"type":             true,
		"title":            true,
		"description":      true,
		"enum":             true,
		"required":         true,
		"default":          true,
		"minimum":          true,
		"maximum":          true,
		"exclusiveMinimum": true,
		"exclusiveMaximum": true,
		"multipleOf":       true,
	},
	"boolean": {
		"type":        true,
		"title":       true,
		"description": true,
		"enum":        true,
		"required":    true,
		"default":     true,
	},
	"object": {
		"type":                 true,
		"title":                true,
		"description":          true,
		"required":             true,
		"properties":           true,
		"additionalProperties": true,
		"patternProperties":    true,
		"minProperties":        true,
		"maxProperties":        true,
	},
	"array": {
		"type":        true,
		"title":       true,
		"description": true,
		"required":    true,
		"items":       true,
		"prefixItems": true,
		"maxItems":    true,
		"minItems":    true,
		"uniqueItems": true,
	},
}
