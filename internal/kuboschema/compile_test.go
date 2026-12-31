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

//nolint:goconst // test inputs read better inline
package kuboschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"kubocd/internal/misc"
	"strings"
	"testing"
	"time"
)

func TestCompileSchemaRejectsPercentEncodedCyclesAndDiamonds(t *testing.T) {
	t.Run("Codex B2 direct self-cycle via percent encoding", func(t *testing.T) {
		sch := map[string]interface{}{
			"$schema": "http://json-schema.org/draft-07/schema#",
			"definitions": map[string]interface{}{
				"a": map[string]interface{}{"$ref": "#/definitions/%61"},
			},
			"$ref": "#/definitions/a",
		}
		if _, err := CompileSchema(sch); err == nil {
			t.Fatal("expected percent-encoded self-cycle #/definitions/%61 to be rejected")
		}
	})

	t.Run("two-node cycle with mixed percent encoding", func(t *testing.T) {
		sch := map[string]interface{}{
			"$schema": "http://json-schema.org/draft-07/schema#",
			"definitions": map[string]interface{}{
				"a": map[string]interface{}{"$ref": "#/definitions/b"},
				"b": map[string]interface{}{"$ref": "#/definitions/%61"},
			},
			"$ref": "#/definitions/%61",
		}
		if _, err := CompileSchema(sch); err == nil {
			t.Fatal("expected mixed percent-encoded 2-node cycle to be rejected")
		}
	})

	t.Run("percent-encoded diamond fanout bomb exceeds expansion limit", func(t *testing.T) {
		defs := map[string]interface{}{
			"d12": map[string]interface{}{"type": "string"},
		}
		for i := 11; i >= 0; i-- {
			// %64 is 'd', creating 2^12 = 4096 expansions > MaxRefExpansions (1024).
			ref := fmt.Sprintf("#/definitions/%%64%d", i+1)
			defs[fmt.Sprintf("d%d", i)] = map[string]interface{}{
				"allOf": []interface{}{
					map[string]interface{}{"$ref": ref},
					map[string]interface{}{"$ref": ref},
				},
			}
		}
		sch := map[string]interface{}{
			"$schema":     "http://json-schema.org/draft-07/schema#",
			"definitions": defs,
			"$ref":        "#/definitions/d0",
		}
		if _, err := CompileSchema(sch); err == nil {
			t.Fatal("expected percent-encoded diamond $ref bomb to be rejected")
		}
	})

	t.Run("root hash self-reference is rejected", func(t *testing.T) {
		sch := map[string]interface{}{
			"$schema": "http://json-schema.org/draft-07/schema#",
			"properties": map[string]interface{}{
				"self": map[string]interface{}{"$ref": "#"},
			},
		}
		if _, err := CompileSchema(sch); err == nil {
			t.Fatal("expected root '#' $ref to be rejected")
		}
	})
}

func TestCompileSchemaCrack1IDHijackRules(t *testing.T) {
	rejected := map[string]map[string]interface{}{
		"defs_map_dollar_id_hijack": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"$defs": map[string]interface{}{
				"$id":  "#/$defs/safe",
				"safe": map[string]interface{}{"type": "string"},
			},
			"$ref": "#/$defs/safe",
		},
		"definitions_map_id_hijack": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"definitions": map[string]interface{}{
				"id":   "#/definitions/safe",
				"safe": map[string]interface{}{"type": "string"},
			},
			"$ref": "#/definitions/safe",
		},
		"default_map_fragment_dollar_id": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"default": map[string]interface{}{"$id": "#/$defs/safe"},
		},
		"default_map_uri_id": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"default": map[string]interface{}{"id": "http://evil.invalid/schema.json"},
		},
		"examples_fragment_id": {
			"$schema":  "http://json-schema.org/draft-07/schema#",
			"type":     "object",
			"examples": []interface{}{map[string]interface{}{"$id": "#/$defs/safe"}},
		},
		"root_local_dollar_id": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"$id":     "#local",
			"type":    "object",
		},
		"nested_extension_map_id": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"x-extra": map[string]interface{}{"$id": "#/$defs/safe"},
		},
	}
	for name, sch := range rejected {
		t.Run("reject/"+name, func(t *testing.T) {
			if _, err := CompileSchema(sch); err == nil {
				t.Fatalf("expected Crack 1 hijack schema %s to be rejected", name)
			}
		})
	}

	accepted := map[string]map[string]interface{}{
		"default_plain_id_value": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"properties": map[string]interface{}{
				"item": map[string]interface{}{
					"type":    "object",
					"default": map[string]interface{}{"id": "abc", "name": "demo"},
				},
			},
		},
		"examples_plain_id_value": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"examples": []interface{}{
				map[string]interface{}{"id": "abc"},
			},
		},
		"properties_named_id_and_dollar_id": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"properties": map[string]interface{}{
				"id":  map[string]interface{}{"type": "string"},
				"$id": map[string]interface{}{"type": "string"},
			},
		},
		"const_and_enum_skipped": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"properties": map[string]interface{}{
				"a": map[string]interface{}{"const": map[string]interface{}{"$id": "#ignored"}},
				"b": map[string]interface{}{"enum": []interface{}{map[string]interface{}{"id": "http://literal.example"}}},
			},
		},
	}
	for name, sch := range accepted {
		t.Run("accept/"+name, func(t *testing.T) {
			if _, err := CompileSchema(sch); err != nil {
				t.Fatalf("expected valid schema %s to compile, got %v", name, err)
			}
		})
	}
}

