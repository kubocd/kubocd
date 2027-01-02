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
	"io"
	kv1alpha1 "kubocd/api/v1alpha1"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	yamlv2 "go.yaml.in/yaml/v2"
	"sigs.k8s.io/yaml"
)

// Ref: https://stackoverflow.com/questions/19979178/what-is-the-idiomatic-go-equivalent-of-cs-ternary-operator

func Ternary[T any](cond bool, vtrue, vfalse T) T {
	if cond {
		return vtrue
	}
	return vfalse
}

func TernaryF[T any](cond bool, fTrue func() T, fFalse func() T) T {
	if cond {
		return fTrue()
	}
	return fFalse()
}

func IsZero(value interface{}) bool {
	if value == nil {
		return true
	}
	return reflect.DeepEqual(value, reflect.Zero(reflect.TypeOf(value)).Interface())
}

func CountNonZero(vals ...interface{}) int {
	cnt := 0
	for b := range vals {
		if !IsZero(vals[b]) {
			cnt++
		}
	}
	return cnt
}

var k8sNameRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func ValidateK8sName(name string) bool {
	return len(name) <= MaxSafeOutputDirNameLen && k8sNameRegex.MatchString(name)
}

// In case we are sure than any is marshal-able

// Any2Yaml marshals arbitrary JSON-serializable Go values to YAML while preserving
// struct field order (via yaml.MapSlice) and safely escaping C0/C1/DEL control
// runes instead of panicking in yaml.v2's input scanner.
func Any2Yaml(data interface{}) []byte {
	result, err := MarshalYAML(data)
	if err != nil {
		panic(err)
	}
	return result
}

type boundedYAMLWriter struct {
	buf         bytes.Buffer
	limit       int64
	errTooLarge error
	err         error
}

func (w *boundedYAMLWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.limit-int64(w.buf.Len()) {
		if w.errTooLarge != nil {
			w.err = w.errTooLarge
			return 0, w.err
		}
		w.err = errors.New("marshaled YAML exceeds maximum allowed size")
		return 0, w.err
	}
	return w.buf.Write(p)
}

func MarshalYAMLBounded(data interface{}, maxBytes int64, errTooLarge error) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = MaxYAMLDecodedBytes
	}
	jsonOut := &boundedYAMLWriter{limit: maxBytes, errTooLarge: errTooLarge}
	enc := json.NewEncoder(jsonOut)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		if jsonOut.err != nil {
			return nil, jsonOut.err
		}
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(jsonOut.buf.Bytes()))
	dec.UseNumber()
	yamlObj, err := decodeJSONTokenToYAMLSlice(dec, 0)
	if err != nil {
		return nil, err
	}
	yamlOut := &boundedYAMLWriter{limit: maxBytes, errTooLarge: errTooLarge}
	yamlEnc := yamlv2.NewEncoder(yamlOut)
	if err := yamlEnc.Encode(yamlObj); err != nil {
		_ = yamlEnc.Close()
		if yamlOut.err != nil {
			return nil, yamlOut.err
		}
		return nil, err
	}
	if err := yamlEnc.Close(); err != nil {
		if yamlOut.err != nil {
			return nil, yamlOut.err
		}
		return nil, err
	}
	return yamlOut.buf.Bytes(), nil
}

func MarshalYAML(data interface{}) ([]byte, error) {
	var jsonBuf bytes.Buffer
	enc := json.NewEncoder(&jsonBuf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return yaml.Marshal(data)
	}
	dec := json.NewDecoder(bytes.NewReader(jsonBuf.Bytes()))
	dec.UseNumber()
	yamlObj, err := decodeJSONTokenToYAMLSlice(dec, 0)
	if err != nil {
		return nil, err
	}
	return yamlv2.Marshal(yamlObj)
}

func decodeJSONTokenToYAMLSlice(dec *json.Decoder, depth int) (interface{}, error) {
	if depth > 256 {
		return nil, errors.New("value exceeds maximum YAML marshaling nesting depth")
	}
	tok, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			ms := make(yamlv2.MapSlice, 0)
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := kt.(string)
				if !ok {
					return nil, errors.New("non-string JSON object key")
				}
				val, err := decodeJSONTokenToYAMLSlice(dec, depth+1)
				if err != nil {
					return nil, err
				}
				ms = append(ms, yamlv2.MapItem{Key: key, Value: val})
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return ms, nil
		case '[':
			items := make([]interface{}, 0)
			for dec.More() {
				item, err := decodeJSONTokenToYAMLSlice(dec, depth+1)
				if err != nil {
					return nil, err
				}
				items = append(items, item)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return items, nil
		default:
			return nil, errors.New("unexpected JSON delimiter")
		}
	case json.Number:
		if iv, err := v.Int64(); err == nil {
			return iv, nil
		}
		if uv, err := strconv.ParseUint(v.String(), 10, 64); err == nil {
			return uv, nil
		}
		return v.Float64()
	default:
		return v, nil
	}
}

