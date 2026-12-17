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

package misc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var literalSequences = map[string]interface{}{
	"set":     "${SEC1_PROBE}",
	"unset":   "${SEC1_UNSET_PROBE}",
	"home":    "prefix-${HOME}",
	"colon":   "${ENV:x}",
	"pattern": "${BUCKET#s3://}",
}

func writeFile(t *testing.T, name string, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadYamlKeepsDollarSequencesLiteral(t *testing.T) {
	t.Setenv("SEC1_PROBE", "from-the-environment")
	path := writeFile(t, "manifest.yaml", `
set: ${SEC1_PROBE}
unset: ${SEC1_UNSET_PROBE}
home: prefix-${HOME}
colon: ${ENV:x}
pattern: ${BUCKET#s3://}
`)
	first, second := map[string]interface{}{}, map[string]interface{}{}
	if err := LoadYaml(path, &first, &second); err != nil {
		t.Fatalf("load failed: %v", err)
	}
	for _, got := range []map[string]interface{}{first, second} {
		if !reflect.DeepEqual(got, literalSequences) {
			t.Errorf("got %v, want %v", got, literalSequences)
		}
	}
}

func TestLoadJsonKeepsDollarSequencesLiteral(t *testing.T) {
	t.Setenv("SEC1_PROBE", "from-the-environment")
	path := writeFile(t, "index.json", `{"set":"${SEC1_PROBE}","unset":"${SEC1_UNSET_PROBE}",`+
		`"home":"prefix-${HOME}","colon":"${ENV:x}","pattern":"${BUCKET#s3://}"}`)
	got := map[string]interface{}{}
	if err := LoadJson(path, &got); err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if !reflect.DeepEqual(got, literalSequences) {
		t.Errorf("got %v, want %v", got, literalSequences)
	}
}

func TestYamlDecodeRejectsKeysThatAreTheSameAsStrings(t *testing.T) {
	cases := map[string]struct {
		manifest string
		want     string
	}{
		"same as strings": {"name: demo\nvalues:\n  1: s3cr3t-a\n  \"1\": s3cr3t-b\n",
			`the YAML document has a map whose keys are the same once converted to strings, such as 1 and "1", or true and "true"`},
		"not convertible": {"name: demo\nvalues:\n  ~: s3cr3t-a\n  18446744073709551615: s3cr3t-b\n",
			"the YAML document has a map key that cannot be converted to a string, such as null"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			outcomes := map[string]int{}
			for range 200 {
				target := map[string]interface{}{}
				outcomes[fmt.Sprint(YamlDecode(c.manifest, &target))]++
			}
			if len(outcomes) != 1 || outcomes[c.want] != 200 {
				t.Fatalf("got outcomes %v, want 200 times %q", outcomes, c.want)
			}
		})
	}
}

func TestYamlDecodeFailsClosedOnAliasAmplificationAndExcessDepth(t *testing.T) {
	var b strings.Builder
	b.WriteString("anchor: &a ")
	b.WriteString(strings.Repeat("x", 16<<10))
	b.WriteString("\nitems:\n")
	for range 600 {
		b.WriteString("  - *a\n")
	}
	target := map[string]interface{}{}
	err := YamlDecode(b.String(), &target)
	if !errors.Is(err, ErrYAMLTooManyNodes) {
		t.Fatalf("expected ErrYAMLTooManyNodes on flat alias scalar amplification, got %v", err)
	}

	var deep strings.Builder
	for i := range 70 {
		deep.WriteString(strings.Repeat("  ", i))
		deep.WriteString("k:\n")
	}
	deep.WriteString(strings.Repeat("  ", 70))
	deep.WriteString("v: 1\n")
	err = YamlDecode(deep.String(), &target)
	if !errors.Is(err, ErrYAMLTooDeep) {
		t.Fatalf("expected ErrYAMLTooDeep on deep YAML nesting, got %v", err)
	}
}