func TestCompileSchemaBansDynamicRefsMarkersWithRefAndKuboPassthrough(t *testing.T) {
	rejected := map[string]map[string]interface{}{
		"recursiveRef": {
			"$schema":       "http://json-schema.org/draft-07/schema#",
			"$recursiveRef": "#",
		},
		"dynamicRef": {
			"$schema":     "http://json-schema.org/draft-07/schema#",
			"$dynamicRef": "#meta",
		},
		"connection_marker_beside_ref": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"definitions": map[string]interface{}{
				"str": map[string]interface{}{"type": "string"},
			},
			"properties": map[string]interface{}{
				"db": map[string]interface{}{
					"$ref":              "#/definitions/str",
					MarkerConnectionRef: map[string]interface{}{"contract": "db-v1"},
				},
			},
		},
		"claim_marker_inside_ref_target": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"definitions": map[string]interface{}{
				"dbClaim": map[string]interface{}{
					"type":      "object",
					MarkerClaim: map[string]interface{}{"contract": "db-v1"},
				},
			},
			"properties": map[string]interface{}{
				"db": map[string]interface{}{"$ref": "#/definitions/dbClaim"},
			},
		},
		"connection_marker_nested_inside_ref_target": {
			"$schema": "http://json-schema.org/draft-07/schema#",
			"definitions": map[string]interface{}{
				"wrap": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"db": map[string]interface{}{
							"type":              "string",
							MarkerConnectionRef: map[string]interface{}{"contract": "db-v1"},
						},
					},
				},
			},
			"properties": map[string]interface{}{
				"cfg": map[string]interface{}{"$ref": "#/definitions/wrap"},
			},
		},
	}
	for name, sch := range rejected {
		t.Run(name, func(t *testing.T) {
			if _, err := CompileSchema(sch); err == nil {
				t.Fatalf("expected %s to be rejected", name)
			}
		})
	}

	t.Run("Kubo2openAPI rejects malicious patternProperties passthrough", func(t *testing.T) {
		kubo := KuboSchema{
			"type":       "object",
			"properties": map[string]interface{}{},
			"patternProperties": map[string]interface{}{
				".*": map[string]interface{}{"$ref": "http://evil.invalid/schema.json"},
			},
		}
		if _, err := Kubo2openAPI(kubo, false); err == nil {
			t.Fatal("expected Kubo2openAPI to reject external $ref inside patternProperties")
		}
	})

	t.Run("Kubo2openAPI rejects malicious prefixItems passthrough", func(t *testing.T) {
		kubo := KuboSchema{
			"type":  "array",
			"items": map[string]interface{}{"type": "string"},
			"prefixItems": []interface{}{
				map[string]interface{}{"$id": "#/$defs/hijack"},
			},
		}
		if _, err := Kubo2openAPI(kubo, false); err == nil {
			t.Fatal("expected Kubo2openAPI to reject $id inside prefixItems")
		}
	})

	t.Run("valid local $ref compiles and validates", func(t *testing.T) {
		sch := map[string]interface{}{
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type":    "object",
			"definitions": map[string]interface{}{
				"port": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 65535},
			},
			"properties": map[string]interface{}{
				"httpPort": map[string]interface{}{"$ref": "#/definitions/port"},
			},
			"required": []interface{}{"httpPort"},
		}
		compiled, err := CompileSchema(sch)
		if err != nil {
			t.Fatalf("valid local $ref failed to compile: %v", err)
		}
		if res, err := compiled.Validate(map[string]interface{}{"httpPort": 8080}); err != nil || !res.Valid() {
			t.Fatalf("valid document rejected: valid=%v err=%v", res.Valid(), err)
		}
		if res, err := compiled.Validate(map[string]interface{}{"httpPort": 70000}); err != nil || res.Valid() {
			t.Fatalf("out-of-range port accepted: valid=%v err=%v", res.Valid(), err)
		}
	})

	t.Run("red-team schema-auditor bypasses and upstream panics", func(t *testing.T) {
		const draft07 = "http://json-schema.org/draft-07/schema#"
		blocked := map[string]map[string]interface{}{
			"network-path //# $id hijack in default": {
				"$schema": draft07,
				"definitions": map[string]interface{}{
					"safe": map[string]interface{}{"type": "string", "const": "MUST_BE_THIS"},
				},
				"default": map[string]interface{}{"$id": "//#/definitions/safe", "type": "integer"},
				"$ref":    "#/definitions/safe",
			},
			"network-path //# draft-04 id stack-overflow cycle in default": {
				"$schema": draft07,
				"definitions": map[string]interface{}{
					"safe": map[string]interface{}{"type": "string"},
				},
				"default": map[string]interface{}{"id": "//#/definitions/safe", "$ref": "#/definitions/safe"},
				"$ref":    "#/definitions/safe",
			},
			"empty $id in default re-anchoring root": {
				"$schema": draft07,
				"default": map[string]interface{}{"$id": "", "type": "integer"},
				"type":    "string",
			},
			"$ref into default literal subtree": {
				"$schema": draft07,
				"definitions": map[string]interface{}{
					"a": map[string]interface{}{"type": "string", "const": "SAFE"},
				},
				"default": map[string]interface{}{
					"id":          "abc",
					"definitions": map[string]interface{}{"a": map[string]interface{}{"type": "integer"}},
					"entry":       map[string]interface{}{"$ref": "#/definitions/a"},
				},
				"$ref": "#/default/entry",
			},
			"$ref targeting definitions map itself": {
				"$schema":     draft07,
				"definitions": map[string]interface{}{"a": map[string]interface{}{"type": "string"}},
				"$ref":        "#/definitions",
			},
			"$defs array hiding KuboCD marker and $dynamicRef": {
				"$schema": draft07,
				"definitions": map[string]interface{}{
					"t": map[string]interface{}{
						"type": "object",
						"$defs": map[string]interface{}{
							"s": []interface{}{
								map[string]interface{}{
									MarkerClaim:   map[string]interface{}{"contract": "db-v1"},
									"$dynamicRef": "#evil",
									"$ref":        "http://evil.invalid/ssrf.json",
								},
							},
						},
					},
				},
				"$ref": "#/definitions/t",
			},
			"upstream panic: boolean definitions": {
				"$schema":     draft07,
				"definitions": true,
			},
			"upstream panic: non-string element in type array": {
				"$schema": draft07,
				"type":    []interface{}{1},
			},
			"KuboCD marker nested under sibling keyword of $ref": {
				"$schema": draft07,
				"definitions": map[string]interface{}{
					"base": map[string]interface{}{"type": "object"},
				},
				"$ref": "#/definitions/base",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						MarkerConnectionRef: map[string]interface{}{"contract": "database-v1"},
					},
				},
			},
		}
		for name, sch := range blocked {
			t.Run(name, func(t *testing.T) {
				if _, err := CompileSchema(sch); err == nil {
					t.Fatalf("expected %s to be rejected without panicking", name)
				}
			})
		}

		// Valid string-array dependencies remain allowed.
		validDeps := map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"dependencies": map[string]interface{}{
				"creditCard": []interface{}{"billingAddress"},
			},
		}
		if _, err := CompileSchema(validDeps); err != nil {
			t.Fatalf("valid string-array dependencies rejected: %v", err)
		}
	})

	t.Run("enforces regex complexity bounds on pattern, patternProperties, and format regex", func(t *testing.T) {
		const draft07 = "http://json-schema.org/draft-07/schema#"
		hugeRepeat := strings.Repeat("a{0,1000}", 50)
		for name, sch := range map[string]map[string]interface{}{
			"unbounded pattern": {
				"$schema": draft07,
				"type":    "object",
				"properties": map[string]interface{}{
					"s": map[string]interface{}{"type": "string", "pattern": hugeRepeat},
				},
			},
			"unbounded patternProperties key": {
				"$schema": draft07,
				"type":    "object",
				"patternProperties": map[string]interface{}{
					hugeRepeat: map[string]interface{}{"type": "string"},
				},
			},
			"format regex": {
				"$schema": draft07,
				"type":    "object",
				"properties": map[string]interface{}{
					"r": map[string]interface{}{"type": "string", "format": "regex"},
				},
			},
		} {
			t.Run(name, func(t *testing.T) {
				if _, err := CompileSchema(sch); err == nil {
					t.Fatalf("expected %s to be rejected", name)
				}
			})
		}

		validPattern := map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"properties": map[string]interface{}{
				"dns": map[string]interface{}{
					"type":    "string",
					"pattern": "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$",
				},
			},
			"patternProperties": map[string]interface{}{
				"^x-": map[string]interface{}{"type": "string"},
			},
		}
		if _, err := CompileSchema(validPattern); err != nil {
			t.Fatalf("valid bounded pattern schema rejected: %v", err)
		}
	})
}

func TestCompileSchemaDeterministicPatternPropertiesErrors(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"
	sch := map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"patternProperties": map[string]interface{}{
			"[z-bad": map[string]interface{}{"type": "string"},
			"[a-bad": map[string]interface{}{"type": "string"},
			"[m-bad": map[string]interface{}{"type": "string"},
		},
	}
	var first string
	for i := range 50 {
		_, err := CompileSchema(sch)
		if err == nil {
			t.Fatal("expected invalid patternProperties to be rejected")
		}
		if i == 0 {
			first = err.Error()
		} else if err.Error() != first {
			t.Fatalf("non-deterministic compile error: got %q, want %q", err.Error(), first)
		}
	}
}

