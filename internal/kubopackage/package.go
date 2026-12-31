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

package kubopackage

import (
	"bytes"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"kubocd/internal/kuboschema"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// MaxTemplateHeaderBytes caps Package.templateHeader size to prevent AST duplication blowups.
	MaxTemplateHeaderBytes = 64 << 10
	// MaxPackageUsageEntries caps the number of entries in Package.usage.
	MaxPackageUsageEntries = 64
	// MaxPackageModules caps the number of modules in Package.modules.
	MaxPackageModules = 128
	// MaxPackageParsedTemplateBytes caps cumulative parsed template bytes (including header expansion) per package.
	MaxPackageParsedTemplateBytes = 4 << 20
	// MaxPackageASTNodes caps cumulative parsed template AST nodes per package to prevent heap amplification.
	MaxPackageASTNodes = 100000
	// MaxPackageInputs caps rendered package input declarations per Release.
	MaxPackageInputs = 64
	// MaxPackageOutputs caps rendered package output Connection declarations per Release.
	MaxPackageOutputs = 64
	// MaxPackageProvisioners caps rendered package provisioner announcements per Release.
	MaxPackageProvisioners = 64
	// MaxProvisionerNamespaces caps namespaces listed per provisioner announcement.
	MaxProvisionerNamespaces = 64
	// MaxProvisionerNameLen caps provisioner name and contract byte length.
	MaxProvisionerNameLen = 253
	// MaxProvisionersTotalBytes caps cumulative serialized size of Release.Status.Provisioners.
	MaxProvisionersTotalBytes = 64 << 10
)

// ErrNamespaceBoundary identifies a package or HelmRelease spec violating namespace or chart-source boundaries.
var ErrNamespaceBoundary = errors.New("namespace boundary violation")

// KcdTemplateMap A template where expected result is a map[string]interface{}.
// Maybe a string or a map[string]interface{}
type KcdTemplateMap interface{}

// KcdTemplateBool A template where expected result is a boolean
type KcdTemplateBool string

// KcdTemplateString A template where expected result is a string
type KcdTemplateString string

// KcdTemplateDuration A template where expected result is a string
type KcdTemplateDuration string

// KcdTemplateStringList A template where expected result is a []string
// May be a string or a []string
type KcdTemplateStringList interface{}

// KcdTemplateObjectList A template where expected result is a []interface{}
// May be a string or a []string
type KcdTemplateObjectList interface{}

// ------------------------------------------------

type PackageSchema struct {
	// Allow Release.spec.parameters validation. And provide default values
	Parameters kuboschema.KuboSchema `json:"parameters,omitempty"`
	// Allow context validation. And provide default values
	Context kuboschema.KuboSchema `json:"context,omitempty"`
}

// ------------------------------------------------

type Package struct {
	// required:true
	ApiVersion string `json:"apiVersion"` // v1alpha1
	// required:false.
	// Default: Package
	Type string `json:"type"` // Always 'Package'
	// required:true
	Name string `json:"name"`
	// required:true
	Tag string `json:"tag"`
	// Package description.
	Description KcdTemplateString `json:"description,omitempty"`
	// A template aimed to be rendered on deployment.
	// Intended to provide user with usage information // (Access link, configuration, ....)
	Usage map[string]KcdTemplateString `json:"usage,omitempty"`
	//Usage KcdTemplateString `json:"usage,omitempty"`
	// Prevent deletion
	// Default: false
	// Act as default for corresponding Release value
	Protected bool           `json:"protected"`
	Schema    *PackageSchema `json:"schema,omitempty"`
	// List of modules (HelmChart) included in the package
	// required: true
	Modules []*Module `json:"modules"`
	// List if role we provide
	Roles KcdTemplateStringList `json:"roles,omitempty"`
	// List of role we depend on
	Dependencies KcdTemplateStringList `json:"dependencies,omitempty"`
	// A template snippet which will be added at the beginning of all templates
	// Intended to be used to compute some global values
	TemplateHeader string `json:"templateHeader,omitempty"`
	// List of inputs referencing connections.
	Inputs KcdTemplateObjectList `json:"inputs,omitempty"`
	// List of outputs, to generate connections
	Outputs KcdTemplateObjectList `json:"outputs,omitempty"`
	// The provisioners the package runs, published in the status of the Release
	Provisioners KcdTemplateObjectList `json:"provisioners,omitempty"`
	// Data owned by other tools, keyed by their domain. Carried in the package, never read by KuboCD.
	Extensions map[string]interface{} `json:"extensions,omitempty"`
	// ------------------- Private part
	templates           *packageTemplates
	paramSchema         *kuboschema.Schema
	contextSchema       *kuboschema.Schema
	parsedTemplateBytes int
	parsedASTNodes      int
}

