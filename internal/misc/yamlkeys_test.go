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
package misc

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	yamlv2 "go.yaml.in/yaml/v2"
	"sigs.k8s.io/yaml"
)

func TestCheckYAMLKeysGivesTheSameResultEveryTime(t *testing.T) {
	cases := map[string]struct {
		doc  string
		want error
	}{
		"integer and string":               {"1: int\n\"1\": str", ErrYAMLKeysCollide},
		"boolean and string":               {"true: bool\n\"true\": str", ErrYAMLKeysCollide},
		"on and string":                    {"on: on\n\"true\": str", ErrYAMLKeysCollide},
		"integer and float":                {"1: int\n1.0: float", ErrYAMLKeysCollide},
		"two .nan":                         {".nan: a\n.nan: b", ErrYAMLKeysCollide},
		"nested in a list":                 {"outer:\n  - name: x\n    inner:\n      2: int\n      \"2\": str", ErrYAMLKeysCollide},
		"merged":                           {"base: &base {3: int}\nmerged:\n  <<: *base\n  \"3\": str", ErrYAMLKeysCollide},
		"colliding non-finite value":       {"k:\n  1: .inf\n  \"1\": str", ErrYAMLKeysCollide},
		"collision and unsupported keys":   {"a:\n  ~: x\nb:\n  1: int\n  \"1\": str", ErrYAMLKeysCollide},
		"null key":                         {"~: x", ErrYAMLKeyUnsupported},
		"null key and empty key":           {"~: x\n\"\": y", ErrYAMLKeyUnsupported},
		"null and out of range keys":       {"a:\n  ~: x\nb:\n  18446744073709551615: y", ErrYAMLKeyUnsupported},
		"distinct keys":                    {"1: a\n2: b\n\"3\": c\nyes: d\n\"\": e", nil},
		"same key twice, the last is kept": {"a: 1\na: 2", nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			outcomes := map[error]int{}
			for range 200 {
				outcomes[CheckYAMLKeys([]byte(c.doc))]++
			}
			if len(outcomes) != 1 || outcomes[c.want] != 200 {
				t.Fatalf("got outcomes %v, want 200 times %v", outcomes, c.want)
			}
		})
	}
}

func TestCheckYAMLKeysReturnsTheDecodingError(t *testing.T) {
	err := CheckYAMLKeys([]byte("a: [unclosed"))
	if err == nil || errors.Is(err, ErrYAMLKeysCollide) || errors.Is(err, ErrYAMLKeyUnsupported) {
		t.Fatalf("got %v, want the error of the YAML library", err)
	}
}

// jsonKey must give the string sigs.k8s.io/yaml makes of each kind of key.
func TestJSONKeyIsTheKeyOfSigsYAML(t *testing.T) {
	keys := []string{"name", `"quoted"`, "1", "-7", "0x1F", "0o17", "1_000", "1.5", "1.0", "1e3", "3.4028235e+38",
		"0.1", ".inf", "-.inf", ".nan", "true", "False", "on", "no", "y", "9223372036854775807"}
	for _, key := range keys {
		doc := []byte(key + ": value")
		converted := map[string]interface{}{}
		if err := yaml.Unmarshal(doc, &converted); err != nil || len(converted) != 1 {
			t.Fatalf("%s: sigs.k8s.io/yaml gives %v (%v)", key, converted, err)
		}
		typed := map[interface{}]interface{}{}
		if err := yamlv2.Unmarshal(doc, &typed); err != nil || len(typed) != 1 {
			t.Fatalf("%s: go.yaml.in/yaml/v2 gives %v (%v)", key, typed, err)
		}
		for typedKey := range typed {
			got, ok := jsonKey(typedKey)
			if _, want := converted[got]; !ok || !want {
				t.Errorf("%s: jsonKey(%#v) = %q, sigs.k8s.io/yaml gives %v", key, typedKey, got, converted)
			}
		}
	}
	for _, key := range []string{"~", "18446744073709551615"} {
		if err := yaml.Unmarshal([]byte(key+": value"), &map[string]interface{}{}); err == nil {
			t.Errorf("%s: sigs.k8s.io/yaml converts it, jsonKey does not", key)
		}
		typed := map[interface{}]interface{}{}
		if err := yamlv2.Unmarshal([]byte(key+": value"), &typed); err != nil {
			t.Fatal(err)
		}
		for typedKey := range typed {
			if _, ok := jsonKey(typedKey); ok {
				t.Errorf("%s: jsonKey converts %#v", key, typedKey)
			}
		}
	}
}