func TestSchemaRegexRefFanoutAndValidationWorkBounds(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"

	t.Run("rejects $ref fanout multiplying patternProperties beyond MaxSchemaPatternProperties", func(t *testing.T) {
		patProps := make(map[string]interface{}, 10)
		for i := range 10 {
			patProps[fmt.Sprintf("^k%d$", i)] = true
		}
		sch := map[string]interface{}{
			"$schema": draft07,
			"definitions": map[string]interface{}{
				"p": map[string]interface{}{"type": "object", "patternProperties": patProps},
			},
			"allOf": []interface{}{
				map[string]interface{}{"$ref": "#/definitions/p"},
				map[string]interface{}{"$ref": "#/definitions/p"},
			},
		}
		if _, err := CompileSchema(sch); err == nil {
			t.Fatal("expected $ref fanout exceeding MaxSchemaPatternProperties to be rejected")
		}
	})

	t.Run("rejects $ref fanout multiplying pattern beyond MaxSchemaRegexTotalInsts", func(t *testing.T) {
		allOf := make([]interface{}, 20)
		for i := range allOf {
			allOf[i] = map[string]interface{}{"$ref": "#/definitions/r"}
		}
		sch := map[string]interface{}{
			"$schema": draft07,
			"definitions": map[string]interface{}{
				"r": map[string]interface{}{"type": "string", "pattern": "a{0,240}b"},
			},
			"allOf": allOf,
		}
		if _, err := CompileSchema(sch); err == nil {
			t.Fatal("expected $ref fanout exceeding MaxSchemaRegexTotalInsts to be rejected")
		}
	})

	t.Run("rejects flat patternProperties key multiplication and oversized keys at Validate time", func(t *testing.T) {
		patProps := make(map[string]interface{}, MaxSchemaPatternProperties)
		for i := range MaxSchemaPatternProperties {
			patProps[fmt.Sprintf("^a{0,200}%d$", i)] = true
		}
		compiled, err := CompileSchema(map[string]interface{}{
			"$schema":           draft07,
			"type":              "object",
			"patternProperties": patProps,
		})
		if err != nil {
			t.Fatalf("expected bounded patternProperties schema to compile: %v", err)
		}

		// Many keys -> exceeds patternProperties validation budget immediately.
		manyKeys := make(map[string]interface{}, 500)
		for i := range 500 {
			manyKeys[fmt.Sprintf("k%d", i)] = "v"
		}
		start := time.Now()
		if _, err := compiled.Validate(manyKeys); err == nil {
			t.Fatal("expected Validate to reject oversized patternProperties key fanout")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("patternProperties rejection took too long: %s", elapsed)
		}

		// Oversized single key -> exceeds patternProperties key-byte budget immediately.
		hugeKey := map[string]interface{}{strings.Repeat("a", 64*1024): "v"}
		if _, err := compiled.Validate(hugeKey); err == nil {
			t.Fatal("expected Validate to reject oversized map key against patternProperties")
		}

		// Empty object and small valid object succeed.
		for _, validDoc := range []map[string]interface{}{{}, {"x": "ok"}} {
			res, err := compiled.Validate(validDoc)
			if err != nil || !res.Valid() {
				t.Fatalf("expected valid document %v to pass, got res=%v err=%v", validDoc, res, err)
			}
		}
	})

	t.Run("rejects large string against heavy $ref-expanded pattern at Validate time and allows legitimate SHA-512 $ref", func(t *testing.T) {
		allOf := make([]interface{}, 12)
		for i := range allOf {
			allOf[i] = map[string]interface{}{"$ref": "#/definitions/r"}
		}
		compiled, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"definitions": map[string]interface{}{
				"r": map[string]interface{}{"type": "string", "pattern": "a{0,240}b"},
			},
			"allOf": allOf,
		})
		if err != nil {
			t.Fatalf("expected bounded $ref pattern schema to compile: %v", err)
		}
		start := time.Now()
		if _, err := compiled.Validate(strings.Repeat("a", 256*1024)); err == nil {
			t.Fatal("expected Validate to reject large string exceeding pattern work budget")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("pattern work rejection took too long: %s", elapsed)
		}

		// Positive business case: legitimate SHA-512 hex, 255-char label, and a large PEM cert
		// in an unrelated non-pattern field must all pass without false-positive budget rejection.
		shaSchema, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"definitions": map[string]interface{}{
				"sha512": map[string]interface{}{"type": "string", "pattern": "^[0-9a-f]{128}$"},
				"onePat": map[string]interface{}{
					"type":              "object",
					"patternProperties": map[string]interface{}{"^x-": map[string]interface{}{"type": "string"}},
				},
			},
			"properties": map[string]interface{}{
				"a":       map[string]interface{}{"$ref": "#/definitions/sha512"},
				"b":       map[string]interface{}{"$ref": "#/definitions/sha512"},
				"label":   map[string]interface{}{"type": "string", "pattern": "^.{0,255}$"},
				"tlsCert": map[string]interface{}{"type": "string"},
				"meta":    map[string]interface{}{"$ref": "#/definitions/onePat"},
			},
		})
		if err != nil {
			t.Fatalf("legitimate SHA-512/label/PEM schema rejected: %v", err)
		}
		hex128 := strings.Repeat("a", 128)
		pemCert := "-----BEGIN CERTIFICATE-----\n" + strings.Repeat("A", 100*1024) + "\n-----END CERTIFICATE-----\n"
		res, err := shaSchema.Validate(map[string]interface{}{
			"a":       hex128,
			"b":       hex128,
			"label":   strings.Repeat("x", 255),
			"tlsCert": pemCert,
			"meta":    map[string]interface{}{"x-env": "prod"},
		})
		if err != nil || !res.Valid() {
			t.Fatalf("legitimate SHA-512/PEM validation failed: res=%v err=%v", res, err)
		}
	})
}

func TestSchemaPropertyNamesUnicodeFoldAndDependencies(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"
	t.Run("enforces propertyNames pattern budget, rejects Unicode class amplification, and avoids double-counting definitions", func(t *testing.T) {
		// propertyNames with heavy $ref pattern and non-string values must still charge map key bytes.
		allOf := make([]interface{}, 12)
		for i := range allOf {
			allOf[i] = map[string]interface{}{"$ref": "#/definitions/r"}
		}
		propNamesSchema, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"definitions": map[string]interface{}{
				"r": map[string]interface{}{"type": "string", "pattern": "a{0,240}b"},
			},
			"propertyNames": map[string]interface{}{"allOf": allOf},
		})
		if err != nil {
			t.Fatalf("expected bounded propertyNames schema to compile: %v", err)
		}
		if _, err := propNamesSchema.Validate(map[string]interface{}{strings.Repeat("a", 512*1024): 1}); err == nil {
			t.Fatal("expected propertyNames oversized key to exceed pattern validation budget")
		}
		if res, err := propNamesSchema.Validate(map[string]interface{}{"ab": 1}); err != nil || !res.Valid() {
			t.Fatalf("expected valid short propertyNames key to pass: res=%v err=%v", res, err)
		}

		// Unicode property class amplification ([\pL\pL...]) must be rejected at CompileSchema.
		unicodeBomb := "[" + strings.Repeat(`\pL`, 100) + "]"
		if _, err := CompileSchema(map[string]interface{}{
			"$schema":           draft07,
			"type":              "object",
			"patternProperties": map[string]interface{}{unicodeBomb: true},
		}); err == nil {
			t.Fatal("expected Unicode property class amplification in patternProperties to be rejected")
		}

		// Definition with 1 patternProperties referenced exactly MaxSchemaPatternProperties times succeeds (no double-counting).
		exactRefs := make([]interface{}, MaxSchemaPatternProperties)
		for i := range exactRefs {
			exactRefs[i] = map[string]interface{}{"$ref": "#/definitions/p"}
		}
		if _, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"definitions": map[string]interface{}{
				"p": map[string]interface{}{
					"type":              "object",
					"patternProperties": map[string]interface{}{"^x-": true},
				},
			},
			"allOf": exactRefs,
		}); err != nil {
			t.Fatalf("expected %d $ref uses of 1 patternProperties definition to succeed: %v", MaxSchemaPatternProperties, err)
		}

		// Case-folded wide class range ((?i)[B-\U0001e943] / (?i)[B-\x{1e942}]) must be rejected pre-parse.
		for _, badPat := range []string{
			"(?i)[B-\U0001e943]",
			`(?i)[B-\x{1e942}]`,
			`(?msUi:[\102-\x{1e942}])`,
			`(?i)[]-\x{1e942}]`,
			"[0-[:](?i)[B-\U0001e943]:]",
			`[!-[:](?i)[B-\x{1e942}]:]`,
			`(?i)[[:foo][B-\x{1e942}]:]`,
		} {
			if _, err := CompileSchema(map[string]interface{}{
				"$schema": draft07,
				"type":    "string",
				"pattern": badPat,
			}); err == nil {
				t.Fatalf("expected case-folded wide range %q to be rejected", badPat)
			}
		}
		// Legitimate case-insensitive ASCII/Latin-1/POSIX classes pass.
		for _, okPat := range []string{`(?i)^[a-z0-9_-]+$`, `(?i)[[:alpha:]a-zÀ-ÿ]+`, `(?-i)[B-\x{1e942}]`} {
			if _, err := CompileSchema(map[string]interface{}{
				"$schema": draft07,
				"type":    "string",
				"pattern": okPat,
			}); err != nil {
				t.Fatalf("legitimate case-folded pattern %q rejected: %v", okPat, err)
			}
		}

		// Schema-valued dependencies alongside a pattern must validate without false cyclic-object errors,
		// while still enforcing pattern budgets inside dependencies.
		depSchema, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{"type": "string", "pattern": "^[a-z]+$"},
				"tls":  map[string]interface{}{"type": "boolean"},
				"cert": map[string]interface{}{"type": "string"},
			},
			"dependencies": map[string]interface{}{
				"tls": map[string]interface{}{
					"required": []interface{}{"cert"},
					"properties": map[string]interface{}{
						"cert": map[string]interface{}{"type": "string", "pattern": "a{0,240}b"},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("valid schema-valued dependencies rejected at compile: %v", err)
		}
		if res, err := depSchema.Validate(map[string]interface{}{"name": "ok", "tls": true, "cert": "ab"}); err != nil || !res.Valid() {
			t.Fatalf("valid schema-valued dependencies failed Validate: res=%v err=%v", res, err)
		}
		if _, err := depSchema.Validate(map[string]interface{}{"name": "ok", "tls": true, "cert": strings.Repeat("a", 64*1024)}); err == nil {
			t.Fatal("expected over-budget pattern inside schema-valued dependencies to be rejected")
		}
	})
}

