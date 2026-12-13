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
package controller

import (
	"strings"
	"testing"
)

// parametersPackage takes the string parameters v and w.
const parametersPackage = `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
schema:
  parameters:
    properties:
      v:
        type: string
      w:
        type: string
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`

// emoji is U+1F600, replacement U+FFFD, and nextLine U+0085, a line break of
// YAML that JSON lets a string hold as it is.
const (
	emoji       = string(rune(0x1F600))
	nextLine    = string(rune(0x85))
	replacement = string(rune(0xFFFD))
)

// parameterV renders the parameters given in their stored JSON form, and
// returns the parameter v.
func parameterV(t *testing.T, parameters string) (interface{}, error) {
	t.Helper()
	kcontext := map[string]interface{}{"a": "app", "b": "example.com", "apos": "it's", "nl": "line1\nline2", "lt": "<"}
	result, err := HandleParameters(newTestRelease("demo", parameters), kcontext, newTestStore(t),
		newTestPackage(t, parametersPackage))
	if err != nil {
		return nil, err
	}
	return result["v"], nil
}

func TestParametersThatRenderAsStoredRenderTheSame(t *testing.T) {
	cases := map[string]struct{ parameters, want string }{
		"action":                     {`{"v":"{{ .Context.a }}"}`, "app"},
		"backslash char constant":    {`{"v":"{{ '\\\\' }}{{/* ' */}}"}`, "92"},
		"newline char constant":      {`{"v":"{{ '\\n' }}"}`, "10"},
		"char constant":              {`{"v":"{{ if eq (index .Context.a 0) 'a' }}yes{{ end }}"}`, "yes"},
		"raw string":                 {"{\"v\":\"{{ `a\\\\b\\\"c` }}\"}", `a\b"c`},
		"raw string holding }}":      {"{\"v\":\"{{ `}}` }}\"}", "}}"},
		"raw string compared":        {"{\"v\":\"{{ if eq `\\u003c` .Context.lt }}yes{{ end }}\"}", "yes"},
		"backslash outside actions":  {`{"v":"x\\y {{ .Context.a }}"}`, `x\y app`},
		"apostrophe in a value":      {`{"v":"{{ .Context.apos }}"}`, "it's"},
		"newline in a value":         {`{"v":"{{ .Context.nl }}"}`, "line1\nline2"},
		"comment holding quotes":     {`{"v":"{{/* a \"comment\" */}}{{ .Context.a }}"}`, "app"},
		"trim markers and escapes":   {"{\"v\":\"{{- .Context.a -}} \\u003ctag\\u003e\"}", "app<tag>"},
		"negative number":            {`{"v":"{{-3}}"}`, "-3"},
		"adjacent actions":           {`{"v":"{{ .Context.a }}{{ .Context.b }}"}`, "appexample.com"},
		"literal text with a quote":  {`{"v":"say \"{{ .Context.a }}\""}`, `say "app"`},
		"comment after trim marker":  {`{"v":"{{- /* \" */ -}}x"}`, "x"},
		"number written as a string": {`{"v":"{{ 3 }}"}`, "3"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := parameterV(t, c.parameters)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("got v = %q, want %q", got, c.want)
			}
		})
	}
}

func TestAnActionOfMapWrittenParametersCanQuoteAString(t *testing.T) {
	cases := map[string]struct{ parameters, want string }{
		"printf":                      {`{"v":"{{ printf \"%s.%s\" .Context.a .Context.b }}"}`, "app.example.com"},
		"}} in a quoted string":       {`{"v":"{{ \"}}\" }}"}`, "}}"},
		"variable":                    {`{"v":"{{ $x := \"v\" }}{{ $x }}"}`, "v"},
		"newline inside an action":    {`{"v":"{{ printf \"%s\"\n.Context.a }}"}`, "app"},
		"escaped HTML characters":     {"{\"v\":\"{{ printf \\\"\\u003c%s\\u003e\\\" .Context.a }}\"}", "<app>"},
		"emoji as the API returns it": {"{\"v\":\"{{ printf \\\"%s " + emoji + "\\\" .Context.a }}\"}", "app " + emoji},
		"escaped U+FFFD":              {"{\"v\":\"{{ printf \\\"%s \\ufffd\\\" .Context.a }}\"}", "app " + replacement},
		"U+FFFD written as it is":     {"{\"v\":\"{{ printf \\\"%s " + replacement + "\\\" .Context.a }}\"}", "app " + replacement},
		"raw string compared":         {"{\"v\":\"{{ if eq `say \\\"hi\\\"` (printf \\\"say %q\\\" \\\"hi\\\") }}yes{{ end }}\"}", "yes"},
		"comment after a tab":         {`{"v":"{{-\t/* \" }} */ -}}{{ \"ok\" }}"}`, "ok"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := parameterV(t, c.parameters)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("got v = %q, want %q", got, c.want)
			}
		})
	}
}