func TestCheckYAMLKeysPrecheckRejectsNodeBombsAndPreservesLegitimateYAML(t *testing.T) {
	t.Run("rejects 4 MiB flow map bomb promptly before yaml.v3 unmarshal", func(t *testing.T) {
		doc := []byte("{" + strings.Repeat("a,", 1500000) + "a}")
		start := time.Now()
		err := CheckYAMLKeys(doc)
		if !errors.Is(err, ErrYAMLTooManyNodes) {
			t.Fatalf("expected ErrYAMLTooManyNodes, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("flow bomb rejection took too long: %s", elapsed)
		}
	})

	t.Run("rejects apostrophe-preceded flow bomb and deep inline sequences", func(t *testing.T) {
		apostropheBomb := []byte("msg: it's fine\nbomb: {" + strings.Repeat("a,", maxYAMLNodes+5) + "a}\n")
		if err := CheckYAMLKeys(apostropheBomb); !errors.Is(err, ErrYAMLTooManyNodes) {
			t.Fatalf("apostrophe-preceded flow bomb: expected ErrYAMLTooManyNodes, got %v", err)
		}
		deepSeq := []byte(strings.Repeat("- ", maxYAMLDepth+2) + "x\n")
		if err := CheckYAMLKeys(deepSeq); !errors.Is(err, ErrYAMLTooDeep) {
			t.Fatalf("deep inline sequence: expected ErrYAMLTooDeep, got %v", err)
		}
		deepFlow := []byte(strings.Repeat("[", maxYAMLDepth+2) + strings.Repeat("]", maxYAMLDepth+2))
		if err := CheckYAMLKeys(deepFlow); !errors.Is(err, ErrYAMLTooDeep) {
			t.Fatalf("deep flow sequence: expected ErrYAMLTooDeep, got %v", err)
		}
	})

	t.Run("accepts large block scalar PEM cert, tagged/anchored keys, and valid JSON flow maps", func(t *testing.T) {
		var block strings.Builder
		block.WriteString("items:\n  - cert: |\n      -----BEGIN CERTIFICATE-----\n")
		for range 12000 {
			block.WriteString("      MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEA7p0v9k3m2n1p0q2r3s4t\n")
		}
		block.WriteString("      -----END CERTIFICATE-----\n")
		block.WriteString("    tags: a,b,c\n")
		block.WriteString("    url: https://example.com:8443/path#frag\n")
		block.WriteString("    quoted: \"{a,b,c,d}\"\n")
		block.WriteString("    json: {\"k1\":1,\"k2\" :2}\n")
		if err := CheckYAMLKeys([]byte(block.String())); err != nil {
			t.Fatalf("legitimate YAML with large PEM block scalar rejected: %v", err)
		}
		for name, doc := range map[string]string{
			"tagged_key":   "a:\n  !!str k: |\n" + strings.Repeat("   hello world\n", 1000),
			"anchored_key": "a:\n  &myanchor k: |\n" + strings.Repeat("   hello world\n", 1000),
		} {
			if err := CheckYAMLKeys([]byte(doc)); err != nil {
				t.Fatalf("legitimate %s YAML rejected: %v", name, err)
			}
		}
	})
}

func TestCheckYAMLKeysPrecheckZeroSkipRejectsAllParserDifferentials(t *testing.T) {
	bomb := "{" + strings.Repeat("a,", maxRawYAMLIndicators+5) + "a}"
	for name, doc := range map[string][]byte{
		"cr_comment":              []byte("#\r" + bomb),
		"nel_comment":             []byte("#\xc2\x85" + bomb),
		"ls_comment":              []byte("#\xe2\x80\xa8" + bomb),
		"ps_comment":              []byte("#\xe2\x80\xa9" + bomb),
		"utf8_bom":                append([]byte{0xef, 0xbb, 0xbf}, []byte(bomb)...),
		"compact_flow_key_block":  []byte("- [a]: |1\n  b: " + bomb),
		"compact_flow_key_lines":  []byte("- [a]: |\n" + strings.Repeat("  a:\n", maxRawYAMLIndicators+5)),
		"anchored_key_lines":      []byte("    &a: |\n" + strings.Repeat("    a:\n", maxRawYAMLIndicators+5)),
		"plain_cont_double_quote": []byte("a: x\n  \"\nb: " + bomb + "\n"),
		"plain_cont_single_quote": []byte("a: x\n  '\nb: " + bomb + "\n"),
		"plain_cont_pipe":         []byte("a: x\n  |\nb: " + bomb + "\n"),
		"plain_cont_gt":           []byte("a: x\n  >\nb: " + bomb + "\n"),
		"nextline_block_scalar":   []byte("a:\n  |\nb: " + bomb + "\n"),
		"blank_indent_block":      []byte("a: |\n    \nb: " + bomb + "\n"),
	} {
		t.Run("rejects_"+name, func(t *testing.T) {
			start := time.Now()
			err := CheckYAMLKeys(doc)
			if !errors.Is(err, ErrYAMLTooManyNodes) {
				t.Fatalf("%s: expected ErrYAMLTooManyNodes, got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
				t.Fatalf("%s took too long: %s", name, elapsed)
			}
		})
	}

	t.Run("rejects UTF-16 BOM and NUL bytes", func(t *testing.T) {
		if err := CheckYAMLKeys([]byte{0xff, 0xfe, 'a', 0, ':', 0, ' ', 0, '1', 0}); err == nil {
			t.Fatal("expected UTF-16LE YAML to be rejected")
		}
		if err := CheckYAMLKeys([]byte("a: 1\x00")); err == nil {
			t.Fatal("expected NUL byte YAML to be rejected")
		}
	})

	t.Run("accepts multiline plain scalar with leading bracket or apostrophe before PEM block", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("notes: see section\n  [appendix A\n  '90s style\ncert: |\n")
		for range 5000 {
			sb.WriteString("  MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEA7p0v9k3m2n1p0q2r3s4t\n")
		}
		if err := CheckYAMLKeys([]byte(sb.String())); err != nil {
			t.Fatalf("valid multiline plain scalar + block scalar rejected: %v", err)
		}
	})
}

func TestCheckYAMLKeysWithLimitBoundsAliasesAndHTMLEscaping(t *testing.T) {
	// 1. Alias expansion past explicit manifest limit is rejected with ErrYAMLTooManyNodes.
	aliasDoc := "a: &x " + strings.Repeat("v", 2048) + "\nitems:\n" + strings.Repeat("  - *x\n", 100)
	if _, err := CheckYAMLKeysWithLimit([]byte(aliasDoc), 64<<10); !errors.Is(err, ErrYAMLTooManyNodes) {
		t.Fatalf("expected alias expansion > 64 KiB to fail with ErrYAMLTooManyNodes, got %v", err)
	}

	// 2. '<' HTML-escape 6x amplification is accounted for in DecodedBytes and rejected.
	ltDoc := "a: &x " + strings.Repeat("<", 4000) + "\nitems:\n" + strings.Repeat("  - *x\n", 10)
	if _, err := CheckYAMLKeysWithLimit([]byte(ltDoc), 100000); !errors.Is(err, ErrYAMLTooManyNodes) {
		t.Fatalf("expected '<' 6x JSON-escape alias expansion to fail with ErrYAMLTooManyNodes, got %v", err)
	}

	// 3. Valid mapping, empty doc, and top-level sequence report exact RootIsMapping/RootIsEmpty/DecodedBytes.
	mapStats, err := CheckYAMLKeysWithLimit([]byte("k: hello\nn: 1\n"), 4096)
	if err != nil || !mapStats.RootIsMapping || mapStats.RootIsEmpty || mapStats.DecodedBytes < 7 {
		t.Fatalf("valid mapping stats=%+v err=%v", mapStats, err)
	}
	emptyStats, err := CheckYAMLKeysWithLimit([]byte("# comment only\n"), 4096)
	if err != nil || !emptyStats.RootIsEmpty || emptyStats.RootIsMapping {
		t.Fatalf("empty doc stats=%+v err=%v", emptyStats, err)
	}
	seqStats, err := CheckYAMLKeysWithLimit([]byte("- a\n- b\n"), 4096)
	if err != nil || seqStats.RootIsMapping || seqStats.RootIsEmpty {
		t.Fatalf("sequence doc stats=%+v err=%v", seqStats, err)
	}

	// 4. !!binary scalar JSON \u0000 expansion (up to 4.5x) is accounted for against limit.
	binBomb := "b: !!binary " + strings.Repeat("A", 16000) + "\n"
	if _, err := CheckYAMLKeysWithLimit([]byte(binBomb), 64<<10); !errors.Is(err, ErrYAMLTooManyNodes) {
		t.Fatalf("expected !!binary expansion > 64 KiB to fail with ErrYAMLTooManyNodes, got %v", err)
	}
	if _, err := CheckYAMLKeysWithLimit([]byte("b: !!binary SGVsbG8=\n"), 4096); err != nil {
		t.Fatalf("expected small valid !!binary scalar to succeed, got %v", err)
	}
}

// Deep block nesting combined with a comment burst is quadratic in yaml.v3, so raw comment
// markers times raw indicators are bounded before parsing, whatever precedes the nesting
// (BOM, a value indicator, or a NEL/LS/PS line break), while legitimate documents still decode.
func TestCheckYAMLKeysPrecheckBoundsCommentWorkBeforeParsing(t *testing.T) {
	burst := strings.Repeat("- ", 9999) + "x\n" + strings.Repeat(" #\n#\n", 800000)
	for name, prefix := range map[string]string{
		"none": "", "bom": "\xef\xbb\xbf", "value indicator": ": ", "nel": "a\xc2\x85", "ls": "a\xe2\x80\xa8",
	} {
		doc := prefix + burst
		start := time.Now()
		if _, err := checkYAMLNodeLimitsWithStats([]byte(doc), len(doc)+1, maxYAMLNodes); !errors.Is(err, ErrYAMLTooManyNodes) {
			t.Fatalf("%s: expected ErrYAMLTooManyNodes on nested comment burst, got %v", name, err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("%s: nested comment burst was not rejected before parsing: took %s", name, elapsed)
		}
	}
	// The worst admitted document stays cheap: alternating comment columns create one record
	// per comment, at the yaml.v3 nesting limit, just under the work bound.
	comments := maxYAMLCommentWork/maxYAMLScannerIndents - 1
	worst := strings.Repeat("- ", maxYAMLScannerIndents-1) + "x\n" + strings.Repeat(" #\n#\n", comments/2)
	start := time.Now()
	_, _ = checkYAMLNodeLimitsWithStats([]byte(worst), len(worst)+1, maxYAMLNodes)
	elapsed := time.Since(start)
	t.Logf("worst admitted comment work took %s", elapsed)
	// About 0.3s on a laptop: the bound leaves a wide margin for 2-vCPU runners, and the race
	// detector multiplies the cost without reflecting production, so it only logs the duration.
	if !raceEnabled && elapsed > 3*time.Second {
		t.Fatalf("worst admitted comment work took %s", elapsed)
	}
	// A large flat index keeps its indicator budget with a few hundred '#' in its scalars.
	flat := strings.Repeat("- {u: \"https://x/c#f\", d: C#}\n", 300)
	if _, err := precheckYAMLNodeBound([]byte(flat+strings.Repeat("- a: 1\n", 400000)), 1<<30, 1<<30); err != nil {
		t.Fatalf("large flat index with a few hundred '#' was rejected: %v", err)
	}
	var commented strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&commented, "# setting %d\nkey%d: {a: 1, b: 2}\n", i, i)
	}
	literal := "script: |\n  " + strings.Repeat("-", 300) + "\n" + strings.Repeat(" ", 1000) + "echo indented\n"
	for name, doc := range map[string]string{"commented values": commented.String(), "indented literal": literal} {
		if _, err := checkYAMLNodeLimitsWithStats([]byte(doc), maxYAMLDecodedBytes, maxYAMLNodes); err != nil {
			t.Fatalf("legitimate %s was rejected: %v", name, err)
		}
	}
}

