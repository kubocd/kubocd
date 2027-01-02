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
	"kubocd/internal/cache"
	"kubocd/internal/configstore"
	"kubocd/internal/kuboschema"
	"kubocd/internal/tmpl"
	"regexp"
	"strings"
	"time"
)

type PckContainer struct {
	insertionTime     time.Time
	Package           *Package               `json:"package"` // The groomed version
	Revision          string                 `json:"revision"`
	Status            *Status                `json:"status"`
	DefaultParameters map[string]interface{} `json:"defaultParameters"`
	DefaultContext    map[string]interface{} `json:"defaultContext"`
	ParameterSchema   *kuboschema.Schema     `json:"parameterSchema"`
	ContextSchema     *kuboschema.Schema     `json:"contextSchema"`
	// The connectionRef declarations of both schemas
	ParamConnectionDecls   []kuboschema.ConnectionDecl `json:"paramConnectionDecls,omitempty"`
	ContextConnectionDecls []kuboschema.ConnectionDecl `json:"contextConnectionDecls,omitempty"`
	// The claim declarations of the parameters
	ParamClaimDecls []kuboschema.ClaimDecl `json:"paramClaimDecls,omitempty"`
}

var _ cache.Entry = &PckContainer{}

func (p *PckContainer) GetInsertionTime() time.Time {
	return p.insertionTime
}

func (p *PckContainer) SetInsertionTime(t time.Time) {
	p.insertionTime = t
}

func (p *PckContainer) String() string {
	return fmt.Sprintf("Package %s:%s (%s)", p.Package.Name, p.Package.Tag, p.Revision)
}

var revisionDigestPattern = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

// ExtractRevisionDigest validates revision (for example "0.1.1@sha256:<hex>")
// and returns the lowercase hex digest prefix (12 chars) and full hex digest.
func ExtractRevisionDigest(revision string) (shortDigest string, fullDigest string, err error) {
	_, digestPart, ok := strings.Cut(revision, ":")
	if !ok || !revisionDigestPattern.MatchString(digestPart) {
		return "", "", fmt.Errorf("invalid package revision digest format")
	}
	return digestPart[:12], digestPart, nil
}

func (p *PckContainer) SetPackage(pck *Package, status *Status, revision string, configStore configstore.Configuration, functions tmpl.Functions) error {
	cfg := configstore.Snapshot(configStore)
	shortDigest, _, err := ExtractRevisionDigest(revision)
	if err != nil {
		return err
	}
	p.Package = pck
	p.Revision = shortDigest
	p.Status = status
	err = p.Package.Groom(cfg, functions)
	if err != nil {
		return err
	}
	// Extensions are only preserved for CLI tooling via Package.Groom; drop them
	// from cached controller containers so unreferenced metadata cannot bloat RAM.
	pck.Extensions = nil
	if pck.Schema != nil {
		var paramTree, contextTree map[string]interface{}
		if pck.paramSchema != nil {
			p.ParameterSchema = pck.paramSchema
			paramTree = p.ParameterSchema.Decoded()
			pck.Schema.Parameters = paramTree
		}
		if pck.contextSchema != nil {
			p.ContextSchema = pck.contextSchema
			contextTree = p.ContextSchema.Decoded()
			pck.Schema.Context = contextTree
		}
		p.DefaultParameters, err = kuboschema.Defaulter(paramTree)
		if err != nil {
			return fmt.Errorf("defaultParameters: %w", err)
		}
		p.DefaultContext, err = kuboschema.Defaulter(contextTree)
		if err != nil {
			return fmt.Errorf("defaultContext: %w", err)
		}
		p.ParamConnectionDecls, err = kuboschema.CollectConnectionDecls(paramTree, false)
		if err != nil {
			return fmt.Errorf("schema.parameters: %w", err)
		}
		p.ContextConnectionDecls, err = kuboschema.CollectConnectionDecls(contextTree, true)
		if err != nil {
			return fmt.Errorf("schema.context: %w", err)
		}
		p.ParamClaimDecls, err = kuboschema.CollectClaimDecls(paramTree, false)
		if err != nil {
			return fmt.Errorf("schema.parameters: %w", err)
		}
		if _, err = kuboschema.CollectClaimDecls(contextTree, true); err != nil {
			return fmt.Errorf("schema.context: %w", err)
		}
	} else {
		p.DefaultParameters = map[string]interface{}{}
		p.DefaultContext = map[string]interface{}{}
	}
	return nil
}

// CacheWeight returns the effective memory weight of the compiled package container
// for PackageCache accounting, preventing small YAML manifests with expanded
// TemplateHeader ASTs or compiled regexes from under-reporting their footprint.
func (p *PckContainer) CacheWeight(rawManifestBytes int64) int64 {
	if p == nil || p.Package == nil {
		return rawManifestBytes
	}
	// text/template retains both parse.Tree.text and parse.TextNode.Text (2x source bytes)
	// in addition to parsed non-text AST nodes.
	weight := rawManifestBytes + int64(p.Package.parsedASTNodes)*256 + int64(p.Package.parsedTemplateBytes)*2
	if p.ParameterSchema != nil {
		weight += p.ParameterSchema.Weight()
	}
	if p.ContextSchema != nil {
		weight += p.ContextSchema.Weight()
	}
	return weight
}

func (p *PckContainer) ValidateParameters(params map[string]interface{}) error {
	if p.ParameterSchema == nil {
		return nil
	}
	validate, err := p.ParameterSchema.Validate(params)
	if err != nil {
		return err
	}
	if !validate.Valid() {
		return fmt.Errorf("parameters schema validation error: %s", SchemaError(validate, p.ParameterSchema.Decoded(), params))
	}
	return nil
}

func (p *PckContainer) ValidateContext(context map[string]interface{}) error {
	if p.ContextSchema == nil {
		return nil
	}
	validate, err := p.ContextSchema.Validate(context)
	if err != nil {
		return err
	}
	if !validate.Valid() {
		return fmt.Errorf("context schema validation error: %s", SchemaError(validate, p.ContextSchema.Decoded(), context))
	}
	return nil
}
