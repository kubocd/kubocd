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

package misc

import "reflect"

const maxTreeDepth = 64

type treeVisitKey struct {
	kind reflect.Kind
	ptr  uintptr
	len  int
}

// DeepCopyMap returns a deep copy of m, bounded against cyclic graphs and excessive depth.
func DeepCopyMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return nil
	}
	ancestors := make(map[treeVisitKey]bool)
	return deepCopyMap(m, 0, ancestors)
}

func deepCopyMap(m map[string]interface{}, depth int, ancestors map[treeVisitKey]bool) map[string]interface{} {
	if m == nil || depth > maxTreeDepth {
		return nil
	}
	key := treeVisitKey{kind: reflect.Map, ptr: reflect.ValueOf(m).Pointer()}
	if ancestors[key] {
		return nil
	}
	ancestors[key] = true
	defer delete(ancestors, key)

	cp := make(map[string]interface{}, len(m))
	for k, v := range m {
		cp[k] = deepCopy(v, depth+1, ancestors)
	}
	return cp
}

func deepCopy(v interface{}, depth int, ancestors map[treeVisitKey]bool) interface{} {
	if depth > maxTreeDepth {
		return nil
	}
	switch val := v.(type) {
	case map[string]interface{}:
		return deepCopyMap(val, depth, ancestors)
	case []interface{}:
		if val == nil {
			return val
		}
		if len(val) > 0 {
			key := treeVisitKey{kind: reflect.Slice, ptr: reflect.ValueOf(val).Pointer(), len: len(val)}
			if ancestors[key] {
				return nil
			}
			ancestors[key] = true
			defer delete(ancestors, key)
		}
		out := make([]interface{}, len(val))
		for i, item := range val {
			out[i] = deepCopy(item, depth+1, ancestors)
		}
		return out
	case map[interface{}]interface{}:
		if val == nil {
			return val
		}
		key := treeVisitKey{kind: reflect.Map, ptr: reflect.ValueOf(val).Pointer()}
		if ancestors[key] {
			return nil
		}
		ancestors[key] = true
		defer delete(ancestors, key)
		out := make(map[interface{}]interface{}, len(val))
		for k, item := range val {
			out[k] = deepCopy(item, depth+1, ancestors)
		}
		return out
	case string, int, int64, float64, bool, nil:
		return val
	default:
		return val
	}
}