type ChartRef struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

var noParamSchema = map[string]interface{}{
	"$schema":              "http://json-schema.org/draft-04/schema#",
	"type":                 "object",
	"properties":           map[string]interface{}{},
	"required":             []string{},
	"additionalProperties": false,
}

func (pck *Package) groomSchemas() error {
	var err error
	if pck.Schema == nil {
		pck.Schema = &PackageSchema{}
	}
	if len(pck.Schema.Parameters) > 0 {
		pck.paramSchema, err = kuboschema.Kubo2openAPISchema(pck.Schema.Parameters, false)
		if err != nil {
			return fmt.Errorf("invalid 'schema.parameters': %w", err)
		}
		if pck.paramSchema != nil {
			pck.Schema.Parameters = pck.paramSchema.Decoded()
		} else {
			pck.Schema.Parameters = nil
		}
	} else {
		pck.paramSchema, err = kuboschema.CompileSchema(noParamSchema)
		if err != nil {
			return fmt.Errorf("invalid default 'schema.parameters': %w", err)
		}
		pck.Schema.Parameters = pck.paramSchema.Decoded()
	}
	if pck.Schema.Context != nil {
		pck.contextSchema, err = kuboschema.Kubo2openAPISchema(pck.Schema.Context, true)
		if err != nil {
			return fmt.Errorf("invalid 'schema.context': %w", err)
		}
		if pck.contextSchema != nil {
			pck.Schema.Context = pck.contextSchema.Decoded()
		} else {
			pck.Schema.Context = nil
		}
	}
	return nil
}

// Groom validates the package, sets its defaults and parses its templates,
// which can call the given functions.
func (pck *Package) Groom(configSore configstore.Configuration, functions tmpl.Functions) error {
	configSore = configstore.Snapshot(configSore)
	// ------------------------ Normalize
	if pck.Roles == nil {
		pck.Roles = []string{}
	}
	if pck.Dependencies == nil {
		pck.Dependencies = []string{}
	}
	// Validation
	if pck.ApiVersion != global.PackageApiVersion {
		return fmt.Errorf("'apiVersion' must be %s (is '%s')", global.PackageApiVersion, pck.ApiVersion)
	}
	if pck.Type == "" {
		pck.Type = global.PackageType
	}
	if pck.Type != global.PackageType {
		return fmt.Errorf("'type' must be %s", global.PackageType)
	}
	x := misc.CountNonZero(pck.Name, pck.Tag)
	if x != 2 {
		return fmt.Errorf("'name' and 'tag' must be set")
	}
	if !misc.ValidateK8sName(pck.Name) {
		return fmt.Errorf("invalid 'name'. Must contain only alphanumeric characters, dashes and underscores")
	}
	if len(pck.TemplateHeader) > MaxTemplateHeaderBytes {
		return fmt.Errorf("'templateHeader' exceeds maximum size of %d bytes", MaxTemplateHeaderBytes)
	}
	if len(pck.Usage) > MaxPackageUsageEntries {
		return fmt.Errorf("'usage' exceeds maximum of %d entries", MaxPackageUsageEntries)
	}
	if len(pck.Modules) > MaxPackageModules {
		return fmt.Errorf("'modules' exceeds maximum of %d entries", MaxPackageModules)
	}
	var err error
	pck.paramSchema = nil
	pck.contextSchema = nil
	pck.parsedTemplateBytes = 0
	pck.parsedASTNodes = 0
	if err = pck.groomSchemas(); err != nil {
		return err
	}
	if len(pck.Modules) == 0 {
		return fmt.Errorf("a package must have at least one module")
	}
	// ------- Now, check modules
	moduleByName := make(map[string]*Module)
	for idx := range pck.Modules {
		module := pck.Modules[idx]
		if module == nil {
			return fmt.Errorf("module[%d]: module entry cannot be null", idx)
		}
		err := module.groom(pck, idx, configSore, functions)
		if err != nil {
			return fmt.Errorf("module '%s': %w", module.Name, err)
		}
		_, ok := moduleByName[module.Name]
		if ok {
			return fmt.Errorf("duplicate module name: %s", module.Name)
		}
		moduleByName[module.Name] = module
	}
	for _, field := range []struct {
		name string
		raw  interface{}
	}{
		{"roles", pck.Roles},
		{"dependencies", pck.Dependencies},
		{"inputs", pck.Inputs},
		{"outputs", pck.Outputs},
		{"provisioners", pck.Provisioners},
	} {
		if err := rejectNilListElements(field.name, field.raw); err != nil {
			return err
		}
	}
	pck.templates = &packageTemplates{}
	if pck.templates.description, err = pck.parseTextTemplate("description", string(pck.Description), functions); err != nil {
		return err
	}
	if pck.templates.roles, err = pck.parseAnyTemplate("roles", pck.Roles, functions); err != nil {
		return err
	}
	if pck.templates.dependencies, err = pck.parseAnyTemplate("dependencies", pck.Dependencies, functions); err != nil {
		return err
	}
	pck.templates.usage = make(map[string]tmpl.Tmpl)
	for _, key := range slices.Sorted(maps.Keys(pck.Usage)) {
		pck.templates.usage[key], err = pck.parseTextTemplate(fmt.Sprintf("usage[%s]", key), string(pck.Usage[key]), functions)
		if err != nil {
			return err
		}
	}
	if pck.templates.inputs, err = pck.parseAnyTemplate("inputs", pck.Inputs, functions); err != nil {
		return err
	}
	if pck.templates.outputs, err = pck.parseAnyTemplate("outputs", pck.Outputs, functions); err != nil {
		return err
	}
	if pck.templates.provisioners, err = pck.parseAnyTemplate("provisioners", pck.Provisioners, functions); err != nil {
		return err
	}

	// NB We can't test intra-module dependencies here, as it is a template. Will be checked after rendering
	return nil
}

