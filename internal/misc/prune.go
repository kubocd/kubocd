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

package misc

import "reflect"

// Prune recursively removes all null items of the given map, bounded against cycles and excessive depth.
func Prune(m map[string]interface{}) map[string]interface{} {
	return pruneMap(m, 0, make(map[treeVisitKey]bool))
}

func pruneMap(m map[string]interface{}, depth int, ancestors map[treeVisitKey]bool) map[string]interface{} {
	result := make(map[string]interface{}, len(m))
	if m == nil || depth > maxTreeDepth {
		return result
	}
	key := treeVisitKey{kind: reflect.Map, ptr: reflect.ValueOf(m).Pointer()}
	if ancestors[key] {
		return result
	}
	ancestors[key] = true
	defer delete(ancestors, key)

	for k, v := range m {
		if v == nil {
			continue
		}
		if nested, ok := v.(map[string]interface{}); ok {
			if nested == nil {
				continue
			}
			if len(nested) == 0 {
				if depth+1 <= maxTreeDepth {
					result[k] = map[string]interface{}{}
				}
				continue
			}
			pruned := pruneMap(nested, depth+1, ancestors)
			if len(pruned) > 0 {
				result[k] = pruned
			}
			continue
		}
		if slice, ok := v.([]interface{}); ok {
			result[k] = pruneSlice(slice, depth+1, ancestors)
			continue
		}
		result[k] = v
	}
	return result
}

func pruneSlice(s []interface{}, depth int, ancestors map[treeVisitKey]bool) []interface{} {
	result := make([]interface{}, 0, len(s))
	if depth > maxTreeDepth {
		return result
	}
	if len(s) > 0 {
		key := treeVisitKey{kind: reflect.Slice, ptr: reflect.ValueOf(s).Pointer(), len: len(s)}
		if ancestors[key] {
			return result
		}
		ancestors[key] = true
		defer delete(ancestors, key)
	}
	for _, v := range s {
		if v == nil {
			continue
		}
		if nested, ok := v.(map[string]interface{}); ok {
			if nested == nil {
				continue
			}
			if len(nested) == 0 {
				if depth+1 <= maxTreeDepth {
					result = append(result, map[string]interface{}{})
				}
				continue
			}
			pruned := pruneMap(nested, depth+1, ancestors)
			if len(pruned) > 0 {
				result = append(result, pruned)
			}
			continue
		}
		if slice, ok := v.([]interface{}); ok {
			result = append(result, pruneSlice(slice, depth+1, ancestors))
			continue
		}
		result = append(result, v)
	}
	return result
}
