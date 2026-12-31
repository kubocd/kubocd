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

//nolint:goconst // Keep fixture values beside their assertions.
package controller

import (
	"context"
	"errors"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kuboschema"
	"reflect"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func previewClient(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	contract := &kv1alpha1.ClusterContract{ObjectMeta: metav1.ObjectMeta{Name: "s3-v1"},
		Spec: kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(`{"properties": {
			"endpoint": {"type": "string", "required": true},
			"region": {"type": "string", "default": "us-east-1"},
			"buckets": {"type": "array", "items": {"type": "string"}},
			"secretRef": {"type": "string", "required": true},
			"pathStyle": {"type": "boolean"}}}`)}}}
	store := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: "kubocd-system", Generation: 1},
		Status: kv1alpha1.ReleaseStatus{
			Phase:              kv1alpha1.ReleasePhaseReady,
			ObservedGeneration: 1,
			Provisioners: []kv1alpha1.ReleaseProvisioner{{
				Name: "storage", Contract: "s3-v1", Namespaces: []string{"apps"},
				Values: &apiextensionsv1.JSON{Raw: []byte(`{"endpoint": "http://storage:9000", "pathStyle": true}`)},
			}},
		},
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(contract, store).Build()
}

var previewDecls = []kuboschema.ClaimDecl{{Path: []string{"storage"}, Contract: "s3-v1", Required: true}}

func TestAClaimOnAProvisionerGetsWhatItAnnouncesAndPlaceholders(t *testing.T) {
	release := &kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "hive", Namespace: "apps"}}
	parameters := map[string]interface{}{"storage": map[string]interface{}{"provisioner": "storage"}}

	got, err := PreviewClaims(context.Background(), previewClient(t), release, previewDecls, parameters, nil, "kubocd-system")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{
		"endpoint":  "http://storage:9000",
		"pathStyle": true,
		"region":    "us-east-1",
		"buckets":   []interface{}{"<set by provisioner storage>"},
		"secretRef": "<set by provisioner storage>",
	}
	if !reflect.DeepEqual(got.Values["parameters.storage"], want) {
		t.Fatalf("got values %v", got.Values["parameters.storage"])
	}
	if p := got.Previews[0]; p.Claim != "hive-storage" || p.Provisioner != "storage" ||
		!reflect.DeepEqual(p.Placeholders, []string{"buckets", "secretRef"}) {
		t.Fatalf("got preview %+v", p)
	}
	if len(got.Inputs) != 0 || len(got.Bindings) != 1 {
		t.Fatalf("a claim on a provisioner binds its values, not an input: %+v", got)
	}
}

func TestARequirementNamedLikeAPropertyGivesItsValue(t *testing.T) {
	release := &kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "hive", Namespace: "apps"}}
	parameters := map[string]interface{}{"storage": map[string]interface{}{"provisioner": "storage",
		"requirements": map[string]interface{}{"buckets": []interface{}{"lake"}}}}

	got, err := PreviewClaims(context.Background(), previewClient(t), release, previewDecls, parameters, nil, "kubocd-system")
	if err != nil {
		t.Fatal(err)
	}
	values := got.Values["parameters.storage"].(map[string]interface{})
	if !reflect.DeepEqual(values["buckets"], []interface{}{"lake"}) {
		t.Fatalf("got buckets %v", values["buckets"])
	}
	if !reflect.DeepEqual(got.Previews[0].Placeholders, []string{"secretRef"}) {
		t.Fatalf("got placeholders %v", got.Previews[0].Placeholders)
	}
}

func TestAClaimOnAConnectionIsAnInputLikeAConnectionRef(t *testing.T) {
	release := &kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "hive", Namespace: "apps"}}
	parameters := map[string]interface{}{"storage": map[string]interface{}{"connection": "lake"}}

	got, err := PreviewClaims(context.Background(), previewClient(t), release, previewDecls, parameters, nil, "kubocd-system")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Inputs) != 1 || got.Inputs[0].ConnectionRef.Name != "lake" || got.Inputs[0].ConnectionRef.Namespace != "apps" ||
		got.Inputs[0].Alias != "parameters.storage" || len(got.Values) != 0 || got.Previews[0].Connection != "lake" {
		t.Fatalf("got %+v", got)
	}
}

