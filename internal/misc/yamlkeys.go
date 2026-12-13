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

import (
	"errors"
	"strconv"

	yamlv2 "go.yaml.in/yaml/v2"
	yamlv3 "go.yaml.in/yaml/v3"
)

// ErrYAMLKeysCollide reports a YAML map with two keys that sigs.k8s.io/yaml
// converts to the same string. It would keep one of their values at random.
var ErrYAMLKeysCollide = errors.New(`has a map whose keys are the same once converted to strings, such as 1 and "1", or true and "true"`)

// ErrYAMLKeyUnsupported reports a YAML map key that sigs.k8s.io/yaml cannot
// convert to a string. The error of sigs.k8s.io/yaml names one such key at
// random.
var ErrYAMLKeyUnsupported = errors.New("has a map key that cannot be converted to a string, such as null")

// ErrYAMLTooDeep reports a YAML document that exceeds the maximum nesting depth.
var ErrYAMLTooDeep = errors.New("exceeds the maximum YAML nesting depth")

// ErrYAMLTooManyNodes reports a YAML document that exceeds the maximum node budget.
var ErrYAMLTooManyNodes = errors.New("exceeds the maximum YAML node limit")

const (
	maxYAMLDepth        = 64
	maxYAMLNodes        = 50000
	maxYAMLDecodedBytes = 8 << 20
)

// CheckYAMLKeys checks the map keys of the YAML document doc before
// sigs.k8s.io/yaml converts them to strings. It first checks the unexpanded
// YAML AST for alias-amplified depth, node count, and scalar byte blowups
// before decoding doc with go.yaml.in/yaml/v2, the YAML library of
// sigs.k8s.io/yaml, which keeps the keys typed. It returns ErrYAMLKeysCollide
// when a map has two keys that give the same string, else ErrYAMLKeyUnsupported
// when a key cannot be converted, or ErrYAMLTooDeep / ErrYAMLTooManyNodes when
// structure limits are exceeded. Neither depends on the order of the keys.
// When doc does not decode, it returns the error of go.yaml.in/yaml/v2, which
// can quote the document.
func CheckYAMLKeys(doc []byte) error {
	if err := checkYAMLNodeLimits(doc); err != nil {
		return err
	}
	var typed interface{}
	if err := yamlv2.Unmarshal(doc, &typed); err != nil {
		return err
	}
	var check keyCheck
	if err := check.collide(typed, 0); err != nil {
		return err
	}
	if check.unsupported {
		return ErrYAMLKeyUnsupported
	}
	return nil
}

type nodeLimitCheck struct {
	nodes int
	bytes int
}

// checkYAMLNodeLimits parses doc into an unexpanded yaml.v3 AST and walks aliases
// virtually so alias bombs abort before yaml.v2 allocates expanded structures.
// It fails closed when yaml.v3 cannot parse doc so parser differentials cannot
// bypass alias and depth limits by falling through to yaml.v2.
func checkYAMLNodeLimits(doc []byte) error {
	var root yamlv3.Node
	if err := yamlv3.Unmarshal(doc, &root); err != nil {
		return err
	}
	var check nodeLimitCheck
	return check.walk(&root, 0)
}

func (c *nodeLimitCheck) walk(node *yamlv3.Node, depth int) error {
	if node == nil || node.Kind == 0 {
		return nil
	}
	if node.Kind == yamlv3.DocumentNode {
		for _, child := range node.Content {
			if err := c.walk(child, depth); err != nil {
				return err
			}
		}
		return nil
	}
	if depth > maxYAMLDepth {
		return ErrYAMLTooDeep
	}
	c.nodes++
	if c.nodes > maxYAMLNodes {
		return ErrYAMLTooManyNodes
	}
	switch node.Kind {
	case yamlv3.AliasNode:
		if node.Alias == nil {
			return nil
		}
		return c.walk(node.Alias, depth+1)
	case yamlv3.MappingNode:
		for i := 0; i < len(node.Content); i += 2 {
			if err := c.walk(node.Content[i], depth+1); err != nil {
				return err
			}
			if i+1 < len(node.Content) {
				if err := c.walk(node.Content[i+1], depth+1); err != nil {
					return err
				}
			}
		}
	case yamlv3.SequenceNode:
		for _, item := range node.Content {
			if err := c.walk(item, depth+1); err != nil {
				return err
			}
		}
	case yamlv3.ScalarNode:
		if len(node.Value) > maxYAMLDecodedBytes-c.bytes {
			return ErrYAMLTooManyNodes
		}
		c.bytes += len(node.Value)
	}
	return nil
}

type keyCheck struct {
	unsupported bool
	nodes       int
}

// collide checks node for colliding stringified keys, depth overflow, and node budget overflow.
func (c *keyCheck) collide(node interface{}, depth int) error {
	if depth > maxYAMLDepth {
		return ErrYAMLTooDeep
	}
	c.nodes++
	if c.nodes > maxYAMLNodes {
		return ErrYAMLTooManyNodes
	}
	switch n := node.(type) {
	case map[interface{}]interface{}:
		seen := make(map[string]bool, len(n))
		for key, value := range n {
			if s, ok := jsonKey(key); !ok {
				c.unsupported = true
			} else if seen[s] {
				return ErrYAMLKeysCollide
			} else {
				seen[s] = true
			}
			if err := c.collide(value, depth+1); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, item := range n {
			if err := c.collide(item, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// jsonKey is the string sigs.k8s.io/yaml makes of a map key decoded by
// go.yaml.in/yaml/v2 (convertToJSONableObject). It fails on the other types.
func jsonKey(key interface{}) (string, bool) {
	switch k := key.(type) {
	case string:
		return k, true
	case int:
		return strconv.Itoa(k), true
	case int64:
		return strconv.FormatInt(k, 10), true
	case float64:
		switch s := strconv.FormatFloat(k, 'g', -1, 32); s {
		case "+Inf":
			return ".inf", true
		case "-Inf":
			return "-.inf", true
		case "NaN":
			return ".nan", true
		default:
			return s, true
		}
	case bool:
		return strconv.FormatBool(k), true
	}
	return "", false
}
