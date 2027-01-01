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
	"bytes"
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
	maxYAMLDepth         = 64
	maxYAMLNodes         = 50000
	maxYAMLDecodedBytes  = 8 << 20
	MaxYAMLDecodedBytes  = maxYAMLDecodedBytes
	maxRawYAMLIndicators = maxYAMLNodes * 2
	// maxYAMLCommentWork bounds comment records times indentation levels yaml.v3 walks
	// while closing levels, maxRawYAMLComments bounds the comment records it allocates,
	// and maxYAMLScannerIndents is the yaml.v3 scanner nesting limit (max_indents).
	maxYAMLCommentWork    = 1 << 28
	maxRawYAMLComments    = maxRawYAMLIndicators
	maxYAMLScannerIndents = 10000
	yamlNodeByteOverhead  = 64
)

// YAMLStats reports structural work and decoded scalar bytes observed while
// checking a YAML document.
type YAMLStats struct {
	Nodes          int
	DecodedBytes   int
	RootIsMapping  bool
	RootIsSequence bool
	RootIsEmpty    bool
}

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
	_, err := CheckYAMLKeysWithLimit(doc, maxYAMLDecodedBytes)
	return err
}

// CheckYAMLKeysWithStats runs CheckYAMLKeys and returns the structural node
// work performed before returning, including on invalid or non-object YAML.
func CheckYAMLKeysWithStats(doc []byte) (int, error) {
	stats, err := CheckYAMLKeysWithLimit(doc, maxYAMLDecodedBytes)
	return stats.Nodes, err
}

// CheckYAMLKeysWithLimit runs CheckYAMLKeys enforcing maxDecodedBytes on both
// raw input length and alias-expanded JSON-escaped scalar bytes.
func CheckYAMLKeysWithLimit(doc []byte, maxDecodedBytes int) (YAMLStats, error) {
	if maxDecodedBytes <= 0 || maxDecodedBytes > maxYAMLDecodedBytes {
		maxDecodedBytes = maxYAMLDecodedBytes
	}
	return checkYAMLKeysBounded(doc, maxDecodedBytes, maxYAMLNodes)
}

// CheckLargeYAMLKeys checks a bounded large YAML document (such as a remote
// Helm repository index.yaml) against YAML alias bombs, nesting depth overflow,
// node explosions, and colliding or non-stringifiable map keys using explicit
// decoded-byte and node budgets.
func CheckLargeYAMLKeys(doc []byte, maxDecodedBytes, maxNodes int) error {
	if maxDecodedBytes <= 0 {
		maxDecodedBytes = maxYAMLDecodedBytes
	}
	if maxNodes <= 0 {
		maxNodes = maxYAMLNodes
	}
	_, err := checkYAMLKeysBounded(doc, maxDecodedBytes, maxNodes)
	return err
}

func checkYAMLKeysBounded(doc []byte, maxDecodedBytes, maxNodes int) (YAMLStats, error) {
	stats, err := checkYAMLNodeLimitsWithStats(doc, maxDecodedBytes, maxNodes)
	if err != nil {
		return stats, err
	}
	var typed interface{}
	if err := yamlv2.Unmarshal(doc, &typed); err != nil {
		return stats, err
	}
	check := keyCheck{maxNodes: maxNodes}
	if err := check.collide(typed, 0); err != nil {
		stats.Nodes = max(stats.Nodes, check.nodes)
		return stats, err
	}
	stats.Nodes = max(stats.Nodes, check.nodes)
	if check.unsupported {
		return stats, ErrYAMLKeyUnsupported
	}
	return stats, nil
}

type nodeLimitCheck struct {
	nodes    int
	maxNodes int
	bytes    int
	maxBytes int
}

// checkYAMLNodeLimitsWithStats runs a zero-allocation structural pre-check before
// parsing doc into an unexpanded yaml.v3 AST and walking aliases virtually so
// huge flow/block collections and alias bombs abort before large allocations.
// It fails closed when yaml.v3 cannot parse doc so parser differentials cannot
// bypass alias and depth limits by falling through to yaml.v2.
func checkYAMLNodeLimitsWithStats(doc []byte, maxDecodedBytes, maxNodes int) (YAMLStats, error) {
	maxIndicators := maxRawYAMLIndicators
	if maxNodes > maxYAMLNodes {
		if maxNodes > (1<<30)/2 {
			maxIndicators = 1 << 30
		} else {
			maxIndicators = maxNodes * 2
		}
	}
	indicators, err := precheckYAMLNodeBound(doc, maxDecodedBytes, maxIndicators)
	if err != nil {
		return YAMLStats{Nodes: indicators}, err
	}
	var root yamlv3.Node
	if err := yamlv3.Unmarshal(doc, &root); err != nil {
		return YAMLStats{Nodes: indicators}, err
	}
	rootIsEmpty, rootIsMapping, rootIsSequence := classifyYAMLRoot(&root)
	check := nodeLimitCheck{maxBytes: maxDecodedBytes, maxNodes: maxNodes}
	err = check.walk(&root, 0)
	return YAMLStats{
		Nodes:          max(indicators, check.nodes),
		DecodedBytes:   check.bytes,
		RootIsMapping:  rootIsMapping,
		RootIsSequence: rootIsSequence,
		RootIsEmpty:    rootIsEmpty,
	}, err
}

