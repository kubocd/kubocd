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
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kubopackage"
	"kubocd/internal/kuboschema"
	"strconv"
	"strings"
)

// The connectionRef parameter type generates its input entries: alias = the
// declaration path (parameters.datasources[1].trino,
// context.platform.connections.oidc), unique by construction. After
// BuildInputModel, the resolved values replace the connection name IN PLACE
// in the Parameters / Context maps: templates read the declaration point
// (.Parameters.db.host), and .Inputs / .InputLists stay reserved for the
// hand-written stanza.

// RefBinding links a generated input (by alias) to the location, in the
// Parameters or Context tree, where the resolved values must be substituted.
type RefBinding struct {
	Alias string
	// Path in the tree: map keys and array indices (as decimal strings)
	Path []string
	// The tree: true for Context, false for Parameters
	InContext bool
}

// GenerateRefInputs walks the connection declarations of the package schema
// and the ACTUAL parameter / context values, and produces the generated
// inputs plus their bindings. Stanza aliases are checked for collisions.
func GenerateRefInputs(paramDecls, contextDecls []kuboschema.ConnectionDecl, parameters, context map[string]interface{}, releaseNamespace string, stanzaInputs []*kubopackage.InputRendered) ([]*kubopackage.InputRendered, []RefBinding, error) {
	generated := make([]*kubopackage.InputRendered, 0)
	bindings := make([]RefBinding, 0)
	err := generateFromDecls(paramDecls, parameters, false, releaseNamespace, &generated, &bindings)
	if err != nil {
		return nil, nil, err
	}
	err = generateFromDecls(contextDecls, context, true, releaseNamespace, &generated, &bindings)
	if err != nil {
		return nil, nil, err
	}
	// A stanza alias colliding with a generated one would fight for the same
	// entry of the input model
	stanzaAliases := make(map[string]bool, len(stanzaInputs))
	for _, si := range stanzaInputs {
		stanzaAliases[si.Alias] = true
	}
	for _, gi := range generated {
		if stanzaAliases[gi.Alias] {
			return nil, nil, fmt.Errorf("the inputs stanza alias '%s' collides with a generated connection parameter", gi.Alias)
		}
	}
	return generated, bindings, nil
}

func generateFromDecls(decls []kuboschema.ConnectionDecl, tree map[string]interface{}, inContext bool, releaseNamespace string, generated *[]*kubopackage.InputRendered, bindings *[]RefBinding) error {
	for _, decl := range decls {
		err := expandDecl(decl, decl.Path, nil, tree, inContext, releaseNamespace, generated, bindings)
		if err != nil {
			return err
		}
	}
	return nil
}

// expandDecl resolves the "[]" segments of a declaration path against the
// actual values, producing one concrete path per array element.
func expandDecl(decl kuboschema.ConnectionDecl, remaining []string, concrete []string, node interface{}, inContext bool, releaseNamespace string, generated *[]*kubopackage.InputRendered, bindings *[]RefBinding) error {
	if len(remaining) == 0 {
		return emitDecl(decl, concrete, node, inContext, releaseNamespace, generated, bindings)
	}
	seg := remaining[0]
	if seg == "[]" {
		list, ok := node.([]interface{})
		if !ok {
			// Absent or not a list: nothing to expand (schema validation
			// already rejected wrong types)
			return nil
		}
		for i, item := range list {
			err := expandDecl(decl, remaining[1:], append(append([]string{}, concrete...), strconv.Itoa(i)), item, inContext, releaseNamespace, generated, bindings)
			if err != nil {
				return err
			}
		}
		return nil
	}
	nodeMap, ok := node.(map[string]interface{})
	if !ok {
		return nil
	}
	child, ok := nodeMap[seg]
	if !ok {
		// The field is absent: no name, no input, unless required (emitDecl
		// only sees the empty-name path when the field exists, so enforce the
		// required scalar case here as well).
		if decl.Required && len(remaining) == 1 {
			return fmt.Errorf("parameter '%s' is required: no connection name provided", formatAlias(append(append([]string{}, concrete...), seg), inContext))
		}
		return nil
	}
	return expandDecl(decl, remaining[1:], append(append([]string{}, concrete...), seg), child, inContext, releaseNamespace, generated, bindings)
}

