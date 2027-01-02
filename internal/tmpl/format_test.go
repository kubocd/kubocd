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
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

const (
	shortFormatText        = "text"
	invalidUnicodeString   = "é\xff界"
	dynamicStringWidth     = "%*s"
	dynamicStringPrecision = "%.*s"
	formatDataKey          = "data"
)

var rejectedFormats = []string{
	"%p", "%[1]p", "%-10p", "%#p", "%.3p", "%.p", "%*p", "%[2]*[1]p", "%%%p", "a %s b %p",
	"%[p", "%[x]p", "%[1p", "%+ #0-p",
}

var acceptedFormats = []string{
	"", "100%", "%%p", "%s", "%v", "%d", "%5.2f", "%-8s|", "%[2]s %[1]s", "%x", "%T", "%#v", "%q",
	"%5.", "%!p", "%9999999999p", "%ép", "%[1]*s", dynamicStringPrecision, "%w",
}

func TestPrintfRejectsThePointerVerb(t *testing.T) {
	for _, format := range rejectedFormats {
		if _, err := printf(format, map[string]interface{}{"a": 1}); err == nil || !hasPointerVerb(format) {
			t.Errorf("%q: the %%p verb should be rejected", format)
		}
	}
	for _, format := range acceptedFormats {
		args := []interface{}{"x", 1.5}
		got, err := printf(format, args...)
		if err != nil || hasPointerVerb(format) {
			t.Errorf("%q: unexpected error %v", format, err)
			continue
		}
		if want := fmt.Sprintf(format, args...); got != want {
			t.Errorf("%q: got %q, want %q", format, got, want)
		}
	}
}

