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

// MergeMaps merges two maps and returns a new one.
// Second parameter map overrides the first one.
// From https://github.com/helm/helm/blob/v3.14.1/pkg/cli/values/options.go
func MergeMaps(a, b map[string]interface{}) map[string]interface{} {
	return mergeMaps(a, b, 0, make(map[uintptr]bool), make(map[uintptr]bool))
}

// MergeMapsInPlace merges b into an owned destination map a in O(len(b)) time
// without cloning a on every call. Callers must ensure a (and any nested maps
// within a) is not shared with immutable cached state.
func MergeMapsInPlace(a, b map[string]interface{}) map[string]interface{} {
	if a == nil {
		a = make(map[string]interface{}, len(b))
	}
	if len(b) == 0 {
		return a
	}
	return mergeMapsInPlace(a, b, 0, make(map[uintptr]bool), make(map[uintptr]bool))
}

func mergeMapsInPlace(a, b map[string]interface{}, depth int, seenA, seenB map[uintptr]bool) map[string]interface{} {
	if a == nil {
		a = make(map[string]interface{}, len(b))
	}
	if depth >= maxTreeDepth {
		for k, v := range b {
			a[k] = v
		}
		return a
	}
	ptrA := reflect.ValueOf(a).Pointer()
	if seenA[ptrA] {
		return a
	}
	seenA[ptrA] = true
	defer delete(seenA, ptrA)
	if b != nil {
		ptrB := reflect.ValueOf(b).Pointer()
		if seenB[ptrB] {
			return a
		}
		seenB[ptrB] = true
		defer delete(seenB, ptrB)
	}
	for k, v := range b {
		if vMap, ok := v.(map[string]interface{}); ok {
			if existing, ok := a[k]; ok {
				if existingMap, ok := existing.(map[string]interface{}); ok {
					a[k] = mergeMapsInPlace(existingMap, vMap, depth+1, seenA, seenB)
					continue
				}
			}
			a[k] = mergeMapsInPlace(make(map[string]interface{}, len(vMap)), vMap, depth+1, seenA, seenB)
			continue
		}
		a[k] = v
	}
	return a
}

func mergeMaps(a, b map[string]interface{}, depth int, seenA, seenB map[uintptr]bool) map[string]interface{} {
	out := make(map[string]interface{}, len(a))
	for k, v := range a {
		out[k] = v
	}
	if depth >= maxTreeDepth {
		for k, v := range b {
			out[k] = v
		}
		return out
	}
	var ptrA, ptrB uintptr
	if a != nil {
		ptrA = reflect.ValueOf(a).Pointer()
		if seenA[ptrA] {
			return out
		}
		seenA[ptrA] = true
		defer delete(seenA, ptrA)
	}
	if b != nil {
		ptrB = reflect.ValueOf(b).Pointer()
		if seenB[ptrB] {
			return out
		}
		seenB[ptrB] = true
		defer delete(seenB, ptrB)
	}
	for k, v := range b {
		if v, ok := v.(map[string]interface{}); ok {
			if bv, ok := out[k]; ok {
				if bv, ok := bv.(map[string]interface{}); ok {
					out[k] = mergeMaps(bv, v, depth+1, seenA, seenB)
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}
