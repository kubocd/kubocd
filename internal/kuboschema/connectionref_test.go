//nolint:goconst // test inputs read better inline
package kuboschema

import (
	"reflect"
	"strings"
	"testing"
)

func TestDesugarConnectionRefScalar(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"metadataDb": map[string]interface{}{
				"type":     TypeConnectionRef,
				"contract": "database-server",
				"required": true,
			},
		},
	}
	openAPI, err := Kubo2openAPI(schema, false)
	if err != nil {
		t.Fatalf("Kubo2openAPI failed: %v", err)
	}
	props := openAPI["properties"].(map[string]interface{})
	node := props["metadataDb"].(map[string]interface{})
	if node["type"] != "string" {
		t.Errorf("de-sugared type should be string, got %v", node["type"])
	}
	marker, ok := node[MarkerConnectionRef].(map[string]interface{})
	if !ok || marker["contract"] != "database-server" {
		t.Errorf("marker missing or wrong: %v", node)
	}
	decls, err := CollectConnectionDecls(openAPI, false)
	if err != nil {
		t.Fatalf("collect failed: %v", err)
	}
	if len(decls) != 1 || decls[0].Contract != "database-server" || !decls[0].Required {
		t.Errorf("unexpected decl: %+v", decls)
	}
}

func TestDesugarConnectionRefLiteralDefaultRejected(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"db": map[string]interface{}{
				"type":     TypeConnectionRef,
				"contract": "database-server",
				"default":  "my-hardcoded-connection",
			},
		},
	}
	if _, err := Kubo2openAPI(schema, false); err == nil ||
		!strings.Contains(err.Error(), "template string") {
		t.Fatalf("expected a literal default rejection, got %v", err)
	}
}

func TestDesugarConnectionRefInArray(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"datasources": map[string]interface{}{
				"items": map[string]interface{}{
					"properties": map[string]interface{}{
						"trino":   map[string]interface{}{"type": TypeConnectionRef, "contract": "trino", "required": true},
						"catalog": map[string]interface{}{"type": "string", "default": "hive"},
					},
				},
			},
		},
	}
	openAPI, err := Kubo2openAPI(schema, false)
	if err != nil {
		t.Fatalf("Kubo2openAPI failed: %v", err)
	}
	decls, err := CollectConnectionDecls(openAPI, false)
	if err != nil {
		t.Fatalf("collect failed: %v", err)
	}
	if len(decls) != 1 {
		t.Fatalf("expected 1 decl, got %+v", decls)
	}
	want := []string{"datasources", "[]", "trino"}
	if len(decls[0].Path) != 3 || decls[0].Path[0] != want[0] || decls[0].Path[1] != want[1] || decls[0].Path[2] != want[2] {
		t.Errorf("unexpected path: %v", decls[0].Path)
	}
	if !decls[0].Required {
		t.Errorf("item-level required should be carried")
	}
}

func TestDesugarConnectionRefKind(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"metadataDb": map[string]interface{}{
				"type":     TypeConnectionRef,
				"contract": "database-server",
				"kind":     "Connection",
				"required": true,
			},
		},
	}
	openAPI, err := Kubo2openAPI(schema, false)
	if err != nil {
		t.Fatalf("Kubo2openAPI failed: %v", err)
	}
	node := openAPI["properties"].(map[string]interface{})["metadataDb"].(map[string]interface{})
	if _, leaked := node["kind"]; leaked {
		t.Errorf("'kind' must be removed from the de-sugared node: %v", node)
	}
	marker := node[MarkerConnectionRef].(map[string]interface{})
	if marker["kind"] != "Connection" {
		t.Errorf("marker should carry kind Connection, got %v", marker)
	}
	decls, err := CollectConnectionDecls(openAPI, false)
	if err != nil {
		t.Fatalf("collect failed: %v", err)
	}
	if len(decls) != 1 || decls[0].KindFilter != "Connection" {
		t.Errorf("unexpected decl for kind Connection: %+v", decls)
	}
}