func TestPrintfInATemplate(t *testing.T) {
	tt, err := New("", `{{ printf "%s-%03d" .name 7 }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := tt.RenderToText(map[string]interface{}{"name": "db"}); err != nil || got != "db-007" {
		t.Fatalf("got %q (%v), want %q", got, err, "db-007")
	}
	tt, err = New("", `{{ printf .format .data }}`, "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	_, err = tt.RenderToText(map[string]interface{}{"format": "%p", formatDataKey: map[string]interface{}{}})
	if want := "printf: the %p verb is not allowed"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got error %v, want one containing %q", err, want)
	}
}

// FuzzPrintfGuard checks that printf behaves as fmt.Sprintf whenever it
// accepts a format, and that it rejects every format that makes fmt.Sprintf
// print an address or a misplaced %p.
func FuzzPrintfGuard(f *testing.F) {
	for _, format := range append(rejectedFormats, acceptedFormats...) {
		f.Add(format)
	}
	args := []interface{}{
		map[string]interface{}{"a": 1}, map[string]interface{}{"b": 2}, []interface{}{"c"}, map[string]interface{}{},
	}
	addresses := make([]string, 0, len(args))
	for _, arg := range args {
		addresses = append(addresses, strings.TrimPrefix(fmt.Sprintf("%p", arg), "0x"))
	}
	printsAddress := func(s string) bool {
		for _, address := range addresses {
			if strings.Contains(s, address) {
				return true
			}
		}
		return false
	}
	f.Fuzz(func(t *testing.T, format string) {
		want := fmt.Sprintf(format, args...)
		got, err := printf(format, args...)
		if err == nil {
			if got != want {
				t.Fatalf("%q: got %q, want %q", format, got, want)
			}
			if printsAddress(got) {
				t.Fatalf("%q: accepted, but prints an address: %q", format, got)
			}
			return
		}
		if errors.Is(err, ErrLimit) {
			return
		}
		if !printsAddress(want) && !strings.Contains(want, "%!p(") {
			t.Fatalf("%q: rejected, but fmt.Sprintf prints no pointer verb: %q", format, want)
		}
	})
}

// TestPrintfFormattingCompatibility keeps fmt as the producer for ordinary and malformed formats.
func TestPrintfFormattingCompatibility(t *testing.T) {
	cases := []struct {
		format string
		args   []interface{}
	}{
		{"%.0T %.0v %100s", []interface{}{nil, nil, nil}},
		{"%.0t %#v %20d", []interface{}{true, false, false}},
		{"%v %v", []interface{}{complex64(1i), complex128(1i)}},
		{"%#.10f %20.4x %q", []interface{}{complex(math.MaxFloat64, -math.MaxFloat64), complex64(1 + 2i), complex128(1 - 2i)}},
		{"%s-main", []interface{}{"demo"}}, {"%s.%s", []interface{}{"a", "b"}}, {"%s-%03d", []interface{}{"a", 7}},
		{"%v %+v %#v", []interface{}{[]interface{}{nil, "é"}, map[string]interface{}{"x": 1}, map[string]interface{}{"x": "é"}}},
		{"%T %t", []interface{}{map[string]interface{}{}, true}},
		{"%d %+08d %#x", []interface{}{int64(math.MinInt64), 42, uint64(math.MaxUint64)}},
		{"%x % X %# x", []interface{}{"é", "ab", "ab"}},
		{"%q %+q %#q", []interface{}{"é\xff", "é\xff", "plain"}},
		{"%-8s|%.2s", []interface{}{"界", invalidUnicodeString}},
		{"%5.2f %g %#g %e %x", []interface{}{1.5, math.MaxFloat64, 1.5, 1.5, 1.5}},
		{"%% %9999999%", nil}, {"%[2]s %[1]s", []interface{}{"a", "b"}},
		{dynamicStringWidth, []interface{}{-8, "é"}}, {dynamicStringPrecision, []interface{}{2, invalidUnicodeString}},
		{"%*.*f", []interface{}{8, 2, 1.5}}, {"%[3]*.[2]*[1]f", []interface{}{1.5, 2, 8}},
		{"%9999999999s", []interface{}{"x"}}, {"%1000001s", []interface{}{"x"}},
		{dynamicStringWidth, []interface{}{int(^uint(0) >> 1), "x"}}, {dynamicStringWidth, []interface{}{-int(^uint(0)>>1) - 1, "x"}},
		{dynamicStringPrecision, []interface{}{-2, shortFormatText}}, {dynamicStringPrecision, []interface{}{1000001, shortFormatText}},
		{dynamicStringWidth, []interface{}{"bad width", "x"}}, {dynamicStringPrecision, []interface{}{"bad precision", "x"}},
		{"%[9]s", []interface{}{"x"}}, {"%s", nil}, {"%s", []interface{}{"x", "extra"}},
		{"%d", []interface{}{"wrong verb"}}, {"%w", []interface{}{"wrong verb"}},
		{"%*.*s", []interface{}{4, 2, "é界x"}}, {"%[1]s", []interface{}{"x", "unused"}},
		{"%.9999999t", []interface{}{true}}, {"%.9999999v", []interface{}{nil}},
	}
	for i, c := range cases {
		t.Run(fmt.Sprintf("%d/%s", i, c.format), func(t *testing.T) {
			got, err := printf(c.format, c.args...)
			want := fmt.Sprintf(c.format, c.args...)
			if err != nil || got != want {
				t.Fatalf("got %d bytes (%v), want %d bytes equal to fmt", len(got), err, len(want))
			}
		})
	}
}

func TestTier2EscapeBuiltinsPrecheckWorstCaseExpansion(t *testing.T) {
	// 1 MiB of '&' expands 5x in html (&amp; = 5 MiB) and 6x in js (\u0026 = 6 MiB),
	// exceeding maxRenderedText (4 MiB) in exceedsEscapedTextBound before allocating.
	for _, fn := range []string{"js", "html"} {
		tt, err := New("", fmt.Sprintf("{{ %s .s }}", fn), "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tt.RenderToText(map[string]interface{}{"s": strings.Repeat("&", 1<<20)}); !errors.Is(err, ErrLimit) {
			t.Fatalf("%s on 1 MiB '&' should fail with ErrLimit, got %v", fn, err)
		}
	}
	// 2 MiB of '<' in urlquery expands 3x to 6 MiB > 4 MiB -> ErrLimit.
	{
		tt, err := New("", "{{ urlquery .s }}", "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tt.RenderToText(map[string]interface{}{"s": strings.Repeat("<", 2<<20)}); !errors.Is(err, ErrLimit) {
			t.Fatalf("urlquery on 2 MiB '<' should fail with ErrLimit, got %v", err)
		}
	}
	// Positive case: 1 MiB of plain ASCII characters without escaping expansion succeeds cleanly.
	{
		tt, err := New("", "{{ html .s }}", "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		plain := strings.Repeat("a", 1<<20)
		got, err := tt.RenderToText(map[string]interface{}{"s": plain})
		if err != nil || len(got) != len(plain) {
			t.Fatalf("plain 1 MiB html failed: len=%d err=%v", len(got), err)
		}
	}
	// Positive cases for js: 800 KiB of printable UTF-8 ("é") and 1.2 MiB with 600k quotes succeed.
	{
		tt, err := New("", "{{ js .s }}", "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		utf8Text := strings.Repeat("é", 400000)
		if got, err := tt.RenderToText(map[string]interface{}{"s": utf8Text}); err != nil || got != utf8Text {
			t.Fatalf("800 KiB printable UTF-8 js failed: len=%d err=%v", len(got), err)
		}
		quotedText := strings.Repeat(`"a`, 600000)
		if got, err := tt.RenderToText(map[string]interface{}{"s": quotedText}); err != nil || len(got) != 1800000 {
			t.Fatalf("1.2 MiB quoted js failed: len=%d err=%v", len(got), err)
		}
	}
	// Container arguments (list / dict) wrapping 3.9 MiB of '&' hit pre-allocation ErrLimit across js/html/urlquery.
	for _, expr := range []string{"{{ js (list .s) }}", "{{ html (list .s) }}", `{{ urlquery (dict "k" .s) }}`} {
		tt, err := New("", expr, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tt.RenderToText(map[string]interface{}{"s": strings.Repeat("&", 3900000)}); !errors.Is(err, ErrLimit) {
			t.Fatalf("%s on 3.9 MiB '&' container arg should fail with ErrLimit, got %v", expr, err)
		}
	}
}

func TestReleaseTruncSubstrNegativeBoundsAndMalformedImageRedirect(t *testing.T) {
	big := strings.Repeat("x", 1500<<10) + "0123456789abcdef"
	state := NewReleaseState(false)
	prepared, err := PrepareModel(map[string]interface{}{"bundle": big})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		expr string
		want string
	}{
		{"{{ trunc -16 .bundle }}", "0123456789abcdef"},
		{"{{ substr -1 16 .bundle }}", strings.Repeat("x", 16)},
		{fmt.Sprintf("{{ substr %d -1 .bundle }}", len(big)-16), "0123456789abcdef"},
		{"{{ substr 0 0 .bundle }}", ""},
	} {
		for range 5 {
			tt, err := New("", tc.expr, "", ReleaseFunctions())
			if err != nil {
				t.Fatal(err)
			}
			got, err := tt.RenderPrepared(prepared, state)
			if err != nil || got != tc.want {
				t.Fatalf("Release template %s = (%q, %v), want (%q, nil)", tc.expr, got, err, tc.want)
			}
		}
	}
	over, err := New("", "{{ trunc 1200000 .bundle }}", "", ReleaseFunctions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := over.RenderPrepared(prepared, NewReleaseState(false)); !errors.Is(err, ErrLimit) {
		t.Fatalf("expected oversized trunc result to hit ErrLimit, got %v", err)
	}

	redirData := map[string]interface{}{
		"ImageRedirects": []interface{}{
			map[string]interface{}{"oldPrefix": "quay.io/org/", "newPrefix": "mirror.corp/cache"},
		},
	}
	for _, badImg := range []string{`{{ imageRedirect "quay.io/org/:1.0" . }}`, `{{ imageRedirect ":1.0" . }}`} {
		tt, err := New("", badImg, "", PackageFunctions(false))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tt.RenderToText(redirData); err == nil {
			t.Fatalf("expected malformed imageRedirect input %s to fail closed", badImg)
		}
	}

	// Tier 1 releasePrintfSize must match fmt.Sprintf on trailing '.' directives ("%999.", "%.").
	for _, tc := range []struct {
		format string
		args   []interface{}
	}{
		{"%999.", []interface{}{"x"}},
		{"%.", nil},
		{"%.4s", []interface{}{"abcdef"}},
	} {
		est, err := releasePrintfSize(tc.format, tc.args)
		if err != nil {
			t.Fatalf("releasePrintfSize(%q) failed: %v", tc.format, err)
		}
		actual := len(fmt.Sprintf(tc.format, tc.args...))
		if est < actual {
			t.Fatalf("releasePrintfSize(%q) = %d underestimated fmt.Sprintf length %d", tc.format, est, actual)
		}
	}
}