func emitDecl(decl kuboschema.ConnectionDecl, concrete []string, value interface{}, inContext bool, releaseNamespace string, generated *[]*kubopackage.InputRendered, bindings *[]RefBinding) error {
	alias := formatAlias(concrete, inContext)
	name, ok := value.(string)
	if !ok {
		return fmt.Errorf("parameter '%s' is a %s: it must carry a connection name (string), got %T", alias, kuboschema.TypeConnectionRef, value)
	}
	if name == "" {
		// Unset (or an empty templated default)
		if decl.Required {
			return fmt.Errorf("parameter '%s' is required: no connection name provided", alias)
		}
		return nil
	}
	if len(*generated) >= MaxWatchedInputConnections {
		return fmt.Errorf("package inputs exceed the maximum of %d entries", MaxWatchedInputConnections)
	}
	ns, connName, err := kv1alpha1.ParseConnectionRef(name, releaseNamespace)
	if err != nil {
		return fmt.Errorf("parameter '%s': %w", alias, err)
	}
	ir := &kubopackage.InputRendered{}
	ir.Contract = decl.Contract
	ir.Alias = alias
	ir.Kind = kv1alpha1.KindConnection
	ir.ConnectionRef.Name = connName
	ir.ConnectionRef.Namespace = ns
	// The deployer (or the Context) named this connection: always gate until
	// it is READY, whatever the schema-level required flag
	ir.Optional = false
	*generated = append(*generated, ir)
	*bindings = append(*bindings, RefBinding{Alias: alias, Path: concrete, InContext: inContext})
	return nil
}

// ApplyRefBindings substitutes the resolved values at the declaration points
// and removes the generated entries from the input model, so that .Inputs only
// exposes the hand-written stanza. Must be called once the release is NOT
// gated: every non-optional generated input is resolved.
func ApplyRefBindings(bindings []RefBinding, inputModel, parameters, context map[string]interface{}) error {
	for _, b := range bindings {
		tree := parameters
		if b.InContext {
			tree = context
		}
		values, ok := inputModel[b.Alias]
		if !ok {
			// Only possible for an unresolved input, which would have gated
			// the release before this point
			return fmt.Errorf("internal: no resolved values for '%s'", b.Alias)
		}
		if err := setAtPath(tree, b.Path, values); err != nil {
			return fmt.Errorf("could not substitute '%s': %w", b.Alias, err)
		}
		delete(inputModel, b.Alias)
	}
	return nil
}

func formatAlias(concrete []string, inContext bool) string {
	var sb strings.Builder
	if inContext {
		sb.WriteString("context")
	} else {
		sb.WriteString("parameters")
	}
	for _, seg := range concrete {
		if _, err := strconv.Atoi(seg); err == nil {
			sb.WriteString("[" + seg + "]")
		} else {
			sb.WriteString("." + seg)
		}
	}
	return sb.String()
}

// RenderRefDefaults renders, against the given model (which carries the
// Context), the templated defaults of the connectionRef parameters that
// releaseParameters, the rendered parameters of the Release, leave unset.
// Called on parameters, the result of the defaults merge. A value set by the
// Release is a connection name, never parsed as a template. An empty
// rendering means "not set".
func RenderRefDefaults(decls []kuboschema.ConnectionDecl, parameters, releaseParameters, model map[string]interface{}) error {
	return renderRefDefaultsWithState(decls, parameters, releaseParameters, model, newParamRenderState(true))
}