func TestDesugarConnectionRefWithoutKind(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"metadataDb": map[string]interface{}{
				"type":     TypeConnectionRef,
				"contract": "database-server",
			},
		},
	}
	openAPI, err := Kubo2openAPI(schema, false)
	if err != nil {
		t.Fatalf("Kubo2openAPI failed: %v", err)
	}
	marker := openAPI["properties"].(map[string]interface{})["metadataDb"].(map[string]interface{})[MarkerConnectionRef].(map[string]interface{})
	if _, ok := marker["kind"]; ok {
		t.Errorf("no 'kind' declared: the marker must not carry one, got %v", marker)
	}
	decls, err := CollectConnectionDecls(openAPI, false)
	if err != nil {
		t.Fatalf("collect failed: %v", err)
	}
	if len(decls) != 1 || decls[0].KindFilter != "" {
		t.Errorf("KindFilter should stay empty: %+v", decls)
	}
}

func TestDesugarConnectionRefInvalidKindRejected(t *testing.T) {
	for _, badKind := range []string{"Cnx", "ClusterConnection"} {
		schema := KuboSchema{
			"properties": map[string]interface{}{
				"db": map[string]interface{}{
					"type":     TypeConnectionRef,
					"contract": "database-server",
					"kind":     badKind,
				},
			},
		}
		if _, err := Kubo2openAPI(schema, false); err == nil ||
			!strings.Contains(err.Error(), "'kind' must be 'Connection'") {
			t.Fatalf("kind=%s: expected an invalid kind rejection, got %v", badKind, err)
		}
	}
}

func TestDesugarConnectionRefKindInContext(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"platform": map[string]interface{}{
				"properties": map[string]interface{}{
					"oidc": map[string]interface{}{
						"type":     TypeConnectionRef,
						"contract": "oidc",
						"kind":     "Connection",
						"required": true,
					},
				},
			},
		},
	}
	openAPI, err := Kubo2openAPI(schema, true)
	if err != nil {
		t.Fatalf("Kubo2openAPI failed: %v", err)
	}
	decls, err := CollectConnectionDecls(openAPI, true)
	if err != nil {
		t.Fatalf("collect failed: %v", err)
	}
	if len(decls) != 1 || decls[0].KindFilter != "Connection" || !decls[0].Required {
		t.Fatalf("unexpected context decl: %+v", decls)
	}
	if len(decls[0].Path) != 2 || decls[0].Path[0] != "platform" || decls[0].Path[1] != "oidc" {
		t.Errorf("unexpected path: %v", decls[0].Path)
	}
}

func TestRefDefaultRejectedInContext(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"oidc": map[string]interface{}{
				"type":     TypeConnectionRef,
				"contract": "oidc",
				"default":  "{{ .Context.platform.defaults.oidc }}",
			},
		},
	}
	openAPI, err := Kubo2openAPI(schema, true)
	if err != nil {
		t.Fatalf("Kubo2openAPI failed: %v", err)
	}
	if _, err := CollectConnectionDecls(openAPI, true); err == nil ||
		!strings.Contains(err.Error(), "cannot have a default") {
		t.Fatalf("expected a context default rejection, got %v", err)
	}
}

func TestRefDefaultRejectedInArrayItems(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"list": map[string]interface{}{
				"items": map[string]interface{}{
					"properties": map[string]interface{}{
						"db": map[string]interface{}{
							"type": TypeConnectionRef, "contract": "database-server",
							"default": "{{ .Context.defaults.db }}",
						},
					},
				},
			},
		},
	}
	openAPI, err := Kubo2openAPI(schema, false)
	if err != nil {
		t.Fatalf("Kubo2openAPI failed: %v", err)
	}
	if _, err := CollectConnectionDecls(openAPI, false); err == nil ||
		!strings.Contains(err.Error(), "array items cannot have a default") {
		t.Fatalf("expected an array-default rejection, got %v", err)
	}
}

func TestAllDigitPropertyNameRejected(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"ports": map[string]interface{}{
				"properties": map[string]interface{}{
					"8080": map[string]interface{}{"type": TypeConnectionRef, "contract": "trino"},
				},
			},
		},
	}
	openAPI, err := Kubo2openAPI(schema, false)
	if err != nil {
		t.Fatalf("Kubo2openAPI failed: %v", err)
	}
	if _, err := CollectConnectionDecls(openAPI, false); err == nil ||
		!strings.Contains(err.Error(), "all-digit") {
		t.Fatalf("expected an all-digit rejection, got %v", err)
	}
}

