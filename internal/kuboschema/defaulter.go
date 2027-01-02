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
	"kubocd/internal/misc"
	"maps"
	"slices"
	"strings"
)

func Defaulter(schema KuboSchema) (map[string]interface{}, error) {
	def, err := BaseDefaulter(schema)
	if err != nil {
		return nil, err
	}
	_, ok := def.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("resulting default value is not a map")
	}
	return def.(map[string]interface{}), nil
}

func BaseDefaulter(schema KuboSchema) (interface{}, error) {
	if misc.IsZero(schema) {
		return map[string]interface{}{}, nil
	}
	_, ok := schema["$schema"]
	if !ok {
		return nil, fmt.Errorf("$schema is not defined. Seems it is not an openAPI schema")
	}
	nodes := 0
	var path []string
	result, err := defaulterHandleNode(path, schema, 0, &nodes)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return map[string]interface{}{}, nil
	}
	return result, nil
}

func defaulterHandleNode(path []string, node map[string]interface{}, depth int, nodes *int) (interface{}, error) {
	if depth > MaxSchemaDepth {
		return nil, fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	*nodes++
	if *nodes > MaxSchemaNodes {
		return nil, fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
	}
	// A default declared on the node wins over the one built from its properties or its type.
	if defaultVal, ok := node["default"]; ok {
		return cloneDefaultValue(defaultVal, depth, nodes)
	}
	properties, ok := node["properties"]
	if ok {
		propertiesMap, ok := properties.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("node '%s': properties is not a map", strings.Join(path, "."))
		}
		result := make(map[string]interface{})
		for _, k := range slices.Sorted(maps.Keys(propertiesMap)) {
			v := propertiesMap[k]
			if _, isBool := v.(bool); isBool {
				continue
			}
			property, ok := v.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("node '%s': properties is not a map", strings.Join(path, "."))
			}
			path = append(path, k)
			node2, err := defaulterHandleNode(path, property, depth+1, nodes)
			path = path[:len(path)-1]
			if err != nil {
				return nil, err
			}
			if node2 != nil {
				result[k] = node2
			}
		}
		if len(result) == 0 {
			return nil, nil
		}
		return result, nil
	}
	t, ok := node["type"]
	if ok {
		t, ok = t.(string)
		if ok && t == "array" {
			// It is an array
			return make([]interface{}, 0), nil
		}
	}
	return nil, nil
}

func cloneDefaultValue(val interface{}, depth int, nodes *int) (interface{}, error) {
	if depth > MaxSchemaDepth {
		return nil, fmt.Errorf("schema exceeds maximum nesting depth of %d", MaxSchemaDepth)
	}
	switch v := val.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for _, k := range slices.Sorted(maps.Keys(v)) {
			item := v[k]
			*nodes++
			if *nodes > MaxSchemaNodes {
				return nil, fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
			}
			cloned, err := cloneDefaultValue(item, depth+1, nodes)
			if err != nil {
				return nil, err
			}
			out[k] = cloned
		}
		return out, nil
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			*nodes++
			if *nodes > MaxSchemaNodes {
				return nil, fmt.Errorf("schema exceeds maximum node limit of %d", MaxSchemaNodes)
			}
			cloned, err := cloneDefaultValue(item, depth+1, nodes)
			if err != nil {
				return nil, err
			}
			out[i] = cloned
		}
		return out, nil
	default:
		return v, nil
	}
}
