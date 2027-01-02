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
package tmpl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"maps"
	"net"
	"runtime"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/Masterminds/sprig/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// Changing these lists changes what Release and package templates can do.
var expectedReleaseFunctions = []string{
	"add", "add1", "all", "any", "atoi", "b64dec", "b64enc",
	"camelcase", "coalesce", "contains", "default",
	"div", "divf", "empty", "fail", "first", "float64",
	"get", "hasKey", "hasPrefix", "hasSuffix", "imageRedirect", "indent",
	"int", "int64", "join", "kebabcase", "keys", "kindIs", "kindOf", "last",
	"lower", "max", "min", "mod", "mul", "mulf", "nindent",
	"nospace", "quote", "repeat", "replace",
	"required", "sha256sum", "snakecase",
	"sub", "substr", "ternary", "title", "toJson", "toYaml",
	"trim", "trimAll", "trimPrefix", "trimSuffix", "trunc",
	"upper", "urlParse",
}

// packageOnlyFunctions are available to package templates, never to Release
// parameters.
var packageOnlyFunctions = []string{
	"append", "compact", "concat", "deepEqual", "dict", "dig",
	"fromJson", "fromYaml", "has", "list", "omit", "prepend",
	"regexMatch", "regexReplaceAll", "resolveDNS", "semverCompare",
	"seq", "set", "sortAlpha", "split", "splitList", "splitn",
	"uniq", "until", "untilStep", "without",
}

// releaseOverriddenBuiltins are text/template builtins replaced in ReleaseFunctions.
var releaseOverriddenBuiltins = []string{"print", "printf", "println"}

// packageOverriddenBuiltins are text/template builtins replaced in PackageFunctions.
var packageOverriddenBuiltins = []string{"html", "js", "print", "printf", "println", "urlquery"}

func functionNames(f Functions) []string {
	return slices.Sorted(maps.Keys(f.funcs))
}

func sortedCopy(lists ...[]string) []string {
	return slices.Sorted(slices.Values(slices.Concat(lists...)))
}

func TestFunctionListIsFrozen(t *testing.T) {
	sets := map[string]struct {
		functions Functions
		want      []string
	}{
		"release":              {ReleaseFunctions(), sortedCopy(expectedReleaseFunctions, releaseOverriddenBuiltins)},
		packageFunctionSetName: {PackageFunctions(false), sortedCopy(expectedReleaseFunctions, packageOnlyFunctions, packageOverriddenBuiltins)},
		"package with DNS set": {PackageFunctions(true), sortedCopy(expectedReleaseFunctions, packageOnlyFunctions, packageOverriddenBuiltins)},
	}
	for name, set := range sets {
		if got := functionNames(set.functions); !slices.Equal(got, set.want) {
			t.Errorf("%s functions differ from the frozen list\ngot:  %v\nwant: %v", name, got, set.want)
		}
	}
	for _, name := range packageOverriddenBuiltins {
		if _, err := template.New("").Parse(fmt.Sprintf("{{ %s }}", name)); err != nil {
			t.Errorf("%s is not a text/template builtin: %v", name, err)
		}
	}
}

func TestExcludedFunctionsAreRejected(t *testing.T) {
	excluded := []string{
		"env", "expandenv", "getHostByName", "now", "date", "dateInZone", "randAlphaNum",
		"randBytes", "uuidv4", "genPrivateKey", "genCA", "htpasswd", "derivePassword",
		"merge", "mergeOverwrite", "mustWithout", "unset", "pick", "values", "semver", "toStrings", "toString",
		"readFile", "lookup", "include", "tpl", "toToml", "fromYamlArray", "fromJsonArray",
	}
	allAllowed := sortedCopy(expectedReleaseFunctions, packageOnlyFunctions)
	for name := range sprig.TxtFuncMap() {
		if slices.Contains(allAllowed, name) {
			continue
		}
		// Skip the sprig names that are also text/template builtins
		if _, err := template.New("").Parse(fmt.Sprintf("{{ %s }}", name)); err == nil {
			continue
		}
		excluded = append(excluded, name)
	}
	check := func(set string, functions Functions, name string) {
		t.Helper()
		_, err := New("", fmt.Sprintf("value: {{ %s }}", name), "", functions)
		if err == nil {
			t.Errorf("%s: %s: parsing should fail", set, name)
			return
		}
		if want := fmt.Sprintf("function %q not defined", name); !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %s: error %q does not contain %q", set, name, err.Error(), want)
		}
	}
	for _, name := range excluded {
		check("release", ReleaseFunctions(), name)
		check(packageFunctionSetName, PackageFunctions(true), name)
	}
	for _, name := range packageOnlyFunctions {
		check("release", ReleaseFunctions(), name)
	}
}

