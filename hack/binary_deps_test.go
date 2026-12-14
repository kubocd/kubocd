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

package hack

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func matchesDependencyPath(candidate, prefix string) bool {
	return candidate == prefix || strings.HasPrefix(candidate, prefix+"/")
}

func TestBinaryDependencyBoundaries(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	controllerForbiddenModules := []string{
		"helm.sh/helm/v4",
		"github.com/go-git/go-git/v5",
		"oras.land/oras-go/v2",
		"github.com/mittwald/go-helm-client",
		"github.com/olekukonko/tablewriter",
		"github.com/tetratelabs/wazero",
		"github.com/extism/go-sdk",
		"k8s.io/kubectl",
		"k8s.io/cli-runtime",
	}

	webhookForbiddenModules := append(append([]string(nil), controllerForbiddenModules...),
		"github.com/Masterminds/sprig/v3",
		"github.com/Masterminds/semver/v3",
		"github.com/xeipuuv/gojsonschema",
		"github.com/fluxcd/helm-controller/api",
	)

	cases := []struct {
		target           string
		requireImport    string
		forbiddenModules []string
		forbiddenImports []string
	}{
		{
			target:           "./cmd/kubocd-controller",
			requireImport:    "kubocd/internal/controller",
			forbiddenModules: controllerForbiddenModules,
			forbiddenImports: []string{
				"kubocd/internal/webhook",
				"kubocd/cmd/kubocd",
				"kubocd/cmd/kubocd-webhook",
			},
		},
		{
			target:           "./cmd/kubocd-webhook",
			requireImport:    "kubocd/internal/webhook/v1alpha1",
			forbiddenModules: webhookForbiddenModules,
			forbiddenImports: []string{
				"kubocd/internal/controller",
				"kubocd/internal/tmpl",
				"kubocd/internal/kubopackage",
				"kubocd/internal/kuboschema",
				"kubocd/internal/configstore",
				"kubocd/internal/rolestore",
				"kubocd/cmd/kubocd",
				"kubocd/cmd/kubocd-controller",
			},
		},
		{
			target:        "./cmd/kubocd",
			requireImport: "kubocd/cmd/kubocd/cmd",
			forbiddenImports: []string{
				"kubocd/internal/webhook",
				"kubocd/cmd/kubocd-controller",
				"kubocd/cmd/kubocd-webhook",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			cmd := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}|{{if .Module}}{{.Module.Path}}{{end}}", tc.target)
			cmd.Dir = repoRoot
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("go list -deps %s failed: %v\n%s", tc.target, err, stderr.String())
			}

			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			if len(lines) == 0 || (len(lines) == 1 && lines[0] == "") {
				t.Fatalf("go list -deps %s returned empty output", tc.target)
			}

			seenRequired := false
			for _, line := range lines {
				importPath, modulePath, ok := strings.Cut(line, "|")
				if !ok {
					t.Fatalf("unexpected go list line %q", line)
				}
				if importPath == tc.requireImport {
					seenRequired = true
				}
				for _, forbiddenMod := range tc.forbiddenModules {
					if matchesDependencyPath(modulePath, forbiddenMod) {
						t.Errorf("%s linked forbidden module %q via package %q", tc.target, modulePath, importPath)
					}
				}
				for _, forbiddenImp := range tc.forbiddenImports {
					if matchesDependencyPath(importPath, forbiddenImp) {
						t.Errorf("%s linked forbidden internal package %q", tc.target, importPath)
					}
				}
			}
			if !seenRequired {
				t.Fatalf("%s dependency list did not include expected package %q", tc.target, tc.requireImport)
			}
		})
	}
}