func (pck *Package) chargeParsedTemplate(t tmpl.Tmpl) error {
	pck.parsedTemplateBytes += tmpl.ParsedSourceBytes(t)
	if pck.parsedTemplateBytes > MaxPackageParsedTemplateBytes {
		return fmt.Errorf("package templates exceed maximum cumulative parsed size of %d bytes", MaxPackageParsedTemplateBytes)
	}
	pck.parsedASTNodes += tmpl.ParsedASTNodes(t)
	if pck.parsedASTNodes > MaxPackageASTNodes {
		return fmt.Errorf("package templates exceed maximum cumulative AST node limit of %d", MaxPackageASTNodes)
	}
	return nil
}

func (pck *Package) parseTextTemplate(field, text string, functions tmpl.Functions) (tmpl.Tmpl, error) {
	t, err := tmpl.New("", text, pck.TemplateHeader, functions)
	if err != nil {
		return nil, fmt.Errorf("could not parse '%s' template: %w", field, err)
	}
	if err := pck.chargeParsedTemplate(t); err != nil {
		return nil, err
	}
	return t, nil
}

func (pck *Package) parseAnyTemplate(field string, value interface{}, functions tmpl.Functions) (tmpl.Tmpl, error) {
	t, err := tmpl.NewFromAny("", value, pck.TemplateHeader, functions)
	if err != nil {
		return nil, fmt.Errorf("could not parse '%s' template: %w", field, err)
	}
	if err := pck.chargeParsedTemplate(t); err != nil {
		return nil, err
	}
	return t, nil
}

type packageTemplates struct {
	usage        map[string]tmpl.Tmpl
	roles        tmpl.Tmpl
	dependencies tmpl.Tmpl
	description  tmpl.Tmpl
	outputs      tmpl.Tmpl
	inputs       tmpl.Tmpl
	provisioners tmpl.Tmpl
}

// Rendered object is a proxy for a release of a package.
// Aim is to concentrate all error detection in its constructor
// Standard way should be to have Getters on package and module object.
// But each getter may generate an error, thus complicate the code.
type Rendered struct {
	Usage                map[string]string
	Roles                []string
	Dependencies         []string
	ModuleRenderedByName map[string]*ModuleRendered
	Description          string
	Inputs               []*InputRendered // Warning: Lifecycle is different. Computed in advance
	Outputs              []*OutputRendered
	Provisioners         []kv1alpha1.ReleaseProvisioner
}