func TestSchemaRuneTableAndNonRegexValidationBudgets(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"

	t.Run("rejects compileOnePass rune-table amplification and cumulative schema rune blowup", func(t *testing.T) {
		// Single anchored repeated Unicode class (294 * 724 = 212k runes) must fail before regexp.Compile.
		if _, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "string",
			"pattern": `^\p{Cn}{294}00$`,
		}); err == nil {
			t.Fatal("expected repeated Unicode class rune-table amplification to be rejected")
		}
		if _, err := CompileSchema(map[string]interface{}{
			"$schema":           draft07,
			"type":              "object",
			"patternProperties": map[string]interface{}{`^\p{Cn}{294}00$`: true},
		}); err == nil {
			t.Fatal("expected repeated Unicode class in patternProperties to be rejected")
		}

		// Cumulative rune cap across many patterns in one schema (10 patterns * 4344 runes > 32768).
		props := make(map[string]interface{}, 10)
		for i := range 10 {
			props[fmt.Sprintf("p%d", i)] = map[string]interface{}{
				"type":    "string",
				"pattern": fmt.Sprintf(`^\p{Cn}{6}%02d$`, i),
			}
		}
		if _, err := CompileSchema(map[string]interface{}{
			"$schema":    draft07,
			"type":       "object",
			"properties": props,
		}); err == nil {
			t.Fatal("expected cumulative schema rune-table budget to reject multi-pattern amplification")
		}

		// Legitimate Unicode and bounded-ASCII patterns pass and report non-zero weight.
		for _, okPat := range []string{`^[\p{L}\p{N}_-]+$`, `^[a-zA-Z0-9._%+-]{1,255}$`} {
			sch, err := CompileSchema(map[string]interface{}{
				"$schema": draft07,
				"type":    "string",
				"pattern": okPat,
			})
			if err != nil {
				t.Fatalf("legitimate pattern %q rejected: %v", okPat, err)
			}
			if sch.Weight() <= 0 {
				t.Fatalf("expected positive Schema.Weight() for %q", okPat)
			}
		}
	})

	t.Run("enforces Validate step budget on non-regex schemas with boolean subschema fanout", func(t *testing.T) {
		allOfFalse := make([]interface{}, 2000)
		for i := range allOfFalse {
			allOfFalse[i] = false
		}
		sch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items":   map[string]interface{}{"allOf": allOfFalse},
		})
		if err != nil {
			t.Fatalf("failed to compile non-regex allOf schema: %v", err)
		}
		bigList := make([]interface{}, 100)
		for i := range bigList {
			bigList[i] = 1
		}
		if _, err := sch.Validate(bigList); err == nil {
			t.Fatal("expected non-regex allOf:[false...] array fanout to hit validation step budget")
		}

		// Normal non-regex array schema validates cleanly.
		okSchema, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items":   map[string]interface{}{"type": "integer"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := okSchema.Validate([]interface{}{1, 2, 3}); err != nil || !res.Valid() {
			t.Fatalf("valid non-regex array failed Validate: res=%v err=%v", res, err)
		}
	})
}

func TestSchemaOnePassPropagationAndNonRegexMultiplicativeBudgets(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"

	t.Run("rejects compileOnePass empty-width and capture rune-table propagation", func(t *testing.T) {
		for name, badPat := range map[string]string{
			"empty_width_anchors": strings.Repeat("^", 585) + `[\p{Lu}\p{Cn}\p{Mn}\p{Po}\p{So}\p{Nd}\p{Sm}\p{Sk}]$`,
			"word_boundaries":     "^" + strings.Repeat(`\b`, 580) + `\p{Lu}$`,
			"nested_captures":     "^" + strings.Repeat("(", 280) + `[\p{Lu}\p{Cn}]` + strings.Repeat(")", 280) + "$",
			"onepass_copy_opt":    "^" + strings.Repeat("(", 290) + `(?:a??)?[\p{Lu}\p{Cn}]` + strings.Repeat(")", 290) + "$",
		} {
			if _, err := CompileSchema(map[string]interface{}{
				"$schema": draft07,
				"type":    "string",
				"pattern": badPat,
			}); err == nil {
				t.Fatalf("%s: expected compileOnePass rune-table propagation to be rejected", name)
			}
		}
		for _, okPat := range []string{`^[\p{L}\p{N}_-]+$`, `^([\p{L}\p{N}_-]+)$`, `^[a-zA-Z0-9._%+-]{1,255}$`} {
			if _, err := CompileSchema(map[string]interface{}{
				"$schema": draft07,
				"type":    "string",
				"pattern": okPat,
			}); err != nil {
				t.Fatalf("legitimate anchored pattern %q rejected: %v", okPat, err)
			}
		}
	})

	t.Run("rejects enum, required, dependencies property-list, and properties O(K*P) fanout", func(t *testing.T) {
		enumSchema, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items":   map[string]interface{}{"enum": []interface{}{strings.Repeat("x", 1<<20)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		zeros := make([]interface{}, 50)
		for i := range zeros {
			zeros[i] = 0
		}
		if _, err := enumSchema.Validate(zeros); err == nil {
			t.Fatal("expected large enum error amplification to hit validation memory budget")
		}

		reqList := make([]interface{}, 1000)
		for i := range reqList {
			reqList[i] = fmt.Sprintf("r%d", i)
		}
		reqSchema, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items":   map[string]interface{}{"type": "object", "required": reqList},
		})
		if err != nil {
			t.Fatal(err)
		}
		emptyObjs := make([]interface{}, 400)
		for i := range emptyObjs {
			emptyObjs[i] = map[string]interface{}{}
		}
		if _, err := reqSchema.Validate(emptyObjs); err == nil {
			t.Fatal("expected required property fanout to hit validation step budget")
		}

		depSchema, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items": map[string]interface{}{
				"type":         "object",
				"dependencies": map[string]interface{}{"a": reqList},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		triggerObjs := make([]interface{}, 400)
		for i := range triggerObjs {
			triggerObjs[i] = map[string]interface{}{"a": 1}
		}
		if _, err := depSchema.Validate(triggerObjs); err == nil {
			t.Fatal("expected dependencies property-list fanout to hit validation step budget")
		}

		manyProps := make(map[string]interface{}, 4000)
		for i := range 4000 {
			manyProps[fmt.Sprintf("p%d", i)] = map[string]interface{}{"type": "string"}
		}
		propsSchema, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items":   map[string]interface{}{"type": "object", "properties": manyProps},
		})
		if err != nil {
			t.Fatal(err)
		}
		unmatched := make(map[string]interface{}, 1000)
		for i := range 1000 {
			unmatched[fmt.Sprintf("u%d", i)] = "v"
		}
		objArr := make([]interface{}, 50)
		for i := range objArr {
			objArr[i] = unmatched
		}
		if _, err := propsSchema.Validate(objArr); err == nil {
			t.Fatal("expected properties O(K*P) unmatched-key scan to hit validation step budget")
		}
	})
}

