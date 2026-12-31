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
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestBothTiersBanSubtemplatesBreakAndContinue(t *testing.T) {
	cases := map[string]string{
		"define":   `{{ define "x" }}hi{{ end }}ok`,
		"block":    `{{ block "x" . }}hi{{ end }}`,
		"template": `{{ template "x" . }}`,
		"break":    `{{ range .list }}{{ break }}{{ end }}`,
		"continue": `{{ range .list }}{{ continue }}{{ end }}`,
	}
	tiers := map[string]Functions{
		"release":              ReleaseFunctions(),
		packageFunctionSetName: PackageFunctions(false),
	}
	for tierName, funcs := range tiers {
		for name, src := range cases {
			t.Run(tierName+"/"+name, func(t *testing.T) {
				_, err := New("", src, "", funcs)
				if err == nil || !errors.Is(err, ErrLimit) {
					t.Fatalf("%s/%s: expected ErrLimit at parse time, got %v", tierName, name, err)
				}
			})
		}
	}
}

func TestTier1RejectsLoopsBuiltinsAndDynamicOperandBlowup(t *testing.T) {
	t.Run("range rejected at parse time", func(t *testing.T) {
		_, err := New("", `{{ range .items }}{{ . }}{{ end }}`, "", ReleaseFunctions())
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit for range in ReleaseFunctions, got %v", err)
		}
	})

	t.Run("D1 add with repeated 1 MiB dynamic args rejected at parse time", func(t *testing.T) {
		args := strings.Repeat(" $z", maxReleaseOperands+1)
		src := `{{ $z := repeat 1048576 "0" }}{{ $_ := add` + args + ` }}`
		start := time.Now()
		_, err := New("", src, "", ReleaseFunctions())
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit for D1 add PoC, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("D1 add PoC took too long: %s", elapsed)
		}
	})

	t.Run("cumulative operand budget across leaves", func(t *testing.T) {
		state := NewReleaseState(true)
		prepared, err := PrepareModel(map[string]interface{}{"a": "x", "b": "y"})
		if err != nil {
			t.Fatal(err)
		}
		// Each leaf has 10 dynamic operands. 103 leaves exceed 1024.
		leaf := `{{ if eq .a .b .a .b .a .b .a .b .a .b }}1{{ end }}`
		tt, err := New("", leaf, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		for i := range 102 {
			if _, err := tt.RenderPrepared(prepared, state); err != nil {
				t.Fatalf("leaf %d unexpectedly failed: %v", i, err)
			}
		}
		if _, err := tt.RenderPrepared(prepared, state); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected cumulative operand ErrLimit, got %v", err)
		}
	})
}

func TestTier1StrictPrintfScalarArgsAndDerivedStringCap(t *testing.T) {
	model := map[string]interface{}{
		"dict": map[string]interface{}{"a": "v"},
		"list": []interface{}{"a", "b"},
		"big":  strings.Repeat("a", maxReleaseDerivedString+1),
		"half": strings.Repeat("a", maxReleaseDerivedString/2+1),
	}
	rejected := map[string]string{
		"printf positional index":  `{{ printf "%[1]s" "a" }}`,
		"printf dynamic width":     `{{ printf "%*s" 10 "a" }}`,
		"printf dynamic precision": `{{ printf "%.*s" 10 "a" }}`,
		"printf 4-digit width":     `{{ printf "%1000s" "a" }}`,
		"printf 4-digit precision": `{{ printf "%.1000f" 1.5 }}`,
		"printf map arg":           `{{ printf "%v" .dict }}`,
		"print map arg":            `{{ print .dict }}`,
		"println list arg":         `{{ println .list }}`,
		"quote map arg":            `{{ quote .dict }}`,
		"join nested container":    `{{ join "," .nested }}`,
		"repeat over 1 MiB":        `{{ repeat 1048577 "a" }}`,
		"printf over 1 MiB":        `{{ printf "%s%s" .half .half }}`,
		"upper over 1 MiB":         `{{ upper .big }}`,
		"replace over 1 MiB":       `{{ replace "a" "aa" .half }}`,
		"b64enc over 1 MiB":        `{{ b64enc .big }}`,
		"toJson over 1 MiB":        `{{ toJson .big }}`,
		"toYaml over 1 MiB":        `{{ toYaml .big }}`,
	}
	model["nested"] = []interface{}{map[string]interface{}{"k": "v"}}
	for name, src := range rejected {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", src, "", ReleaseFunctions())
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			if _, err := tt.RenderToText(model); err == nil || !errors.Is(err, ErrLimit) {
				t.Fatalf("%s: expected ErrLimit, got %v", name, err)
			}
		})
	}
}