func classifyYAMLRoot(root *yamlv3.Node) (isEmpty, isMapping, isSequence bool) {
	if root == nil || root.Kind == 0 {
		return true, false, false
	}
	cur := root
	if cur.Kind == yamlv3.DocumentNode {
		if len(cur.Content) == 0 {
			return true, false, false
		}
		cur = cur.Content[0]
	}
	for depth := 0; cur != nil && cur.Kind == yamlv3.AliasNode && depth <= maxYAMLDepth; depth++ {
		cur = cur.Alias
	}
	if cur == nil || cur.Kind == 0 {
		return true, false, false
	}
	if cur.Kind == yamlv3.MappingNode {
		return false, true, false
	}
	if cur.Kind == yamlv3.SequenceNode {
		return false, false, true
	}
	if cur.Kind == yamlv3.ScalarNode && cur.Tag == "!!null" {
		return true, false, false
	}
	return false, false, false
}

// jsonEncodedScalarBytes returns an upper bound on the byte length encoding/json
// allocates for scalar s (including default HTML escaping of '<', '>', '&',
// control bytes, quotes, backslashes, and U+2028/U+2029 line separators).
func jsonEncodedScalarBytes(s string) int {
	extra := 0
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case b < 0x20 || b == '<' || b == '>' || b == '&':
			extra += 5
		case b == '"' || b == '\\':
			extra++
		case b == 0xe2 && i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xa8 || s[i+2] == 0xa9):
			extra += 3
			i += 2
		}
	}
	return len(s) + extra
}

// precheckYAMLNodeBound enforces a zero-allocation, zero-skip upper bound on
// raw structural indicator bytes before yaml.v3 builds a yaml.Node tree.
// Because comments, quotes, and block scalars are never skipped, no YAML
// scanner differential (CR/NEL/LS/PS line breaks, BOMs, multiline plain
// scalars, or block indentation) can hide nodes from this guard.
// It also bounds raw comment markers: yaml.v3 allocates one comment record per
// comment and walks the pending comments once per closed indentation level. Each
// level needs an indicator byte and yaml.v3 refuses more than maxYAMLScannerIndents
// levels, so comments times min(indicators, maxYAMLScannerIndents) bounds that work.
func precheckYAMLNodeBound(doc []byte, maxDecodedBytes, maxIndicators int) (int, error) {
	if len(doc) > maxDecodedBytes {
		return 0, ErrYAMLTooManyNodes
	}
	if len(doc) >= 2 && ((doc[0] == 0xff && doc[1] == 0xfe) || (doc[0] == 0xfe && doc[1] == 0xff)) {
		return 0, errors.New("UTF-16 YAML documents are not supported")
	}
	indicators, comments := 0, 0
	for i := 0; i < len(doc); i++ {
		switch doc[i] {
		case 0:
			return indicators, errors.New("YAML document contains NUL byte")
		case '{', '[', ',', ':', '-', '?':
			indicators++
			if indicators > maxIndicators {
				return indicators, ErrYAMLTooManyNodes
			}
		case '#':
			comments++
			if comments > maxRawYAMLComments {
				return indicators, ErrYAMLTooManyNodes
			}
		case '%':
			// Reject %YAML/%TAG directives before yaml.v3 parses them: %TAG prefixes
			// can amplify memory quadratically and %TAG directives are compared pairwise.
			if (i == 0 || isYAMLLineStartByte(doc[i-1])) && isYAMLDirectivePrefix(doc[i:]) {
				return indicators, errors.New("YAML directives are not supported")
			}
		}
	}
	if comments > 0 && min(indicators, maxYAMLScannerIndents) > maxYAMLCommentWork/comments {
		return indicators, ErrYAMLTooManyNodes
	}
	return indicators, nil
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
	if c.nodes > c.maxNodes {
		return ErrYAMLTooManyNodes
	}
	if yamlNodeByteOverhead > c.maxBytes-c.bytes {
		return ErrYAMLTooManyNodes
	}
	c.bytes += yamlNodeByteOverhead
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
		cost := jsonEncodedScalarBytes(node.Value)
		if node.ShortTag() == "!!binary" && len(node.Value) > 0 {
			if len(node.Value) > (c.maxBytes-c.bytes)/5 {
				return ErrYAMLTooManyNodes
			}
			if binCost := len(node.Value) * 5; binCost > cost {
				cost = binCost
			}
		}
		if cost > c.maxBytes-c.bytes {
			return ErrYAMLTooManyNodes
		}
		c.bytes += cost
	}
	return nil
}

type keyCheck struct {
	unsupported bool
	nodes       int
	maxNodes    int
}

// collide checks node for colliding stringified keys, depth overflow, and node budget overflow.
func (c *keyCheck) collide(node interface{}, depth int) error {
	if depth > maxYAMLDepth {
		return ErrYAMLTooDeep
	}
	c.nodes++
	if c.nodes > c.maxNodes {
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

// isYAMLLineStartByte reports whether the byte before a '%' may leave yaml.v3 at the start
// of a line: LF, CR, the last byte of NEL, LS and PS, or the last byte of a UTF-8 BOM.
func isYAMLLineStartByte(b byte) bool {
	return b == '\n' || b == '\r' || b == 0x85 || b == 0xa8 || b == 0xa9 || b == 0xbf
}

func isYAMLDirectivePrefix(rest []byte) bool {
	return bytes.HasPrefix(rest, []byte("%TAG")) || bytes.HasPrefix(rest, []byte("%YAML"))
}
