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

package cmd

import (
	"kubocd/internal/tmpl"
	"strconv"
	"strings"
	"testing"
)

func TestAllowDNSLookupsIsOffByDefault(t *testing.T) {
	flag := renderCmd.PersistentFlags().Lookup("allowDNSLookups")
	if flag == nil || flag.DefValue != strconv.FormatBool(false) {
		t.Errorf("%s: got flag %v, want --allowDNSLookups off by default", renderCmd.Name(), flag)
	}
}

func TestRenderGivesItsDNSPolicyToPackageTemplates(t *testing.T) {
	t.Cleanup(func() { renderParams.allowDNSLookups = false })
	for _, args := range [][]string{nil, {"--allowDNSLookups"}} {
		renderParams.allowDNSLookups = false
		if err := renderCmd.PersistentFlags().Parse(args); err != nil {
			t.Fatal(err)
		}
		tt, err := tmpl.New("", `{{ resolveDNS "127.0.0.1" }}`, "", renderPackageFunctions())
		if err != nil {
			t.Fatal(err)
		}
		got, err := tt.RenderToText(map[string]interface{}{})
		if args == nil {
			if want := "resolveDNS is disabled by platform policy"; err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("without the flag: got %q (%v), want an error containing %q", got, err, want)
			}
		} else if err != nil || got != "127.0.0.1" {
			t.Errorf("with the flag: got %q (%v), want 127.0.0.1", got, err)
		}
	}
}