func TestTier1CumulativeAllocAndScanBudgets(t *testing.T) {
	t.Run("allocBytes capped at 16 MiB across ReleaseState", func(t *testing.T) {
		state := NewReleaseState(true)
		prepared, err := PrepareModel(map[string]interface{}{})
		if err != nil {
			t.Fatal(err)
		}
		tt, err := New("", `{{ $s := repeat 1048576 "a" }}ok`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		for i := range 16 {
			if _, err := tt.RenderPrepared(prepared, state); err != nil {
				t.Fatalf("leaf %d failed: %v", i, err)
			}
		}
		if _, err := tt.RenderPrepared(prepared, state); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected 16 MiB allocBytes ErrLimit, got %v", err)
		}
	})

	t.Run("scanBytes capped at 16 MiB across ReleaseState", func(t *testing.T) {
		state := NewReleaseState(true)
		prepared, err := PrepareModel(map[string]interface{}{"s": strings.Repeat("a", 1<<20)})
		if err != nil {
			t.Fatal(err)
		}
		tt, err := New("", `{{ sha256sum .s }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		for i := range 16 {
			if _, err := tt.RenderPrepared(prepared, state); err != nil {
				t.Fatalf("leaf %d failed: %v", i, err)
			}
		}
		if _, err := tt.RenderPrepared(prepared, state); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected 16 MiB scanBytes ErrLimit, got %v", err)
		}
	})
}

func TestTier1WithholdsUserFailAndCapsShownMessages(t *testing.T) {
	prepared, err := PrepareModel(map[string]interface{}{
		"Context": map[string]interface{}{"secret": canary},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"fail":     `{{ fail (toJson .Context) }}`,
		"required": `{{ required (toJson .Context) .missing }}`,
	} {
		t.Run("withheld/"+name, func(t *testing.T) {
			tt, err := New("", src, "", ReleaseFunctions())
			if err != nil {
				t.Fatal(err)
			}
			_, err = tt.RenderPrepared(prepared, NewReleaseState(true))
			if err == nil || strings.Contains(err.Error(), canary) {
				t.Fatalf("%s leaked canary when withheld: %v", name, err)
			}
			if !strings.Contains(err.Error(), withheld) {
				t.Fatalf("%s error = %v, want withheld notice", name, err)
			}
		})
	}

	t.Run("giant fail message capped UTF-8 safely", func(t *testing.T) {
		tt, err := New("", `{{ fail (repeat 5000 "é") }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		_, err = tt.RenderPrepared(prepared, NewReleaseState(false))
		if err == nil {
			t.Fatal("expected error")
		}
		if len(err.Error()) > maxShownMessageBytes+128 || !utf8.ValidString(err.Error()) || !strings.HasSuffix(err.Error(), "...") {
			t.Fatalf("unexpected giant fail error: len=%d valid=%v msg=%q", len(err.Error()), utf8.ValidString(err.Error()), err.Error())
		}
	})
}

func TestTier2BlocksCodexB1DiamondDAGBareActionOOM(t *testing.T) {
	t.Run("constructed 30-level diamond DAG with bare root output", func(t *testing.T) {
		src := `{{ $root := dict "a" (repeat 16 "x") }}{{ range until 30 }}{{ $root = dict "l" $root "r" $root }}{{ end }}{{ $root }}`
		tt, err := New("", src, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = tt.RenderToText(map[string]interface{}{})
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on constructed diamond DAG, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("constructed diamond DAG took too long: %s", elapsed)
		}
	})

	t.Run("pre-built 30-level diamond DAG passed into bare action output", func(t *testing.T) {
		node := map[string]interface{}{"leaf": "xxxxxxxxxxxxxxxx"}
		for range 25 {
			node = map[string]interface{}{"l": node, "r": node}
		}
		tt, err := New("", `{{ .root }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = tt.(*tmpl).executePackage(map[string]interface{}{"root": node}, NewPackageState())
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit from __kcdOut plainSize guard on bare diamond DAG, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("bare diamond DAG guard took too long: %s", elapsed)
		}
	})
}

func TestTier2BlocksRetainedBytesOOMLoops(t *testing.T) {
	cases := map[string]string{
		"D2 append+repeat 40 GB loop": `{{ $l := list }}{{ range until 10000 }}{{ $l = append $l (repeat 4000000 "x") }}{{ end }}`,
		"Fable B1 set+repeat loop":    `{{ $d := dict }}{{ range $i := until 10000 }}{{ $_ := set $d (printf "%d" $i) (repeat 4000000 "x") }}{{ end }}`,
		"aliased dict set loop":       `{{ $s := repeat 4000000 "x" }}{{ $d := dict }}{{ range $i := until 100 }}{{ $_ := set $d (printf "%d" $i) $s }}{{ end }}`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", src, "", PackageFunctions(false))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = tt.RenderToText(map[string]interface{}{})
			if err == nil || !errors.Is(err, ErrLimit) {
				t.Fatalf("%s: expected ErrLimit, got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s took too long: %s", name, elapsed)
			}
		})
	}
}

func TestTier2TickCapAndRetryableTimeout(t *testing.T) {
	t.Run("range tick cap returns fatal ErrLimit", func(t *testing.T) {
		for name, src := range map[string]string{
			"nested range until 10000": `{{ range until 10000 }}{{ range until 10000 }}{{ end }}{{ end }}`,
			"range over MaxInt64":      `{{ range 9223372036854775807 }}{{ end }}`,
		} {
			t.Run(name, func(t *testing.T) {
				tt, err := New("", src, "", PackageFunctions(false))
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				_, err = tt.RenderToText(map[string]interface{}{})
				if err == nil || !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
					t.Fatalf("%s: expected ErrLimit (not ErrRenderTimeout), got %v", name, err)
				}
				if strings.Contains(err.Error(), "__kcd") {
					t.Fatalf("%s: error leaked internal symbol: %v", name, err)
				}
				if elapsed := time.Since(start); elapsed > 2*time.Second {
					t.Fatalf("%s took too long: %s", name, elapsed)
				}
			})
		}
	})

	t.Run("expired deadline returns distinct retryable ErrRenderTimeout on straight-line action", func(t *testing.T) {
		tt, err := New("", `{{ $_ := ne .a .b }}ok`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		expired := &PackageState{deadline: time.Now().Add(-time.Second)}
		pr := &PackageRenderer{state: expired}
		_, err = pr.RenderToText(tt, map[string]interface{}{"a": "x", "b": "y"})
		if err == nil || !errors.Is(err, ErrRenderTimeout) {
			t.Fatalf("expected ErrRenderTimeout, got %v", err)
		}
		if errors.Is(err, ErrLimit) {
			t.Fatalf("ErrRenderTimeout must NOT match ErrLimit: %v", err)
		}
		if strings.Contains(err.Error(), "__kcd") {
			t.Fatalf("timeout error leaked internal symbol: %v", err)
		}
	})

	t.Run("PackageRenderer shares state across multiple templates", func(t *testing.T) {
		pr := NewPackageRenderer()
		tt, err := New("", `{{ range until 10000 }}{{ end }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		for i := range 4 {
			if _, err := pr.RenderToText(tt, map[string]interface{}{}); err != nil {
				t.Fatalf("render %d failed: %v", i, err)
			}
		}
		if _, err := pr.RenderToText(tt, map[string]interface{}{}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected shared PackageRenderer tick ErrLimit, got %v", err)
		}
	})
}

func TestUserTemplatesCannotCallInternalHooks(t *testing.T) {
	for _, funcs := range []Functions{ReleaseFunctions(), PackageFunctions(false)} {
		for _, fn := range []string{tickFuncName, outFuncName, rangeFuncName} {
			if _, err := New("", "{{ "+fn+" }}", "", funcs); err == nil {
				t.Fatalf("expected parse error for internal function %q", fn)
			}
		}
	}
}

func TestTier2RegexAndEscaperGuards(t *testing.T) {
	t.Run("SF1 455x a{0,1000}+b repeat expansion bomb", func(t *testing.T) {
		pattern := strings.Repeat("a{0,1000}", 455) + "b"
		input := strings.Repeat("a", 10*1024)
		for name, src := range map[string]string{
			"regexMatch":      `{{ regexMatch .pat .in }}`,
			"regexReplaceAll": `{{ regexReplaceAll .pat .in "x" }}`,
		} {
			t.Run(name, func(t *testing.T) {
				tt, err := New("", src, "", PackageFunctions(false))
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				_, err = tt.RenderToText(map[string]interface{}{"pat": pattern, "in": input})
				if err == nil || !errors.Is(err, ErrLimit) {
					t.Fatalf("%s: expected ErrLimit, got %v", name, err)
				}
				if elapsed := time.Since(start); elapsed > 2*time.Second {
					t.Fatalf("%s took too long: %s", name, elapsed)
				}
			})
		}
	})

	t.Run("SF1 OpLiteral repeat bomb rejected pre-Simplify", func(t *testing.T) {
		for _, litLen := range []int{2000, 4000} {
			pattern := "(?:" + strings.Repeat("a", litLen) + "){1000}"
			for name, src := range map[string]string{
				"regexMatch":      `{{ regexMatch .pat "a" }}`,
				"regexReplaceAll": `{{ regexReplaceAll .pat "a" "b" }}`,
			} {
				t.Run(fmt.Sprintf("%s/%d", name, litLen), func(t *testing.T) {
					tt, err := New("", src, "", PackageFunctions(false))
					if err != nil {
						t.Fatal(err)
					}
					start := time.Now()
					_, err = tt.RenderToText(map[string]interface{}{"pat": pattern})
					if err == nil || !errors.Is(err, ErrLimit) {
						t.Fatalf("%s/%d: expected ErrLimit, got %v", name, litLen, err)
					}
					if elapsed := time.Since(start); elapsed > 2*time.Second {
						t.Fatalf("%s/%d took too long: %s", name, litLen, elapsed)
					}
				})
			}
		}
	})

	t.Run("escapers bound oversized output", func(t *testing.T) {
		big := strings.Repeat("<", maxRenderedText/2)
		for _, fn := range []string{"html", "js", "urlquery"} {
			t.Run(fn, func(t *testing.T) {
				tt, err := New("", "{{ "+fn+" .big }}", "", PackageFunctions(false))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tt.RenderToText(map[string]interface{}{"big": big}); err == nil || !errors.Is(err, ErrLimit) {
					t.Fatalf("%s: expected ErrLimit on oversized escape, got %v", fn, err)
				}
			})
		}
	})
}

func TestFromYamlBlocksAliasBombsAndFailsClosedOnYamlV3Error(t *testing.T) {
	t.Run("exponential alias graph", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("a0: &a0 [x, x, x, x, x, x, x, x, x, x]\n")
		for i := 1; i <= 12; i++ {
			fmt.Fprintf(&sb, "a%d: &a%d [*a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d]\n",
				i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
		}
		tt, err := New("", `{{ fromYaml .doc }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = tt.RenderToText(map[string]interface{}{"doc": sb.String()})
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on YAML alias graph bomb, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("YAML alias bomb took too long: %s", elapsed)
		}
	})

	t.Run("large scalar alias amplification", func(t *testing.T) {
		big := strings.Repeat("a", 512*1024)
		doc := fmt.Sprintf("s: &s %q\nl: [%s]\n", big, strings.TrimSuffix(strings.Repeat("*s,", 30), ","))
		tt, err := New("", `{{ fromYaml .doc }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		_, err = tt.RenderToText(map[string]interface{}{"doc": doc})
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on YAML scalar alias bomb, got %v", err)
		}
	})

	t.Run("yaml.v3 parse error fails closed before yaml.v2", func(t *testing.T) {
		// Unquoted colon inside a flow sequence or tab indentation is rejected by yaml.v3
		// before yaml.v2 can parse or expand any aliases.
		diffDoc := "a: &a [x, x]\nb:\n\t- *a\n"
		m, err := fromYAML(diffDoc)
		if err != nil {
			t.Fatalf("fromYaml returned error instead of Error map entry: %v", err)
		}
		if _, ok := m["Error"]; !ok {
			t.Fatalf("expected fromYaml to fail closed on yaml.v3 parse error, got %v", m)
		}
		tt, err := New("", `{{ .doc }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tt.RenderToMap(map[string]interface{}{"doc": diffDoc}); err == nil {
			t.Fatalf("expected RenderToMap to fail closed on yaml.v3 parse error")
		}
	})
}

func TestPreparedModelReusesReadOnlyDataAndIsolatesMutators(t *testing.T) {
	model := map[string]interface{}{
		"Context": map[string]interface{}{"host": "demo.example", "items": []string{"b", "a"}},
	}
	prepared, err := PrepareModel(model)
	if err != nil {
		t.Fatal(err)
	}
	state := NewReleaseState(true)
	readOnly, err := New("", `{{ .Context.host }}-{{ join "," .Context.items }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	mutator, err := New("", `{{ $_ := set .Context "host" "mutated" }}{{ .Context.host }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	gotMut, err := mutator.RenderPrepared(prepared, state)
	if err != nil || gotMut != "mutated" {
		t.Fatalf("mutator render: got %q (%v), want mutated", gotMut, err)
	}
	gotRead, err := readOnly.RenderPrepared(prepared, state)
	if err != nil || gotRead != "demo.example-b,a" {
		t.Fatalf("readOnly render after mutator: got %q (%v), want demo.example-b,a", gotRead, err)
	}
	chainMutator, err := New("", `{{ (set .Context "host" "chain-mutated").host }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	gotChain, err := chainMutator.RenderPrepared(prepared, state)
	if err != nil || gotChain != "chain-mutated" {
		t.Fatalf("chainMutator render: got %q (%v), want chain-mutated", gotChain, err)
	}
	gotReadAfterChain, err := readOnly.RenderPrepared(prepared, state)
	if err != nil || gotReadAfterChain != "demo.example-b,a" {
		t.Fatalf("readOnly render after chainMutator: got %q (%v), want demo.example-b,a", gotReadAfterChain, err)
	}
}

func TestTier1MathAndConversionRejectContainersAndChargeStrings(t *testing.T) {
	largeCtx := make(map[string]interface{}, 200)
	for i := range 200 {
		largeCtx[fmt.Sprintf("k%d", i)] = strings.Repeat("x", 1024)
	}
	model := map[string]interface{}{"Context": largeCtx, "list": []interface{}{1, 2, 3}}
	prepared, err := PrepareModel(model)
	if err != nil {
		t.Fatal(err)
	}
	containerCalls := []string{
		`{{ int .Context }}`,
		`{{ int64 .Context }}`,
		`{{ float64 .Context }}`,
		`{{ add1 .Context }}`,
		`{{ add 1 .Context }}`,
		`{{ sub .Context 1 }}`,
		`{{ mul .Context 2 }}`,
		`{{ div .Context 2 }}`,
		`{{ mod .Context 2 }}`,
		`{{ max 1 .Context }}`,
		`{{ min 1 .Context }}`,
		`{{ divf .Context 2 }}`,
		`{{ mulf .Context 2 }}`,
		`{{ int .list }}`,
	}
	for _, src := range containerCalls {
		t.Run(src, func(t *testing.T) {
			tt, err := New("", src, "", ReleaseFunctions())
			if err != nil {
				t.Fatalf("parse %s: %v", src, err)
			}
			start := time.Now()
			_, err = tt.RenderPrepared(prepared, NewReleaseState(true))
			if err == nil || !errors.Is(err, ErrLimit) {
				t.Fatalf("expected ErrLimit for %s, got %v", src, err)
			}
			if time.Since(start) > 500*time.Millisecond {
				t.Fatalf("container rejection for %s took too long", src)
			}
		})
	}

	// Scalar calls work normally and charge string scan bytes against the shared 16 MiB cap.
	emptyPrepared, err := PrepareModel(map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	ttOK, err := New("", `{{ add (int "40") (atoi "2") }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	got, err := ttOK.RenderPrepared(emptyPrepared, NewReleaseState(true))
	if err != nil || got != "42" {
		t.Fatalf("scalar math got %q (%v), want 42", got, err)
	}
	bigNum := strings.Repeat("9", 512*1024)
	scanPrepared, err := PrepareModel(map[string]interface{}{"s": bigNum})
	if err != nil {
		t.Fatal(err)
	}
	ttScan, err := New("", `{{ int .s }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	st := NewReleaseState(true)
	hitLimit := false
	for range 40 {
		if _, err := ttScan.RenderPrepared(scanPrepared, st); err != nil {
			if !errors.Is(err, ErrLimit) {
				t.Fatalf("expected ErrLimit on math string scan cap, got %v", err)
			}
			hitLimit = true
			break
		}
	}
	if !hitLimit {
		t.Fatal("expected shared scan cap to stop repeated large string conversions")
	}
}

func TestTier2ResolveDNSRespectsPackageDeadlineAndPostExecCheck(t *testing.T) {
	origLookup := lookupIPAddr
	t.Cleanup(func() { lookupIPAddr = origLookup })

	t.Run("trailing resolveDNS cancelled by package deadline returns ErrRenderTimeout", func(t *testing.T) {
		lookupIPAddr = func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		tt, err := New("", `{{ $x := resolveDNS "slow.example" }}ok`, "", PackageFunctions(true))
		if err != nil {
			t.Fatal(err)
		}
		renderer := &PackageRenderer{state: &PackageState{deadline: time.Now().Add(60 * time.Millisecond)}}
		start := time.Now()
		_, err = renderer.RenderToText(tt, map[string]interface{}{})
		if err == nil || !errors.Is(err, ErrRenderTimeout) || !errors.Is(err, ErrDNSTimeout) || errors.Is(err, ErrLimit) {
			t.Fatalf("expected retryable ErrDNSTimeout/ErrRenderTimeout, got %v", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("resolveDNS did not abort promptly on deadline (%s)", time.Since(start))
		}
	})

	t.Run("post-execution deadline check rejects render finishing after deadline", func(t *testing.T) {
		lookupIPAddr = func(_ context.Context, _ string) ([]net.IPAddr, error) {
			time.Sleep(60 * time.Millisecond)
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		tt, err := New("", `{{ $x := resolveDNS "slow-success.example" }}ok`, "", PackageFunctions(true))
		if err != nil {
			t.Fatal(err)
		}
		renderer := &PackageRenderer{state: &PackageState{deadline: time.Now().Add(30 * time.Millisecond)}}
		_, err = renderer.RenderToText(tt, map[string]interface{}{})
		if err == nil || !errors.Is(err, ErrRenderTimeout) || !errors.Is(err, ErrDNSTimeout) || errors.Is(err, ErrLimit) {
			t.Fatalf("expected post-execution ErrDNSTimeout/ErrRenderTimeout, got %v", err)
		}
	})
}

func TestTier2RegexWorkBudgetAndTickCharging(t *testing.T) {
	t.Run("rejects heavy single-call regexMatch and regexReplaceAll on large inputs promptly", func(t *testing.T) {
		for name, src := range map[string]string{
			"regexMatch_inst_cap":        `{{ regexMatch "a{0,900}b" "a" }}`,
			"regexReplaceAll_inst_cap":   `{{ regexReplaceAll "a{0,900}b" "a" "" }}`,
			"regexMatch_work_budget":     `{{ $s := repeat 4194304 "a" }}{{ regexMatch "a{0,240}b" $s }}`,
			"regexReplaceAll_work_limit": `{{ $s := repeat 4194304 "a" }}{{ regexReplaceAll "a{0,240}b" $s "" }}`,
		} {
			t.Run(name, func(t *testing.T) {
				tt, err := New("", src, "", PackageFunctions(false))
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{})
				if err == nil || !errors.Is(err, ErrLimit) {
					t.Fatalf("%s: expected deterministic ErrLimit, got %v", name, err)
				}
				if elapsed := time.Since(start); elapsed > time.Second {
					t.Fatalf("%s took too long: %s", name, elapsed)
				}
			})
		}
	})

	t.Run("chained regexMatch calls inside one action hit deterministic ErrLimit via tick charging", func(t *testing.T) {
		var calls strings.Builder
		calls.WriteString(`{{ $s := repeat 4096 "a" }}{{ if or`)
		for range 100 {
			calls.WriteString(` (regexMatch "a{0,240}b" $s)`)
		}
		calls.WriteString(` }}yes{{ end }}`)
		tt, err := New("", calls.String(), "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{})
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("chained regexMatch: expected deterministic ErrLimit, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("chained regexMatch took too long (%s), expected prompt step limit", elapsed)
		}
	})

	t.Run("empty-subject compile loop and Unicode class amplification hit deterministic ErrLimit", func(t *testing.T) {
		ttUnicode, err := New("", `{{ regexMatch .pat "" }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewPackageRenderer().RenderToText(ttUnicode, map[string]interface{}{
			"pat": "[" + strings.Repeat(`\pL`, 100) + "]",
		}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on Unicode property class amplification, got %v", err)
		}
		if _, err := NewPackageRenderer().RenderToText(ttUnicode, map[string]interface{}{
			"pat": "(?i)[" + strings.Repeat("B-\U0001e943", 100) + "]",
		}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on case-folded wide range amplification, got %v", err)
		}
		if _, err := NewPackageRenderer().RenderToText(ttUnicode, map[string]interface{}{
			"pat": "[0-[:](?i)[" + strings.Repeat("B-\U0001e943", 100) + "]:]",
		}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on range-bracket (?i) bypass, got %v", err)
		}

		ttLoop, err := New("", `{{ range until 24000 }}{{ $_ := regexMatch "a{0,240}b" "" }}{{ end }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = NewPackageRenderer().RenderToText(ttLoop, map[string]interface{}{})
		if err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("empty-subject compile loop: expected deterministic ErrLimit, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("empty-subject compile loop took too long (%s)", elapsed)
		}
	})

	t.Run("legitimate regexMatch and regexReplaceAll succeed under Tier 2 budgets", func(t *testing.T) {
		tt, err := New("", `{{ regexMatch "^[0-9a-f]{128}$" .hex }}:{{ regexMatch "^.{0,255}$" .lbl }}:{{ regexReplaceAll "[0-9]+" "v12-r34" "X" }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		out, err := NewPackageRenderer().RenderToText(tt, map[string]interface{}{
			"hex": strings.Repeat("a", 128),
			"lbl": strings.Repeat("x", 255),
		})
		if err != nil {
			t.Fatalf("legitimate regex template failed: %v", err)
		}
		if out != "true:true:vX-rX" {
			t.Fatalf("got %q, want true:true:vX-rX", out)
		}
	})
}

func TestBoundedDecimalDivfMulf(t *testing.T) {
	// Exact decimal semantics (no float64 binary rounding drift like 0.30000000000000004)
	// and preservation of wide intermediate scientific exponents (e.g. -1200 -> 1).
	exactExpr := "{{ mulf 0.1 3 }}:{{ mulf 0.1 0.2 }}:{{ divf 0.3 0.1 }}:{{ divf 7 2 }}:{{ mulf 1.5 2 }}:{{ divf -7 2 }}:{{ mulf 1e-308 1e-308 }}:{{ mulf 1e-300 1e-300 1e-300 1e-300 1e300 1e300 1e300 1e300 }}:{{ divf 1e-300 1e300 1e300 1e300 1e-300 1e-300 1e-300 1e-300 }}"
	ttExact, err := New("", exactExpr, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	out, err := ttExact.RenderToText(map[string]interface{}{})
	if err != nil {
		t.Fatalf("exact bounded decimal divf/mulf failed: %v", err)
	}
	if out != "0.3:0.02:3:3.5:3:-3.5:0:1:1" {
		t.Fatalf("got %q, want 0.3:0.02:3:3.5:3:-3.5:0:1:1", out)
	}
	// Intermediate exponent underflow or overflow past maxDecimalAbsExp fails explicitly
	// instead of silently collapsing an intermediate value to zero.
	small := boundedDecimal{mant: bigOne, exp: -maxDecimalAbsExp}
	step, err := boundedDecimalFromFloat("mulf", 1e-10)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := mulBoundedDecimal("mulf", small, step); err == nil {
		t.Fatalf("expected explicit error on intermediate exponent underflow past -maxDecimalAbsExp, got %+v", got)
	}
	large := boundedDecimal{mant: bigOne, exp: maxDecimalAbsExp}
	upStep, err := boundedDecimalFromFloat("mulf", 1e10)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := mulBoundedDecimal("mulf", large, upStep); err == nil {
		t.Fatalf("expected explicit error on intermediate exponent overflow past +maxDecimalAbsExp, got %+v", got)
	}
	// Division by zero and extreme overflows must fail fast and never return +Inf or NaN.
	for _, badExpr := range []string{
		"{{ divf 1 0 }}",
		"{{ divf 0 0 }}",
		"{{ divf 1e308 7e-308 7e-308 7e-308 }}",
		"{{ mulf 1e308 1e308 }}",
	} {
		ttBad, err := New("", badExpr, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if badOut, err := ttBad.RenderToText(map[string]interface{}{}); err == nil {
			t.Fatalf("expected %q to fail on division-by-zero/non-finite result, got %q", badExpr, badOut)
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("bounded decimal %q took too long: %s", badExpr, elapsed)
		}
	}
}

func TestMathAndSingleActionFanoutHardening(t *testing.T) {
	t.Run("Tier 1 rejects literal operand flood and >maxMathArgs divf", func(t *testing.T) {
		flood := "{{ divf 1e308" + strings.Repeat(" 7e-308", maxReleaseOperands+1) + " }}"
		if _, err := New("", flood, "", ReleaseFunctions()); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected parse-time ErrLimit on Tier 1 literal operand flood, got %v", err)
		}
		tooManyMathArgs := "{{ divf 1e308" + strings.Repeat(" 7e-308", maxMathArgs) + " }}"
		ttMany, err := New("", tooManyMathArgs, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ttMany.RenderToText(map[string]interface{}{}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on >maxMathArgs divf, got %v", err)
		}
	})

	t.Run("Tier 2 rejects single-action command/arg fanout and bounds contains/hasPrefix/hasSuffix and rune-heavy regexes", func(t *testing.T) {
		var manyContains strings.Builder
		manyContains.WriteString(`{{ if or`)
		for range maxPackagePipeCommands + 1 {
			manyContains.WriteString(` (contains "x" "y")`)
		}
		manyContains.WriteString(` }}yes{{ end }}`)
		if _, err := New("", manyContains.String(), "", PackageFunctions(false)); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected parse-time ErrLimit on single-action command fanout, got %v", err)
		}

		eqFlood := `{{ if eq "a"` + strings.Repeat(` "b"`, maxPackagePipeArgs) + ` }}yes{{ end }}`
		if _, err := New("", eqFlood, "", PackageFunctions(false)); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected parse-time ErrLimit on single-action eq arg flood, got %v", err)
		}

		// Looped contains on 4 MiB string charges ticks and hits deterministic ErrLimit promptly.
		ttContains, err := New("", `{{ $h := repeat 4194304 "a" }}{{ range until 100 }}{{ $_ := contains "b" $h }}{{ end }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := NewPackageRenderer().RenderToText(ttContains, map[string]interface{}{}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on repeated 4 MiB contains, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("contains tick charging took too long: %s", elapsed)
		}

		// Repeated Unicode class compileOnePass rune bomb hits deterministic ErrLimit.
		ttRune, err := New("", `{{ regexMatch .pat "a" }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		for _, badPat := range []string{
			`^\p{Cn}{294}00$`,
			strings.Repeat("^", 585) + `[\p{Lu}\p{Cn}\p{Mn}\p{Po}\p{So}\p{Nd}\p{Sm}\p{Sk}]$`,
			"^" + strings.Repeat("(", 290) + `(?:a??)?[\p{Lu}\p{Cn}]` + strings.Repeat(")", 290) + "$",
		} {
			if _, err := NewPackageRenderer().RenderToText(ttRune, map[string]interface{}{"pat": badPat}); err == nil || !errors.Is(err, ErrLimit) {
				t.Fatalf("expected ErrLimit on regex rune-table amplification (%q), got %v", badPat, err)
			}
		}

		// Shrinking string helpers (trim, trimAll) on 4 MiB inputs charge ticks and hit deterministic ErrLimit.
		ttTrim, err := New("", `{{ $s := repeat 4194304 " " }}{{ range until 100 }}{{ $_ := trim $s }}{{ end }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewPackageRenderer().RenderToText(ttTrim, map[string]interface{}{}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected deterministic ErrLimit on repeated 4 MiB trim, got %v", err)
		}

		// Legitimate contains/hasPrefix/hasSuffix/sha256sum succeed cleanly.
		ttOK, err := New("", `{{ contains "bc" "abcd" }}:{{ hasPrefix "ab" "abcd" }}:{{ hasSuffix "cd" "abcd" }}:{{ len (sha256sum "hello") }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		out, err := NewPackageRenderer().RenderToText(ttOK, map[string]interface{}{})
		if err != nil || out != "true:true:true:64" {
			t.Fatalf("legitimate Tier 2 string checks: got %q (%v), want true:true:true:64", out, err)
		}
	})
}

func TestFromJSONStreamingNodeBound(t *testing.T) {
	// Streaming fromJson rejects map-flood JSON promptly before allocating >50k maps.
	ttFromJSON, err := New("", `{{ $s := printf "{\"a\":[%s{}]}" (repeat 100000 "{},") }}{{ $m := fromJson $s }}ok`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	startJSON := time.Now()
	if _, err := NewPackageRenderer().RenderToText(ttFromJSON, map[string]interface{}{}); err == nil || !errors.Is(err, ErrLimit) {
		t.Fatalf("expected ErrLimit on streaming fromJson node bomb, got %v", err)
	}
	if elapsed := time.Since(startJSON); elapsed > 500*time.Millisecond {
		t.Fatalf("streaming fromJson bomb took too long: %s", elapsed)
	}
	ttFromJSONOK, err := New("", `{{ $m := fromJson "{\"a\":1,\"b\":[true,\"x\"]}" }}{{ $m.a }}:{{ len $m.b }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttFromJSONOK, map[string]interface{}{}); err != nil || out != "1:2" {
		t.Fatalf("valid fromJson got %q (%v), want 1:2", out, err)
	}
}

func TestKeysOutputGuardAndLazyPlainCopyPathHardening(t *testing.T) {
	t.Run("Tier 1 and Tier 2 keys enforce cumulative key bytes before sort and output", func(t *testing.T) {
		bigKey := strings.Repeat("k", 600000)
		model := map[string]interface{}{
			"Context": map[string]interface{}{bigKey: 1},
		}
		// Tier 1: calling keys on .Context twice exceeds maxReleaseDerivedString (1 MiB).
		ttRel, err := New("", `{{ keys .Context .Context }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ttRel.RenderToText(model); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on Tier 1 oversized keys, got %v", err)
		}
		// Tier 1 positive: small keys succeed.
		ttRelOK, err := New("", `{{ keys .Context | join "," }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		if out, err := ttRelOK.RenderToText(map[string]interface{}{"Context": map[string]interface{}{"b": 1, "a": 2}}); err != nil || out != "a,b" {
			t.Fatalf("valid Tier 1 keys: got %q (%v), want a,b", out, err)
		}
		// Tier 2: calling keys on 8 copies of 600 KB key exceeds maxRenderedText (4 MiB) before sort.
		ttPkg, err := New("", `{{ keys .Context .Context .Context .Context .Context .Context .Context .Context }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewPackageRenderer().RenderToText(ttPkg, model); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on Tier 2 oversized keys, got %v", err)
		}
	})

	t.Run("Tier 1 __kcdOut rejects oversized composite values before fmt.Fprint", func(t *testing.T) {
		bigStr := strings.Repeat("x", 1<<20)
		bigMap := map[string]interface{}{"a": bigStr, "b": bigStr, "c": bigStr, "d": bigStr, "e": bigStr}
		ttRel, err := New("", `{{ .Context }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ttRel.RenderToText(map[string]interface{}{"Context": bigMap}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit from Tier 1 __kcdOut guard on >4 MiB composite output, got %v", err)
		}
	})

	t.Run("plainCopy avoids quadratic path allocation under huge keys while preserving violation path formatting", func(t *testing.T) {
		bigKey := strings.Repeat("a", 500000)
		arr := make([]interface{}, 50000)
		for i := range arr {
			arr[i] = i
		}
		model := map[string]interface{}{
			"Context": map[string]interface{}{bigKey: arr},
		}
		start := time.Now()
		renderer, err := NewPackageRendererWithModel(model)
		if err != nil {
			t.Fatalf("NewPackageRendererWithModel failed: %v", err)
		}
		tt, err := New("", `ok`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if out, err := renderer.RenderToText(tt, model); err != nil || out != "ok" {
				t.Fatalf("render with prepared PackageRenderer failed: out=%q err=%v", out, err)
			}
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("lazy plainCopy + prepared PackageRenderer took too long: %s", elapsed)
		}

		// Violation formatting still reports exact dotted/indexed path.
		badModel := map[string]interface{}{
			"Entries": []map[string]interface{}{{"bad": struct{}{}}},
		}
		if _, err := PrepareModel(badModel); err == nil || !strings.Contains(err.Error(), "Entries[0].bad is a struct {}") {
			t.Fatalf("expected exact violation path 'Entries[0].bad is a struct {}', got %v", err)
		}
	})
}

func TestPrintfIndexScanAndLinearSubstringSearchHardening(t *testing.T) {
	t.Run("printf rejects unclosed and trailing-bracket %[ floods in O(N) across both tiers", func(t *testing.T) {
		ttRel, err := New("", `{{ printf (repeat 120000 "%[a") }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := ttRel.RenderToText(map[string]interface{}{}); err == nil || !errors.Is(err, ErrLimit) {
			t.Fatalf("expected ErrLimit on Tier 1 %%[ flood, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("Tier 1 %%[ flood took too long: %s", elapsed)
		}

		for name, tmplSrc := range map[string]string{
			"unclosed":         `{{ printf (repeat 140000 "%[%") }}`,
			"trailing_bracket": `{{ printf (print (repeat 140000 "%[%") "]") }}`,
		} {
			ttPkg, err := New("", tmplSrc, "", PackageFunctions(false))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if _, err := NewPackageRenderer().RenderToText(ttPkg, map[string]interface{}{}); err == nil || !errors.Is(err, ErrLimit) {
				t.Fatalf("Tier 2 %s: expected ErrLimit, got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("Tier 2 %s took too long: %s", name, elapsed)
			}
		}

		// Valid positional indexing and short %p rejection remain intact.
		ttOK, err := New("", `{{ printf "%[2]s-%[1]s" "a" "b" }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := NewPackageRenderer().RenderToText(ttOK, map[string]interface{}{}); err != nil || out != "b-a" {
			t.Fatalf("valid positional printf got %q (%v), want b-a", out, err)
		}
	})

	t.Run("Rabin-Karp Thue-Morse collision stays strictly linear across contains, replace, and split*", func(t *testing.T) {
		var w strings.Builder
		for i := range 256 {
			bits := 0
			for x := i; x > 0; x &= x - 1 {
				bits++
			}
			if bits%2 == 0 {
				w.WriteByte('c')
			} else {
				w.WriteByte('a')
			}
		}
		collisionSuffix := w.String()
		haystack := strings.Repeat("b", 1<<20)
		needle := strings.Repeat("b", (1<<19)-256) + collisionSuffix
		model := map[string]interface{}{"s": haystack, "p": needle}

		start := time.Now()
		ttRel, err := New("", `{{ contains .p .s }}:{{ len (replace .p "x" .s) }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		out, err := ttRel.RenderToText(model)
		if err != nil || out != "false:1048576" {
			t.Fatalf("Tier 1 collision test got %q (%v), want false:1048576", out, err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Tier 1 Thue-Morse contains/replace took too long: %s", elapsed)
		}

		startPkg := time.Now()
		ttPkg, err := New("", `{{ contains .p .s }}:{{ len (splitList .p .s) }}:{{ len (split .p .s) }}:{{ len (splitn .p 2 .s) }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		outPkg, err := NewPackageRenderer().RenderToText(ttPkg, model)
		if err != nil || outPkg != "false:1:1:1" {
			t.Fatalf("Tier 2 collision test got %q (%v), want false:1:1:1", outPkg, err)
		}
		if elapsed := time.Since(startPkg); elapsed > 2*time.Second {
			t.Fatalf("Tier 2 Thue-Morse contains/split* took too long: %s", elapsed)
		}

		// Differential parity on long periodic/overlapping needles (> 63 bytes).
		longSep := strings.Repeat("ab", 40) + "a"
		src := longSep + "X" + longSep + longSep + "Y"
		gotRepl, err := linearReplaceAll(longSep, "Z", src, maxRenderedText, nil, nil)
		if err != nil || gotRepl != strings.ReplaceAll(src, longSep, "Z") {
			t.Fatalf("linearReplaceAll parity mismatch: got %q (%v), want %q", gotRepl, err, strings.ReplaceAll(src, longSep, "Z"))
		}
		gotParts, err := linearSplit("splitList", longSep, src, -1, nil)
		if err != nil || strings.Join(gotParts, "|") != strings.Join(strings.Split(src, longSep), "|") {
			t.Fatalf("linearSplit parity mismatch: got %v (%v)", gotParts, err)
		}
	})
}

func TestCollapsedHighParseCostRegexDeterministicErrLimit(t *testing.T) {
	pat := `(?i)[` + strings.Repeat(`\p{Lu}`, 15) + `\P{Lu}]`
	tt, err := New("", `{{ range until 5000 }}{{ $_ := regexMatch $.pat "a" }}{{ end }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{"pat": pat})
	if err == nil || !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
		t.Fatalf("expected deterministic ErrLimit (not timeout) on collapsed regex loop, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("collapsed regex loop took too long: %s", elapsed)
	}
}

func TestRegexReplaceAllQuadraticRestartAndValidLinearPatterns(t *testing.T) {
	bigA := strings.Repeat("a", 4<<20)
	midA := strings.Repeat("a", 200000)
	medA := strings.Repeat("a", 1500000)

	adversarial := map[string]struct {
		pattern string
		source  string
		repl    string
	}{
		"alt_unbounded_4m":       {pattern: `a.*b|a`, source: bigA, repl: ""},
		"alt_unbounded_callback": {pattern: `a.*b|a`, source: midA, repl: ""},
		"alt_unbounded_dollar":   {pattern: `a.*b|a`, source: midA, repl: "$0"},
		"opt_unbounded_callback": {pattern: `a(?:.*b)?`, source: midA, repl: ""},
		"star_concat_unbounded":  {pattern: `(?:.*b)*`, source: midA, repl: ""},
		"repeat_zero_unbounded":  {pattern: `a(?:.*b){0,1}`, source: midA, repl: ""},
		"opt_bounded_fanout":     {pattern: `a(?:.{0,25}b)?`, source: medA, repl: ""},
	}
	for name, tc := range adversarial {
		tt, err := New("", `{{ regexReplaceAll .pat .input .repl }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		start := time.Now()
		_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{
			"pat": tc.pattern, "input": tc.source, "repl": tc.repl,
		})
		if err == nil || !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
			t.Fatalf("%s: expected deterministic ErrLimit (not timeout), got %v", name, err)
		}
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("%s: took too long (%s)", name, elapsed)
		}
	}

	// Legitimate linear patterns with tens of thousands of matches and backreferences still succeed.
	t.Run("legitimate_patterns_succeed", func(t *testing.T) {
		spaces := strings.Repeat("a ", 20000)
		tt1, err := New("", `{{ len (regexReplaceAll " " .s "-") }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := NewPackageRenderer().RenderToText(tt1, map[string]interface{}{"s": spaces}); err != nil || out != "40000" {
			t.Fatalf("space replace got %q (%v), want 40000", out, err)
		}

		ws := strings.Repeat("a  ", 10000)
		tt2, err := New("", `{{ len (regexReplaceAll "\\s+" .s "-") }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := NewPackageRenderer().RenderToText(tt2, map[string]interface{}{"s": ws}); err != nil || out != "20000" {
			t.Fatalf("whitespace replace got %q (%v), want 20000", out, err)
		}

		tt3, err := New("", `{{ regexReplaceAll "a.*b|a" "aaaa" "x" }}|{{ regexReplaceAll "([a-z]+)" "abc def" "[$1]" }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := NewPackageRenderer().RenderToText(tt3, map[string]interface{}{}); err != nil || out != "xxxx|[abc] [def]" {
			t.Fatalf("small valid replace got %q (%v)", out, err)
		}

		altSrc := strings.Repeat("foo ", 200)
		tt4, err := New("", `{{ len (regexReplaceAll "(?:foo|bar)+" .s "x") }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := NewPackageRenderer().RenderToText(tt4, map[string]interface{}{"s": altSrc}); err != nil || out != "400" {
			t.Fatalf("alternation-plus replace got %q (%v), want 400", out, err)
		}
	})
}

func TestTier2ShrinkingAndErrorSwallowingTickAccounting(t *testing.T) {
	// 49k-node sequence YAML/JSON fails to unmarshal into map and returns a tiny {"Error": ...} map.
	seqDoc := "[" + strings.Repeat("1,", 48999) + "1]"
	badB64 := strings.Repeat("A", (4<<20)-1) + "!"
	emptyList := make([]interface{}, 4000)
	for i := range emptyList {
		emptyList[i] = ""
	}
	complexList := make([]interface{}, 200)
	for i := range complexList {
		complexList[i] = map[string]interface{}{"k": i}
	}

	cases := map[string]struct {
		tmpl  string
		model map[string]interface{}
	}{
		"fromYaml_error_loop": {
			tmpl:  `{{ range until 100 }}{{ $_ := fromYaml $.doc }}{{ end }}`,
			model: map[string]interface{}{"doc": seqDoc},
		},
		"fromJson_error_loop": {
			tmpl:  `{{ range until 100 }}{{ $_ := fromJson $.doc }}{{ end }}`,
			model: map[string]interface{}{"doc": seqDoc},
		},
		"b64dec_invalid_loop": {
			tmpl:  `{{ range until 100 }}{{ $_ := b64dec $.b64 }}{{ end }}`,
			model: map[string]interface{}{"b64": badB64},
		},
		"uniq_complex_loop": {
			tmpl:  `{{ range until 100 }}{{ $_ := uniq $.items }}{{ end }}`,
			model: map[string]interface{}{"items": complexList},
		},
		"compact_shrinking_loop": {
			tmpl:  `{{ range until 500 }}{{ $_ := compact $.empties }}{{ end }}`,
			model: map[string]interface{}{"empties": emptyList},
		},
		"without_shrinking_loop": {
			tmpl:  `{{ range until 500 }}{{ $_ := without $.empties "" }}{{ end }}`,
			model: map[string]interface{}{"empties": emptyList},
		},
		"join_shrinking_loop": {
			tmpl:  `{{ range until 500 }}{{ $_ := join "" $.empties }}{{ end }}`,
			model: map[string]interface{}{"empties": emptyList},
		},
	}

	for name, tc := range cases {
		tt, err := New("", tc.tmpl, "", PackageFunctions(false))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		start := time.Now()
		_, err = NewPackageRenderer().RenderToText(tt, tc.model)
		if err == nil || !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
			t.Fatalf("%s: expected deterministic ErrLimit (not timeout), got %v", name, err)
		}
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("%s: took too long (%s)", name, elapsed)
		}
	}

	// Positive sanity checks for valid invocations.
	ttOK, err := New("", `{{ (fromYaml "a: 1").a }}:{{ (fromJson "{\"b\":2}").b }}:{{ b64dec "aGk=" }}:{{ len (compact (list "" "x" "")) }}:{{ len (without (list "a" "b") "a") }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttOK, map[string]interface{}{}); err != nil || out != "1:2:hi:1:1" {
		t.Fatalf("valid Tier 2 functions got %q (%v), want 1:2:hi:1:1", out, err)
	}
}

func TestBoundedComparisonIndexAndLookupTickAccounting(t *testing.T) {
	prefix := strings.Repeat("a", (4<<20)-1)
	sA := prefix + "a"
	sB := prefix + "b"
	model := map[string]interface{}{
		"a": sA,
		"b": sB,
		"m": map[string]interface{}{"x": 1},
		"d": map[string]interface{}{sA: 1},
		"l": []interface{}{sA},
	}

	manyB := strings.Repeat(" $.b", 128)
	manyA := strings.Repeat(" $.a", 128)
	cases := map[string]string{
		"tier2_eq_fanout":   `{{ range until 100 }}{{ $_ := eq $.a` + manyB + ` }}{{ end }}`,
		"tier2_lt_loop":     `{{ range until 100 }}{{ $_ := lt $.a $.b }}{{ end }}`,
		"tier2_hasKey_loop": `{{ range until 100 }}{{ $_ := hasKey $.m $.a }}{{ end }}`,
		"tier2_get_loop":    `{{ range until 100 }}{{ $_ := get $.m $.a }}{{ end }}`,
		"tier2_index_loop":  `{{ range until 100 }}{{ $_ := index $.m $.a }}{{ end }}`,
		"tier2_dig_loop":    `{{ range until 100 }}{{ $_ := dig $.a "def" $.m }}{{ end }}`,
		"tier2_without_str": `{{ range until 10 }}{{ $_ := without $.l` + manyA + ` }}{{ end }}`,
		"tier2_omit_str":    `{{ range until 10 }}{{ $_ := omit $.d` + manyA + ` }}{{ end }}`,
	}
	for name, src := range cases {
		tt, err := New("", src, "", PackageFunctions(false))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		start := time.Now()
		_, err = NewPackageRenderer().RenderToText(tt, model)
		if err == nil || !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
			t.Fatalf("%s: expected deterministic ErrLimit (not timeout), got %v", name, err)
		}
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("%s: took too long (%s)", name, elapsed)
		}
	}

	// Tier 1 eq scan budget catches 1 MiB x 32 comparisons > 16 MiB scan cap.
	bigRel := strings.Repeat("z", 1<<20)
	ttRel, err := New("", `{{ eq .a`+strings.Repeat(" .b", 32)+` }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ttRel.RenderToText(map[string]interface{}{"a": bigRel, "b": bigRel[:(1<<20)-1] + "y"}); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected Tier 1 eq scan ErrLimit, got %v", err)
	}

	// Positive parity across comparison operators and index.
	ttOK, err := New("", `{{ eq 1 2 1 }}:{{ ne "a" "b" }}:{{ lt 1 2 }}:{{ le 2 2 }}:{{ gt "b" "a" }}:{{ ge 3 2 }}:{{ index .nested "k" 1 }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	out, err := NewPackageRenderer().RenderToText(ttOK, map[string]interface{}{
		"nested": map[string]interface{}{"k": []interface{}{"zero", "one"}},
	})
	if err != nil || out != "true:true:true:true:true:true:one" {
		t.Fatalf("positive comparison/index got %q (%v)", out, err)
	}
}

func TestAppendPrependImageRedirectAndCopyModelTickAccounting(t *testing.T) {
	// R3: append/prepend walking a 49k-node nested DAG hits deterministic ErrLimit.
	dagPrefix := `{{- $leaf := until 49 -}}{{- $row := list` + strings.Repeat(" $leaf", 32) +
		` -}}{{- $grid := list` + strings.Repeat(" $row", 31) + ` -}}{{- $big := list $grid -}}`
	for name, op := range map[string]string{"append_dag": "append", "prepend_dag": "prepend"} {
		src := dagPrefix + `{{ range until 200 }}{{ $_ := ` + op + ` $big nil }}{{ end }}`
		tt, err := New("", src, "", PackageFunctions(false))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		start := time.Now()
		_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{})
		if err == nil || !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
			t.Fatalf("%s: expected deterministic ErrLimit (not timeout), got %v", name, err)
		}
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Fatalf("%s: took too long (%s)", name, elapsed)
		}
	}

	// R4: oversized oldPrefix in crafted scope is rejected in both Tier 1 and Tier 2.
	bigUpper := strings.Repeat("A", 1<<20)
	scope := map[string]interface{}{
		ImageRedirectsKey: []interface{}{map[string]interface{}{"oldPrefix": bigUpper}},
	}
	ttImgPkg, err := New("", `{{ imageRedirect "ghcr.io/a/b:1" . }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPackageRenderer().RenderToText(ttImgPkg, scope); !errors.Is(err, ErrLimit) {
		t.Fatalf("Tier 2 oversized oldPrefix expected ErrLimit, got %v", err)
	}
	ttImgRel, err := New("", `{{ (imageRedirect "ghcr.io/a/b:1" .).url }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ttImgRel.RenderToText(scope); !errors.Is(err, ErrLimit) {
		t.Fatalf("Tier 1 oversized oldPrefix expected ErrLimit, got %v", err)
	}

	// R4 positive: legitimate imageRedirect still rewrites normally.
	validScope := map[string]interface{}{
		ImageRedirectsKey: []interface{}{map[string]interface{}{
			"oldPrefix": "docker.io/library",
			"newPrefix": "mirror.local/docker",
		}},
	}
	ttImgOK, err := New("", `{{ (imageRedirect "docker.io/library/nginx:1.25" .).url }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttImgOK, validScope); err != nil || out != "mirror.local/docker/nginx:1.25" {
		t.Fatalf("valid imageRedirect got %q (%v)", out, err)
	}

	// R7: repeated deep-copying via mutating templateHeader hits deterministic ErrLimit.
	bigModel := make(map[string]interface{}, 20000)
	for i := range 20000 {
		bigModel[fmt.Sprintf("k%05d", i)] = i
	}
	renderer, err := NewPackageRendererWithModel(bigModel)
	if err != nil {
		t.Fatal(err)
	}
	mutTmpl, err := New("", `ok`, `{{if false}}{{$_ := set (dict) "k" 1}}{{end}}`, PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	var copyErr error
	for range 800 {
		if _, err := renderer.RenderToText(mutTmpl, bigModel); err != nil {
			copyErr = err
			break
		}
	}
	if copyErr == nil || !errors.Is(copyErr, ErrLimit) || errors.Is(copyErr, ErrRenderTimeout) {
		t.Fatalf("expected deterministic ErrLimit on repeated full-model recopying, got %v", copyErr)
	}
}

func TestTemplateASTNodeAndDepthLimits(t *testing.T) {
	// 20,000 {{.}} actions -> 60,000 AST nodes > maxTemplateASTNodes (50,000).
	if _, err := New("", strings.Repeat("{{.}}", 20000), "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected ErrLimit on excessive AST nodes, got %v", err)
	}
	// 300 nested {{if true}} levels > maxTemplateASTDepth (256).
	deep := strings.Repeat("{{if true}}", 300) + "x" + strings.Repeat("{{end}}", 300)
	if _, err := New("", deep, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected ErrLimit on excessive AST nesting depth, got %v", err)
	}
	// Positive check: normal template reports positive AST node count.
	okT, err := New("", `{{ if .ok }}{{ .val }}{{ end }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if ParsedASTNodes(okT) <= 0 {
		t.Fatalf("expected positive ParsedASTNodes, got %d", ParsedASTNodes(okT))
	}
}

func TestImageRedirectPullSecretsPolicyBoundsAndUnsignedIndex(t *testing.T) {
	// Excess imagePullSecrets rejected before allocation in Tier 1 & Tier 2.
	tooManySecrets := make([]interface{}, maxImagePullSecrets+1)
	for i := range tooManySecrets {
		tooManySecrets[i] = "sec"
	}
	scopeTooMany := map[string]interface{}{
		ImageRedirectsKey: []interface{}{map[string]interface{}{
			"oldPrefix":        "a.io",
			"imagePullSecrets": tooManySecrets,
		}},
	}
	ttRel, err := New("", `{{ (imageRedirect "a.io/b:1" .).url }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ttRel.RenderToText(scopeTooMany); !errors.Is(err, ErrLimit) {
		t.Fatalf("Tier 1 excessive imagePullSecrets expected ErrLimit, got %v", err)
	}

	// Cumulative Tier 1 alloc charging on repeated imageRedirect calls with large imagePullSecrets.
	bigSecrets := make([]interface{}, 200)
	for i := range bigSecrets {
		bigSecrets[i] = strings.Repeat("s", 1024)
	}
	scopeBig := map[string]interface{}{
		ImageRedirectsKey: []interface{}{map[string]interface{}{
			"oldPrefix":        "a.io",
			"imagePullSecrets": bigSecrets,
		}},
	}
	var sb strings.Builder
	for i := range 100 {
		fmt.Fprintf(&sb, `{{- $v%d := imageRedirect "a.io/b:1" . -}}`, i)
	}
	ttRelLoop, err := New("", sb.String(), "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ttRelLoop.RenderToText(scopeBig); !errors.Is(err, ErrLimit) {
		t.Fatalf("Tier 1 repeated imagePullSecrets allocation expected ErrLimit, got %v", err)
	}

	// Oversized imagePullPolicy rejected with ErrLimit.
	scopePolicy := map[string]interface{}{
		ImageRedirectsKey: []interface{}{map[string]interface{}{
			"oldPrefix":       "a.io",
			"imagePullPolicy": strings.Repeat("P", maxRedirectPrefixLen+1),
		}},
	}
	if _, err := ttRel.RenderToText(scopePolicy); !errors.Is(err, ErrLimit) {
		t.Fatalf("oversized imagePullPolicy expected ErrLimit, got %v", err)
	}

	// Positive valid imageRedirect preserves imagePullPolicy and imagePullSecrets.
	validScope := map[string]interface{}{
		ImageRedirectsKey: []interface{}{map[string]interface{}{
			"oldPrefix":        "a.io",
			"newPrefix":        "mirror.local/a",
			"imagePullPolicy":  "Always",
			"imagePullSecrets": []interface{}{"regcred"},
		}},
	}
	ttOK, err := New("", `{{- $r := imageRedirect "a.io/b:1" . -}}{{$r.url}}|{{$r.imagePullPolicy}}|{{index $r.imagePullSecrets 0}}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttOK, validScope); err != nil || out != "mirror.local/a/b:1|Always|regcred" {
		t.Fatalf("valid imageRedirect got %q (%v)", out, err)
	}

	// Unsigned out-of-range index returns clean error (no panic).
	ttIdx, err := New("", `{{ index "" (index "\x00" 0) }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPackageRenderer().RenderToText(ttIdx, map[string]interface{}{}); err == nil {
		t.Fatal("expected out-of-range unsigned index on empty string to return error")
	}
}

func TestPackageCumulativeRenderedBytesFromYAMLAndFormatTicks(t *testing.T) {
	// 1. Cumulative rendered text across multiple templates in one PackageRenderer hits ErrLimit at 16 MiB.
	pr := NewPackageRenderer()
	ttBig, err := New("", `{{- $s := repeat 65536 "a" -}}{{- range until 32 -}}{{$s}}{{- end -}}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	hitLimit := false
	for i := range 12 {
		_, err := pr.RenderToText(ttBig, map[string]interface{}{})
		if err != nil {
			if !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
				t.Fatalf("iteration %d: expected deterministic ErrLimit, got %v", i, err)
			}
			hitLimit = true
			break
		}
	}
	if !hitLimit {
		t.Fatal("expected cumulative PackageRenderer output > 16 MiB to hit ErrLimit")
	}

	// Positive: single 1 MiB template renders cleanly.
	ttOne, err := New("", `{{- $s := repeat 65536 "b" -}}{{- range until 16 -}}{{$s}}{{- end -}}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttOne, map[string]interface{}{}); err != nil || len(out) != 1<<20 {
		t.Fatalf("valid 1 MiB render got len=%d err=%v", len(out), err)
	}

	// 2. fromYaml on '<'-aliased sequence hits ErrLimit fast and rejects non-mapping YAML cleanly.
	ltSeqYAML := "a: &x " + strings.Repeat("<", 45000) + "\n- *x\n"
	ltBomb := "- &x " + strings.Repeat("<", 45000) + "\n" + strings.Repeat("- *x\n", 177)
	ttYAML, err := New("", `{{ $r := fromYaml .doc }}{{ $r.Error }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPackageRenderer().RenderToText(ttYAML, map[string]interface{}{"doc": ltBomb}); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected '<' alias bomb in fromYaml to hit ErrLimit, got %v", err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttYAML, map[string]interface{}{"doc": "- a\n- b\n"}); err != nil || out == "" {
		t.Fatalf("expected non-mapping YAML to return Error entry cleanly, got out=%q err=%v", out, err)
	}
	_ = ltSeqYAML
	ttYAMLOK, err := New("", `{{ $r := fromYaml .doc }}{{ $r.tag }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttYAMLOK, map[string]interface{}{"doc": "tag: \"<ok>\"\n"}); err != nil || out != "<ok>" {
		t.Fatalf("valid fromYaml with '<' got %q (%v)", out, err)
	}

	// 3. Repeated printf/toYaml/toJson on a large map hits deterministic ErrLimit well before 5s timeout.
	bigMap := make(map[string]interface{}, 5000)
	for i := range 5000 {
		bigMap[fmt.Sprintf("key_%05d", i)] = ""
	}
	for name, src := range map[string]string{
		"printf_zero_prec": `{{- range until 200 -}}{{- $_ := printf "%.0s" $.m -}}{{- end -}}`,
		"print_map":        `{{- range until 200 -}}{{- $_ := print $.m -}}{{- end -}}`,
		"toYaml_map":       `{{- range until 200 -}}{{- $_ := toYaml $.m -}}{{- end -}}`,
		"toJson_map":       `{{- range until 200 -}}{{- $_ := toJson $.m -}}{{- end -}}`,
	} {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", src, "", PackageFunctions(false))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{"m": bigMap})
			if err == nil || !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
				t.Fatalf("%s: expected deterministic ErrLimit (not timeout), got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s took too long: %s", name, elapsed)
			}
		})
	}
}

func TestPackageRendererDecodeYAMLChargingAndBoundedNewFromAny(t *testing.T) {
	// 1. Repeated RenderToMap on a compact YAML alias DAG hits deterministic ErrLimit well before OOM.
	aliasYAML := "a: &a \"" + strings.Repeat("A", 16384) + "\"\n" +
		"b: &b [*a, *a, *a, *a, *a, *a, *a, *a, *a, *a, *a, *a, *a, *a, *a, *a]\n" +
		"c: [*b, *b, *b, *b, *b, *b, *b, *b, *b, *b, *b, *b]\n"
	ttAlias, err := New("", aliasYAML, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	pr := NewPackageRenderer()
	hitLimit := false
	for i := range 20 {
		if _, err := pr.RenderToMap(ttAlias, map[string]interface{}{}); err != nil {
			if !errors.Is(err, ErrLimit) {
				t.Fatalf("iteration %d: expected deterministic ErrLimit, got %v", i, err)
			}
			hitLimit = true
			break
		}
	}
	if !hitLimit {
		t.Fatal("expected repeated aliased RenderToMap to hit PackageState retained/tick ErrLimit")
	}

	// Positive: normal map renders cleanly through PackageRenderer.RenderToMap.
	ttNormal, err := New("", "k: hello\nn: 42\n", "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewPackageRenderer().RenderToMap(ttNormal, map[string]interface{}{})
	if err != nil || m["k"] != "hello" {
		t.Fatalf("normal RenderToMap got m=%v err=%v", m, err)
	}

	// 2. New rejects template source > maxTemplateSourceBytes up front.
	if _, err := New("", strings.Repeat("x", maxTemplateSourceBytes+1), "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected oversized template source to return ErrLimit, got %v", err)
	}

	// 3. NewFromAny uses bounded YAML encoding instead of unbounded Any2Yaml (no panic, no 60 MiB wrap blowup).
	deep := interface{}(strings.Repeat("a ", 50000))
	for range 55 {
		deep = map[string]interface{}{"n": deep}
	}
	if _, err := NewFromAny("values", deep, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected deeply indented plain-scalar NewFromAny to fail with ErrLimit, got %v", err)
	}
}

func TestPreParseControlDepthParenDepthActionFloodAndZeroAllocReplace(t *testing.T) {
	// 1. Deep unclosed {{if.}} nesting (and else-if chains) fail fast before text/template.Parse.
	deepIf := strings.Repeat("{{if.}}", 50000)
	start := time.Now()
	if _, err := New("", deepIf, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected 50k nested {{if.}} to fail with ErrLimit, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("deep {{if.}} precheck took too long: %s", elapsed)
	}

	deepElseIf := "{{if .a}}" + strings.Repeat("{{else if .a}}", 300) + "{{end}}"
	if _, err := New("", deepElseIf, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected 300 chained {{else if}} to fail with ErrLimit, got %v", err)
	}

	// 2. Deep parenthesized pipelines fail fast in both Tier 1 and Tier 2.
	deepParens := "{{" + strings.Repeat("(", 100) + "." + strings.Repeat(")", 100) + "}}"
	for name, fns := range map[string]Functions{
		"tier1": ReleaseFunctions(),
		"tier2": PackageFunctions(false),
	} {
		if _, err := New("", deepParens, "", fns); !errors.Is(err, ErrLimit) {
			t.Fatalf("%s: expected 100 nested parens to fail with ErrLimit, got %v", name, err)
		}
	}

	// 3. Action flood (>50,000 {{.}}) fails before text/template.Parse builds huge ASTs.
	actionFlood := strings.Repeat("{{.}}", maxTemplateASTNodes+10)
	if _, err := New("", actionFlood, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected >50k actions to fail with ErrLimit, got %v", err)
	}

	// Positive: comments, quoted delimiters/keywords, balanced else-if chains, and moderate parens succeed.
	validSrc := `{{- /* comment with {{if.}} and ((((( */ -}}` +
		`{{if .a}}{{"{{if.}}"}}{{else if .b}}{{"}}"}}{{else}}{{(((.c)))}}{{end}}`
	ttValid, err := New("", validSrc, "", PackageFunctions(false))
	if err != nil {
		t.Fatalf("legitimate template with comments/quotes/else-if rejected: %v", err)
	}
	out, err := NewPackageRenderer().RenderToText(ttValid, map[string]interface{}{"c": "ok"})
	if err != nil || out != "ok" {
		t.Fatalf("legitimate template render got %q (%v)", out, err)
	}

	// 4. Streaming replace on 4 MiB string with empty replacement runs fast without 32 MiB offsets allocation.
	ttRepl, err := New("", `{{- $s := repeat 1048576 "a" -}}{{- range until 30 -}}{{- $_ := replace "a" "" $s -}}{{- end -}}ok`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	replStart := time.Now()
	if got, err := NewPackageRenderer().RenderToText(ttRepl, map[string]interface{}{}); err != nil || got != "ok" {
		t.Fatalf("short-needle streaming replace got %q (%v)", got, err)
	}
	if elapsed := time.Since(replStart); elapsed > 2*time.Second {
		t.Fatalf("short-needle streaming replace took too long: %s", elapsed)
	}
	// Long-needle (>63 bytes) KMP streaming replace parity check.
	longNeedle := strings.Repeat("ab", 40)
	gotLong, err := linearReplaceAll(longNeedle, "X", longNeedle+"-"+longNeedle+"-tail", maxRenderedText, nil, nil)
	if err != nil || gotLong != "X-X-tail" {
		t.Fatalf("long-needle KMP replace got %q (%v)", gotLong, err)
	}
}

func TestPreParseVarDeclFloodActionTokenFloodAndFieldChainCaps(t *testing.T) {
	// 1. Single-action variable declaration O(N^2) flood (Tier 2) fails fast in precheck before template.Parse.
	varFloodT2 := "{{eq " + strings.Repeat("($a:=1) ", 3000) + "($b:=1) " + strings.Repeat("$b ", 3000) + "}}"
	start := time.Now()
	if _, err := New("", varFloodT2, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected Tier 2 var-decl flood to fail with ErrLimit, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Tier 2 var-decl flood took too long: %s", elapsed)
	}

	// 2. Multi-action Tier 1 variable declaration O(N^2) flood inside {{if false}} fails fast.
	varFloodT1 := "{{if false}}" + strings.Repeat("{{$a:=1}}", maxReleaseVarDecls+20) + "{{$b:=1}}" + strings.Repeat("{{$b}}", 100) + "{{end}}"
	start = time.Now()
	if _, err := New("", varFloodT1, "", ReleaseFunctions()); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected Tier 1 var-decl flood to fail with ErrLimit, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Tier 1 var-decl flood took too long: %s", elapsed)
	}

	// 3. Single-action parenthesized-group and operand floods fail in precheck without AST amplification.
	for name, payload := range map[string]string{
		"paren_groups": "{{" + strings.Repeat("(1) ", 2000) + "}}",
		"pipe_groups":  "{{" + strings.Repeat("(1)|", 2000) + "1}}",
		"number_flood": "{{eq " + strings.Repeat("1 ", 2000) + "}}",
	} {
		if _, err := New("", payload, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
			t.Fatalf("%s: expected ErrLimit, got %v", name, err)
		}
	}

	// 4. Long field chains (.a.a..., $x.a.a..., (.).a.a...) fail in both Tier 1 and Tier 2.
	deepChain := strings.Repeat(".a", maxTemplateFieldChain+1)
	for tierName, fns := range map[string]Functions{
		"tier1": ReleaseFunctions(),
		"tier2": PackageFunctions(false),
	} {
		for caseName, src := range map[string]string{
			"field":    "{{" + deepChain + "}}",
			"variable": "{{$x := .}}{{$x" + deepChain + "}}",
			"chain":    "{{(.)" + deepChain + "}}",
		} {
			if _, err := New("", src, "", fns); !errors.Is(err, ErrLimit) {
				t.Fatalf("%s/%s: expected ErrLimit for deep field chain, got %v", tierName, caseName, err)
			}
		}
	}

	// 5. Positive: legitimate multi-level field chains, range $k,$v :=, floats, and large string literals succeed.
	bigLit := strings.Repeat("hello world ", 2000)
	legit := fmt.Sprintf(`{{- $m := dict "a" (dict "b" (dict "c" "ok")) -}}{{- range $k, $v := $m.a.b -}}{{$k}}={{$v}}={{mulf 1.5 2.0}}={{len %q}}{{- end -}}`, bigLit)
	ttLegit, err := New("", legit, "", PackageFunctions(false))
	if err != nil {
		t.Fatalf("legitimate template rejected: %v", err)
	}
	got, err := NewPackageRenderer().RenderToText(ttLegit, map[string]interface{}{})
	want := fmt.Sprintf("c=ok=3=%d", len(bigLit))
	if err != nil || got != want {
		t.Fatalf("legitimate template got %q (%v), want %q", got, err, want)
	}

	// 6. compactList handles nil cleanly and rejects non-slice input without panicking.
	if out, err := compactList(nil); err != nil || len(out) != 0 {
		t.Fatalf("compactList(nil) = %v, %v; want nil, nil", out, err)
	}
	if _, err := compactList(42); err == nil {
		t.Fatal("expected compactList(42) to return an error")
	}

	// 7. Variable assignments '=' (itemAssign) count toward varDecls identically to ':=' in both tiers.
	assignFloodT2 := strings.Repeat("{{$a =1}}", maxTemplateVarDecls+10) + strings.Repeat("{{$a}}", 100)
	if _, err := New("", assignFloodT2, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected Tier 2 '=' assignment flood to fail with ErrLimit, got %v", err)
	}
	assignParenT2 := "{{print " + strings.Repeat("($a =1) ", maxTemplateVarDecls+10) + "}}"
	if _, err := New("", assignParenT2, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected Tier 2 parenthesized '=' assignment flood to fail with ErrLimit, got %v", err)
	}
	assignFloodT1 := "{{if false}}" + strings.Repeat("{{$a =1}}", maxReleaseVarDecls+10) + "{{end}}"
	if _, err := New("", assignFloodT1, "", ReleaseFunctions()); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected Tier 1 '=' assignment flood to fail with ErrLimit, got %v", err)
	}
	// Non-ASCII Unicode digit field chains are also caught in precheck before template.Parse.
	unicodeDigitChain := "{{" + strings.Repeat(".\u0662", maxTemplateFieldChain+1) + "}}"
	if _, err := New("", unicodeDigitChain, "", PackageFunctions(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected deep Unicode-digit field chain to fail with ErrLimit, got %v", err)
	}
	// Positive: legitimate '=' variable reassignment succeeds cleanly.
	ttReassign, err := New("", `{{- $x := "a" -}}{{- $x = "b" -}}{{$x}}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatalf("legitimate '=' reassignment rejected: %v", err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttReassign, map[string]interface{}{}); err != nil || out != "b" {
		t.Fatalf("legitimate '=' reassignment got %q (%v), want \"b\"", out, err)
	}
}

func TestTier1ContainerFormatChargingAndTier2SortAlphaOutDictUniqBudgets(t *testing.T) {
	// Build an 8,100-key map to test weighted container format charging across Tier 1 & Tier 2.
	bigMap := make(map[string]interface{}, 8100)
	for i := range 8100 {
		bigMap[fmt.Sprintf("k%04d", i)] = ""
	}
	model := map[string]interface{}{"m": bigMap}

	// 1. Tier 1 toYaml, toJson, and __kcdOut charge weighted map-sorting scan cost and hit ErrLimit fast.
	for name, leaf := range map[string]string{
		"tier1_toYaml": `{{ $_ := toYaml .m }}`,
		"tier1_toJson": `{{ $_ := toJson .m }}`,
		"tier1_out":    `{{ .m }}`,
	} {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", leaf, "", ReleaseFunctions())
			if err != nil {
				t.Fatal(err)
			}
			prep, err := PrepareModel(model)
			if err != nil {
				t.Fatal(err)
			}
			st := NewReleaseState(true)
			start := time.Now()
			hit := false
			for range 10 {
				if _, err := tt.RenderPrepared(prep, st); err != nil {
					if !errors.Is(err, ErrLimit) {
						t.Fatalf("%s: expected ErrLimit, got %v", name, err)
					}
					hit = true
					break
				}
			}
			if !hit {
				t.Fatalf("%s: expected weighted scan budget ErrLimit within 10 calls", name)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s took too long: %s", name, elapsed)
			}
		})
	}

	// 2. Tier 2 sortAlpha, __kcdOut, and dict with map keys hit deterministic ErrLimit (never ErrRenderTimeout).
	for name, src := range map[string]string{
		"tier2_sortAlpha_map":  `{{- range until 50 -}}{{- $_ := sortAlpha $.m -}}{{- end -}}ok`,
		"tier2_sortAlpha_list": `{{- $l := list .m .m -}}{{- range until 30 -}}{{- $_ := sortAlpha $l -}}{{- end -}}ok`,
		"tier2_out":            `{{- range until 40 -}}{{ $.m }}{{- end -}}`,
		"tier2_dict_map_key":   `{{- range until 50 -}}{{- $_ := dict $.m 1 -}}{{- end -}}ok`,
	} {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", src, "", PackageFunctions(false))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = NewPackageRenderer().RenderToText(tt, model)
			if !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
				t.Fatalf("%s: expected deterministic ErrLimit (not timeout), got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s took too long: %s", name, elapsed)
			}
		})
	}

	// 3. Tier 2 uniq with 245 deep distinct non-comparable items hits deterministic ErrLimit fast.
	uniqSrc := `{{- $open := repeat 30 "{\"a\":" -}}` +
		`{{- $close := repeat 30 "}" -}}` +
		`{{- $chain := printf "%s0%s" $open $close -}}` +
		`{{- $rows := list -}}` +
		`{{- range $i := until 245 -}}` +
		`{{- $rows = append $rows (printf "[%s,%s,%s,%d]" $chain $chain $chain $i) -}}` +
		`{{- end -}}` +
		`{{- $j := printf "{\"r\":[%s]}" (join "," $rows) -}}` +
		`{{- $d := fromJson $j -}}` +
		`{{- $_ := uniq (get $d "r") -}}ok`
	ttUniq, err := New("", uniqSrc, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	uniqStart := time.Now()
	if _, err := NewPackageRenderer().RenderToText(ttUniq, map[string]interface{}{}); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected deep uniq quadratic comparison flood to hit ErrLimit, got %v", err)
	}
	if elapsed := time.Since(uniqStart); elapsed > 2*time.Second {
		t.Fatalf("deep uniq flood took too long: %s", elapsed)
	}

	// 4. Positive: legitimate Tier 1 toYaml/toJson/scalar output and Tier 2 sortAlpha/dict/uniq succeed.
	ttT1OK, err := New("", `{{ toJson .small }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	if out, err := ttT1OK.RenderToText(map[string]interface{}{"small": map[string]interface{}{"a": 1}}); err != nil || out != `{"a":1}` {
		t.Fatalf("legitimate Tier 1 toJson got %q (%v)", out, err)
	}
	ttT2OK, err := New("", `{{ join "," (sortAlpha (list "b" "a")) }}:{{ len (uniq (list (dict "k" 1) (dict "k" 1) (dict "k" 2))) }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := NewPackageRenderer().RenderToText(ttT2OK, map[string]interface{}{}); err != nil || out != "a,b:2" {
		t.Fatalf("legitimate Tier 2 sortAlpha/uniq got %q (%v)", out, err)
	}
}

func TestAllowlistedSprigFunctionsNeverPanicOnInvalidArgs(t *testing.T) {
	// Every previously panicking Sprig call returns a clean error without panicking in both tiers.
	tier1Cases := map[string]string{
		"div_zero":         `{{ div 1 0 }}`,
		"div_empty_string": `{{ div 1 "" }}`,
		"mod_zero":         `{{ mod 1 0 }}`,
		"substr_inverted":  `{{ substr 5 2 "abc" }}`,
		"substr_neg_oob":   `{{ substr -1 99 "abc" }}`,
		"substr_start_oob": `{{ substr 10 -1 "abc" }}`,
		"first_non_list":   `{{ first "x" }}`,
		"last_non_list":    `{{ last 42 }}`,
	}
	for name, src := range tier1Cases {
		for tierName, fns := range map[string]Functions{
			"tier1": ReleaseFunctions(),
			"tier2": PackageFunctions(false),
		} {
			t.Run(tierName+"/"+name, func(t *testing.T) {
				tt, err := New("", src, "", fns)
				if err != nil {
					t.Fatalf("parse failed: %v", err)
				}
				if _, err := tt.RenderToText(map[string]interface{}{}); err == nil {
					t.Fatalf("%s/%s: expected clean error, got nil", tierName, name)
				}
			})
		}
	}

	// nil inputs to first/last/has succeed cleanly without panicking.
	for name, src := range map[string]string{
		"first_nil": `{{ first nil }}`,
		"last_nil":  `{{ last nil }}`,
	} {
		tt, err := New("", src, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tt.RenderToText(map[string]interface{}{}); err != nil {
			t.Fatalf("%s: expected clean nil handling, got %v", name, err)
		}
	}

	// Tier 2 dig and has invalid inputs return clean errors instead of panicking.
	tier2Cases := map[string]string{
		"dig_short":       `{{ dig "a" }}`,
		"dig_not_map":     `{{ dig "a" "def" "notamap" }}`,
		"dig_int_key":     `{{ dig 1 "def" . }}`,
		"dig_mid_not_map": `{{ dig "a" "b" "def" (dict "a" "x") }}`,
		"has_not_list":    `{{ has "a" "notalist" }}`,
	}
	for name, src := range tier2Cases {
		t.Run("tier2/"+name, func(t *testing.T) {
			tt, err := New("", src, "", PackageFunctions(false))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := NewPackageRenderer().RenderToText(tt, map[string]interface{}{}); err == nil {
				t.Fatalf("tier2/%s: expected clean error, got nil", name)
			}
		})
	}

	// Positive: valid div, mod, substr, first, last, has, dig preserve exact Sprig semantics.
	ttOK, err := New("", `{{ div 7 2 }}:{{ mod 7 2 }}:{{ substr 1 3 "abcd" }}:{{ substr -1 2 "abcd" }}:{{ substr 2 -1 "abcd" }}:{{ first (list "x" "y") }}:{{ last (list "x" "y") }}:{{ has "b" (list "a" "b") }}:{{ has "b" nil }}:{{ dig "a" "b" "def" (dict "a" (dict "b" "ok")) }}:{{ dig "a" "missing" "def" (dict "a" (dict "b" "ok")) }}`, "", PackageFunctions(false))
	if err != nil {
		t.Fatal(err)
	}
	got, err := NewPackageRenderer().RenderToText(ttOK, map[string]interface{}{})
	if err != nil || got != "3:1:bc:ab:cd:x:y:true:false:ok:def" {
		t.Fatalf("valid Sprig calls got %q (%v)", got, err)
	}
}

func TestTier2MapRangeAndFormatSortTickAccounting(t *testing.T) {
	// 1. Negative: ranging over a map with multi-MB common-prefix keys (PoC A & C) and
	// formatting it via printf "%.0s" hit deterministic ErrLimit promptly (never ErrRenderTimeout).
	cases := map[string]string{
		"range_4x4mb_keys":        `{{- $s := repeat 4000000 "a" -}}{{- $d := dict -}}{{- $_ := set $d (printf "%s3" $s) 1 -}}{{- $_ := set $d (printf "%s2" $s) 1 -}}{{- $_ := set $d (printf "%s1" $s) 1 -}}{{- $_ := set $d $s 1 -}}{{- range $_ := until 8000 -}}{{- range $k, $v := $d -}}{{- end -}}{{- end -}}`,
		"range_14x1mb_keys":       `{{- $s := repeat 1000000 "a" -}}{{- $d := dict -}}{{- range $i := until 14 -}}{{- $_ := set $d (printf "%s%02d" $s $i) 1 -}}{{- end -}}{{- range $_ := until 2400 -}}{{- range $k, $v := $d -}}{{- end -}}{{- end -}}`,
		"printf_prec0_4x4mb_keys": `{{- $s := repeat 4000000 "a" -}}{{- $d := dict -}}{{- $_ := set $d (printf "%s3" $s) 1 -}}{{- $_ := set $d (printf "%s2" $s) 1 -}}{{- $_ := set $d (printf "%s1" $s) 1 -}}{{- $_ := set $d $s 1 -}}{{- range $_ := until 8000 -}}{{- $_ := printf "%.0s" $d -}}{{- end -}}`,
		"omit_dag_walk":           `{{- $d := dict -}}{{- range $i := until 15 -}}{{- $n := dict -}}{{- $_ := set $n "a" $d -}}{{- $_ := set $n "b" $d -}}{{- $d = $n -}}{{- end -}}{{- range $_ := until 500 -}}{{- $_ := omit $d "z" -}}{{- end -}}`,
		"compact_dag_walk":        `{{- $d := dict -}}{{- range $i := until 15 -}}{{- $n := dict -}}{{- $_ := set $n "a" $d -}}{{- $_ := set $n "b" $d -}}{{- $d = $n -}}{{- end -}}{{- $l := list $d -}}{{- range $_ := until 500 -}}{{- $_ := compact $l -}}{{- end -}}`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", src, "", PackageFunctions(false))
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			start := time.Now()
			_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{})
			if !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
				t.Fatalf("%s: expected deterministic ErrLimit (not ErrRenderTimeout), got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s: took too long (%s)", name, elapsed)
			}
		})
	}

	// 2. Non-DNS deadline timeout matches ErrRenderTimeout and does NOT match ErrDNSTimeout.
	t.Run("non-DNS deadline does not match ErrDNSTimeout", func(t *testing.T) {
		tt, err := New("", `{{ .x }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		renderer := &PackageRenderer{state: &PackageState{deadline: time.Now().Add(-time.Second)}}
		_, err = renderer.RenderToText(tt, map[string]interface{}{"x": "v"})
		if !errors.Is(err, ErrRenderTimeout) || errors.Is(err, ErrDNSTimeout) {
			t.Fatalf("expected pure ErrRenderTimeout (not ErrDNSTimeout), got %v", err)
		}
	})

	// 3. Positive: legitimate range forms (map 1/2 vars, assign, missing key else, int, slice,
	// parenthesized pipe) and snakecase/kebabcase preserve exact semantics.
	t.Run("positive range forms and case helpers", func(t *testing.T) {
		src := `{{- $d := dict "b" 2 "a" 1 -}}{{- range $k, $v := $d -}}{{ $k }}={{ $v }};{{- end -}}|{{- $k := "" -}}{{- $v := 0 -}}{{- range $k, $v = ($d) -}}{{ $k }}:{{ $v }},{{- end -}}|{{- range .Missing -}}bad{{- else -}}none{{- end -}}|{{- range 3 -}}{{ . }}{{- end -}}|{{ snakecase "HelloWorld" }}|{{ kebabcase "HelloWorld" }}`
		tt, err := New("", src, "", PackageFunctions(false))
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		got, err := NewPackageRenderer().RenderToText(tt, map[string]interface{}{})
		want := "a=1;b=2;|a:1,b:2,|none|012|hello_world|hello-world"
		if err != nil || got != want {
			t.Fatalf("got %q (%v), want %q", got, err, want)
		}
	})
}

func TestImageRedirectPreparedTargetAndRegexRestartBounds(t *testing.T) {
	// 1. imageRedirect with a 1 MiB (Tier 1) or 4 MiB (Tier 2) non-slash URL against 10,000
	// mismatching entries must NOT re-scan or allocate url on every entry (completes in <1s).
	entries := make([]interface{}, maxContainerEntries)
	for i := range entries {
		entries[i] = map[string]interface{}{"oldPrefix": "b"}
	}
	scope := map[string]interface{}{ImageRedirectsKey: entries}

	t.Run("Tier 1 imageRedirect 1MiB non-slash URL x 10000 entries", func(t *testing.T) {
		ttRel, err := New("", `{{ (imageRedirect (print "a:" (repeat 1048570 "9")) .).url }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = ttRel.RenderToText(scope)
		if err == nil || !strings.Contains(err.Error(), "image reference is invalid") {
			t.Fatalf("expected fast invalid image error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Tier 1 imageRedirect took too long (%s), quadratic host scan leaked", elapsed)
		}
	})

	t.Run("Tier 2 imageRedirect 4MiB non-slash URL x 10000 entries", func(t *testing.T) {
		ttPkg, err := New("", `{{ (imageRedirect (print "a:" (repeat 4194300 "9")) .).url }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = NewPackageRenderer().RenderToText(ttPkg, scope)
		if err == nil || !strings.Contains(err.Error(), "image reference is invalid") {
			t.Fatalf("expected fast invalid image error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Tier 2 imageRedirect took too long (%s), quadratic host scan leaked", elapsed)
		}
	})

	// Zero-copy refSlashSuffix check: host-matching bare trailing-colon oldPrefix ("a:")
	// against a 1 MiB / 4 MiB "a:/..." URL must NOT allocate "/" + refAfterSlash per entry.
	colonEntries := make([]interface{}, maxContainerEntries)
	for i := range colonEntries {
		colonEntries[i] = map[string]interface{}{"oldPrefix": "a:"}
	}
	colonScope := map[string]interface{}{ImageRedirectsKey: colonEntries}
	t.Run("Tier 1 and Tier 2 imageRedirect zero-copy slash suffix on a:/... x 10000 a: entries", func(t *testing.T) {
		ttRel, err := New("", `{{ (imageRedirect (print "a:/" (repeat 1048565 "x")) .).url }}`, "", ReleaseFunctions())
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = ttRel.RenderToText(colonScope)
		if err == nil || !strings.Contains(err.Error(), "image reference is invalid") {
			t.Fatalf("expected invalid image error on a:/..., got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Tier 1 a:/... x a: took too long (%s), per-entry path copy leaked", elapsed)
		}

		ttPkg, err := New("", `{{ (imageRedirect (print "a:/" (repeat 4194290 "x")) .).url }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		_, err = NewPackageRenderer().RenderToText(ttPkg, colonScope)
		if err == nil || !strings.Contains(err.Error(), "image reference is invalid") {
			t.Fatalf("expected invalid image error on Tier 2 a:/..., got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Tier 2 a:/... x a: took too long (%s), per-entry path copy leaked", elapsed)
		}
	})

	// 2. regexReplaceAll O(N^2) leftmost-first restart traps (top-level multi-step +, *, {1,},
	// multi-rune literal, nested repeat, and $0 two-pass) hit deterministic ErrLimit promptly.
	longTailSrc := strings.Repeat("xxabya", 63) + strings.Repeat("a", 3_999_000)
	mediumTrapSrc := strings.Repeat("xxabya", 40_000)
	charClassParitySrc := strings.Repeat("xxaxaya", 30_000)
	literalParitySrc := strings.Repeat("aaayb", 40_000)
	for name, tc := range map[string]struct {
		pat  string
		src  string
		repl string
	}{
		"top_level_plus_4mb":         {`x(?:..)+?y`, longTailSrc, "z"},
		"top_level_plus_240kb":       {`x(?:..)+?y`, mediumTrapSrc, "z"},
		"top_level_plus_dollars":     {`x(?:..)+?y`, strings.Repeat("xxabya", 20_000), "$0"},
		"top_level_charclass_parity": {`x(?:[ax][ax])+?y`, charClassParitySrc, "z"},
		"top_level_literal_parity":   {`a(?:aa)+?y`, literalParitySrc, "z"},
		"top_level_repeat_min1":      {`x(?:..){1,}?y`, mediumTrapSrc, "z"},
		"top_level_star":             {`x(?:..)*?y`, mediumTrapSrc, "z"},
		"nested_plus_group":          {`(?:x(?:..)+?y)+`, mediumTrapSrc, "z"},
		"bounded_repeat_group":       {`(?:x(?:..)+?y){1,2}`, mediumTrapSrc, "z"},
	} {
		t.Run(name, func(t *testing.T) {
			tt, err := New("", `{{ regexReplaceAll .pat .subj .repl }}`, "", PackageFunctions(false))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{
				"pat":  tc.pat,
				"subj": tc.src,
				"repl": tc.repl,
			})
			if !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
				t.Fatalf("%s: expected deterministic ErrLimit (not timeout), got %v", name, err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s: took too long (%s)", name, elapsed)
			}
		})
	}

	// 3. Positive: sequential simple-atom quantifiers (such as key = value config rewriting and CSV
	// whitespace normalization) remain linear O(N) and succeed across multi-KiB inputs.
	t.Run("positive sequential simple-atom quantifiers", func(t *testing.T) {
		kvConf := strings.Repeat("alpha = bravo\n", 600)
		csvData := strings.Repeat("item , ", 600) + "tail"
		ttKV, err := New("", `{{ len (regexReplaceAll "(\\w+) *= *(\\w+)" .kv "$1: $2") }}|{{ len (regexReplaceAll "\\s*,\\s*" .csv ",") }}`, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		got, err := NewPackageRenderer().RenderToText(ttKV, map[string]interface{}{
			"kv":  kvConf,
			"csv": csvData,
		})
		want := fmt.Sprintf("%d|%d", len("alpha: bravo\n")*600, len("item,")*600+len("tail"))
		if err != nil || got != want {
			t.Fatalf("sequential simple-atom regexReplaceAll got %q (%v), want %q", got, err, want)
		}
	})
}

func TestHasAndUniqBoundedSwissTableKeyHashing(t *testing.T) {
	// 1. Negative: has with a 9-key map needle (> 8 SwissTable group slots) holding a 4.19 MB key
	// against a 2,500-entry haystack of tiny 9-key maps must hit deterministic ErrLimit promptly
	// without hashing 10.48 GB of needle keys.
	t.Run("has 9-key SwissTable large needle vs 2500-item haystack", func(t *testing.T) {
		src := `{{- $item := dict "0" nil "1" nil "2" nil "3" nil "4" nil "5" nil "6" nil "7" nil "8" nil -}}
{{- $needle := dict "0" nil "1" nil "2" nil "3" nil "4" nil "5" nil "6" nil "7" nil (repeat 4194000 "a") nil -}}
{{- $h := list $item -}}
{{- range until 11 -}}{{- $h = concat $h $h -}}{{- end -}}
{{- $h = concat $h (slice $h 0 452) -}}
{{ has $needle $h }}`
		tt, err := New("", src, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = NewPackageRenderer().RenderToText(tt, map[string]interface{}{})
		if !errors.Is(err, ErrLimit) || errors.Is(err, ErrRenderTimeout) {
			t.Fatalf("expected deterministic ErrLimit on has SwissTable map loop, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("has SwissTable loop took too long (%s)", elapsed)
		}
	})

	// 2. Negative/bounded: uniq with 37 distinct tiny 9-key maps followed by a 4.18 MB-key 9-key map
	// passes the cheaper operand first to reflect.DeepEqual so repeated calls complete promptly.
	t.Run("uniq 9-key SwissTable cheaper-first ordering", func(t *testing.T) {
		src := `{{- $items := list -}}
{{- range $i := until 37 -}}
{{- $m := dict "0" nil "1" nil "2" nil "3" nil "4" nil "5" nil "6" nil "7" nil (printf "k%d" $i) nil -}}
{{- $items = append $items $m -}}
{{- end -}}
{{- $big := dict "0" nil "1" nil "2" nil "3" nil "4" nil "5" nil "6" nil "7" nil (repeat 4180000 "a") nil -}}
{{- $items = append $items $big -}}
{{- $out := list -}}
{{- range until 7 -}}{{- $out = uniq $items -}}{{- end -}}
{{ len $out }}`
		tt, err := New("", src, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		got, err := NewPackageRenderer().RenderToText(tt, map[string]interface{}{})
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("uniq SwissTable loop took too long (%s)", elapsed)
		}
		if err != nil && !errors.Is(err, ErrLimit) {
			t.Fatalf("unexpected error from uniq SwissTable loop: %v", err)
		}
		if err == nil && got != "38" {
			t.Fatalf("expected 38 unique maps, got %q", got)
		}
	})

	// 3. Positive: has, uniq, and deepEqual preserve exact equality semantics across scalar,
	// 9-key map, and asymmetric-cost nested map operands in both argument orders.
	t.Run("positive asymmetric-cost has uniq and deepEqual parity", func(t *testing.T) {
		src := `{{- $bigKey := repeat 16384 "k" -}}
{{- $small := dict "0" 1 "1" 2 "2" 3 "3" 4 "4" 5 "5" 6 "6" 7 "7" 8 "8" 9 -}}
{{- $bigA := dict "0" 1 "1" 2 "2" 3 "3" 4 "4" 5 "5" 6 "6" 7 "7" 8 $bigKey 9 -}}
{{- $bigB := dict "0" 1 "1" 2 "2" 3 "3" 4 "4" 5 "5" 6 "6" 7 "7" 8 $bigKey 9 -}}
{{ has $bigA (list $small $bigB) }}|{{ has $bigA (list $small) }}|{{ has $small (list $bigA) }}|{{ len (uniq (list $small $bigA $bigB $small)) }}|{{ deepEqual $small $bigA }}|{{ deepEqual $bigA $small }}|{{ deepEqual $bigA $bigB }}`
		tt, err := New("", src, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		got, err := NewPackageRenderer().RenderToText(tt, map[string]interface{}{})
		if err != nil || got != "true|false|false|2|false|false|true" {
			t.Fatalf("positive parity got %q (%v), want true|false|false|2|false|false|true", got, err)
		}
	})
}