func TestAllowedFunctionsWork(t *testing.T) {
	releaseCases := map[string]struct {
		text string
		want string
	}{
		"add":           {`{{ add 1 2 3 }}`, "6"},
		"add1":          {`{{ add1 2 }}`, "3"},
		"all":           {`{{ all true 1 "x" }}`, "true"},
		"any":           {`{{ any false "" "x" }}`, "true"},
		"atoi":          {`{{ atoi "42" }}`, "42"},
		"b64dec":        {`{{ b64dec "aGVsbG8=" }}`, "hello"},
		"b64enc":        {`{{ b64enc "hello" }}`, "aGVsbG8="},
		"camelcase":     {`{{ camelcase "hello_world" }}`, "HelloWorld"},
		"coalesce":      {`{{ coalesce "" .missing "x" }}`, "x"},
		"contains":      {`{{ contains "ell" "hello" }}`, "true"},
		"default":       {`{{ .missing | default "d" }}`, "d"},
		"div":           {`{{ div 7 2 }}`, "3"},
		"divf":          {`{{ divf 7 2 }}`, "3.5"},
		"empty":         {`{{ empty "" }}`, "true"},
		"fail":          {`{{ if false }}{{ fail "never" }}{{ end }}ok`, "ok"},
		"first":         {`{{ first .list }}`, "a"},
		"float64":       {`{{ float64 "1.5" }}`, "1.5"},
		"get":           {`{{ get .dict "a" }}`, "v"},
		"hasKey":        {`{{ hasKey .dict "a" }}`, "true"},
		"hasPrefix":     {`{{ hasPrefix "he" "hello" }}`, "true"},
		"hasSuffix":     {`{{ hasSuffix "lo" "hello" }}`, "true"},
		"imageRedirect": {`{{ (imageRedirect "quay.io/org/img:1.0" .).registry }}`, "quay.io"},
		"indent":        {`{{ indent 2 "a" }}`, "  a"},
		"int":           {`{{ int "42" }}`, "42"},
		"int64":         {`{{ int64 "42" }}`, "42"},
		"join":          {`{{ join "," .list }}`, "a,b"},
		"kebabcase":     {`{{ kebabcase "HelloWorld" }}`, "hello-world"},
		"keys":          {`{{ keys .dict | toJson }}`, `["a"]`},
		"kindIs":        {`{{ kindIs "map" .dict }}`, "true"},
		"kindOf":        {`{{ kindOf .dict }}`, "map"},
		"last":          {`{{ last .list }}`, "b"},
		"lower":         {`{{ lower "ABC" }}`, "abc"},
		"max":           {`{{ max 2 7 4 }}`, "7"},
		"min":           {`{{ min 4 2 3 }}`, "2"},
		"mod":           {`{{ mod 7 3 }}`, "1"},
		"mul":           {`{{ mul 2 3 4 }}`, "24"},
		"mulf":          {`{{ mulf 1.5 2 }}`, "3"},
		"nindent":       {`{{ nindent 2 "a" }}`, "\n  a"},
		"nospace":       {`{{ nospace "a b c" }}`, "abc"},
		"quote":         {`{{ quote "a" }}`, `"a"`},
		"repeat":        {`{{ repeat 3 "ab" }}`, "ababab"},
		"replace":       {`{{ replace "." "-" "a.b" }}`, "a-b"},
		"required":      {`{{ required "needed" "v" }}`, "v"},
		"sha256sum":     {`{{ sha256sum "a" }}`, "ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"},
		"snakecase":     {`{{ snakecase "HelloWorld" }}`, "hello_world"},
		"sub":           {`{{ sub 7 3 }}`, "4"},
		"substr":        {`{{ substr 1 4 "hello" }}`, "ell"},
		"ternary":       {`{{ ternary "y" "n" true }}`, "y"},
		"title":         {`{{ title "hello world" }}`, "Hello World"},
		"toJson":        {`{{ toJson .list }}`, `["a","b"]`},
		"toYaml":        {`{{ toYaml .dict }}`, "a: v"},
		"trim":          {`{{ trim "  a  " }}`, "a"},
		"trimAll":       {`{{ trimAll "-" "--a--" }}`, "a"},
		"trimPrefix":    {`{{ trimPrefix "v" "v1.0" }}`, "1.0"},
		"trimSuffix":    {`{{ trimSuffix ".csv" "data.csv" }}`, "data"},
		"trunc":         {`{{ trunc 3 "abcdef" }}`, "abc"},
		"upper":         {`{{ upper "abc" }}`, "ABC"},
		"urlParse":      {`{{ (urlParse "https://h:8443/p").host }}`, "h:8443"},
	}
	packageCases := map[string]struct {
		text string
		want string
	}{
		"append":          {`{{ append (list 1) 2 | toJson }}`, "[1,2]"},
		"compact":         {`{{ compact (list "a" "" "b") | toJson }}`, `["a","b"]`},
		"concat":          {`{{ concat (list 1) (list 2 3) | toJson }}`, "[1,2,3]"},
		"deepEqual":       {`{{ deepEqual (list 1 2) (list 1 2) }}`, "true"},
		"dict":            {`{{ dict "a" 1 | toJson }}`, `{"a":1}`},
		"dig":             {`{{ dig "a" "b" "none" (dict "a" (dict "b" "v")) }}`, "v"},
		"fromJson":        {`{{ (fromJson "{\"a\":\"b\"}").a }}`, "b"},
		"fromYaml":        {`{{ (fromYaml "a: b").a }}`, "b"},
		"has":             {`{{ has 2 (list 1 2) }}`, "true"},
		"list":            {`{{ list 1 2 | toJson }}`, "[1,2]"},
		"omit":            {`{{ omit (dict "a" 1 "b" 2) "a" | toJson }}`, `{"b":2}`},
		"prepend":         {`{{ prepend (list 2) 1 | toJson }}`, "[1,2]"},
		"regexMatch":      {`{{ regexMatch "^[a-z]+$" "hello" }}`, "true"},
		"regexReplaceAll": {`{{ regexReplaceAll "[0-9]" "a1b2" "-" }}`, "a-b-"},
		"semverCompare":   {`{{ semverCompare ">=1.2.0" "1.3.0" }}`, "true"},
		"seq":             {`{{ seq 1 2 5 }}`, "1 3 5"},
		"set":             {`{{ $d := dict }}{{ $_ := set $d "a" 1 }}{{ toJson $d }}`, `{"a":1}`},
		"sortAlpha":       {`{{ sortAlpha (list "b" "a") | toJson }}`, `["a","b"]`},
		"split":           {`{{ (split "." "a.b")._1 }}`, "b"},
		"splitList":       {`{{ splitList "." "a.b" | toJson }}`, `["a","b"]`},
		"splitn":          {`{{ (splitn "." 2 "a.b.c")._1 }}`, "b.c"},
		"uniq":            {`{{ uniq (list 1 1 2) | toJson }}`, "[1,2]"},
		"until":           {`{{ until 3 | toJson }}`, "[0,1,2]"},
		"untilStep":       {`{{ untilStep 1 7 2 | toJson }}`, "[1,3,5]"},
		"without":         {`{{ without (list "a" "b" "a" "c") "a" "c" | toJson }}`, `["b"]`},
	}
	if got, want := slices.Sorted(maps.Keys(releaseCases)), sortedCopy(expectedReleaseFunctions); !slices.Equal(got, want) {
		t.Fatalf("release test cases differ from the frozen list\ngot:  %v\nwant: %v", got, want)
	}
	wantPkgOnly := slices.DeleteFunc(slices.Clone(packageOnlyFunctions), func(s string) bool { return s == "resolveDNS" })
	if got, want := slices.Sorted(maps.Keys(packageCases)), sortedCopy(wantPkgOnly); !slices.Equal(got, want) {
		t.Fatalf("package-only test cases differ from the frozen list\ngot:  %v\nwant: %v", got, want)
	}
	model := map[string]interface{}{
		"list":            []interface{}{"a", "b"},
		"dict":            map[string]interface{}{"a": "v"},
		ImageRedirectsKey: ImageRedirectTable(nil),
	}
	for name, c := range releaseCases {
		t.Run("release/"+name, func(t *testing.T) {
			tt, err := New("", c.text, "", ReleaseFunctions())
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			got, err := tt.RenderToText(model)
			if err != nil {
				t.Fatalf("render error: %v", err)
			}
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
	for name, c := range packageCases {
		t.Run("package/"+name, func(t *testing.T) {
			tt, err := New("", c.text, "", PackageFunctions(false))
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			got, err := tt.RenderToText(model)
			if err != nil {
				t.Fatalf("render error: %v", err)
			}
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestWithoutInAirflowScope(t *testing.T) {
	text := `{{ append (without (splitList " " (.Context.oidc.scope | default "openid profile email groups")) "openid") "offline_access" | join " " | quote }}`
	cases := map[string]struct {
		oidc map[string]interface{}
		want string
	}{
		"no scope":       {map[string]interface{}{}, `"profile email groups offline_access"`},
		"explicit scope": {map[string]interface{}{"scope": "openid email"}, `"email offline_access"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", text, "", PackageFunctions(false))
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			got, err := tt.RenderToText(map[string]interface{}{
				"Context": map[string]interface{}{"oidc": c.oidc},
			})
			if err != nil {
				t.Fatalf("render error: %v", err)
			}
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestWithoutDoesNotModifyInput(t *testing.T) {
	without := PackageFunctions(false).funcs["without"].(func(interface{}, ...interface{}) ([]interface{}, error))
	input := []interface{}{"openid", "email", "openid", "groups"}
	want := slices.Clone(input)
	omit := []interface{}{"openid"}
	got, err := without(input, omit...)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []interface{}{"email", "groups"}) {
		t.Fatalf("got %v, want [email groups]", got)
	}
	if !slices.Equal(input, want) || !slices.Equal(omit, []interface{}{"openid"}) {
		t.Fatalf("without modified its arguments: input %v, omit %v", input, omit)
	}
	got[0] = "changed"
	if !slices.Equal(input, want) {
		t.Fatalf("result shares the input list storage: got %v, want %v", input, want)
	}
}

func TestWithoutRejectsNonListWithoutQuotingData(t *testing.T) {
	tt, err := New("", `{{ without .secret "openid" }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	secret := "private-scope-value"
	got, err := tt.RenderToText(map[string]interface{}{"secret": secret})
	if err == nil {
		t.Fatal("without accepted a non-list")
	}
	if got != "" || strings.Contains(err.Error(), secret) {
		t.Fatalf("failed render exposed data: output %q, error %v", got, err)
	}
	if want := "line 1, column 4: error calling without: without: the input must be a list"; err.Error() != want {
		t.Fatalf("got error %v, want %q", err, want)
	}
}

func TestFailAndRequiredReportTheAuthorMessage(t *testing.T) {
	cases := map[string]struct {
		text string
		want string
	}{
		"fail":                   {`{{ fail "the bucket is mandatory" }}`, "error calling fail: the bucket is mandatory"},
		"required, missing":      {`{{ required "a host is required" .missing }}`, "error calling required: a host is required"},
		"required, empty string": {`{{ required "a host is required" .empty }}`, "error calling required: a host is required"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", c.text, "", ReleaseFunctions())
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			_, err = tt.RenderToText(map[string]interface{}{"empty": ""})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got error %v, want one containing %q", err, c.want)
			}
		})
	}
}

func TestResolveDNSIsDisabledByDefault(t *testing.T) {
	tt, err := New("", `ip: {{ resolveDNS "localhost" }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatalf("a package calling resolveDNS must parse: %v", err)
	}
	_, err = tt.RenderToText(map[string]interface{}{})
	if want := "resolveDNS is disabled by platform policy"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got error %v, want one containing %q", err, want)
	}
}

func TestResolveDNSResolvesWhenAllowed(t *testing.T) {
	if _, err := net.LookupIP("localhost"); err != nil {
		t.Skipf("localhost does not resolve on this machine: %v", err)
	}
	tt, err := New("", `{{ resolveDNS "localhost" }}`, "", PackageFunctions(true))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	got, err := tt.RenderToText(map[string]interface{}{})
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	if ip := net.ParseIP(got); ip == nil || !ip.IsLoopback() {
		t.Fatalf("got %q, want a loopback address", got)
	}
}

func TestBuildFunctionsRejectsAnInconsistentList(t *testing.T) {
	src := template.FuncMap{"a": strings.ToUpper, "b": strings.ToLower}
	cases := map[string]struct {
		names []string
		extra template.FuncMap
		want  string
	}{
		"unknown name":     {[]string{"a", "c"}, nil, `"c" is not provided`},
		"name twice":       {[]string{"a", "a"}, nil, `"a" is listed twice`},
		"extra overriding": {[]string{"a"}, template.FuncMap{"a": strings.TrimSpace}, `"a" is defined twice`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := buildFunctions(src, c.names, c.extra)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got error %v, want one containing %q", err, c.want)
			}
		})
	}
}

func TestTextTemplateBuiltinsAreAvailable(t *testing.T) {
	packageText := `{{ printf "%s-%d" "a" 1 }} {{ len .l }} {{ index .l 0 }} {{ slice "abc" 1 }} ` +
		`{{ eq 1 1 }} {{ ne 1 2 }} {{ lt 1 2 }} {{ le 1 1 }} {{ gt 2 1 }} {{ ge 1 1 }} ` +
		`{{ and true false }} {{ or false true }} {{ not false }} {{ print "p" }} {{ println "q" }}` +
		`{{ html "<" }} {{ js "'" }} {{ urlquery "a b" }}`
	model := map[string]interface{}{"l": []string{"x"}}
	wantPackage := `a-1 1 x bc true true true true true true false true true p q
&lt; \' a+b`

	bare, err := template.New("").Parse(packageText)
	if err != nil {
		t.Fatalf("builtins need no FuncMap: %v", err)
	}
	buf := &bytes.Buffer{}
	if err := bare.Execute(buf, model); err != nil {
		t.Fatalf("render error: %v", err)
	}
	if buf.String() != wantPackage {
		t.Fatalf("got %q, want %q", buf.String(), wantPackage)
	}

	tt, err := New("", packageText, "", PackageFunctions(false))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	got, err := tt.RenderToText(model)
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	if got != wantPackage {
		t.Fatalf("got %q, want %q", got, wantPackage)
	}

	releaseText := `{{ printf "%s-%d" "a" 1 }} {{ len .l }} {{ index .l 0 }} ` +
		`{{ eq 1 1 }} {{ ne 1 2 }} {{ lt 1 2 }} {{ le 1 1 }} {{ gt 2 1 }} {{ ge 1 1 }} ` +
		`{{ and true false }} {{ or false true }} {{ not false }} {{ print "p" }} {{ println "q" }}`
	wantRelease := "a-1 1 x true true true true true true false true true p q\n"
	rt, err := New("", releaseText, "", ReleaseFunctions())
	if err != nil {
		t.Fatalf("release parse error: %v", err)
	}
	gotRelease, err := rt.RenderToText(model)
	if err != nil || gotRelease != wantRelease {
		t.Fatalf("release got %q (%v), want %q", gotRelease, err, wantRelease)
	}

	for _, forbidden := range []string{`{{ html "<" }}`, `{{ js "'" }}`, `{{ urlquery "a b" }}`, `{{ slice "abc" 1 }}`} {
		if _, err := New("", forbidden, "", ReleaseFunctions()); err == nil || !errors.Is(err, ErrLimit) {
			t.Errorf("release should reject builtin %s with ErrLimit, got %v", forbidden, err)
		}
	}
}

func TestKubocdToJsonOverridesSprig(t *testing.T) {
	toJson, ok := ReleaseFunctions().funcs["toJson"].(func(interface{}) (string, error))
	if !ok {
		t.Fatalf("toJson is not the KuboCD function: %T", ReleaseFunctions().funcs["toJson"])
	}
	if got, err := toJson(make(chan int)); err == nil || got != "" {
		t.Fatalf("toJson should return an error on unmarshalable values, got %q and %v", got, err)
	}
}

func TestImageRedirect(t *testing.T) {
	store := configstore.New()
	err := store.AddConfigs(&v1alpha1.ConfigList{Items: []v1alpha1.Config{
		{ObjectMeta: metav1.ObjectMeta{Name: "b-config"}, Spec: v1alpha1.ConfigSpec{ImageRedirects: []*v1alpha1.ImageRedirectSpec{
			{OldPrefix: "docker.io/", NewPrefix: "other.local/", ImagePullPolicy: "IfNotPresent"},
			{OldPrefix: "ghcr.io/", ImagePullPolicy: "Always", ImagePullSecrets: []string{"ghcr-pull"}},
		}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "a-config"}, Spec: v1alpha1.ConfigSpec{ImageRedirects: []*v1alpha1.ImageRedirectSpec{
			{OldPrefix: "docker.io/bitnami/", NewPrefix: "mirror.local:5000/bitnami/", ImagePullPolicy: "Always",
				ImagePullSecrets: []string{"mirror-pull", "extra"}},
		}}},
	}}, "kubocd")
	if err != nil {
		t.Fatal(err)
	}
	// Configs apply in name order: a-config wins over b-config for docker.io/bitnami/
	cases := []struct {
		url  string
		want string
	}{
		{"docker.io/bitnami/redis:7.2.4", `{"baseRepository":"bitnami/redis","imagePullPolicy":"Always","imagePullSecrets":["mirror-pull","extra"],"registry":"mirror.local:5000","repository":"mirror.local:5000/bitnami/redis","tag":"7.2.4","url":"mirror.local:5000/bitnami/redis:7.2.4"}`},
		{"docker.io/bitnami/redis", `{"baseRepository":"bitnami/redis","imagePullPolicy":"Always","imagePullSecrets":["mirror-pull","extra"],"registry":"mirror.local:5000","repository":"mirror.local:5000/bitnami/redis","tag":"latest","url":"mirror.local:5000/bitnami/redis"}`},
		{"docker.io/library/nginx:1.27", `{"baseRepository":"library/nginx","imagePullPolicy":"IfNotPresent","imagePullSecrets":null,"registry":"other.local","repository":"other.local/library/nginx","tag":"1.27","url":"other.local/library/nginx:1.27"}`},
		{"ghcr.io/org/tool:v1", `{"baseRepository":"org/tool","imagePullPolicy":"Always","imagePullSecrets":["ghcr-pull"],"registry":"ghcr.io","repository":"ghcr.io/org/tool","tag":"v1","url":"ghcr.io/org/tool:v1"}`},
		{"quay.io/jetstack/cert-manager-controller:v1.17.0", `{"baseRepository":"jetstack/cert-manager-controller","imagePullPolicy":"","imagePullSecrets":null,"registry":"quay.io","repository":"quay.io/jetstack/cert-manager-controller","tag":"v1.17.0","url":"quay.io/jetstack/cert-manager-controller:v1.17.0"}`},
		{"registry.local:5000/team/app:2.0", `{"baseRepository":"team/app","imagePullPolicy":"","imagePullSecrets":null,"registry":"registry.local:5000","repository":"registry.local:5000/team/app","tag":"2.0","url":"registry.local:5000/team/app:2.0"}`},
	}
	render := func(url string, model map[string]interface{}) (string, error) {
		tt, err := New("", fmt.Sprintf("{{ toJson (imageRedirect %q .) }}", url), "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		return tt.RenderToText(model)
	}
	model := map[string]interface{}{ImageRedirectsKey: ImageRedirectTable(store.GetImageRedirects())}
	for _, c := range cases {
		got, err := render(c.url, model)
		if err != nil {
			t.Errorf("%s: %v", c.url, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s:\ngot:  %s\nwant: %s", c.url, got, c.want)
		}
	}

	got, err := render("quay.io/org/img:1.0", map[string]interface{}{ImageRedirectsKey: ImageRedirectTable(nil)})
	if want := `{"baseRepository":"org/img","imagePullPolicy":"","imagePullSecrets":null,"registry":"quay.io","repository":"quay.io/org/img","tag":"1.0","url":"quay.io/org/img:1.0"}`; err != nil || got != want {
		t.Errorf("without redirects: got %q (%v), want %q", got, err, want)
	}
	generic := []interface{}{map[string]interface{}{"oldPrefix": "quay.io/", "imagePullSecrets": []interface{}{"a", "b"}}}
	got, err = render("quay.io/org/img:1.0", map[string]interface{}{ImageRedirectsKey: generic})
	if want := `["a","b"]`; err != nil || !strings.Contains(got, want) {
		t.Errorf("generic list of pull secrets: got %q (%v), want it to contain %q", got, err, want)
	}

	failures := map[string]struct {
		url   string
		model map[string]interface{}
		want  string
	}{
		"no table":      {"quay.io/org/img:1.0", map[string]interface{}{}, "pass the root context"},
		"invalid image": {"a:b", model, "imageRedirect: the image reference is invalid"},
		"invalid image after redirection": {"docker.io/org/img:1.0",
			map[string]interface{}{ImageRedirectsKey: []interface{}{map[string]interface{}{"oldPrefix": "docker.io/", "newPrefix": "a:b/c:d:"}}},
			"imageRedirect: the redirected image reference is invalid"},
		"entry not a map": {"quay.io/org/img:1.0",
			map[string]interface{}{ImageRedirectsKey: []interface{}{"quay.io/", map[string]interface{}{"oldPrefix": "quay.io/"}}},
			"entry 0 of the image redirect table is not a map"},
		"entry without oldPrefix": {"quay.io/org/img:1.0",
			map[string]interface{}{ImageRedirectsKey: []interface{}{map[string]interface{}{"newPrefix": "mirror.local/"}}},
			"entry 0 of the image redirect table has no oldPrefix"},
		"pull secrets not strings": {"quay.io/org/img:1.0",
			map[string]interface{}{ImageRedirectsKey: []interface{}{map[string]interface{}{"oldPrefix": "quay.io/", "imagePullSecrets": []interface{}{1}}}},
			"imagePullSecrets is not a list of strings"},
	}
	for name, c := range failures {
		t.Run(name, func(t *testing.T) {
			_, err := render(c.url, c.model)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got error %v, want one containing %q", err, c.want)
			}
		})
	}
}

const realisticValues = `
{{- $full := printf "%s-main" .Release.metadata.name }}
image:
  {{- $redirection := imageRedirect "quay.io/jetstack/cert-manager-controller:v1.17.0" . }}
  repository: {{ $redirection.repository }}
  tag: {{ $redirection.tag }}
fullnameOverride: {{ $full }}
replicas: {{ .Parameters.replicas | default 1 }}
checksum: {{ toJson (.Parameters.grants | default list) | sha256sum | quote }}
{{- if gt (int .Parameters.replicas) 1 }}
retryJoin:
{{- range $i := until (int .Parameters.replicas) }}
  - "http://{{ $full }}-{{ $i }}.{{ $full }}-internal:8200"
{{- end }}
{{- end }}
host: {{ printf "%s.%s" .Release.metadata.name .Context.ingress.domain | quote }}
{{- with .Parameters.extraLabels }}
labels:
  {{- toYaml . | nindent 2 }}
{{- end }}
groups: {{ .Parameters.groups | default (list) | toJson }}
adminPassword: {{ required "adminPassword is required" .Parameters.adminPassword | quote }}
roles: {{ splitList "," "a, b" | join "," | replace " " "" | upper | quote }}
`

func TestRealisticPackageTemplate(t *testing.T) {
	tt, err := New("", realisticValues, "", PackageFunctions(false))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	model := map[string]interface{}{
		"Release": map[string]interface{}{"metadata": map[string]interface{}{"name": "vault"}},
		"Context": map[string]interface{}{"ingress": map[string]interface{}{"domain": "example.com"}},
		"Parameters": map[string]interface{}{
			"replicas":      3,
			"grants":        []interface{}{"read"},
			"extraLabels":   map[string]interface{}{"team": "data"},
			"adminPassword": "secret",
		},
		ImageRedirectsKey: ImageRedirectTable(nil),
	}
	got, err := tt.RenderToText(model)
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	want := `
image:
  repository: quay.io/jetstack/cert-manager-controller
  tag: v1.17.0
fullnameOverride: vault-main
replicas: 3
checksum: "8a2d0b87e8c712cc8e06c5c3f8de5e7f9dc8edcca03079a7aec0cb6436294927"
retryJoin:
  - "http://vault-main-0.vault-main-internal:8200"
  - "http://vault-main-1.vault-main-internal:8200"
  - "http://vault-main-2.vault-main-internal:8200"
host: "vault.example.com"
labels:
  team: data
groups: []
adminPassword: "secret"
roles: "A,B"
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestKeysAreSorted(t *testing.T) {
	cases := map[string]struct {
		text string
		want string
	}{
		"one dict":            {`{{ keys (dict "e" 1 "c" 2 "a" 3 "d" 4 "b" 5) | toJson }}`, `["a","b","c","d","e"]`},
		"several dicts":       {`{{ keys (dict "b" 1 "a" 2) (dict "a" 3) | toJson }}`, `["a","a","b"]`},
		"empty dict":          {`{{ keys (dict) | toJson }}`, `[]`},
		"no dict":             {`{{ keys | toJson }}`, `[]`},
		"dict from the model": {`{{ keys .labels | toJson }}`, `["app","team","tier"]`},
	}
	model := map[string]interface{}{"labels": map[string]interface{}{"tier": "x", "app": "y", "team": "z"}}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			funcs := PackageFunctions(false)
			if name == "dict from the model" || name == "no dict" {
				funcs = ReleaseFunctions()
			}
			tt, err := New("", c.text, "", funcs)
			if err != nil {
				t.Fatal(err)
			}
			for range 50 {
				got, err := tt.RenderToText(model)
				if err != nil || got != c.want {
					t.Fatalf("got %q (%v), want %q", got, err, c.want)
				}
			}
		})
	}
}

func TestNewRejectsTheZeroFunctions(t *testing.T) {
	for _, text := range []string{`{{ printf "%p" .list }}`, ""} {
		if _, err := New("", text, "", Functions{}); err == nil || !strings.Contains(err.Error(), "a template needs a function set") {
			t.Errorf("%q: got error %v, want the zero Functions rejected", text, err)
		}
	}
	if _, err := NewFromAny("", nil, "", Functions{}); err == nil {
		t.Error("NewFromAny accepted the zero Functions")
	}
}

func TestWithoutRejectsContainers(t *testing.T) {
	cases := map[string]string{
		"map item":                  `without (list (dict "secret" "private")) "x"`,
		"list item":                 `without (list (list "private")) "x"`,
		"map omit":                  `without (list "x") (dict "secret" "private")`,
		"list omit":                 `without (list "x") (list "private")`,
		"omitted map":               `without (list (dict "secret" "private")) (dict "secret" "private")`,
		"empty input with map omit": `without (list) (dict "secret" "private")`,
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			for _, functions := range amplifierFunctionSets {
				tt, err := New("", "{{ "+call+" }}", "", functions)
				if err != nil {
					t.Fatal(err)
				}
				got, err := tt.RenderToText(nil)
				want := "line 1, column 4: error calling without: without: the list items must be strings, numbers, booleans or null"
				if got != "" || err == nil || err.Error() != want {
					t.Fatalf("got %q (%v), want %q", got, err, want)
				}
				if !errors.Is(err, ErrLimit) {
					t.Fatalf("got error %v, want ErrLimit", err)
				}
			}
		})
	}
}

func TestWithoutScalarTypes(t *testing.T) {
	type namedNumber int
	input := []interface{}{nil, "x", true, int(1), int8(1), int16(1), int32(1), int64(1),
		uint(1), uint8(1), uint16(1), uint32(1), uint64(1), uintptr(1), float32(1), float64(1),
		complex64(1), complex128(1), namedNumber(1)}
	original := sprig.TxtFuncMap()["without"].(func(interface{}, ...interface{}) []interface{})
	for _, omit := range input {
		got, err := without(input, omit)
		want := original(input, omit)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("omit %T: got %v (%v), want %v", omit, got, err, want)
		}
	}
	for _, input := range []interface{}{[]string{"a", "b"}, [2]string{"a", "b"}, []interface{}{}, []string(nil)} {
		got, err := without(input)
		if err != nil || got == nil || !slices.Equal(got, original(input)) {
			t.Fatalf("input %T: got %v (%v), want a fresh list with the same items", input, got, err)
		}
	}
}

func TestImageRedirectPrefixBoundariesCaseAndDigest(t *testing.T) {
	table := []interface{}{
		map[string]interface{}{
			"oldPrefix":        "quay.io/org",
			"newPrefix":        "oci://mirror.local/org",
			"imagePullPolicy":  "Always",
			"imagePullSecrets": []string{"mirror-pull"},
		},
		map[string]interface{}{
			"oldPrefix":        "ghcr.io/team",
			"imagePullPolicy":  "IfNotPresent",
			"imagePullSecrets": []string{"ghcr-pull"},
		},
	}
	model := map[string]interface{}{ImageRedirectsKey: table}
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	cases := []struct {
		name       string
		url        string
		wantURL    string
		wantRepo   string
		wantTag    string
		wantPolicy string
	}{
		{
			name:       "exact prefix segment matches",
			url:        "quay.io/org/app:1.0",
			wantURL:    "mirror.local/org/app:1.0",
			wantRepo:   "mirror.local/org/app",
			wantTag:    "1.0",
			wantPolicy: "Always",
		},
		{
			name:       "sibling repository prefix is not matched",
			url:        "quay.io/org-evil/app:1.0",
			wantURL:    "quay.io/org-evil/app:1.0",
			wantRepo:   "quay.io/org-evil/app",
			wantTag:    "1.0",
			wantPolicy: "",
		},
		{
			name:       "sibling registry host prefix is not matched",
			url:        "quay.io.evil.com/org/app:1.0",
			wantURL:    "quay.io.evil.com/org/app:1.0",
			wantRepo:   "quay.io.evil.com/org/app",
			wantTag:    "1.0",
			wantPolicy: "",
		},
		{
			name:       "uppercase registry host matches case-insensitively",
			url:        "QUAY.IO/org/app:1.0",
			wantURL:    "mirror.local/org/app:1.0",
			wantRepo:   "mirror.local/org/app",
			wantTag:    "1.0",
			wantPolicy: "Always",
		},
		{
			name:       "oci scheme prefix is stripped before matching",
			url:        "oci://quay.io/org/app:1.0",
			wantURL:    "mirror.local/org/app:1.0",
			wantRepo:   "mirror.local/org/app",
			wantTag:    "1.0",
			wantPolicy: "Always",
		},
		{
			name:       "digest reference is redirected and recomposes repository:tag",
			url:        "quay.io/org/app@" + digest,
			wantURL:    "mirror.local/org/app@" + digest,
			wantRepo:   "mirror.local/org/app@sha256",
			wantTag:    strings.TrimPrefix(digest, "sha256:"),
			wantPolicy: "Always",
		},
		{
			name:       "tag plus digest reference is redirected and recomposes repository:tag",
			url:        "quay.io/org/app:1.0@" + digest,
			wantURL:    "mirror.local/org/app:1.0@" + digest,
			wantRepo:   "mirror.local/org/app",
			wantTag:    "1.0@" + digest,
			wantPolicy: "Always",
		},
		{
			name:       "uppercase host without newPrefix keeps pull settings and lowercases host",
			url:        "GHCR.IO/team/tool:2.0",
			wantURL:    "ghcr.io/team/tool:2.0",
			wantRepo:   "ghcr.io/team/tool",
			wantTag:    "2.0",
			wantPolicy: "IfNotPresent",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := imageRedirect(c.url, model)
			if err != nil {
				t.Fatalf("imageRedirect(%q) returned unexpected error: %v", c.url, err)
			}
			if res["url"] != c.wantURL {
				t.Errorf("url = %q, want %q", res["url"], c.wantURL)
			}
			if res["repository"] != c.wantRepo {
				t.Errorf("repository = %q, want %q", res["repository"], c.wantRepo)
			}
			if res["tag"] != c.wantTag {
				t.Errorf("tag = %q, want %q", res["tag"], c.wantTag)
			}
			if res["imagePullPolicy"] != c.wantPolicy {
				t.Errorf("imagePullPolicy = %q, want %q", res["imagePullPolicy"], c.wantPolicy)
			}
			if recomposed := fmt.Sprintf("%s:%s", res["repository"], res["tag"]); strings.Contains(c.wantURL, ":") && recomposed != c.wantURL {
				t.Errorf("recomposed repository:tag = %q, want %q", recomposed, c.wantURL)
			}
		})
	}

	t.Run("slash boundaries prevent authority escape and double slashes", func(t *testing.T) {
		slashModel := map[string]interface{}{
			ImageRedirectsKey: []interface{}{
				map[string]interface{}{
					"oldPrefix":        "quay.io/",
					"newPrefix":        "mirror.corp",
					"imagePullSecrets": []interface{}{"mirror-secret"},
				},
				map[string]interface{}{
					"oldPrefix": "docker.io",
					"newPrefix": "MIRROR.CORP/",
				},
				map[string]interface{}{
					"oldPrefix": "ghcr.io/org/app",
					"newPrefix": "mirror.corp",
				},
			},
		}
		res, err := imageRedirect("quay.io/.attacker.example.com/pkg:1.0", slashModel)
		if err != nil {
			t.Fatalf("unexpected error on slash-joined redirect: %v", err)
		}
		if res["registry"] != "mirror.corp" || res["url"] != "mirror.corp/.attacker.example.com/pkg:1.0" {
			t.Fatalf("unexpected redirect result (authority escape risk): %#v", res)
		}
		res, err = imageRedirect("docker.io/library/nginx:1.27", slashModel)
		if err != nil {
			t.Fatalf("unexpected error on bare-to-slash redirect: %v", err)
		}
		if res["registry"] != "mirror.corp" || res["url"] != "mirror.corp/library/nginx:1.27" {
			t.Fatalf("unexpected normalized redirect result: %#v", res)
		}
		if _, err := imageRedirect("ghcr.io/org/app:1.0", slashModel); err == nil {
			t.Fatal("expected bare-host tag-suffix authority mutation to be rejected")
		}
	})
}

func TestToYAMLParityWithK8sYAMLAndStreamingLimit(t *testing.T) {
	type taggedStruct struct {
		Host string `json:"host"`
		Port int    `json:"port,omitempty"`
	}

	cases := map[string]interface{}{
		"nil":         nil,
		"empty map":   map[string]interface{}{},
		"empty slice": []interface{}{},
		"sorted keys": map[string]interface{}{
			"z": 1, "a": 2,
			"a10": 10, "a2": 2,
			"a_b": "underscore", "aB": "camel",
			"m": map[string]interface{}{"b": true, "a": false},
		},
		"nested list": map[string]interface{}{
			"items": []interface{}{
				map[string]interface{}{"name": "first", "ports": []int{80, 443}},
				map[string]interface{}{"name": "second", "empty": map[string]interface{}{}},
			},
		},
		"yaml 1.1 scalars": map[string]interface{}{
			"s_yes":   "yes",
			"s_no":    "no",
			"s_on":    "on",
			"s_off":   "off",
			"s_true":  "true",
			"s_false": "false",
			"s_null":  "null",
			"s_tilde": "~",
			"s_empty": "",
			"b_true":  true,
			"b_false": false,
			"int64":   int64(9007199254740993),
			"float":   3.14,
		},
		"html and unicode": map[string]interface{}{
			"html":    "<script>a & b > c</script>",
			"unicode": "café 界",
		},
		"multiline": map[string]interface{}{
			"block": "line1\nline2\n  indented\n",
			"plain": "a\nb\nc",
		},
		"json struct tags": taggedStruct{Host: "db.internal", Port: 5432},
		"top-level list":   []interface{}{"yes", 1, true, nil, map[string]interface{}{"b": 2, "a": 1}},
		"top-level scalar": "yes",
	}

	for name, val := range cases {
		t.Run("parity/"+name, func(t *testing.T) {
			got, err := toYAML(val)
			if err != nil {
				t.Fatalf("toYAML failed: %v", err)
			}
			wantBytes, err := yaml.Marshal(val)
			if err != nil {
				t.Fatalf("yaml.Marshal failed: %v", err)
			}
			want := strings.TrimSuffix(string(wantBytes), "\n")
			if got != want {
				t.Fatalf("toYAML mismatch:\ngot:\n%q\nwant:\n%q", got, want)
			}
		})
	}

	t.Run("deeply nested multiline payload aborts promptly with bounded allocation", func(t *testing.T) {
		var leaf interface{} = strings.Repeat("a\n", 1800000)
		nested := leaf
		for range 60 {
			nested = map[string]interface{}{"a": nested}
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		_, err := toYAML(nested)
		runtime.ReadMemStats(&after)
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on indented multiline YAML amplification, got %v", err)
		}
		// Unbounded yaml.Marshal allocated ~480 MiB+ on this payload; streaming stays well under 128 MiB cumulative TotalAlloc.
		if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta > 128<<20 {
			t.Fatalf("streaming toYAML allocated %d bytes (> 128 MiB)", allocDelta)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("streaming toYAML took too long: %s", elapsed)
		}
	})

	t.Run("escaped control characters abort at JSON intermediate bound", func(t *testing.T) {
		ctrl := strings.Repeat("\x01", 2000000)
		_, err := toYAML(ctrl)
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on control-character JSON expansion, got %v", err)
		}
	})
}

func TestResolveDNSDeterministicOrdering(t *testing.T) {
	origLookup := lookupIPAddr
	t.Cleanup(func() { lookupIPAddr = origLookup })

	t.Run("prefers IPv4 over IPv6 and compares numerically across permutations", func(t *testing.T) {
		orders := [][]net.IPAddr{
			{
				{IP: net.ParseIP("2001:db8::1")},
				{IP: net.ParseIP("10.0.0.10")},
				{IP: net.ParseIP("::1")},
				{IP: net.ParseIP("10.0.0.2")},
			},
			{
				{IP: net.ParseIP("::1")},
				{IP: net.ParseIP("10.0.0.2")},
				{IP: net.ParseIP("2001:db8::1")},
				{IP: net.ParseIP("10.0.0.10")},
			},
			{
				{IP: net.ParseIP("10.0.0.10")},
				{IP: net.ParseIP("10.0.0.2")},
				{IP: net.ParseIP("2001:db8::1")},
			},
		}
		for idx, addrs := range orders {
			snapshot := slices.Clone(addrs)
			lookupIPAddr = func(_ context.Context, _ string) ([]net.IPAddr, error) {
				return addrs, nil
			}
			got, err := resolveDNS("svc.example.local")
			if err != nil {
				t.Fatalf("order %d failed: %v", idx, err)
			}
			if got != "10.0.0.2" {
				t.Fatalf("order %d: got %q, want 10.0.0.2", idx, got)
			}
			if !slices.EqualFunc(addrs, snapshot, func(a, b net.IPAddr) bool {
				return a.IP.Equal(b.IP) && a.Zone == b.Zone
			}) {
				t.Fatalf("order %d: resolveDNS mutated the slice returned by lookupIPAddr", idx)
			}
		}
	})

	t.Run("orders IPv6-only responses deterministically", func(t *testing.T) {
		lookupIPAddr = func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("2001:db8::2")},
				{IP: net.ParseIP("2001:db8::1")},
				{IP: net.ParseIP("::1")},
			}, nil
		}
		got, err := resolveDNS("ipv6.example.local")
		if err != nil || got != "::1" {
			t.Fatalf("got %q (%v), want ::1", got, err)
		}
	})
}