func renderRefDefaultsWithState(
	decls []kuboschema.ConnectionDecl,
	parameters, releaseParameters, model map[string]interface{},
	state *paramRenderState,
) error {
	for _, decl := range decls {
		if decl.Default == "" || isSetAt(releaseParameters, decl.Path) {
			continue
		}
		if err := renderRefDefaultAt(decl.Path, nil, parameters, model, state); err != nil {
			return fmt.Errorf("default of connection parameter '%s': %w", strings.Join(decl.Path, "."), err)
		}
	}
	return nil
}

func renderRefDefaultAt(remaining, concrete []string, node interface{}, model map[string]interface{}, state *paramRenderState) error {
	if len(remaining) == 0 {
		return nil
	}
	seg := remaining[0]
	if seg == "[]" {
		list, ok := node.([]interface{})
		if !ok {
			return nil
		}
		for i := range list {
			if err := renderRefDefaultAt(remaining[1:], append(append([]string{}, concrete...), strconv.Itoa(i)), list[i], model, state); err != nil {
				return err
			}
		}
		return nil
	}
	nodeMap, ok := node.(map[string]interface{})
	if !ok {
		return nil
	}
	if len(remaining) == 1 {
		value, ok := nodeMap[seg].(string)
		if !ok || !strings.Contains(value, "{{") {
			return nil
		}
		// The value is the schema default. It shares the Release Tier 1
		// render state and function profile with Release.spec.parameters.
		rendered, err := renderParamLeaf(value, model, state)
		if err != nil {
			return err
		}
		nodeMap[seg] = strings.TrimSpace(rendered)
		return nil
	}
	return renderRefDefaultAt(remaining[1:], append(concrete, seg), nodeMap[seg], model, state)
}

// isSetAt tells whether tree sets the value at path, or a value other than a
// map on the way to it. A list on the way counts as set: its items are not
// defaulted.
func isSetAt(tree map[string]interface{}, path []string) bool {
	node := tree
	for i, seg := range path {
		if seg == "[]" {
			return true
		}
		value, ok := node[seg]
		if !ok {
			return false
		}
		if i == len(path)-1 {
			return true
		}
		if node, ok = value.(map[string]interface{}); !ok {
			return true
		}
	}
	return false
}

// DeepCopyTree deep-copies a parameters or context tree (maps, lists and
// scalars). The defaults merge shares subtrees with the cached package
// defaults: substituting resolved connections in place without a copy would
// contaminate them across releases.
func DeepCopyTree(src map[string]interface{}) map[string]interface{} {
	out, _ := deepCopyValue(src).(map[string]interface{})
	return out
}

func deepCopyValue(src interface{}) interface{} {
	switch v := src.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for k, item := range v {
			out[k] = deepCopyValue(item)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			out[i] = deepCopyValue(item)
		}
		return out
	default:
		return src
	}
}

func setAtPath(tree map[string]interface{}, path []string, value interface{}) error {
	if len(path) == 0 {
		return fmt.Errorf("empty path")
	}
	var node interface{} = tree
	for _, seg := range path[:len(path)-1] {
		if idx, err := strconv.Atoi(seg); err == nil {
			list, ok := node.([]interface{})
			if !ok || idx < 0 || idx >= len(list) {
				return fmt.Errorf("path step '%s': not a list or out of range", seg)
			}
			node = list[idx]
			continue
		}
		nodeMap, ok := node.(map[string]interface{})
		if !ok {
			return fmt.Errorf("path step '%s': not a map", seg)
		}
		node = nodeMap[seg]
	}
	last := path[len(path)-1]
	if idx, err := strconv.Atoi(last); err == nil {
		list, ok := node.([]interface{})
		if !ok || idx < 0 || idx >= len(list) {
			return fmt.Errorf("path step '%s': not a list or out of range", last)
		}
		list[idx] = value
		return nil
	}
	nodeMap, ok := node.(map[string]interface{})
	if !ok {
		return fmt.Errorf("path step '%s': not a map", last)
	}
	nodeMap[last] = value
	return nil
}