//func Map2YamlByteA(data interface{}) []byte {
//	return map2YamlBuffer(data)
//}
//
//func Map2YamlStr(data interface{}) string {
//	return string(map2YamlBuffer(data))
//}

func Map2Json(data interface{}) []byte {
	b := bytes.Buffer{}
	encoder := json.NewEncoder(&b)
	err := encoder.Encode(data)
	if err != nil {
		panic(err)
	}
	return b.Bytes()
}

// hasJSONSurrogateEscape reports whether valid JSON bytes contain a UTF-16
// surrogate \uD800..\uDFFF escape sequence, matching yaml.v2's rejection of
// surrogate escapes in O(len(ba)) without YAML indentation expansion.
func hasJSONSurrogateEscape(ba []byte) bool {
	inString := false
	for i := 0; i < len(ba); i++ {
		c := ba[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			inString = false
			continue
		}
		if c != '\\' {
			continue
		}
		if i+1 >= len(ba) {
			break
		}
		next := ba[i+1]
		if next == 'u' && i+5 < len(ba) {
			d1, d2 := ba[i+2], ba[i+3]
			isD := d1 == 'd' || d1 == 'D'
			isSurrogateHi := d2 == '8' || d2 == '9' || (d2 >= 'a' && d2 <= 'f') || (d2 >= 'A' && d2 <= 'F')
			if isD && isSurrogateHi && isHexDigit(ba[i+4]) && isHexDigit(ba[i+5]) {
				return true
			}
		}
		i++
	}
	return false
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// ObjectToMap returns obj as a map via direct JSON marshaling, avoiding O(depth^2) YAML indentation blowup.
func ObjectToMap(obj interface{}) (map[string]interface{}, error) {
	ba, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	if hasJSONSurrogateEscape(ba) {
		return nil, errors.New("object JSON contains an invalid UTF-16 surrogate escape")
	}
	result := make(map[string]interface{})
	if err := json.Unmarshal(ba, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func RemoveDuplicates(elements []string) []string {
	if elements == nil {
		return nil
	}
	cloned := slices.Clone(elements)
	slices.Sort(cloned)
	return slices.Compact(cloned)
}

//
//func map2JsonBuffer(data interface{}) *bytes.Buffer {
//	b := bytes.Buffer{}
//	encoder := json.NewEncoder(&b)
//	err := encoder.Encode(data)
//	if err != nil {
//		panic(err)
//	}
//	return &b
//}
//
//func Map2JsonByteA(data interface{}) []byte {
//	return map2JsonBuffer(data).Bytes()
//}

// ------------------------------------------

func FlattenNamespacedNames(nsa []kv1alpha1.NamespacedName) string {
	ctxs := make([]string, len(nsa))
	for idx := range nsa {
		ctxs[idx] = nsa[idx].String()
	}
	return strings.Join(ctxs, ",")
}

// MaxSafePathSegmentLen bounds single-segment chart, version, and module path components.
const MaxSafePathSegmentLen = 128

// MaxSafeOutputDirNameLen bounds single-segment CLI output directory names derived from
// Kubernetes resource names (DNS-1123 subdomains up to 253 bytes) or chart-version pairs.
const MaxSafeOutputDirNameLen = 253

// ValidateSafePathSegment enforces a single printable ASCII path segment used across
// CLI packaging, package extraction, and controller chart publishing (no empty values,
// length above MaxSafePathSegmentLen, leading '.' or '-', any '..' sequence, control or
// non-ASCII bytes, or path/drive separators).
func ValidateSafePathSegment(value string) error {
	return validateSafeSegmentWithLimit(value, MaxSafePathSegmentLen)
}

// ValidateSafeOutputDirName enforces the same single-segment printable ASCII safety rules
// as ValidateSafePathSegment while allowing output directory names up to MaxSafeOutputDirNameLen
// (253 bytes) for valid Kubernetes Release/Package names and chart-version output directories.
func ValidateSafeOutputDirName(value string) error {
	return validateSafeSegmentWithLimit(value, MaxSafeOutputDirNameLen)
}

func validateSafeSegmentWithLimit(value string, maxLen int) error {
	if value == "" || len(value) > maxLen ||
		strings.HasPrefix(value, ".") || strings.HasPrefix(value, "-") || strings.Contains(value, "..") {
		return errors.New("must stay a single safe path segment")
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c <= 0x20 || c >= 0x7f || c == '/' || c == '\\' || c == ':' {
			return errors.New("contains disallowed path segment character")
		}
	}
	return nil
}
