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

package kuboschema

import (
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// schemaOf decodes a schema written in YAML.
func schemaOf(t *testing.T, text string) KuboSchema {
	t.Helper()
	schema := KuboSchema{}
	if err := yaml.Unmarshal([]byte(text), &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestAnArrayKeepsItsDefault(t *testing.T) {
	schema := schemaOf(t, `
$schema: http://json-schema.org/schema#
type: object
properties:
  tags:
    type: array
    items:
      type: string
    default: [a, b]
  names:
    type: array
    items:
      type: string
  nested:
    type: object
    properties:
      list:
        type: array
        items:
          type: string
        default: [x]
  replicas:
    type: integer
    default: 2
`)
	got, err := Defaulter(schema)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{
		"tags":     []interface{}{"a", "b"},
		"names":    []interface{}{},
		"nested":   map[string]interface{}{"list": []interface{}{"x"}},
		"replicas": float64(2),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got the defaults %v, want %v", got, want)
	}
}

func TestAnObjectKeepsItsDefault(t *testing.T) {
	schema := schemaOf(t, `
$schema: http://json-schema.org/schema#
type: object
properties:
  access:
    type: object
    default:
      users: [platform_admin]
    properties:
      users:
        type: array
        items:
          type: string
      admins:
        type: array
        items:
          type: string
  sizing:
    type: object
    properties:
      cpu:
        type: number
        default: 0.5
      tags:
        type: array
        items:
          type: string
`)
	got, err := Defaulter(schema)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{
		"access": map[string]interface{}{"users": []interface{}{"platform_admin"}},
		"sizing": map[string]interface{}{"cpu": 0.5, "tags": []interface{}{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got the defaults %v, want %v", got, want)
	}
}

func TestTheKuboCDFormatRefusesTheDefaultOfAnArray(t *testing.T) {
	schema := schemaOf(t, `
properties:
  tags:
    type: array
    items:
      type: string
    default: [a]
`)
	_, err := Kubo2openAPI(schema, false)
	if err == nil || !strings.Contains(err.Error(), "unknown property 'default'") {
		t.Fatalf("got error %v, want the default of an array refused", err)
	}
}

func TestTheErrorOfTheDefaulterNamesThePathOfItsProperty(t *testing.T) {
	cases := map[string]struct {
		schema string
		want   string
	}{
		"top level": {`
$schema: http://json-schema.org/schema#
properties:
  a: {type: string}
  b:
    properties:
      c: not a map
  d: {type: integer}
`, "node 'b': properties is not a map"},
		"nested": {`
$schema: http://json-schema.org/schema#
properties:
  outer:
    properties:
      a: {type: string}
      b:
        properties:
          c: not a map
      d: {type: integer}
`, "node 'outer.b': properties is not a map"},
	}
	for name, c := range cases {
		schema := schemaOf(t, c.schema)
		// Go ranges over the properties in a random order, which the path must not depend on
		for range 100 {
			if _, err := Defaulter(schema); err == nil || err.Error() != c.want {
				t.Fatalf("%s: got the error %v, want %q", name, err, c.want)
			}
		}
	}
}

func TestDefaulterSkipsDraft07BooleanSubschemas(t *testing.T) {
	schema := schemaOf(t, `
$schema: http://json-schema.org/draft-07/schema#
type: object
properties:
  allowed: true
  forbidden: false
  port:
    type: integer
    default: 8080
`)
	got, err := Defaulter(schema)
	if err != nil {
		t.Fatalf("Defaulter failed on boolean property subschemas: %v", err)
	}
	want := map[string]interface{}{"port": float64(8080)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Defaulter = %#v, want %#v", got, want)
	}
}