func TestOpenAPIConnectionRefParity(t *testing.T) {
	const draft = "http://json-schema.org/schema#"
	rejected := map[string]struct {
		schema KuboSchema
		want   string
	}{
		"literal string default": {
			schema: KuboSchema{
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						"default":           "hardcoded-pg",
						MarkerConnectionRef: map[string]interface{}{"contract": "database-server"},
					},
				},
			},
			want: "template string",
		},
		"non-string default": {
			schema: KuboSchema{
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						"default":           123,
						MarkerConnectionRef: map[string]interface{}{"contract": "database-server"},
					},
				},
			},
			want: "template string",
		},
		"invalid kind": {
			schema: KuboSchema{
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						MarkerConnectionRef: map[string]interface{}{"contract": "database-server", "kind": "ClusterConnection"},
					},
				},
			},
			want: "'kind' must be 'Connection'",
		},
		"missing contract": {
			schema: KuboSchema{
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						MarkerConnectionRef: map[string]interface{}{},
					},
				},
			},
			want: "'contract' is required",
		},
		"non-object marker": {
			schema: KuboSchema{
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						MarkerConnectionRef: "database-server",
					},
				},
			},
			want: "must be an object",
		},
		"dual connectionRef and claim markers": {
			schema: KuboSchema{
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						MarkerConnectionRef: map[string]interface{}{"contract": "database-server"},
						MarkerClaim:         map[string]interface{}{"contract": "database-server"},
					},
				},
			},
			want: "both",
		},
	}

	for name, c := range rejected {
		t.Run(name, func(t *testing.T) {
			if _, err := Kubo2openAPI(c.schema, false); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Kubo2openAPI: got %v, want error containing %q", err, c.want)
			}
			if _, err := CollectConnectionDecls(c.schema, false); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("CollectConnectionDecls: got %v, want error containing %q", err, c.want)
			}
		})
	}

	t.Run("template default accepted in OpenAPI parameters and rejected in context or array", func(t *testing.T) {
		validOpenAPI := KuboSchema{
			"$schema": draft,
			"type":    "object",
			"properties": map[string]interface{}{
				"db": map[string]interface{}{
					"type":              "string",
					"default":           "{{ .Context.defaults.db }}",
					MarkerConnectionRef: map[string]interface{}{"contract": "database-server"},
				},
			},
		}
		openAPI, err := Kubo2openAPI(validOpenAPI, false)
		if err != nil {
			t.Fatalf("Kubo2openAPI rejected valid template default: %v", err)
		}
		decls, err := CollectConnectionDecls(openAPI, false)
		if err != nil || len(decls) != 1 || decls[0].Default != "{{ .Context.defaults.db }}" {
			t.Fatalf("unexpected decls: %+v (%v)", decls, err)
		}
		if _, err := CollectConnectionDecls(openAPI, true); err == nil || !strings.Contains(err.Error(), "cannot have a default") {
			t.Fatalf("expected context default rejection, got %v", err)
		}
	})
}

func TestInvalidRefPathSegmentsRejectedInBothModes(t *testing.T) {
	const draft = "http://json-schema.org/schema#"
	badKeys := []string{"[]", "0", "8080", "+0", "-1", ""}

	for _, badKey := range badKeys {
		t.Run("simplified/leaf/"+badKey, func(t *testing.T) {
			schema := KuboSchema{
				"properties": map[string]interface{}{
					"nested": map[string]interface{}{
						"properties": map[string]interface{}{
							badKey: map[string]interface{}{"type": TypeConnectionRef, "contract": "db"},
						},
					},
				},
			}
			openAPI, err := Kubo2openAPI(schema, false)
			if err != nil {
				t.Fatalf("Kubo2openAPI failed: %v", err)
			}
			if _, err := CollectConnectionDecls(openAPI, false); err == nil {
				t.Fatalf("expected CollectConnectionDecls to reject property %q", badKey)
			}
		})

		t.Run("openapi/parent/"+badKey, func(t *testing.T) {
			schema := KuboSchema{
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					badKey: map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"db": map[string]interface{}{
								"type":              "string",
								MarkerConnectionRef: map[string]interface{}{"contract": "db"},
							},
						},
					},
				},
			}
			openAPI, err := Kubo2openAPI(schema, false)
			if err != nil {
				t.Fatalf("Kubo2openAPI failed: %v", err)
			}
			if _, err := CollectConnectionDecls(openAPI, false); err == nil {
				t.Fatalf("expected CollectConnectionDecls to reject parent property %q", badKey)
			}
		})
	}

	t.Run("non-ref properties with numeric or bracket names remain allowed", func(t *testing.T) {
		schema := KuboSchema{
			"properties": map[string]interface{}{
				"8080": map[string]interface{}{"type": "string"},
				"+0":   map[string]interface{}{"type": "string"},
				"-1":   map[string]interface{}{"type": "string"},
				"[]":   map[string]interface{}{"type": "string"},
				"db":   map[string]interface{}{"type": TypeConnectionRef, "contract": "db"},
			},
		}
		openAPI, err := Kubo2openAPI(schema, false)
		if err != nil {
			t.Fatalf("Kubo2openAPI failed: %v", err)
		}
		decls, err := CollectConnectionDecls(openAPI, false)
		if err != nil || len(decls) != 1 || !reflect.DeepEqual(decls[0].Path, []string{"db"}) {
			t.Fatalf("unexpected decls: %+v (%v)", decls, err)
		}
	})
}

