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
		for _, fn := range []string{tickFuncName, outFuncName} {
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
		if err == nil || !errors.Is(err, ErrRenderTimeout) || errors.Is(err, ErrLimit) {
			t.Fatalf("expected retryable ErrRenderTimeout, got %v", err)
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
		if err == nil || !errors.Is(err, ErrRenderTimeout) || errors.Is(err, ErrLimit) {
			t.Fatalf("expected post-execution ErrRenderTimeout, got %v", err)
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
		if elapsed := time.Since(start); elapsed > 2*time.Second {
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
