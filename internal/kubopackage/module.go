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
	"fmt"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"kubocd/internal/misc"
	"kubocd/internal/tmpl"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Module struct {
	// required:true
	// default: id<idx>
	Name string `json:"name,omitempty"`
	// required:true
	// default: HelmChart
	Type   string `json:"type,omitempty"` // HelmChart or Package
	Source struct {
		// Only for HelmChart
		HelmRepository *struct {
			// required:true
			Url string `json:"url"`
			// required:true
			Chart   string `yaml:"chart" json:"chart"`
			Version string `json:"version,omitempty"`
		} `json:"helmRepository,omitempty"`
		Oci *struct {
			// required:true
			Repository string `json:"repository"`
			// required:true
			Tag      string `json:"tag"`
			Insecure bool   `json:"insecure"`
		} `json:"oci,omitempty"`
		Git *struct {
			// required:true
			Url    string `json:"url"`
			Branch string `json:"branch,omitempty"`
			Tag    string `json:"tag,omitempty"`
			// The folder where is located 'Chart.yaml'
			// required:true
			Path string `json:"path"`
			// We filter files to only include chart content, as defined by https://helm.sh/docs/v3/topics/charts
			// Some helm charts require extra files to be included. (i.e argo-workflows community helm chart)
			// This defines a list of prefix for files which should also be included. This starting from the `Path` referenced above
			// and with a leading '/'.
			ExtraFilePrefixes []string `json:"extraFilePrefixes,omitempty"`
		} `json:"git,omitempty"`
		Local *struct {
			Path string `json:"path"`
		} `json:"local,omitempty"`
	} `yaml:"source" json:"source"`
	// For Type == Package
	Parameters KcdTemplateMap `json:"parameters,omitempty"`
	// For Type == HelmChart
	Values KcdTemplateMap `json:"values,omitempty"`
	// Rendered value must be a Map, which will be applied on top of fluxCD helmRelease.spec
	SpecPatch KcdTemplateMap `json:"specPatch,omitempty"`
	// Define the strategy to use in case of Helm deployment failure. Strategies are defined in the KuboCD global configuration.
	// May be overridden at the release level
	OnFailureStrategy KcdTemplateString `json:"onFailureStrategy,omitempty"`
	// Will be set as spec.timeout of the generated HelmRelease, thus providing timeout on Helm deployment.
	// May be overridden at the release level
	// Default from the KuboCD global configuration, or '2m'
	Timeout KcdTemplateDuration `json:"timeout,omitempty"`
	// Will be set as spec.interval of the generated HelmRelease, interval at which to reconcile the Helm release.
	// May be overridden at the release level
	// Default from the KuboCD global configuration, or '30m'
	Interval KcdTemplateDuration `json:"interval,omitempty"`
	// Default: {{ .Release.spec.targetNamespace }}
	TargetNamespace KcdTemplateString `json:"targetNamespace,omitempty"`
	// Default: "true"
	Enabled KcdTemplateBool `json:"enabled,omitempty"`
	// Intra-package dependency. List of module names
	DependsOn KcdTemplateStringList `json:"dependsOn,omitempty"`
	// ------------------- Private part
	templates *moduleTemplates
}

func (m *Module) groom(pck *Package, idx int, configStore configstore.ConfigStore, functions tmpl.Functions) error {
	if m.Name == "" {
		m.Name = fmt.Sprintf("module%02d", idx)
	}
	if m.Type == "" {
		m.Type = global.HelmChartType
		//return fmt.Errorf("module type is required")
	}
	if m.Type != global.HelmChartType && m.Type != global.PackageType {
		return fmt.Errorf("'type' must be %s or %s (is '%s')", global.HelmChartType, global.PackageType, m.Type)
	}
	if misc.IsZero(m.TargetNamespace) {
		m.TargetNamespace = "{{.Release.spec.targetNamespace}}"
	}
	//if m.Enabled == "" {
	//	m.Enabled = "true"
	//}
	if misc.IsZero(m.Timeout) {
		if configStore == nil {
			// When used in packaging
			m.Timeout = "2m0s"
		} else {
			m.Timeout = KcdTemplateDuration(configStore.GetDefaultHelmTimeout().String())
		}
	}
	if misc.IsZero(m.Interval) {
		if configStore == nil {
			// When used in packaging
			m.Interval = "30m0s"
		} else {
			m.Interval = KcdTemplateDuration(configStore.GetDefaultHelmInterval().String())
		}
	}
	// Normalize
	if m.DependsOn == nil {
		m.DependsOn = []string{}
	}
	x := misc.CountNonZero(m.Source.HelmRepository, m.Source.Oci, m.Source.Git, m.Source.Local)
	if x != 1 {
		return fmt.Errorf("one and only one of 'helmRepository', 'git', 'loacl' and 'oci' should be set")
	}
	if m.Source.HelmRepository != nil {
		x := misc.CountNonZero(m.Source.HelmRepository.Url, m.Source.HelmRepository.Chart, m.Source.HelmRepository.Version)
		if x != 3 {
			return fmt.Errorf("'url', 'chart' and 'version' should be set for 'source.helmRepository")
		}
	}
	if m.Source.Oci != nil {
		x := misc.CountNonZero(m.Source.Oci.Repository, m.Source.Oci.Tag)
		if x != 2 {
			return fmt.Errorf("both 'repository' and 'tag' should be set for 'source.oci")
		}
	}
	if m.Source.Git != nil {
		if m.Source.Git.Url == "" {
			return fmt.Errorf("'url' should be set for 'source.git'")
		}
		if m.Source.Git.Path == "" {
			return fmt.Errorf("'path' should be set for 'source.git'")
		}
		x := misc.CountNonZero(m.Source.Git.Branch, m.Source.Git.Tag)
		if x != 1 {
			return fmt.Errorf("one and only one of 'branch' and 'tag' should be set for 'source.git'")
		}
	}
	if m.Type == global.PackageType && !misc.IsZero(m.Values) {
		return fmt.Errorf("'values' should not be defined for 'type.Package'")

	}
	if m.Type == global.HelmChartType && !misc.IsZero(m.Parameters) {
		return fmt.Errorf("'parameters' should not be defined for 'type.HelmChart'")
	}
	return m.parseTemplates(pck.TemplateHeader, functions)
}