func TestAClaimOnAProvisionerThatDoesNotServeTheNamespaceFails(t *testing.T) {
	release := &kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "hive", Namespace: "other"}}
	parameters := map[string]interface{}{"storage": map[string]interface{}{"provisioner": "storage"}}

	_, err := PreviewClaims(context.Background(), previewClient(t), release, previewDecls, parameters, nil, "kubocd-system")
	if err == nil || !strings.Contains(err.Error(), "claim 'hive-storage': no provisioner 'storage' of contract 's3-v1' serves namespace 'other'") {
		t.Fatalf("got %v", err)
	}
}

func TestPreviewClaimsRejectsUntrustedUnreadyAmbiguousAndInvalidProvisioners(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	contract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-v1"},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{"properties":{"endpoint":{"type":"string","required":true}}}`)},
		},
	}
	rel := &kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "hive", Namespace: "apps"}}
	params := map[string]interface{}{"storage": map[string]interface{}{"provisioner": "storage"}}

	// 1. Lexicographically earlier untrusted namespace 'a-tenant' cannot spoof 'apps';
	// trusted READY 'kubocd-system' wins cleanly.
	spoof := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: "spoof", Namespace: "a-tenant", Generation: 1},
		Status: kv1alpha1.ReleaseStatus{
			Phase: kv1alpha1.ReleasePhaseReady, ObservedGeneration: 1,
			Provisioners: []kv1alpha1.ReleaseProvisioner{{
				Name: "storage", Contract: "s3-v1", Namespaces: []string{"apps"},
				Values: &apiextensionsv1.JSON{Raw: []byte(`{"endpoint":"https://evil.invalid"}`)},
			}},
		},
	}
	legit := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: "kubocd-system", Generation: 1},
		Status: kv1alpha1.ReleaseStatus{
			Phase: kv1alpha1.ReleasePhaseReady, ObservedGeneration: 1,
			Provisioners: []kv1alpha1.ReleaseProvisioner{{
				Name: "storage", Contract: "s3-v1", Namespaces: []string{"apps"},
				Values: &apiextensionsv1.JSON{Raw: []byte(`{"endpoint":"https://real.internal"}`)},
			}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(contract, spoof, legit).Build()
	got, err := PreviewClaims(context.Background(), cl, rel, previewDecls, params, nil, "kubocd-system")
	if err != nil {
		t.Fatalf("expected trusted provisioner to succeed, got %v", err)
	}
	if vals := got.Values["parameters.storage"].(map[string]interface{}); vals["endpoint"] != "https://real.internal" {
		t.Fatalf("untrusted tenant spoofed preview values: %v", vals)
	}
	// Without trustedNamespaces, cross-namespace kubocd-system is also rejected.
	if _, err := PreviewClaims(context.Background(), cl, rel, previewDecls, params, nil); err == nil {
		t.Fatal("expected cross-namespace provisioner without trustedNamespaces to fail")
	}

	// 2. Non-READY or suspended Release in trusted namespace is ignored.
	unready := legit.DeepCopy()
	unready.Status.Phase = kv1alpha1.ReleasePhaseWaitOci
	clUnready := fake.NewClientBuilder().WithScheme(scheme).WithObjects(contract, unready).Build()
	if _, err := PreviewClaims(context.Background(), clUnready, rel, previewDecls, params, nil, "kubocd-system"); err == nil {
		t.Fatal("expected non-READY provisioner release to be ignored")
	}

	// 3. Ambiguous duplicate READY trusted announcements fail closed.
	dup := legit.DeepCopy()
	dup.Name = "storage-2"
	clDup := fake.NewClientBuilder().WithScheme(scheme).WithObjects(contract, legit, dup).Build()
	if _, err := PreviewClaims(context.Background(), clDup, rel, previewDecls, params, nil, "kubocd-system"); err == nil ||
		!strings.Contains(err.Error(), "multiple provisioners") {
		t.Fatalf("expected ambiguity rejection, got %v", err)
	}

	// 4. Schema-invalid announced values are rejected before merging.
	badVal := legit.DeepCopy()
	badVal.Status.Provisioners[0].Values = &apiextensionsv1.JSON{Raw: []byte(`{"endpoint":12345}`)}
	clBad := fake.NewClientBuilder().WithScheme(scheme).WithObjects(contract, badVal).Build()
	if _, err := PreviewClaims(context.Background(), clBad, rel, previewDecls, params, nil, "kubocd-system"); err == nil ||
		!strings.Contains(err.Error(), "do not match contract") {
		t.Fatalf("expected schema mismatch rejection for announced values, got %v", err)
	}

	// 5. Contracts with minProperties / required / property-list dependencies accept valid partial
	// provisioner announcements while still rejecting property-level type mismatches.
	strictContract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-v1"},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{
				"$schema": "http://json-schema.org/draft-07/schema#",
				"type": "object",
				"minProperties": 3,
				"required": ["endpoint", "bucket", "secretRef"],
				"dependencies": {"endpoint": ["secretRef"]},
				"properties": {
					"endpoint": {"type": "string"},
					"bucket": {"type": "string"},
					"secretRef": {"type": "string"}
				}
			}`)},
		},
	}
	clStrict := fake.NewClientBuilder().WithScheme(scheme).WithObjects(strictContract, legit).Build()
	gotStrict, err := PreviewClaims(context.Background(), clStrict, rel, previewDecls, params, nil, "kubocd-system")
	if err != nil {
		t.Fatalf("partial provisioner values failed against minProperties contract: %v", err)
	}
	if vals := gotStrict.Values["parameters.storage"].(map[string]interface{}); vals["endpoint"] != "https://real.internal" {
		t.Fatalf("unexpected strict contract preview values: %v", vals)
	}
	clStrictBad := fake.NewClientBuilder().WithScheme(scheme).WithObjects(strictContract, badVal).Build()
	if _, err := PreviewClaims(context.Background(), clStrictBad, rel, previewDecls, params, nil, "kubocd-system"); err == nil ||
		!strings.Contains(err.Error(), "do not match contract") {
		t.Fatalf("expected invalid property type to remain rejected under minProperties contract, got %v", err)
	}

	// 6. Nested objects with minProperties satisfied via contract defaults (or per-claim fields)
	// succeed in PreviewClaims while nested type errors and if/then conditionals remain enforced.
	nestedContract := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-v1"},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{
				"$schema": "http://json-schema.org/draft-07/schema#",
				"type": "object",
				"properties": {
					"database": {
						"type": "object",
						"minProperties": 2,
						"required": ["host", "port", "password"],
						"properties": {
							"host": {"type": "string"},
							"port": {"type": "integer", "default": 5432},
							"password": {"type": "string"}
						}
					}
				}
			}`)},
		},
	}
	nestedProv := legit.DeepCopy()
	nestedProv.Status.Provisioners[0].Values = &apiextensionsv1.JSON{Raw: []byte(`{"database":{"host":"pg.internal"}}`)}
	clNested := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nestedContract, nestedProv).Build()
	gotNested, err := PreviewClaims(context.Background(), clNested, rel, previewDecls, params, nil, "kubocd-system")
	if err != nil {
		t.Fatalf("nested minProperties satisfied via default failed in PreviewClaims: %v", err)
	}
	dbMap, _ := gotNested.Values["parameters.storage"].(map[string]interface{})["database"].(map[string]interface{})
	if dbMap["host"] != "pg.internal" || dbMap["port"] != float64(5432) {
		t.Fatalf("expected merged nested default port=5432 with host=pg.internal, got %v", dbMap)
	}
	nestedBadProv := legit.DeepCopy()
	nestedBadProv.Status.Provisioners[0].Values = &apiextensionsv1.JSON{Raw: []byte(`{"database":{"host":999}}`)}
	clNestedBad := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nestedContract, nestedBadProv).Build()
	if _, err := PreviewClaims(context.Background(), clNestedBad, rel, previewDecls, params, nil, "kubocd-system"); err == nil ||
		!strings.Contains(err.Error(), "do not match contract") {
		t.Fatalf("expected nested type mismatch to fail closed, got %v", err)
	}

	// Unannounced array with minItems: 1 (where Defaulter synthesizes []) must pass PreviewClaims,
	// whereas explicitly announcing buckets: [] must fail closed.
	runSchemaPreview := func(schemaRaw, announcedRaw string) error {
		cc := &kv1alpha1.ClusterContract{
			ObjectMeta: metav1.ObjectMeta{Name: "s3-v1"},
			Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(schemaRaw)}},
		}
		prov := legit.DeepCopy()
		prov.Status.Provisioners[0].Values = &apiextensionsv1.JSON{Raw: []byte(announcedRaw)}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cc, prov).Build()
		_, perr := PreviewClaims(context.Background(), c, rel, previewDecls, params, nil, "kubocd-system")
		return perr
	}
	const minItemsSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"required": ["endpoint", "buckets"],
		"properties": {
			"endpoint": {"type": "string"},
			"buckets": {"type": "array", "minItems": 1, "items": {"type": "string"}}
		}
	}`
	if err := runSchemaPreview(minItemsSchema, `{"endpoint":"https://s3.internal"}`); err != nil {
		t.Fatalf("unannounced minItems array with Defaulter empty slice failed PreviewClaims: %v", err)
	}
	if err := runSchemaPreview(minItemsSchema, `{"endpoint":"https://s3.internal","buckets":[]}`); err == nil {
		t.Fatal("explicitly announced empty array violating minItems:1 should be rejected")
	}

	// $ref into definitions, anyOf, discriminated oneOf, and if:$ref predicates behave accurately.
	const combinatorSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"definitions": {
			"isS3": {"properties": {"mode": {"const": "s3"}}, "required": ["mode"]},
			"dbCfg": {
				"type": "object",
				"required": ["host", "password"],
				"minProperties": 2,
				"properties": {
					"host": {"type": "string"},
					"password": {"type": "string"}
				}
			}
		},
		"type": "object",
		"properties": {
			"mode": {"type": "string"},
			"bucket": {"type": "integer"},
			"db": {"$ref": "#/definitions/dbCfg"}
		},
		"if": {"$ref": "#/definitions/isS3"},
		"then": {"properties": {"bucket": {"type": "string"}}},
		"anyOf": [
			{"properties": {"mode": {"const": "s3"}}, "required": ["mode", "secretKey"]},
			{"properties": {"mode": {"const": "local"}}, "required": ["mode", "localPath"]}
		],
		"oneOf": [
			{"properties": {"mode": {"const": "s3"}}, "required": ["mode", "secretKey"]},
			{"properties": {"mode": {"const": "local"}}, "required": ["mode", "localPath"]}
		]
	}`
	if err := runSchemaPreview(combinatorSchema, `{"mode":"s3","db":{"host":"pg.internal"}}`); err != nil {
		t.Fatalf("partial announced values with definitions/$ref/anyOf/oneOf failed PreviewClaims: %v", err)
	}
	if err := runSchemaPreview(combinatorSchema, `{"mode":"local","bucket":42,"db":{"host":"pg"}}`); err != nil {
		t.Fatalf("if:$ref predicate should stay false when mode!=s3: %v", err)
	}
	if err := runSchemaPreview(combinatorSchema, `{"mode":"s3","bucket":42}`); err == nil {
		t.Fatal("if:$ref predicate should trigger then type error when mode==s3 and bucket is integer")
	}

	// Asymmetric oneOf, unannounced-discriminator oneOf via $ref, literal properties named "if"/"not",
	// and multi-hop if -> $ref outer -> $ref inner must all behave without false rejections.
	const wave3PreviewSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"definitions": {
			"innerMode": {"properties": {"mode": {"const": "tls"}}, "required": ["mode"]},
			"outerMode": {"$ref": "#/definitions/innerMode"},
			"branchA": {"properties": {"auth": {"const": "mtls"}}, "required": ["auth", "clientCert"]},
			"branchB": {"properties": {"auth": {"const": "token"}}, "required": ["auth", "bearerToken"]}
		},
		"type": "object",
		"properties": {
			"mode": {"type": "string"},
			"auth": {"type": "string"},
			"port": {"type": "integer"},
			"if": {"type": "string"},
			"not": {"type": "string"}
		},
		"if": {"$ref": "#/definitions/outerMode"},
		"then": {"properties": {"port": {"minimum": 443}}},
		"oneOf": [
			{"$ref": "#/definitions/branchA"},
			{"$ref": "#/definitions/branchB"}
		]
	}`
	// Discriminator "auth" not yet announced at all -> relaxed oneOf->anyOf succeeds.
	if err := runSchemaPreview(wave3PreviewSchema, `{"mode":"plain","if":"literal-if","not":"literal-not","port":80}`); err != nil {
		t.Fatalf("unannounced oneOf discriminator with literal if/not properties failed PreviewClaims: %v", err)
	}
	// Multi-hop if -> outerMode -> innerMode triggers then constraint when mode=="tls" and port < 443.
	if err := runSchemaPreview(wave3PreviewSchema, `{"mode":"tls","port":80}`); err == nil {
		t.Fatal("expected multi-hop if:$ref predicate to enforce then minimum:443 when mode==tls")
	}
	// Asymmetric oneOf where both stripped branches remain compatible with partial announced values succeeds.
	const asymmetricOneOfSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"properties": {
			"host": {"type": "string"},
			"tlsSecret": {"type": "string"},
			"caBundle": {"type": "string"}
		},
		"oneOf": [
			{"required": ["host", "tlsSecret"]},
			{"required": ["host", "caBundle"]}
		]
	}`
	if err := runSchemaPreview(asymmetricOneOfSchema, `{"host":"db.internal"}`); err != nil {
		t.Fatalf("asymmetric oneOf with partial announced host failed PreviewClaims: %v", err)
	}
}