func TestCollectConnectionDeclsDeterministicOrder(t *testing.T) {
	schema := KuboSchema{
		"properties": map[string]interface{}{
			"zeta":  map[string]interface{}{"type": TypeConnectionRef, "contract": "c", "required": true},
			"alpha": map[string]interface{}{"type": TypeConnectionRef, "contract": "c", "required": true},
			"mid":   map[string]interface{}{"type": TypeConnectionRef, "contract": "c", "required": true},
			"beta":  map[string]interface{}{"type": TypeConnectionRef, "contract": "c", "required": true},
		},
	}
	wantOrder := [][]string{{"alpha"}, {"beta"}, {"mid"}, {"zeta"}}
	wantReq := []interface{}{"alpha", "beta", "mid", "zeta"}
	for range 50 {
		openAPI, err := Kubo2openAPI(schema, false)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(openAPI["required"], wantReq) {
			t.Fatalf("required order = %v, want %v", openAPI["required"], wantReq)
		}
		decls, err := CollectConnectionDecls(openAPI, false)
		if err != nil {
			t.Fatal(err)
		}
		gotOrder := make([][]string, len(decls))
		for i, d := range decls {
			gotOrder[i] = d.Path
		}
		if !reflect.DeepEqual(gotOrder, wantOrder) {
			t.Fatalf("decl order = %v, want %v", gotOrder, wantOrder)
		}
	}
}

func TestRootConnectionRefAndContainerTypedConnectionRefRejected(t *testing.T) {
	const draft = "http://json-schema.org/draft-07/schema#"

	t.Run("root-level connectionRef is rejected", func(t *testing.T) {
		rootRef := KuboSchema{
			"$schema":           draft,
			"type":              "string",
			MarkerConnectionRef: map[string]interface{}{"contract": "database-v1"},
		}
		if _, err := CollectConnectionDecls(rootRef, false); err == nil {
			t.Fatal("expected CollectConnectionDecls to reject root-level connectionRef")
		}
	})

	t.Run("container-typed OpenAPI connectionRef is rejected", func(t *testing.T) {
		badSchemas := map[string]KuboSchema{
			"object type": {
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "object",
						MarkerConnectionRef: map[string]interface{}{"contract": "database-v1"},
					},
				},
			},
			"nested properties under string connectionRef": {
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						MarkerConnectionRef: map[string]interface{}{"contract": "database-v1"},
						"properties": map[string]interface{}{
							"inner": map[string]interface{}{"type": "string"},
						},
					},
				},
			},
			"items under connectionRef": {
				"$schema": draft,
				"type":    "object",
				"properties": map[string]interface{}{
					"db": map[string]interface{}{
						"type":              "string",
						MarkerConnectionRef: map[string]interface{}{"contract": "database-v1"},
						"items":             map[string]interface{}{"type": "string"},
					},
				},
			},
		}
		for name, sch := range badSchemas {
			t.Run(name, func(t *testing.T) {
				if _, err := Kubo2openAPI(sch, false); err == nil {
					t.Fatalf("%s: expected Kubo2openAPI rejection", name)
				}
				if _, err := CollectConnectionDecls(sch, false); err == nil {
					t.Fatalf("%s: expected CollectConnectionDecls rejection", name)
				}
			})
		}
	})
}