// OutputRendered NB: This is yaml/json serializable for dump on render kubocd CLI command
type OutputRendered struct {
	Name        string                 `json:"name"`
	Contract    string                 `json:"contract"`
	Kind        kv1alpha1.Kind         `json:"kind"`
	DisplayName string                 `json:"displayName,omitempty"`
	Priority    int                    `json:"priority,omitempty"`
	Description string                 `json:"description,omitempty"`
	Values      map[string]interface{} `json:"values,omitempty"`
}

// InputRendered NB: This is yaml/json serializable for dump on render kubocd CLI command
type InputRendered struct {
	Contract      string         `json:"contract"`
	Kind          kv1alpha1.Kind `json:"kind,omitempty"`
	ConnectionRef struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"connectionRef"`
	ReleaseRef struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Output    string `json:"output,omitempty"`
	} `json:"releaseRef"`
	Alias         string `json:"alias"`
	Optional      bool   `json:"optional"`
	AllowMultiple bool   `json:"allowMultiple"`
	// Claim validation metadata populated for deploy-time Claim bindings only.
	ClaimName              string                 `json:"-"`
	ClaimRequirements      map[string]interface{} `json:"-"`
	CheckClaimRequirements bool                   `json:"-"`
	// Private field
	contractLookupNamespace string
}

func (ir *InputRendered) GetContractLookupNamespace() string {
	return ir.contractLookupNamespace
}

func (pck *Package) Render(model map[string]interface{}, release *kv1alpha1.Release) (*Rendered, error) {
	r := &Rendered{
		ModuleRenderedByName: make(map[string]*ModuleRendered),
	}
	renderer, err := tmpl.NewPackageRendererWithModel(model)
	if err != nil {
		return nil, err
	}
	r.Usage = make(map[string]string)
	for _, key := range slices.Sorted(maps.Keys(pck.templates.usage)) {
		r.Usage[key], err = renderer.RenderToText(pck.templates.usage[key], model)
		if err != nil {
			return nil, fmt.Errorf("could not render 'usage[%s]' template: %w", key, err)
		}
	}
	r.Roles, err = renderer.RenderToStringList(pck.templates.roles, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'roles' template: %w", err)
	}
	r.Dependencies, err = renderer.RenderToStringList(pck.templates.dependencies, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'dependencies' template: %w", err)
	}
	r.Description, err = renderer.RenderToText(pck.templates.description, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'description' template: %w", err)
	}
	effectiveTargetNamespace := release.Spec.TargetNamespace
	if effectiveTargetNamespace == "" {
		effectiveTargetNamespace = release.Namespace
	}
	for _, module := range pck.Modules {
		mr, err := module.renderWith(model, renderer)
		if err != nil {
			return nil, fmt.Errorf("module '%s': %w", module.Name, err)
		}
		if mr.TargetNamespace == "" {
			mr.TargetNamespace = effectiveTargetNamespace
		} else if mr.TargetNamespace != effectiveTargetNamespace {
			return nil, fmt.Errorf("module '%s': %w: module targetNamespace must match the Release targetNamespace", module.Name, ErrNamespaceBoundary)
		}
		r.ModuleRenderedByName[module.Name] = mr
	}
	// Render intra module dependencies
	for _, module := range pck.Modules {
		rendered, ok := r.ModuleRenderedByName[module.Name]
		if !ok {
			panic(fmt.Sprintf("missing module of name %s", module.Name)) // Should not occur
		}
		for idx, dep := range rendered.DependsOn {
			_, ok = r.ModuleRenderedByName[dep]
			if !ok {
				return nil, fmt.Errorf("module '%s': dependsOn[%d] does not name a module of the package", module.Name, idx)
			}
		}
	}
	// ---------------------------- Render outputs
	a := make([]*OutputRendered, 0)
	err = renderer.RenderInto(pck.templates.outputs, model, &a)
	if err != nil {
		return nil, fmt.Errorf("could not render 'outputs' template: %w", err)
	}
	if a == nil {
		a = make([]*OutputRendered, 0)
	}
	if len(a) > MaxPackageOutputs {
		return nil, fmt.Errorf("outputs exceed the maximum of %d entries", MaxPackageOutputs)
	}
	r.Outputs = a
	// ------- Adjust each output
	for idx, ro := range r.Outputs {
		if ro == nil {
			return nil, fmt.Errorf("output[%d]: output entry cannot be null", idx)
		}
		// WARNING: This works for []*OutputRendered. []OutputRendered will be bogus.
		if ro.Contract == "" {
			return nil, fmt.Errorf("output[%d]: 'contract' is a required parameters", idx)
		}
		if ro.Name == "" {
			ro.Name = ro.Contract
		}
		if ro.DisplayName == "" {
			ro.DisplayName = ro.Name
		}
		if ro.Kind == "" {
			ro.Kind = kv1alpha1.KindConnection
		}
		if ro.Kind != kv1alpha1.KindConnection {
			return nil, fmt.Errorf("output[%d]: 'kind' must be 'Connection'", idx)
		}
		if ro.Priority == 0 {
			ro.Priority = 100
		}
	}

	// --------------- Must ensure output name are uniques
	dupDetect := make(map[string]struct{})
	for idx, output := range r.Outputs {
		if _, ok := dupDetect[output.Name]; ok {
			return nil, fmt.Errorf("output[%d]: duplicate output name", idx)
		}
		dupDetect[output.Name] = struct{}{}
	}

	// ------------------------- Render provisioners
	if r.Provisioners, err = pck.renderProvisioners(model, renderer); err != nil {
		return nil, err
	}

	return r, nil
}

func (pck *Package) RenderInputs(model map[string]interface{}, defaultNamespace string) ([]*InputRendered, error) {
	result := make([]*InputRendered, 0)
	err := tmpl.NewPackageRenderer().RenderInto(pck.templates.inputs, model, &result)
	if err != nil {
		return nil, fmt.Errorf("could not render 'inputs' template: %w", err)
	}
	if result == nil {
		result = make([]*InputRendered, 0)
	}
	if len(result) > MaxPackageInputs {
		return nil, fmt.Errorf("inputs exceed the maximum of %d entries", MaxPackageInputs)
	}

	for idx, ir := range result {
		if ir == nil {
			return nil, fmt.Errorf("input[%d]: input entry cannot be null", idx)
		}
		if ir.Alias == "" {
			ir.Alias = ir.Contract
		}
		if ir.Contract == "" {
			return nil, fmt.Errorf("input[%d]: contract is required", idx)
		}
		if ir.Kind != "" && ir.Kind != kv1alpha1.KindConnection {
			return nil, fmt.Errorf("input[%d]: 'kind' must be 'Connection'", idx)
		}
		if ir.ConnectionRef.Name != "" {
			if strings.Contains(ir.ConnectionRef.Name, "/") {
				return nil, fmt.Errorf("input[%d]: connectionRef.name must not contain '/' (use connectionRef.namespace)", idx)
			}
			if len(validation.IsDNS1123Subdomain(ir.ConnectionRef.Name)) > 0 {
				return nil, fmt.Errorf("input[%d]: connectionRef.name is not a valid connection name", idx)
			}
			if ir.ConnectionRef.Namespace == "" {
				ir.ConnectionRef.Namespace = defaultNamespace
			} else if len(validation.IsDNS1123Label(ir.ConnectionRef.Namespace)) > 0 {
				return nil, fmt.Errorf("input[%d]: connectionRef.namespace is not a valid namespace name", idx)
			}
		}
		if ir.ReleaseRef.Name != "" {
			if ir.ReleaseRef.Namespace == "" {
				ir.ReleaseRef.Namespace = defaultNamespace
			}
			if ir.ReleaseRef.Namespace != defaultNamespace {
				return nil, fmt.Errorf("input[%d]: %w: cross-namespace releaseRef is not allowed", idx, ErrNamespaceBoundary)
			}
		}

		x := misc.CountNonZero(ir.ConnectionRef.Name, ir.ReleaseRef.Name)
		if x > 1 {
			return nil, fmt.Errorf("input[%d]: 0 or one of 'connectionRef.name' or 'releaseRef.name' sub element may be specified", idx)
		}
		if x == 0 {
			// No name specified. Search falls back by contract within the Release namespace only.
			nsCount := misc.CountNonZero(ir.ConnectionRef.Namespace, ir.ReleaseRef.Namespace)
			if nsCount > 1 {
				return nil, fmt.Errorf("input[%d]: only one of 'connectionRef.namespace' or 'releaseRef.namespace' sub element may be specified", idx)
			}
			if nsCount == 0 {
				ir.contractLookupNamespace = defaultNamespace
			} else if ir.ConnectionRef.Namespace != "" {
				ir.contractLookupNamespace = ir.ConnectionRef.Namespace
			} else {
				ir.contractLookupNamespace = ir.ReleaseRef.Namespace
			}
			if ir.contractLookupNamespace != defaultNamespace {
				return nil, fmt.Errorf("input[%d]: %w: cross-namespace contract discovery is not allowed", idx, ErrNamespaceBoundary)
			}
		}
	}
	return result, nil
}

//func (pck *Package) RenderOutputs(model map[string]interface{}) ([]OutputRendered, error) {
//	result := make([]OutputRendered, len(pck.Outputs))
//	for idx, output := range pck.Outputs {
//		or, err := output.Render(model)
//		if err != nil {
//			return nil, fmt.Errorf("could not render 'output[%d]': %w", idx, err)
//		}
//		result[idx] = *or
//	}
//	// Must ensure name are uniques
//	dupDetect := make(map[string]struct{})
//	for _, outp := range result {
//		if _, ok := dupDetect[outp.Name]; ok {
//			return nil, fmt.Errorf("duplicate output name '%s'", outp.Name)
//		}
//		dupDetect[outp.Name] = struct{}{}
//	}
//	return result, nil
//}

func rejectNilListElements(field string, raw interface{}) error {
	list, ok := raw.([]interface{})
	if !ok {
		return nil
	}
	for idx, item := range list {
		if item == nil {
			return fmt.Errorf("%s[%d]: entry cannot be null", field, idx)
		}
	}
	return nil
}

func isJSONObject(raw []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{"))
}

func (pck *Package) renderProvisioners(model map[string]interface{}, renderer *tmpl.PackageRenderer) ([]kv1alpha1.ReleaseProvisioner, error) {
	provisioners := make([]kv1alpha1.ReleaseProvisioner, 0)
	if err := renderer.RenderInto(pck.templates.provisioners, model, &provisioners); err != nil {
		return nil, fmt.Errorf("could not render 'provisioners' template: %w", err)
	}
	if provisioners == nil {
		provisioners = make([]kv1alpha1.ReleaseProvisioner, 0)
	}
	if len(provisioners) > MaxPackageProvisioners {
		return nil, fmt.Errorf("provisioners exceed the maximum of %d entries", MaxPackageProvisioners)
	}
	type provisionerKey struct {
		name     string
		contract string
	}
	declared := make(map[provisionerKey]struct{}, len(provisioners))
	totalBytes := 0
	for idx, p := range provisioners {
		if p.Name == "" || p.Contract == "" || len(p.Namespaces) == 0 {
			return nil, fmt.Errorf("provisioners[%d]: 'name', 'contract' and 'namespaces' are required", idx)
		}
		if len(p.Name) > MaxProvisionerNameLen || len(p.Contract) > MaxProvisionerNameLen {
			return nil, fmt.Errorf("provisioners[%d]: 'name' and 'contract' must not exceed %d bytes", idx, MaxProvisionerNameLen)
		}
		if len(p.Namespaces) > MaxProvisionerNamespaces {
			return nil, fmt.Errorf("provisioners[%d]: 'namespaces' exceeds the maximum of %d entries", idx, MaxProvisionerNamespaces)
		}
		entryBytes := len(p.Name) + len(p.Contract) + 64
		for _, ns := range p.Namespaces {
			if len(validation.IsDNS1123Label(ns)) > 0 {
				return nil, fmt.Errorf("provisioners[%d]: invalid namespace name in 'namespaces'", idx)
			}
			entryBytes += len(ns) + 4
		}
		if p.Values != nil {
			if !isJSONObject(p.Values.Raw) {
				return nil, fmt.Errorf("provisioners[%d]: 'values' must be an object", idx)
			}
			entryBytes += len(p.Values.Raw)
		}
		if entryBytes > MaxProvisionersTotalBytes-totalBytes {
			return nil, fmt.Errorf("provisioners exceed the maximum total size of %d bytes", MaxProvisionersTotalBytes)
		}
		totalBytes += entryBytes
		key := provisionerKey{name: p.Name, contract: p.Contract}
		if _, ok := declared[key]; ok {
			return nil, fmt.Errorf("provisioners[%d]: provisioner '%s' of contract '%s' is declared twice", idx, p.Name, p.Contract)
		}
		declared[key] = struct{}{}
	}
	return provisioners, nil
}
