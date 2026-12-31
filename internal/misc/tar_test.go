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
	"archive/tar"
	"bytes"
	"kubocd/internal/testarchive"
	"strings"
	"testing"
)

func TestListTarGzContentsRequiresCompleteArchive(t *testing.T) {
	raw := testarchive.Raw(t, testarchive.Entry{Name: "a", Data: "x"})
	corruptHeader := append([]byte(nil), raw...)
	corruptHeader[1024] = 'x'
	gzipCRC := testarchive.Gzip(t, raw)
	gzipCRC[len(gzipCRC)-8] ^= 1
	footer := testarchive.Gzip(t, raw)
	for name, data := range map[string][]byte{
		"invalid header":        testarchive.Gzip(t, corruptHeader),
		"truncated header":      testarchive.Gzip(t, raw[:200]),
		"truncated body":        testarchive.Gzip(t, raw[:512]),
		"missing trailer":       testarchive.Gzip(t, raw[:1024]),
		"one zero block":        testarchive.Gzip(t, raw[:1536]),
		"bad CRC":               gzipCRC,
		"truncated footer":      footer[:len(footer)-4],
		"corrupt second member": append(append([]byte(nil), footer...), 0x1f, 0x8b),
		"nonzero tail":          testarchive.Gzip(t, append(append([]byte(nil), raw...), 'x')),
	} {
		t.Run(name, func(t *testing.T) {
			listing, err := ListTarGzContentsReader(bytes.NewReader(data))
			if err == nil || listing != "" {
				t.Fatalf("listing succeeded after archive error: %q, %v", listing, err)
			}
		})
	}
	for name, data := range map[string][]byte{
		"ordinary":            testarchive.Gzip(t, raw),
		"zero padding":        testarchive.Gzip(t, append(append([]byte(nil), raw...), make([]byte, 512)...)),
		"concatenated chunks": append(testarchive.Gzip(t, raw[:600]), testarchive.Gzip(t, raw[600:])...),
	} {
		t.Run(name, func(t *testing.T) {
			listing, err := ListTarGzContentsReader(bytes.NewReader(data))
			if err != nil || listing != "a\n" {
				t.Fatalf("healthy archive failed: %q, %v", listing, err)
			}
		})
	}
	t.Run("empty", func(t *testing.T) {
		listing, err := ListTarGzContentsReader(bytes.NewReader(testarchive.Gzip(t, testarchive.Raw(t))))
		if err != nil || listing != "" {
			t.Fatalf("empty archive failed: %q, %v", listing, err)
		}
	})
	for _, format := range []tar.Format{tar.FormatPAX, tar.FormatGNU} {
		t.Run(format.String(), func(t *testing.T) {
			name := strings.Repeat("x", 300)
			raw := testarchive.Raw(t, testarchive.Entry{Name: name, Format: format})
			listing, err := ListTarGzContentsReader(bytes.NewReader(testarchive.Gzip(t, raw)))
			if err != nil || listing != name+"\n" {
				t.Fatalf("long name failed: %q, %v", listing, err)
			}
		})
	}
	t.Run("escapes control characters and invalid UTF-8 in entry names", func(t *testing.T) {
		raw := testarchive.Raw(t,
			testarchive.Entry{Name: "chart/\x1b]52;c;ZXY=\x07Chart.yaml", Data: "x"},
			testarchive.Entry{Name: "chart/bad\xff", Data: "x"},
			testarchive.Entry{Name: "chart/\x80\x81", Data: "x"},
			testarchive.Entry{Name: "chart/\xff\xc3\xa9", Data: "x"},
			testarchive.Entry{Name: "chart/\uFFFD\x1b", Data: "x"},
		)
		listing, err := ListTarGzContentsReader(bytes.NewReader(testarchive.Gzip(t, raw)))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := strings.Join([]string{
			"chart/\\x1b]52;c;ZXY=\\x07Chart.yaml",
			"chart/bad\\xff",
			"chart/\\x80\\x81",
			"chart/\\xff\xc3\xa9",
			"chart/\uFFFD\\x1b",
		}, "\n") + "\n"
		if strings.ContainsAny(listing, "\x1b\x07") || listing != want {
			t.Fatalf("expected terminal escapes and invalid UTF-8 neutralized, got %q want %q", listing, want)
		}
	})
}

func TestSanitizePrintableMultilineNeutralizesBiDiAndPreservesNewlines(t *testing.T) {
	raw := "line1\tok-é\nosc:\x1b]0;PWNED\x07\ncsi:\u009b31m\nbidi:\u202e\u2066\ndel:\x7f_bad:\xff\n"
	got := SanitizePrintableMultiline(raw)
	if strings.ContainsAny(got, "\x1b\x07\x7f\u009b\u202e\u2066") {
		t.Fatalf("expected terminal and BiDi control runes escaped, got %q", got)
	}
	if !strings.Contains(got, "line1\\x09ok-é\n") || !strings.Contains(got, `\x1b]0;PWNED\x07`) {
		t.Fatalf("expected newlines, escaped tabs, and printable UTF-8 preserved, got %q", got)
	}
}
