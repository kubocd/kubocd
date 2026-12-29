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
	"fmt"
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