// parseTemplates parses the templates of the module, each prefixed by header.
func (m *Module) parseTemplates(header string, functions tmpl.Functions) error {
	m.templates = &moduleTemplates{}
	var err error
	m.templates.parameters, err = tmpl.NewFromAny("", m.Parameters, header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'parameters' template: %w", err)
	}
	m.templates.values, err = tmpl.NewFromAny("", m.Values, header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'values' template: %w", err)
	}
	m.templates.specPatch, err = tmpl.NewFromAny("", m.SpecPatch, header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'specPatch' template: %w", err)
	}
	m.templates.timeout, err = tmpl.New("", string(m.Timeout), header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'timeout' template: %w", err)
	}
	m.templates.interval, err = tmpl.New("", string(m.Interval), header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'interval' template: %w", err)
	}
	m.templates.targetNamespace, err = tmpl.New("", string(m.TargetNamespace), header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'targetNamespace' template: %w", err)
	}
	m.templates.enabled, err = tmpl.New("", string(m.Enabled), header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'enabled' template: %w", err)
	}
	if err := rejectNilListElements("dependsOn", m.DependsOn); err != nil {
		return err
	}
	m.templates.dependsOn, err = tmpl.NewFromAny("", m.DependsOn, header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'dependsOn' template: %w", err)
	}
	m.templates.onFailureStrategy, err = tmpl.New("", string(m.OnFailureStrategy), header, functions)
	if err != nil {
		return fmt.Errorf("could not parse 'onFailureStrategy' template: %w", err)
	}
	return nil
}

type moduleTemplates struct {
	parameters        tmpl.Tmpl
	values            tmpl.Tmpl
	specPatch         tmpl.Tmpl
	targetNamespace   tmpl.Tmpl
	enabled           tmpl.Tmpl
	dependsOn         tmpl.Tmpl
	timeout           tmpl.Tmpl
	interval          tmpl.Tmpl
	onFailureStrategy tmpl.Tmpl
}

// ModuleRendered object is a proxy for module. Aim is to concentrate all error detection in its constructor
// Standard way should be to hev Getters on module object.
// But each getter may generate an error, thus complicate the code.
type ModuleRendered struct {
	Parameters        map[string]interface{}
	Values            map[string]interface{}
	SpecPatch         map[string]interface{}
	TargetNamespace   string
	Enabled           bool
	DependsOn         []string
	Timeout           metav1.Duration
	Interval          metav1.Duration
	OnFailureStrategy string
}

var createNamespacePatch = map[string]interface{}{
	"install": map[string]interface{}{
		"createNamespace": true,
	},
}

func (m *Module) Render(model map[string]interface{}) (*ModuleRendered, error) {
	return m.renderWith(model, tmpl.NewPackageRenderer())
}

func (m *Module) renderWith(model map[string]interface{}, renderer *tmpl.PackageRenderer) (*ModuleRendered, error) {
	mr := &ModuleRendered{}
	var err error
	mr.Parameters, err = renderer.RenderToMap(m.templates.parameters, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'parameters' template: %w", err)
	}
	mr.Values, err = renderer.RenderToMap(m.templates.values, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'values' template: %w", err)
	}
	mr.SpecPatch, err = renderer.RenderToMap(m.templates.specPatch, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'specPatch' template: %w", err)
	}
	mr.Timeout, err = renderer.RenderToDuration(m.templates.timeout, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'timeout' template: %w", err)
	}
	mr.Interval, err = renderer.RenderToDuration(m.templates.interval, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'interval' template: %w", err)
	}
	mr.TargetNamespace, err = renderer.RenderToSingleLine(m.templates.targetNamespace, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'targetNamespace' template: %w", err)
	}
	mr.Enabled, err = renderer.RenderToBool(m.templates.enabled, model, true)
	if err != nil {
		return nil, fmt.Errorf("could not render 'enabled' template: %w", err)
	}
	mr.DependsOn, err = renderer.RenderToStringList(m.templates.dependsOn, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'dependsOn' template: %w", err)
	}
	if releaseMap, ok := model["Release"].(map[string]interface{}); ok {
		if specMap, ok := releaseMap["spec"].(map[string]interface{}); ok {
			if createNS, ok := specMap["createNamespace"].(bool); ok && createNS {
				mr.SpecPatch = misc.MergeMaps(mr.SpecPatch, createNamespacePatch)
			}
		}
	}
	mr.OnFailureStrategy, err = renderer.RenderToSingleLine(m.templates.onFailureStrategy, model)
	if err != nil {
		return nil, fmt.Errorf("could not render 'onFailureStrategy' template: %w", err)
	}

	// Remove empty values on some rendered stuff
	mr.Values = misc.Prune(mr.Values)
	mr.SpecPatch = misc.Prune(mr.SpecPatch)

	return mr, nil
}