// %YAML and %TAG directives are rejected before yaml.v3 parses them (closing both
// quadratic pairwise %TAG comparison and %TAG prefix memory amplification), while
// percent signs in regular YAML values and non-directive lines still decode.
func TestCheckYAMLKeysPrecheckRejectsDirectivesBeforeParsing(t *testing.T) {
	prefixBomb := "%TAG !e! " + strings.Repeat("a", 500000) + "\n---\n[" + strings.Repeat("!e!x ,", 1000) + "]\n"
	for name, doc := range map[string]string{
		"tag prefix amplification": prefixBomb,
		"bom tag":                  "\xef\xbb\xbf%TAG !e! !\n---\na: 1\n",
		"cr tag":                   "a: 1\r%TAG !e! !\r---\nb: 2\n",
		"nel tag":                  "a: 1\xc2\x85%TAG !e! !\n---\nb: 2\n",
		"ls tag":                   "a: 1\xe2\x80\xa8%TAG !e! !\n---\nb: 2\n",
		"yaml directive":           "%YAML 1.1\n---\na: 1\n",
	} {
		start := time.Now()
		if _, err := checkYAMLNodeLimitsWithStats([]byte(doc), len(doc)+1, maxYAMLNodes); err == nil ||
			!strings.Contains(err.Error(), "YAML directives are not supported") {
			t.Fatalf("%s: expected YAML directive rejection, got %v", name, err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("%s: directive was not rejected before parsing: took %s", name, elapsed)
		}
	}
	legit := "url: https://x/a%20b\nratio: \"50%\"\nfmt: \"%s %d\"\naccent: \"é%\"\n"
	if _, err := checkYAMLNodeLimitsWithStats([]byte(legit), 1<<20, maxYAMLNodes); err != nil {
		t.Fatalf("legitimate document with percent values was rejected: %v", err)
	}
}