// Under leaf-only parameter rendering, JSON escapes are decoded before Go
// template evaluation, so valid escapes inside actions render cleanly while
// cross-string template blocks, structural injection payloads, and non-object
// parameters are rejected or kept strictly inside the target string leaf.
func TestLeafOnlyParameterRenderingBlocksInjection(t *testing.T) {
	t.Run("escapes inside actions work cleanly", func(t *testing.T) {
		cases := map[string]struct{ parameters, want string }{
			"backslash in both strings": {"{\"v\":\"{{ eq `a\\\\b` \\\"a\\\\\\\\b\\\" }}\"}", "true"},
			"escaped quote":             {`{"v":"{{ len \"a\\\"}}\" }}"}`, "4"},
			"Go escape":                 {`{"v":"{{ printf \"%s\\n\" .Context.a }}"}`, "app\n"},
			"newline in a raw string":   {"{\"v\":\"{{ printf \\\"%s\\\" `a\\nb` }}\"}", "a\nb"},
			"tab in a quoted string":    {`{"v":"{{ printf \"a\tb\" }}"}`, "a\tb"},
			"line break written as is":  {"{\"v\":\"{{ printf \\\"a" + nextLine + "b\\\" }}\"}", "a" + nextLine + "b"},
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				got, err := parameterV(t, c.parameters)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != c.want {
					t.Fatalf("got v = %q, want %q", got, c.want)
				}
			})
		}
	})

	t.Run("cross-string template block is rejected", func(t *testing.T) {
		if _, err := parameterV(t, `{"v":"{{ if true }}x","w":"{{ end }}"}`); err == nil {
			t.Fatal("expected error for template action spanning two JSON strings")
		}
	})

	t.Run("context payload cannot inject sibling keys or alter types", func(t *testing.T) {
		payload := `","w":"injected","extra":true`
		yamlPayload := "ok\nw: injected\nextra: true"
		for name, injected := range map[string]string{"json breakout": payload, "yaml breakout": yamlPayload} {
			t.Run(name, func(t *testing.T) {
				kcontext := map[string]interface{}{"a": injected}
				result, err := HandleParameters(newTestRelease("demo", `{"v":"{{ .Context.a }}","w":"safe"}`), kcontext,
					newTestStore(t), newTestPackage(t, parametersPackage))
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if result["v"] != injected {
					t.Fatalf("got v = %q, want %q", result["v"], injected)
				}
				if result["w"] != "safe" {
					t.Fatalf("got w = %q, want %q", result["w"], "safe")
				}
				if _, exists := result["extra"]; exists {
					t.Fatalf("unexpected injected key 'extra' in result: %v", result)
				}
			})
		}
	})

	t.Run("map keys are never templated", func(t *testing.T) {
		raw := []byte(`{"{{ .Context.a }}":"{{ .Context.b }}"}`)
		out, err := renderParametersObject(raw, map[string]interface{}{"Context": map[string]interface{}{"a": "v", "b": "val"}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, ok := out["v"]; ok {
			t.Fatalf("map key was templated unexpectedly: %v", out)
		}
		if out["{{ .Context.a }}"] != "val" {
			t.Fatalf("expected literal key with rendered value, got %v", out)
		}
	})

	t.Run("non-object parameters are rejected", func(t *testing.T) {
		for _, raw := range []string{`"v: hello"`, `[1,2,3]`, `42`, `true`} {
			if _, err := renderParametersObject([]byte(raw), map[string]interface{}{}); err == nil {
				t.Fatalf("expected error for non-object parameters %s", raw)
			}
		}
	})
}

func TestAnActionAsWrittenStillCallsOnlyTheFunctionsOfTheList(t *testing.T) {
	_, err := parameterV(t, `{"v":"{{ printf \"%s\" now }}"}`)
	if err == nil || !strings.Contains(err.Error(), `function "now" not defined`) {
		t.Fatalf("got error %v, want the function refused", err)
	}
}
