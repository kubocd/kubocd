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

package tmpl

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const (
	maxTemplateDepth     = 64
	maxTemplateCopyDepth = maxTemplateDepth + 2
	maxTemplateNodes     = 50000
	maxPlainCopyNodes    = 1 << 20
	maxContainerEntries  = 10000
)

type visitKey struct {
	kind reflect.Kind
	ptr  uintptr
	len  int
}

type pathStep struct {
	key     string
	index   int
	isIndex bool
}

type copyState struct {
	ancestors  map[visitKey]bool
	nodes      int
	path       []pathStep
	violations []string
	limitErr   error
	pkgState   *PackageState
}

func (s *copyState) formatPath() string {
	var b strings.Builder
	for i, step := range s.path {
		if step.isIndex {
			b.WriteByte('[')
			b.WriteString(strconv.Itoa(step.index))
			b.WriteByte(']')
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(step.key)
	}
	return b.String()
}

// PreparedModel holds a validated, deep-copied plain template model that can be
// reused safely across multiple non-mutating template executions.
type PreparedModel struct {
	data map[string]interface{}
}

// PrepareModel validates that model holds plain data only and deep-copies it once.
func PrepareModel(model map[string]interface{}) (*PreparedModel, error) {
	data, err := plainCopy(model)
	if err != nil {
		return nil, err
	}
	return &PreparedModel{data: data}, nil
}

// plainCopy returns a deep copy of model, which must hold plain data only:
// maps with string keys, lists and scalars. A template can call the exported
// methods of any other value it reaches. It can also modify the maps and
// lists it receives (set), hence a copy when a template may mutate its input.
func plainCopy(model map[string]interface{}) (map[string]interface{}, error) {
	return plainCopyWithState(model, nil)
}

func plainCopyWithState(model map[string]interface{}, pkgState *PackageState) (map[string]interface{}, error) {
	if err := pkgState.checkDeadline(); err != nil {
		return nil, err
	}
	state := &copyState{
		ancestors: make(map[visitKey]bool),
		pkgState:  pkgState,
	}
	if model != nil {
		rootKey := visitKey{kind: reflect.Map, ptr: reflect.ValueOf(model).Pointer()}
		state.ancestors[rootKey] = true
		defer delete(state.ancestors, rootKey)
	}
	data := make(map[string]interface{}, len(model))
	for key, value := range model {
		state.path = append(state.path, pathStep{key: key})
		data[key] = copyValue(value, 0, state)
		state.path = state.path[:len(state.path)-1]
		if state.limitErr != nil {
			return nil, state.limitErr
		}
	}
	if len(state.violations) > 0 {
		slices.Sort(state.violations)
		return nil, fmt.Errorf("the template data is not plain data: %s", state.violations[0])
	}
	return data, nil
}

const errTemplateDataCycle = "the template data contains a cycle"

func copyValue(value interface{}, depth int, state *copyState) interface{} {
	if state.limitErr != nil {
		return nil
	}
	if depth > maxTemplateCopyDepth {
		state.limitErr = &limitError{msg: fmt.Sprintf("the template data exceeds the maximum nesting depth of %d", maxTemplateDepth)}
		return nil
	}
	state.nodes++
	if state.nodes > maxPlainCopyNodes {
		state.limitErr = &limitError{msg: fmt.Sprintf("the template data exceeds the maximum node count of %d", maxPlainCopyNodes)}
		return nil
	}
	if state.pkgState != nil && state.nodes&0x1f == 0 {
		if err := state.pkgState.chargeTicks(1); err != nil {
			state.limitErr = err
			return nil
		}
	}
	switch v := value.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return v
	case map[string]interface{}:
		if v == nil {
			return v
		}
		vk := visitKey{kind: reflect.Map, ptr: reflect.ValueOf(v).Pointer()}
		if state.ancestors[vk] {
			state.limitErr = &limitError{msg: errTemplateDataCycle}
			return nil
		}
		state.ancestors[vk] = true
		defer delete(state.ancestors, vk)
		out := make(map[string]interface{}, len(v))
		for key, item := range v {
			state.path = append(state.path, pathStep{key: key})
			out[key] = copyValue(item, depth+1, state)
			state.path = state.path[:len(state.path)-1]
			if state.limitErr != nil {
				return nil
			}
		}
		return out
	case []interface{}:
		if v == nil {
			return v
		}
		if len(v) > 0 {
			vk := visitKey{kind: reflect.Slice, ptr: reflect.ValueOf(v).Pointer(), len: len(v)}
			if state.ancestors[vk] {
				state.limitErr = &limitError{msg: errTemplateDataCycle}
				return nil
			}
			state.ancestors[vk] = true
			defer delete(state.ancestors, vk)
		}
		out := make([]interface{}, len(v))
		for i, item := range v {
			state.path = append(state.path, pathStep{index: i, isIndex: true})
			out[i] = copyValue(item, depth+1, state)
			state.path = state.path[:len(state.path)-1]
			if state.limitErr != nil {
				return nil
			}
		}
		return out
	case []string:
		if len(v) > maxPlainCopyNodes-state.nodes {
			state.limitErr = &limitError{msg: fmt.Sprintf("the template data exceeds the maximum node count of %d", maxPlainCopyNodes)}
			return nil
		}
		state.nodes += len(v)
		if state.pkgState != nil && len(v) > 0 {
			if err := state.pkgState.chargeTicks(max(1, len(v)/64)); err != nil {
				state.limitErr = err
				return nil
			}
		}
		return slices.Clone(v)
	case []map[string]interface{}:
		if v == nil {
			return v
		}
		if len(v) > 0 {
			vk := visitKey{kind: reflect.Slice, ptr: reflect.ValueOf(v).Pointer(), len: len(v)}
			if state.ancestors[vk] {
				state.limitErr = &limitError{msg: errTemplateDataCycle}
				return nil
			}
			state.ancestors[vk] = true
			defer delete(state.ancestors, vk)
		}
		out := make([]map[string]interface{}, len(v))
		for i, item := range v {
			state.path = append(state.path, pathStep{index: i, isIndex: true})
			out[i], _ = copyValue(item, depth+1, state).(map[string]interface{})
			state.path = state.path[:len(state.path)-1]
			if state.limitErr != nil {
				return nil
			}
		}
		return out
	default:
		state.violations = append(state.violations, fmt.Sprintf("%s is a %T", state.formatPath(), value))
		return nil
	}
}