func TestSchemaErrorMessageAndPathMemoryBudgets(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"
	bigKey := strings.Repeat("k", 256*1024)

	t.Run("rejects large required name amplification across objects", func(t *testing.T) {
		sch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items":   map[string]interface{}{"type": "object", "required": []interface{}{bigKey}},
		})
		if err != nil {
			t.Fatal(err)
		}
		objs := make([]interface{}, 100)
		for i := range objs {
			objs[i] = map[string]interface{}{}
		}
		if _, err := sch.Validate(objs); err == nil {
			t.Fatal("expected large required key amplification to hit validation memory budget")
		}
	})

	t.Run("rejects large dependencies property-list amplification", func(t *testing.T) {
		sch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items": map[string]interface{}{
				"type":         "object",
				"dependencies": map[string]interface{}{"a": []interface{}{bigKey}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		objs := make([]interface{}, 100)
		for i := range objs {
			objs[i] = map[string]interface{}{"a": 1}
		}
		if _, err := sch.Validate(objs); err == nil {
			t.Fatal("expected large dependencies property-list amplification to hit validation memory budget")
		}
	})

	t.Run("rejects 4 KiB pattern amplification on empty strings", func(t *testing.T) {
		bigPat := "^[" + strings.Repeat("a", 4000) + "]+$"
		sch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "array",
			"items":   map[string]interface{}{"type": "string", "pattern": bigPat},
		})
		if err != nil {
			t.Fatal(err)
		}
		empties := make([]interface{}, 10000)
		for i := range empties {
			empties[i] = ""
		}
		if _, err := sch.Validate(empties); err == nil {
			t.Fatal("expected 4 KiB pattern on empty strings to hit validation memory budget")
		}
	})

	t.Run("rejects additionalProperties/propertyNames false and deep path amplification on 256 KiB key", func(t *testing.T) {
		branches := make([]interface{}, 100)
		for i := range branches {
			branches[i] = map[string]interface{}{"additionalProperties": false}
		}
		addSch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"allOf":   branches,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := addSch.Validate(map[string]interface{}{bigKey: 1}); err == nil {
			t.Fatal("expected additionalProperties: false 256 KiB key fanout to hit validation memory budget")
		}

		pathSch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"additionalProperties": map[string]interface{}{
				"type":  "array",
				"items": map[string]interface{}{"type": "string"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		nums := make([]interface{}, 100)
		for i := range nums {
			nums[i] = i
		}
		if _, err := pathSch.Validate(map[string]interface{}{bigKey: nums}); err == nil {
			t.Fatal("expected deep JSON path amplification under 256 KiB key to hit validation memory budget")
		}
	})
}

func TestSchemaDeepPathMultiErrorFanoutAndJSONNumberBounds(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"
	t.Run("rejects deep-path multi-error fanout on uniqueItems, required, dependencies, and huge json.Number exponents", func(t *testing.T) {
		deepKey := strings.Repeat("p", 50000)

		// 1. uniqueItems array fanout under deep key (positive small valid array vs negative duplicate flood).
		uniqueSch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"additionalProperties": map[string]interface{}{
				"type":        "array",
				"uniqueItems": true,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		dupArr := make([]interface{}, 500)
		for i := range dupArr {
			dupArr[i] = 0
		}
		if _, err := uniqueSch.Validate(map[string]interface{}{deepKey: dupArr}); err == nil {
			t.Fatal("expected deep-path uniqueItems error fanout to hit validation memory budget")
		}
		if res, err := uniqueSch.Validate(map[string]interface{}{"items": []interface{}{1, 2, 3}}); err != nil || !res.Valid() {
			t.Fatalf("valid uniqueItems array failed: res=%v err=%v", res, err)
		}

		// 2. required fanout under deep key (negative missing vs positive all-present).
		reqKeys := make([]interface{}, 500)
		presentObj := make(map[string]interface{}, 500)
		for i := range reqKeys {
			k := fmt.Sprintf("r%d", i)
			reqKeys[i] = k
			presentObj[k] = 1
		}
		reqSch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"additionalProperties": map[string]interface{}{
				"type":     "object",
				"required": reqKeys,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reqSch.Validate(map[string]interface{}{deepKey: map[string]interface{}{}}); err == nil {
			t.Fatal("expected deep-path missing required keys fanout to hit validation memory budget")
		}
		if res, err := reqSch.Validate(map[string]interface{}{deepKey: presentObj}); err != nil || !res.Valid() {
			t.Fatalf("deep-path object with all required keys present should succeed: res=%v err=%v", res, err)
		}

		// 3. dependencies property-list fanout under deep key.
		depSch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"additionalProperties": map[string]interface{}{
				"type":         "object",
				"dependencies": map[string]interface{}{"trigger": reqKeys},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := depSch.Validate(map[string]interface{}{deepKey: map[string]interface{}{"trigger": 1}}); err == nil {
			t.Fatal("expected deep-path missing dependencies fanout to hit validation memory budget")
		}
		presentObj["trigger"] = 1
		if res, err := depSch.Validate(map[string]interface{}{deepKey: presentObj}); err != nil || !res.Valid() {
			t.Fatalf("deep-path object with all dependent keys present should succeed: res=%v err=%v", res, err)
		}

		// 4. Scientific-notation json.Number exponent bounds.
		numSch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "number",
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, badNum := range []json.Number{"1e99999999", "1e-500000"} {
			if _, err := numSch.Validate(badNum); err == nil {
				t.Fatalf("expected huge exponent json.Number %q to be rejected", badNum)
			}
		}
		if res, err := numSch.Validate(json.Number("42.5")); err != nil || !res.Valid() {
			t.Fatalf("valid json.Number failed: res=%v err=%v", res, err)
		}

		// Nested out-of-range json.Number under const, enum, uniqueItems, or boolean subschemas
		// must return a clean validation error rather than panicking inside gojsonschema.
		constObjSch, err := CompileSchema(map[string]interface{}{
			"$schema": draft07,
			"type":    "object",
			"const":   map[string]interface{}{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := constObjSch.Validate(map[string]interface{}{"x": json.Number("1e309")}); err == nil {
			t.Fatal("expected out-of-range nested json.Number under const to fail cleanly without panic")
		}
		uniqueArrSch, err := CompileSchema(map[string]interface{}{
			"$schema":     draft07,
			"type":        "array",
			"items":       true,
			"uniqueItems": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := uniqueArrSch.Validate([]interface{}{json.Number("1e309")}); err == nil {
			t.Fatal("expected out-of-range json.Number under items:true + uniqueItems to fail cleanly without panic")
		}
		if res, err := uniqueArrSch.Validate([]interface{}{json.Number("10"), json.Number("20")}); err != nil || !res.Valid() {
			t.Fatalf("valid json.Number array under uniqueItems failed: res=%v err=%v", res, err)
		}
	})
}

func TestSchemaPreSimplificationRegexParseCostBudget(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"
	keys := make(map[string]interface{}, 256)
	for i := range 256 {
		keys[fmt.Sprintf("k%03d", i)] = 1
	}
	for name, pat := range map[string]string{
		"collapsed_class": `(?i)[` + strings.Repeat(`\p{Lu}`, 15) + `\P{Lu}B-\x{0841}` + strings.Repeat(`\W\w`, 200) + `]`,
		"zero_repeat":     `(?i)([` + strings.Repeat(`\p{Lu}`, 16) + `B-\x{0841}` + strings.Repeat(`\w`, 200) + `]){0}`,
	} {
		sch, err := CompileSchema(map[string]interface{}{
			"$schema":           draft07,
			"type":              "object",
			"patternProperties": map[string]interface{}{pat: true},
		})
		if err != nil {
			t.Fatalf("%s: unexpected compile error: %v", name, err)
		}
		start := time.Now()
		if _, err := sch.Validate(keys); err == nil {
			t.Fatalf("%s: expected pre-simplification parse cost to cap patternProperties fanout", name)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("%s: validation budget rejection took too long: %s", name, elapsed)
		}
	}

	// Legitimate Unicode patternProperties on normal object still passes.
	okSch, err := CompileSchema(map[string]interface{}{
		"$schema":           draft07,
		"type":              "object",
		"patternProperties": map[string]interface{}{`^[\p{L}\p{N}_-]+$`: map[string]interface{}{"type": "integer"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := okSch.Validate(map[string]interface{}{"alpha_1": 1, "beta-2": 2}); err != nil || !res.Valid() {
		t.Fatalf("legitimate Unicode patternProperties failed: res=%v err=%v", res, err)
	}
}

func TestValidatePreflightDependenciesRefCacheAndEmptyObjectProperties(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"

	// 1. Large dependencies map validated against many empty objects must stay O(len(doc)).
	deps := make(map[string]interface{}, 4500)
	for i := range 4500 {
		deps[fmt.Sprintf("k%04d", i)] = []interface{}{"req"}
	}
	depSch, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "array",
		"items": map[string]interface{}{
			"type":         "object",
			"dependencies": deps,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	emptyObjs := make([]interface{}, 2000)
	for i := range emptyObjs {
		emptyObjs[i] = map[string]interface{}{}
	}
	start := time.Now()
	if res, err := depSch.Validate(emptyObjs); err != nil || !res.Valid() {
		t.Fatalf("empty objects against large dependencies failed: res=%v err=%v", res, err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("large dependencies on empty objects took too long: %s", elapsed)
	}
	// Positive dependency check still rejects missing required dependent key.
	if res, err := depSch.Validate([]interface{}{map[string]interface{}{"k0001": 1}}); err != nil || res.Valid() {
		t.Fatalf("missing dependent property should fail validation: res=%v err=%v", res, err)
	}
	if res, err := depSch.Validate([]interface{}{map[string]interface{}{"k0001": 1, "req": 2}}); err != nil || !res.Valid() {
		t.Fatalf("satisfied dependency should pass validation: res=%v err=%v", res, err)
	}

	// 2. Repeated $ref into a large schema definition must use O(1) compile-time ref cache.
	refSch, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"definitions": map[string]interface{}{
			"heavy": map[string]interface{}{
				"type":        "integer",
				"description": strings.Repeat("x", 500000),
			},
		},
		"type":  "array",
		"items": map[string]interface{}{"$ref": "#/definitions/heavy"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ints := make([]interface{}, 2000)
	for i := range ints {
		ints[i] = i
	}
	start = time.Now()
	if res, err := refSch.Validate(ints); err != nil || !res.Valid() {
		t.Fatalf("cached $ref validation failed: res=%v err=%v", res, err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("cached $ref validation took too long: %s", elapsed)
	}

	// 3. Large properties map against many empty objects must hit step budget instead of O(N*P) in gojsonschema.
	props := make(map[string]interface{}, 9000)
	for i := range 9000 {
		props[fmt.Sprintf("p%04d", i)] = true
	}
	propSch, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "array",
		"items": map[string]interface{}{
			"type":       "object",
			"properties": props,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if _, err := propSch.Validate(emptyObjs); err == nil {
		t.Fatal("expected large properties map over 2000 empty objects to hit validation step budget")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("empty-object properties budget rejection took too long: %s", elapsed)
	}
	if res, err := propSch.Validate(emptyObjs[:5]); err != nil || !res.Valid() {
		t.Fatalf("small array of empty objects against large properties should pass: res=%v err=%v", res, err)
	}
}

func TestCompileSchemaCanonicalRefLiteralExpansionAndUniqueListBudgets(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"

	// 1. Non-canonical local $ref encodings (percent-encoding, unescaped ~, leading-zero/+ array indices) are rejected.
	for name, sch := range map[string]map[string]interface{}{
		"non_canonical_percent": {
			"$schema":     draft07,
			"definitions": map[string]interface{}{"abc": map[string]interface{}{"type": "string"}},
			"$ref":        "#/definitions/%61bc",
		},
		"unescaped_tilde": {
			"$schema":     draft07,
			"definitions": map[string]interface{}{"a~b": map[string]interface{}{"type": "string"}},
			"$ref":        "#/definitions/a~b",
		},
		"leading_zero_index": {
			"$schema": draft07,
			"anyOf":   []interface{}{map[string]interface{}{"type": "string"}},
			"allOf":   []interface{}{map[string]interface{}{"$ref": "#/anyOf/00"}},
		},
		"plus_index": {
			"$schema": draft07,
			"anyOf":   []interface{}{map[string]interface{}{"type": "string"}},
			"allOf":   []interface{}{map[string]interface{}{"$ref": "#/anyOf/+0"}},
		},
	} {
		if _, err := CompileSchema(sch); err == nil {
			t.Fatalf("%s: expected non-canonical $ref to be rejected", name)
		}
	}

	// Canonical RFC 6901 + RFC 3986 pointers (including %20, ~0, ~1) succeed.
	canonSch, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"definitions": map[string]interface{}{
			"a b": map[string]interface{}{"type": "string"},
			"a/b": map[string]interface{}{"type": "string"},
			"a~b": map[string]interface{}{"type": "string"},
		},
		"allOf": []interface{}{
			map[string]interface{}{"$ref": "#/definitions/a%20b"},
			map[string]interface{}{"$ref": "#/definitions/a~1b"},
			map[string]interface{}{"$ref": "#/definitions/a~0b"},
		},
	})
	if err != nil {
		t.Fatalf("canonical $ref schema failed: %v", err)
	}
	if res, err := canonSch.Validate("ok"); err != nil || !res.Valid() {
		t.Fatalf("canonical $ref validation failed: res=%v err=%v", res, err)
	}

	// 2. Canonical ancestor-chain $ref literal amplification > 4 MiB is rejected; bounded expansion reflected in Weight().
	bigConst := strings.Repeat("x", 900<<10)
	nested := map[string]interface{}{"const": bigConst}
	for range 6 {
		nested = map[string]interface{}{"not": nested}
	}
	if _, err := CompileSchema(map[string]interface{}{
		"$schema":     draft07,
		"definitions": map[string]interface{}{"d": nested},
		"allOf": []interface{}{
			map[string]interface{}{"$ref": "#/definitions/d"},
			map[string]interface{}{"$ref": "#/definitions/d/not"},
			map[string]interface{}{"$ref": "#/definitions/d/not/not"},
			map[string]interface{}{"$ref": "#/definitions/d/not/not/not"},
			map[string]interface{}{"$ref": "#/definitions/d/not/not/not/not"},
		},
	}); err == nil {
		t.Fatal("expected expanded literal payload > 4 MiB to be rejected")
	}
	weightedSch, err := CompileSchema(map[string]interface{}{
		"$schema":     draft07,
		"definitions": map[string]interface{}{"d": map[string]interface{}{"const": strings.Repeat("y", 100<<10)}},
		"allOf":       []interface{}{map[string]interface{}{"$ref": "#/definitions/d"}, map[string]interface{}{"$ref": "#/definitions/d"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if weightedSch.Weight() < 200<<10 {
		t.Fatalf("expected Schema.Weight() to include expanded literals, got %d", weightedSch.Weight())
	}

	// 3. Quadratic enum / required cardinality & work caps.
	tooMany := make([]interface{}, maxSchemaUniqueListItems+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("k%04d", i)
	}
	if _, err := CompileSchema(map[string]interface{}{"$schema": draft07, "required": tooMany}); err == nil {
		t.Fatal("expected oversized required list to be rejected")
	}
	if _, err := CompileSchema(map[string]interface{}{"$schema": draft07, "enum": tooMany}); err == nil {
		t.Fatal("expected oversized enum list to be rejected")
	}
	heavyEnum := make([]interface{}, 500)
	longPref := strings.Repeat("p", 100)
	for i := range heavyEnum {
		heavyEnum[i] = fmt.Sprintf("%s%04d", longPref, i)
	}
	if _, err := CompileSchema(map[string]interface{}{"$schema": draft07, "enum": heavyEnum}); err == nil {
		t.Fatal("expected high quadratic work enum to be rejected")
	}

	// 4. Properties key-byte comparison budget blocks O(K*P*L) memequal scan blowups.
	longKeyPref := strings.Repeat("k", 9995)
	bigProps := make(map[string]interface{}, 50)
	docNonMatch := make(map[string]interface{}, 50)
	for i := range 50 {
		bigProps[fmt.Sprintf("%sp%04d", longKeyPref, i)] = true
		docNonMatch[fmt.Sprintf("%sx%04d", longKeyPref, i)] = 1
	}
	keySch, err := CompileSchema(map[string]interface{}{
		"$schema":    draft07,
		"type":       "object",
		"properties": bigProps,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keySch.Validate(docNonMatch); err == nil {
		t.Fatal("expected 50x50x10KB non-matching properties key comparison to hit validation work budget")
	}
}

func TestUnreferencedDefinitionsFanoutAndPropertiesFreeObjectValidateBudget(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"

	// 1. Over-limit character-class escapes in a single regex fail fast before syntax.Parse.
	heavyPat := `(?i)[\p{Any}` + strings.Repeat(`\W`, 600) + `]`
	if _, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "string",
		"pattern": heavyPat,
	}); err == nil {
		t.Fatal("expected >512 character-class escapes regex to be rejected")
	}

	// 2. Unreferenced definitions.fanout with many $refs to enum/regex finishes fast without re-parsing/re-marshaling.
	bigEnum := []interface{}{strings.Repeat("a", 200<<10), strings.Repeat("b", 200<<10)}
	fanoutRefs := make([]interface{}, 500)
	for i := range fanoutRefs {
		fanoutRefs[i] = map[string]interface{}{"$ref": "#/definitions/big"}
	}
	start := time.Now()
	if _, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"definitions": map[string]interface{}{
			"big": map[string]interface{}{
				"pattern": `(?i)[` + strings.Repeat(`\p{Lu}`, 10) + `]`,
				"enum":    bigEnum,
			},
			"fanout": map[string]interface{}{"allOf": fanoutRefs},
		},
	}); err != nil {
		t.Fatalf("unreferenced definitions fanout unexpectedly failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("unreferenced definitions fanout took too long: %s", elapsed)
	}

	// 3. Properties-free allOf of many {} subschemas charges len(doc) and docKeyBytes.
	emptySubs := make([]interface{}, 500)
	for i := range emptySubs {
		emptySubs[i] = map[string]interface{}{}
	}
	propFreeSch, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"allOf":   emptySubs,
	})
	if err != nil {
		t.Fatal(err)
	}
	manyKeys := make(map[string]interface{}, 500)
	for i := range 500 {
		manyKeys[fmt.Sprintf("k%04d", i)] = 1
	}
	if _, err := propFreeSch.Validate(manyKeys); err == nil {
		t.Fatal("expected 500 properties-free allOf subschemas x 500 keys to hit validation budget")
	}

	// Positive: small legitimate properties-free allOf validates cleanly.
	smallSch, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"allOf":   []interface{}{map[string]interface{}{}, map[string]interface{}{"type": "object"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := smallSch.Validate(map[string]interface{}{"a": 1, "b": 2}); err != nil || !res.Valid() {
		t.Fatalf("legitimate properties-free allOf failed: res=%v err=%v", res, err)
	}
}

func TestNumericAndAssertionErrorFanoutBounded(t *testing.T) {
	// Negative: allOf of 9 subschemas each with 5 numeric assertions over 9,900 numbers
	// would emit ~445,500 ResultErrors (~250-300 MiB) without assertionCount fanout charging.
	numSub := map[string]interface{}{
		"minimum":          5,
		"maximum":          1,
		"exclusiveMinimum": 5,
		"exclusiveMaximum": 1,
		"multipleOf":       7,
	}
	allOf := make([]interface{}, 9)
	for i := range allOf {
		allOf[i] = numSub
	}
	sch, err := CompileSchema(map[string]interface{}{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type":    "array",
		"items":   map[string]interface{}{"allOf": allOf},
	})
	if err != nil {
		t.Fatal(err)
	}
	nums := make([]interface{}, 9900)
	for i := range nums {
		nums[i] = 2
	}
	if _, err := sch.Validate(nums); err == nil {
		t.Fatal("expected numeric assertion error fanout over 9,900 elements to exceed validation budget")
	}

	// Positive: legitimate multi-assertion schema on reasonable array validates cleanly.
	smallNums := []interface{}{2, 2, 2}
	res, err := sch.Validate(smallNums)
	if err != nil {
		t.Fatalf("small multi-assertion array unexpectedly exceeded budget: %v", err)
	}
	if res.Valid() {
		t.Fatal("expected small failing numbers to report invalid result")
	}
}

func TestStaticBoolIfSkipsUnreachableBranchRegexBudget(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"
	// Build a heavy-enough pattern (~360 compiled insts, < 600 cap) so running it against a 30 KiB string
	// exceeds maxValidatePatternWork (8 MiB) when reachable, while remaining well within compile caps.
	heavyPat := "^" + strings.Repeat("(?:ab|cd)", 60) + "$"
	heavySub := map[string]interface{}{"type": "string", "pattern": heavyPat}
	longStr := strings.Repeat("ab", 15000)

	// 1. if: false skips unreachable then branch.
	schIfFalse, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"if":      false,
		"then":    heavySub,
		"else":    map[string]interface{}{"type": "string"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := schIfFalse.Validate(longStr); err != nil || !res.Valid() {
		t.Fatalf("if:false should skip unreachable then regex budget, got res=%v err=%v", res, err)
	}

	// 2. if: true skips unreachable else branch.
	schIfTrue, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"if":      true,
		"then":    map[string]interface{}{"type": "string"},
		"else":    heavySub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := schIfTrue.Validate(longStr); err != nil || !res.Valid() {
		t.Fatalf("if:true should skip unreachable else regex budget, got res=%v err=%v", res, err)
	}

	// 3. Missing if skips both then and else.
	schNoIf, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "string",
		"then":    heavySub,
		"else":    heavySub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := schNoIf.Validate(longStr); err != nil || !res.Valid() {
		t.Fatalf("missing if should skip then/else regex budget, got res=%v err=%v", res, err)
	}

	// 4. Reachable branches (if: true -> then; if: false -> else) MUST still enforce the regex budget.
	schReachableThen, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"if":      true,
		"then":    heavySub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := schReachableThen.Validate(longStr); err == nil {
		t.Fatal("expected reachable if:true -> then heavy regex to exceed validation pattern budget")
	}

	schReachableElse, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"if":      false,
		"else":    heavySub,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := schReachableElse.Validate(longStr); err == nil {
		t.Fatal("expected reachable if:false -> else heavy regex to exceed validation pattern budget")
	}
}

func TestSchemaCumulativeRegexParseCostCap(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"
	singlePat := "[" + strings.Repeat(`\p{L}`, 16) + "]00"
	if _, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "string",
		"pattern": singlePat,
	}); err != nil {
		t.Fatalf("single bounded Unicode-class pattern should compile cleanly: %v", err)
	}
	// Each pattern collapses to one character class (~1,350 runes, <10 insts, parseCost ~16,400 <= 65,536),
	// while 20 distinct copies (~328,000 parseCost) exceed MaxSchemaRegexTotalParseCost (262,144).
	props := make(map[string]interface{}, 20)
	for i := range 20 {
		props[fmt.Sprintf("f%03d", i)] = map[string]interface{}{
			"type":    "string",
			"pattern": "[" + strings.Repeat(`\p{L}`, 16) + fmt.Sprintf("]%02d", i),
		}
	}
	start := time.Now()
	_, err := CompileSchema(map[string]interface{}{
		"$schema":    draft07,
		"type":       "object",
		"properties": props,
	})
	if !errors.Is(err, misc.ErrRegexLimit) || !strings.Contains(err.Error(), "parse cost") {
		t.Fatalf("expected misc.ErrRegexLimit cumulative parse-cost rejection, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cumulative regex parse-cost check took %v, expected < 2s", elapsed)
	}

	// Legitimate multi-field schema with standard DNS, version, and digest patterns still succeeds.
	okProps := map[string]interface{}{
		"host":    map[string]interface{}{"type": "string", "pattern": `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`},
		"version": map[string]interface{}{"type": "string", "pattern": `^[0-9]+\.[0-9]+\.[0-9]+$`},
		"digest":  map[string]interface{}{"type": "string", "pattern": `^sha256:[0-9a-f]{64}$`},
	}
	if _, err := CompileSchema(map[string]interface{}{
		"$schema":    draft07,
		"type":       "object",
		"properties": okProps,
	}); err != nil {
		t.Fatalf("legitimate multi-regex schema rejected: %v", err)
	}
}

func TestAncestorDefaultsOnMarkersAndRawJSONNumberBounds(t *testing.T) {
	const draft07 = "http://json-schema.org/draft-07/schema#"

	// 1. Ancestor default populating x-kubocd-claim is rejected everywhere.
	claimViaParentDefault := map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"default": map[string]interface{}{"db": "prod-pg"},
		"properties": map[string]interface{}{
			"db": map[string]interface{}{
				"type":      "string",
				MarkerClaim: map[string]interface{}{"contract": "postgres"},
			},
		},
	}
	if _, err := CompileSchema(claimViaParentDefault); err == nil || !strings.Contains(err.Error(), "cannot have a default") {
		t.Fatalf("CompileSchema accepted or misreported ancestor default populating x-kubocd-claim: %v", err)
	}
	if _, err := CollectClaimDecls(claimViaParentDefault, false); err == nil || !strings.Contains(err.Error(), "cannot have a default") {
		t.Fatalf("CollectClaimDecls accepted or misreported ancestor default populating x-kubocd-claim: %v", err)
	}

	// 2. Ancestor default populating x-kubocd-connection-ref or array items is rejected.
	connViaParentDefault := map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"default": map[string]interface{}{"db": "prod-pg"},
		"properties": map[string]interface{}{
			"db": map[string]interface{}{
				"type":              "string",
				MarkerConnectionRef: map[string]interface{}{"contract": "postgres"},
			},
		},
	}
	if _, err := CompileSchema(connViaParentDefault); err == nil || !strings.Contains(err.Error(), "ancestor default") {
		t.Fatalf("CompileSchema accepted or misreported ancestor default populating x-kubocd-connection-ref: %v", err)
	}
	if _, err := CollectConnectionDecls(connViaParentDefault, false); err == nil || !strings.Contains(err.Error(), "ancestor default") {
		t.Fatalf("CollectConnectionDecls accepted or misreported ancestor default populating x-kubocd-connection-ref: %v", err)
	}

	arrayItemsConnDefault := map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"properties": map[string]interface{}{
			"dbs": map[string]interface{}{
				"type":    "array",
				"default": []interface{}{"prod-pg"},
				"items": map[string]interface{}{
					"type":              "string",
					MarkerConnectionRef: map[string]interface{}{"contract": "postgres"},
				},
			},
		},
	}
	if _, err := CompileSchema(arrayItemsConnDefault); err == nil || !strings.Contains(err.Error(), "ancestor default") {
		t.Fatalf("CompileSchema accepted non-empty array default on x-kubocd-connection-ref items: %v", err)
	}

	shadowedLeafConnDefault := map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"default": map[string]interface{}{"listenPort": 5432},
		"properties": map[string]interface{}{
			"listenPort": map[string]interface{}{"type": "integer"},
			"db": map[string]interface{}{
				"type":              "string",
				"default":           "{{ .Context.defaultPg }}",
				MarkerConnectionRef: map[string]interface{}{"contract": "postgres"},
			},
		},
	}
	if _, err := CompileSchema(shadowedLeafConnDefault); err == nil || !strings.Contains(err.Error(), "shadow") {
		t.Fatalf("CompileSchema accepted ancestor default shadowing a leaf connectionRef default: %v", err)
	}

	// 3. Positive cases: ancestor default populating only non-marker siblings and empty [] array default pass.
	validSiblingAndEmptyArray := map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"default": map[string]interface{}{"listenPort": 5432},
		"properties": map[string]interface{}{
			"listenPort": map[string]interface{}{"type": "integer"},
			"dbClaim": map[string]interface{}{
				"type":      "string",
				MarkerClaim: map[string]interface{}{"contract": "postgres"},
			},
			"extraConns": map[string]interface{}{
				"type":    "array",
				"default": []interface{}{},
				"items": map[string]interface{}{
					"type":              "string",
					MarkerConnectionRef: map[string]interface{}{"contract": "postgres"},
				},
			},
		},
	}
	if _, err := CompileSchema(validSiblingAndEmptyArray); err != nil {
		t.Fatalf("legitimate sibling default and empty array default rejected: %v", err)
	}

	// 4. Raw json.Number exponent bounds enforced in checkRawGoShape.
	if _, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "number",
		"minimum": json.Number("1e-500000"),
	}); err == nil {
		t.Fatal("expected unbounded json.Number exponent to be rejected")
	}
	if _, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "number",
		"minimum": json.Number("3.14"),
	}); err != nil {
		t.Fatalf("valid json.Number rejected: %v", err)
	}

	// 5. Shadowed intermediate defaults ({}, null, []) cannot erase an outer ancestor default
	// targeting x-kubocd-claim or x-kubocd-connection-ref, nor can an inner default under an
	// unrelated outer default inject into a descendant marker when the user passes parent={}.
	for name, shadowed := range map[string]map[string]interface{}{
		"nested empty default shadowing outer connectionRef": {
			"$schema": draft07,
			"type":    "object",
			"default": map[string]interface{}{"nested": map[string]interface{}{"db": "other-ns/secret-conn"}},
			"properties": map[string]interface{}{
				"nested": map[string]interface{}{
					"type":    "object",
					"default": map[string]interface{}{},
					"properties": map[string]interface{}{
						"db": map[string]interface{}{
							"type":              "string",
							MarkerConnectionRef: map[string]interface{}{"contract": "postgres"},
						},
					},
				},
			},
		},
		"nested null default shadowing outer claim": {
			"$schema": draft07,
			"type":    "object",
			"default": map[string]interface{}{"nested": map[string]interface{}{"db": map[string]interface{}{"connection": "prod"}}},
			"properties": map[string]interface{}{
				"nested": map[string]interface{}{
					"type":    "object",
					"default": nil,
					"properties": map[string]interface{}{
						"db": map[string]interface{}{
							"type":      "string",
							MarkerClaim: map[string]interface{}{"contract": "postgres"},
						},
					},
				},
			},
		},
		"nested empty array default shadowing outer array connectionRef": {
			"$schema": draft07,
			"type":    "object",
			"default": map[string]interface{}{"dbs": []interface{}{"prod-secret"}},
			"properties": map[string]interface{}{
				"dbs": map[string]interface{}{
					"type":    "array",
					"default": []interface{}{},
					"items": map[string]interface{}{
						"type":              "string",
						MarkerConnectionRef: map[string]interface{}{"contract": "postgres"},
					},
				},
			},
		},
		"inner default under outer unrelated sibling default": {
			"$schema": draft07,
			"type":    "object",
			"default": map[string]interface{}{"nested": map[string]interface{}{"other": 1}},
			"properties": map[string]interface{}{
				"nested": map[string]interface{}{
					"type":    "object",
					"default": map[string]interface{}{"db": "prod-secret"},
					"properties": map[string]interface{}{
						"other": map[string]interface{}{"type": "integer"},
						"db": map[string]interface{}{
							"type":              "string",
							MarkerConnectionRef: map[string]interface{}{"contract": "postgres"},
						},
					},
				},
			},
		},
	} {
		if _, err := CompileSchema(shadowed); err == nil {
			t.Fatalf("%s: expected CompileSchema rejection", name)
		}
	}

	// 6. Marker-free schema with a large default array (400 items x 30 properties) stays linear
	// without multiplying MaxSchemaNodes.
	itemProps := make(map[string]interface{}, 30)
	for i := range 30 {
		itemProps[fmt.Sprintf("field_%02d", i)] = map[string]interface{}{"type": "string"}
	}
	bigDef := make([]interface{}, 400)
	for i := range bigDef {
		bigDef[i] = map[string]interface{}{"field_00": "v"}
	}
	if _, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"properties": map[string]interface{}{
			"rules": map[string]interface{}{
				"type":    "array",
				"default": bigDef,
				"items":   map[string]interface{}{"type": "object", "properties": itemProps},
			},
		},
	}); err != nil {
		t.Fatalf("valid marker-free large default array schema rejected: %v", err)
	}

	// 7. Distinct $ref pointers into successive ancestors of an unreferenced definitions chain
	// (#/definitions/c, #/definitions/c/not, ...) cannot bypass cumulative regex or literal budgets.
	leaf := map[string]interface{}{
		"const": strings.Repeat("L", 160<<10),
	}
	chain := leaf
	refs := make([]interface{}, 0, 30)
	ptr := "#/definitions/c"
	for range 30 {
		refs = append(refs, map[string]interface{}{"$ref": ptr})
		ptr += "/not"
		chain = map[string]interface{}{"not": chain}
	}
	if _, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"definitions": map[string]interface{}{
			"c":    chain,
			"bomb": map[string]interface{}{"allOf": refs},
		},
	}); err == nil {
		t.Fatal("expected distinct-pointer definitions chain literal amplification to be rejected")
	}

	// 8. Multiple $ref usages to a single shared large enum definition (e.g. 900 instance types)
	// succeed without per-usage uniqueness overcharging, while multiple unreferenced definitions
	// exceeding cumulative maxSchemaUniqueListWork fail closed.
	sharedEnum := make([]interface{}, 900)
	for i := range sharedEnum {
		sharedEnum[i] = fmt.Sprintf("inst-%07d", i)
	}
	sharedSch, err := CompileSchema(map[string]interface{}{
		"$schema": draft07,
		"type":    "object",
		"definitions": map[string]interface{}{
			"instanceType": map[string]interface{}{"type": "string", "enum": sharedEnum},
		},
		"properties": map[string]interface{}{
			"masterType":  map[string]interface{}{"$ref": "#/definitions/instanceType"},
			"workerType":  map[string]interface{}{"$ref": "#/definitions/instanceType"},
			"bastionType": map[string]interface{}{"$ref": "#/definitions/instanceType"},
		},
	})
	if err != nil {
		t.Fatalf("shared large enum definition referenced across multiple properties failed: %v", err)
	}
	if res, verr := sharedSch.Validate(map[string]interface{}{"masterType": "inst-0000042"}); verr != nil || !res.Valid() {
		t.Fatalf("shared large enum validation failed: res=%v err=%v", res, verr)
	}

	heavyReq := make([]interface{}, 200)
	prefix := strings.Repeat("p", 395)
	for i := range heavyReq {
		heavyReq[i] = fmt.Sprintf("%s%05d", prefix, i)
	}
	unrefDefs := make(map[string]interface{}, 3)
	for i := range 3 {
		unrefDefs[fmt.Sprintf("d%d", i)] = map[string]interface{}{
			"type":     "object",
			"required": heavyReq,
		}
	}
	if _, err := CompileSchema(map[string]interface{}{
		"$schema":     draft07,
		"type":        "object",
		"definitions": unrefDefs,
	}); err == nil {
		t.Fatal("expected unreferenced definitions exceeding cumulative uniqueness budget to be rejected")
	}
}
