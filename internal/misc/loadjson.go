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

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	// MaxJSONNumberLength caps the byte length of a JSON numeric literal before
	// arbitrary-precision parsing (for example math/big.Rat).
	MaxJSONNumberLength = 64
	maxJSONNumberExp    = 308
)

var (
	// ErrJSONTooDeep reports JSON nesting beyond the configured depth limit.
	ErrJSONTooDeep = errors.New("JSON exceeds maximum nesting depth")
	// ErrJSONTooManyNodes reports JSON documents exceeding the configured node limit.
	ErrJSONTooManyNodes = errors.New("JSON exceeds maximum node limit")
)

// IsBoundedJSONNumber reports whether s is a finite JSON number literal whose
// length and base-10 exponent are small enough for safe big.Rat parsing.
func IsBoundedJSONNumber(s string) bool {
	if len(s) == 0 || len(s) > MaxJSONNumberLength {
		return false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return false
	}
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		exp, err := strconv.Atoi(s[idx+1:])
		if err != nil || exp < -maxJSONNumberExp || exp > maxJSONNumberExp {
			return false
		}
	}
	return true
}

// CheckJSONBounds streams JSON tokens in raw without building a Go value tree
// and rejects documents that exceed maxDepth or maxNodes. Non-JSON syntax errors
// are left for the caller's decoder so existing diagnostic handling is preserved.
func CheckJSONBounds(raw []byte, maxDepth, maxNodes int) error {
	_, err := CountJSONBounds(raw, maxDepth, maxNodes)
	return err
}

// CountJSONBounds streams JSON tokens in raw without building a Go value tree,
// returning the decoded JSON value node count and rejecting documents that
// exceed maxDepth or maxNodes.
func CountJSONBounds(raw []byte, maxDepth, maxNodes int) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	type frame struct {
		isObject  bool
		expectKey bool
	}
	var stack []frame
	nodes := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nodes, nil
		}
		if err != nil {
			return nodes, nil
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					stack[len(stack)-1].expectKey = true
				}
				nodes++
				if maxNodes > 0 && nodes > maxNodes {
					return nodes, fmt.Errorf("%w (%d)", ErrJSONTooManyNodes, maxNodes)
				}
				stack = append(stack, frame{isObject: delim == '{', expectKey: delim == '{'})
				if maxDepth > 0 && len(stack) > maxDepth {
					return nodes, fmt.Errorf("%w (%d)", ErrJSONTooDeep, maxDepth)
				}
			case '}', ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1].isObject {
			if stack[len(stack)-1].expectKey {
				stack[len(stack)-1].expectKey = false
				continue
			}
			stack[len(stack)-1].expectKey = true
		}
		nodes++
		if maxNodes > 0 && nodes > maxNodes {
			return nodes, fmt.Errorf("%w (%d)", ErrJSONTooManyNodes, maxNodes)
		}
	}
}

// LoadJson decodes the JSON file fileName into target, as written: a ${...}
// sequence stays literal.
func LoadJson(fileName string, target interface{}) error {
	content, err := os.ReadFile(fileName)
	if err != nil {
		return err
	}
	return JsonDecode(string(content), target)
}

func JsonDecode(content string, target interface{}) error {
	err := json.Unmarshal([]byte(content), target)
	if err != nil {
		if err != io.EOF { // EOF is not an error. Just an empty file (with or without comment)
			return err
		}
	}
	return nil

}
