//nolint:goconst // test inputs read better inline
package kuboschema

import (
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