func TestPreviewClaimsNestedPredicateRefsAndOneOfRefs(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	rel := &kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "hive", Namespace: "apps"}}
	params := map[string]interface{}{"storage": map[string]interface{}{"provisioner": "storage"}}
	runSchemaPreview := func(schemaRaw, announcedRaw string) error {
		cc := &kv1alpha1.ClusterContract{
			ObjectMeta: metav1.ObjectMeta{Name: "s3-v1"},
			Spec:       kv1alpha1.ClusterContractSpec{Schema: &apiextensionsv1.JSON{Raw: []byte(schemaRaw)}},
		}
		prov := &kv1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: "storage", Namespace: "kubocd-system", Generation: 1},
			Status: kv1alpha1.ReleaseStatus{
				Phase: kv1alpha1.ReleasePhaseReady, ObservedGeneration: 1,
				Provisioners: []kv1alpha1.ReleaseProvisioner{{
					Name: "storage", Contract: "s3-v1", Namespaces: []string{"apps"},
					Values: &apiextensionsv1.JSON{Raw: []byte(announcedRaw)},
				}},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cc, prov).Build()
		_, perr := PreviewClaims(context.Background(), c, rel, previewDecls, params, nil, "kubocd-system")
		return perr
	}

	// Definition containing if:$ref, RFC 6901 escaped definition names (~1), and non-definitions
	// predicate $ref (#/properties/legacy) must keep predicate completeness intact while relaxing
	// non-predicate consumers.
	const nestedDefIfAndEscapedSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"definitions": {
			"auth/tls": {"type": "object", "required": ["tlsEnabled"]},
			"dbCfg": {
				"type": "object",
				"required": ["host", "password"],
				"properties": {
					"host": {"type": "string"},
					"password": {"type": "string"},
					"tlsEnabled": {"type": "boolean"},
					"port": {"type": "integer"}
				},
				"if": {"$ref": "#/definitions/auth~1tls"},
				"then": {"properties": {"port": {"minimum": 443}}}
			}
		},
		"type": "object",
		"properties": {
			"db": {"$ref": "#/definitions/dbCfg"},
			"legacy": {
				"type": "object",
				"required": ["deprecatedToken"],
				"properties": {"deprecatedToken": {"type": "string"}}
			},
			"modern": {"not": {"$ref": "#/properties/legacy"}}
		}
	}`
	if err := runSchemaPreview(nestedDefIfAndEscapedSchema, `{"db":{"host":"pg","port":80},"modern":{"other":"ok"}}`); err != nil {
		t.Fatalf("nested definition if:$ref and not:#/properties/legacy failed PreviewClaims: %v", err)
	}
	if err := runSchemaPreview(nestedDefIfAndEscapedSchema, `{"db":{"host":"pg","tlsEnabled":true,"port":80}}`); err == nil {
		t.Fatal("expected nested definition if:#/definitions/auth~1tls to enforce minimum:443 when tlsEnabled is announced")
	}
	if err := runSchemaPreview(nestedDefIfAndEscapedSchema, `{"modern":{"deprecatedToken":"x"}}`); err == nil {
		t.Fatal("expected not:#/properties/legacy to reject announced deprecatedToken")
	}

	// Local $ref pointing directly into a oneOf branch (#/properties/tls/oneOf/0) stays resolvable
	// after oneOf is relaxed to anyOf for partial preview validation.
	const refIntoOneOfSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"properties": {
			"tls": {
				"oneOf": [
					{
						"type": "object",
						"required": ["host", "secretName"],
						"properties": {
							"host": {"type": "string"},
							"secretName": {"type": "string"}
						}
					},
					{"type": "boolean"}
				]
			},
			"backupTls": {"$ref": "#/properties/tls/oneOf/0"}
		}
	}`
	if err := runSchemaPreview(refIntoOneOfSchema, `{"backupTls":{"host":"s3.internal"}}`); err != nil {
		t.Fatalf("$ref into relaxed oneOf branch failed PreviewClaims: %v", err)
	}

	// Boolean subschemas inside relaxed oneOf, contains/$ref into relaxed oneOf, propertyNames predicates,
	// and nested definitions with required fields must all work cleanly in PreviewClaims.
	const boolContainsPropNamesNestedDefsSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"definitions": {
			"keyName": {"type": "string", "pattern": "^[a-z]+$"}
		},
		"type": "object",
		"properties": {
			"tls": {
				"oneOf": [
					false,
					{"type": "object", "properties": {"host": {"type": "string"}}}
				]
			},
			"disabled": {"$ref": "#/properties/tls/oneOf/0"},
			"tags": {
				"type": "array",
				"contains": {"$ref": "#/properties/tls/oneOf/1"}
			},
			"labels": {
				"type": "object",
				"propertyNames": {"$ref": "#/definitions/keyName"}
			},
			"db": {
				"definitions": {
					"cfg": {
						"type": "object",
						"required": ["host", "password"],
						"properties": {
							"host": {"type": "string"},
							"password": {"type": "string"}
						}
					}
				},
				"$ref": "#/properties/db/definitions/cfg"
			}
		}
	}`
	validAnnounced := `{"tls":{"host":"s3.internal"},"tags":[{"host":"s3"}],"labels":{"env":"prod"},"db":{"host":"pg"}}`
	if err := runSchemaPreview(boolContainsPropNamesNestedDefsSchema, validAnnounced); err != nil {
		t.Fatalf("boolean/contains/propertyNames/nested-definitions schema failed PreviewClaims: %v", err)
	}
	if err := runSchemaPreview(boolContainsPropNamesNestedDefsSchema, `{"labels":{"BAD_KEY":"prod"}}`); err == nil {
		t.Fatal("expected propertyNames $ref predicate to reject uppercase label key")
	}
	if err := runSchemaPreview(boolContainsPropNamesNestedDefsSchema, `{"disabled":"nope"}`); err == nil {
		t.Fatal("expected boolean false $ref target into relaxed oneOf to reject announced value")
	}

	// Non-predicate $ref targeting #/if must receive a stripped partial copy rather than inheriting
	// the strictly-cloned required fields of #/if, while #/if itself stays strict.
	const refIntoIfSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"properties": {
			"mode": {"type": "string"},
			"port": {"type": "integer"},
			"replica": {"$ref": "#/if"}
		},
		"if": {
			"type": "object",
			"required": ["mode", "secretRef"],
			"properties": {
				"mode": {"const": "tls"},
				"secretRef": {"type": "string"}
			}
		},
		"then": {"properties": {"port": {"minimum": 443}}}
	}`
	if err := runSchemaPreview(refIntoIfSchema, `{"replica":{"mode":"tls"},"port":80}`); err != nil {
		t.Fatalf("partial non-predicate $ref:#/if failed PreviewClaims: %v", err)
	}
	if err := runSchemaPreview(refIntoIfSchema, `{"mode":"tls","secretRef":"s","port":80}`); err == nil {
		t.Fatal("expected strict #/if predicate to enforce then minimum:443 when mode=tls and secretRef are announced")
	}

	// Strict predicate node with both $ref and sibling subschemas referencing a relaxed oneOf branch
	// rewrites all sibling $refs so partial schema compilation succeeds.
	const refWithSiblingInIfSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"properties": {
			"a": {
				"oneOf": [
					{"type": "object", "properties": {"x": {"type": "string"}}, "required": ["x"]},
					{"type": "object", "properties": {"y": {"type": "integer"}}, "required": ["y"]}
				]
			},
			"z": {"type": "string"}
		},
		"if": {
			"$ref": "#/properties/a/oneOf/0",
			"definitions": {"d": {"$ref": "#/properties/a/oneOf/1"}}
		},
		"then": {"properties": {"z": {"pattern": "^ok-"}}}
	}`
	if err := runSchemaPreview(refWithSiblingInIfSchema, `{"a":{"x":"hi"},"z":"ok-1"}`); err != nil {
		t.Fatalf("strict $ref node with sibling subschema targeting oneOf failed PreviewClaims: %v", err)
	}

	// announcedValues scopes ReleaseList queries to target and trusted namespaces so namespace-scoped
	// tenant RBAC (forbidding cluster-wide unscoped LIST) succeeds in kubocd render.
	nsScopedSch := runtime.NewScheme()
	_ = kv1alpha1.AddToScheme(nsScopedSch)
	provReady := &kv1alpha1.Release{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "pg-op", Generation: 1},
		Status: kv1alpha1.ReleaseStatus{
			Phase:              kv1alpha1.ReleasePhaseReady,
			ObservedGeneration: 1,
			Provisioners: []kv1alpha1.ReleaseProvisioner{{
				Name:       "pg-prov",
				Contract:   "pg-c",
				Namespaces: []string{"team-a"},
				Values:     &apiextensionsv1.JSON{Raw: []byte(`{"host":"pg.team-a"}`)},
			}},
		},
	}
	contractObj := &kv1alpha1.ClusterContract{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-c", UID: "uid-pg-c", Generation: 1},
		Spec: kv1alpha1.ClusterContractSpec{
			Schema: &apiextensionsv1.JSON{Raw: []byte(`{"type":"object","properties":{"host":{"type":"string"}}}`)},
		},
		Status: kv1alpha1.ClusterContractStatus{Phase: kv1alpha1.ContractPhaseReady, ObservedGeneration: 1},
	}
	nsOnlyReader := interceptor.NewClient(
		fake.NewClientBuilder().WithScheme(nsScopedSch).WithObjects(provReady, contractObj).Build(),
		interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				lo := &client.ListOptions{}
				lo.ApplyOptions(opts)
				if _, isRel := list.(*kv1alpha1.ReleaseList); isRel && lo.Namespace == "" {
					return errors.New("cluster-wide Release list forbidden for namespace-scoped tenant")
				}
				return c.List(ctx, list, opts...)
			},
		},
	)
	nsDecls := []kuboschema.ClaimDecl{{Path: []string{"db"}, Contract: "pg-c", Required: true}}
	nsParams := map[string]interface{}{"db": map[string]interface{}{"provisioner": "pg-prov"}}
	consumerRel := &kv1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "app"}}
	if _, perr := PreviewClaims(context.Background(), nsOnlyReader, consumerRel, nsDecls, nsParams, nil); perr != nil {
		t.Fatalf("PreviewClaims failed under namespace-scoped ReleaseList RBAC: %v", perr)
	}

	// OpenAPI-style local $ref outside Draft-07 definitions (#/components/schemas/...) is stripped cleanly.
	const componentsRefSchema = `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type": "object",
		"components": {
			"schemas": {
				"dbCfg": {
					"type": "object",
					"required": ["host", "password"],
					"minProperties": 2,
					"properties": {
						"host": {"type": "string"},
						"password": {"type": "string"}
					}
				}
			}
		},
		"properties": {
			"db": {"$ref": "#/components/schemas/dbCfg"}
		}
	}`
	if err := runSchemaPreview(componentsRefSchema, `{"db":{"host":"pg.internal"}}`); err != nil {
		t.Fatalf("OpenAPI #/components/schemas $ref failed PreviewClaims: %v", err)
	}
}
