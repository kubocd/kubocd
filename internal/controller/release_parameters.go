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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"kubocd/internal/tmpl"
	"maps"
	"slices"
	"strings"
)

const (
	maxParamRenderedBytes       = 4 << 20
	maxParamLeafTemplateBytes   = 64 << 10
	maxParamTemplateSourceBytes = 256 << 10
	maxParamTemplateASTNodes    = 8192
	maxParamTemplateEvals       = 1024
	maxParamNodes               = 10000
	maxParamDepth               = 64
)

type paramRenderState struct {
	bytes               int
	evals               int
	nodes               int
	templateSourceBytes int
	templateASTNodes    int
	prepared            *tmpl.PreparedModel
	release             *tmpl.ReleaseState
}

func newParamRenderState(withholdUserMessages bool) *paramRenderState {
	return &paramRenderState{
		release: tmpl.NewReleaseState(withholdUserMessages),
	}
}

// renderParametersObject decodes Release.spec.parameters strictly as a JSON object
// (preserving float64 numeric types) and renders ONLY string leaf values under one
// cumulative byte, allocation, scan, operand, evaluation, node, and depth budget.
// Map keys are never templated and rendered string leaves are never re-parsed as
// JSON or YAML. User-authored fail/required messages are withheld by default.
func renderParametersObject(raw []byte, model map[string]interface{}) (map[string]interface{}, error) {
	return renderParametersObjectWithOptions(raw, model, true)
}

func renderParametersObjectWithOptions(
	raw []byte, model map[string]interface{}, withholdUserMessages bool,
) (map[string]interface{}, error) {
	return renderParametersObjectWithState(raw, model, newParamRenderState(withholdUserMessages))
}

func renderParametersObjectWithState(
	raw []byte, model map[string]interface{}, state *paramRenderState,
) (map[string]interface{}, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]interface{}{}, nil
	}
	var decoded interface{}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&decoded); err != nil {
		return nil, errors.New("spec.parameters must be a valid JSON object")
	}
	var trailing interface{}
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("spec.parameters must be a single JSON object")
	}
	if decoded == nil {
		return map[string]interface{}{}, nil
	}
	obj, ok := decoded.(map[string]interface{})
	if !ok {
		return nil, errors.New("spec.parameters must be a JSON object")
	}
	rendered, err := renderParamNode(obj, model, 0, state)
	if err != nil {
		return nil, err
	}
	out, ok := rendered.(map[string]interface{})
	if !ok {
		return nil, errors.New("spec.parameters must be a JSON object")
	}
	return out, nil
}

func renderParamNode(node interface{}, model map[string]interface{}, depth int, state *paramRenderState) (interface{}, error) {
	if depth > maxParamDepth {
		return nil, fmt.Errorf("parameters exceed maximum nesting depth of %d: %w", maxParamDepth, tmpl.ErrLimit)
	}
	state.nodes++
	if state.nodes > maxParamNodes {
		return nil, fmt.Errorf("parameters exceed maximum node count of %d: %w", maxParamNodes, tmpl.ErrLimit)
	}
	switch v := node.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for _, k := range slices.Sorted(maps.Keys(v)) {
			rendered, err := renderParamNode(v[k], model, depth+1, state)
			if err != nil {
				return nil, err
			}
			out[k] = rendered
		}
		return out, nil
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			rendered, err := renderParamNode(item, model, depth+1, state)
			if err != nil {
				return nil, err
			}
			out[i] = rendered
		}
		return out, nil
	case string:
		return renderParamLeaf(v, model, state)
	default:
		return v, nil
	}
}

func renderParamLeaf(v string, model map[string]interface{}, state *paramRenderState) (string, error) {
	if !strings.Contains(v, "{{") {
		if len(v) > maxParamRenderedBytes-state.bytes {
			return "", fmt.Errorf("rendered parameters exceed %d bytes: %w", maxParamRenderedBytes, tmpl.ErrLimit)
		}
		state.bytes += len(v)
		return v, nil
	}
	if len(v) > maxParamLeafTemplateBytes {
		return "", fmt.Errorf("parameter template exceeds maximum length of %d bytes: %w", maxParamLeafTemplateBytes, tmpl.ErrLimit)
	}
	if len(v) > maxParamTemplateSourceBytes-state.templateSourceBytes {
		return "", fmt.Errorf("parameter templates exceed maximum cumulative length of %d bytes: %w", maxParamTemplateSourceBytes, tmpl.ErrLimit)
	}
	state.templateSourceBytes += len(v)
	state.evals++
	if state.evals > maxParamTemplateEvals {
		return "", fmt.Errorf("parameters exceed maximum of %d template evaluations: %w", maxParamTemplateEvals, tmpl.ErrLimit)
	}
	if state.prepared == nil {
		var err error
		state.prepared, err = tmpl.PrepareModel(model)
		if err != nil {
			return "", fmt.Errorf("could not prepare parameters template model: %w", err)
		}
	}
	leafTmpl, err := tmpl.New("", v, "", tmpl.ReleaseFunctions())
	if err != nil {
		return "", fmt.Errorf("could not create template from parameters: %w", err)
	}
	astNodes := tmpl.ParsedASTNodes(leafTmpl)
	if astNodes > maxParamTemplateASTNodes-state.templateASTNodes {
		return "", fmt.Errorf("parameter templates exceed maximum cumulative AST nodes of %d: %w", maxParamTemplateASTNodes, tmpl.ErrLimit)
	}
	state.templateASTNodes += astNodes
	rendered, err := leafTmpl.RenderPrepared(state.prepared, state.release)
	if err != nil {
		return "", fmt.Errorf("could not render parameters template: %w", err)
	}
	if len(rendered) > maxParamRenderedBytes-state.bytes {
		return "", fmt.Errorf("rendered parameters exceed %d bytes: %w", maxParamRenderedBytes, tmpl.ErrLimit)
	}
	state.bytes += len(rendered)
	return rendered, nil
}
