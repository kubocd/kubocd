/*
Copyright 2025 Kubotal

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
	"fmt"
	"io"
	"kubocd/internal/archiveio"
	"os"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// SanitizePrintableText escapes non-printable runes (including ANSI escape and
// control characters) and invalid UTF-8 byte sequences as \xNN hex escapes.
func SanitizePrintableText(name string) string {
	clean := utf8.ValidString(name)
	if clean {
		for _, r := range name {
			if !unicode.IsPrint(r) {
				clean = false
				break
			}
		}
	}
	if clean {
		return name
	}
	var b strings.Builder
	b.Grow(len(name) + 8)
	for i := 0; i < len(name); {
		r, width := utf8.DecodeRuneInString(name[i:])
		if (r != utf8.RuneError || width != 1) && unicode.IsPrint(r) {
			b.WriteString(name[i : i+width])
		} else {
			for j := 0; j < width; j++ {
				_, _ = fmt.Fprintf(&b, "\\x%02x", name[i+j])
			}
		}
		i += width
	}
	return b.String()
}

// SanitizePrintableMultiline sanitizes each line of text with SanitizePrintableText
// while preserving LF ('\n') line breaks for safe terminal display.
func SanitizePrintableMultiline(text string) string {
	if !strings.ContainsRune(text, '\n') {
		return SanitizePrintableText(text)
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = SanitizePrintableText(line)
	}
	return strings.Join(lines, "\n")
}

func isTerminalDangerousRune(r rune) bool {
	if r < 0x20 {
		return r != '\n' && r != '\t'
	}
	if r >= 0x7f && r <= 0x9f {
		return true
	}
	// Unicode BiDi control and override characters (Trojan Source).
	return r == 0x061c || (r >= 0x200e && r <= 0x200f) ||
		(r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}

// SanitizeTerminalMultiline escapes terminal control sequences (C0/DEL/C1) and
// Unicode BiDi overrides while preserving valid UTF-8 characters (including
// non-breaking space U+00A0 and printable Unicode) so structured YAML output
// printed to stdout remains valid and faithful.
func SanitizeTerminalMultiline(text string) string {
	clean := utf8.ValidString(text)
	if clean {
		for _, r := range text {
			if isTerminalDangerousRune(r) {
				clean = false
				break
			}
		}
	}
	if clean {
		return text
	}
	var b strings.Builder
	b.Grow(len(text) + 8)
	for i := 0; i < len(text); {
		r, width := utf8.DecodeRuneInString(text[i:])
		if (r != utf8.RuneError || width != 1) && !isTerminalDangerousRune(r) {
			b.WriteString(text[i : i+width])
		} else {
			for j := 0; j < width; j++ {
				_, _ = fmt.Fprintf(&b, "\\x%02x", text[i+j])
			}
		}
		i += width
	}
	return b.String()
}

// EscapeJSONNonPrintable rewrites any non-printable Unicode rune (including C1
// controls, DEL, BiDi overrides, and U+00A0) inside serialized JSON string
// literals into standard RFC 8259 \uXXXX (or UTF-16 surrogate pair) escapes so
// terminal output contains zero raw non-printable runes while remaining valid,
// lossless JSON.
func EscapeJSONNonPrintable(rawJSON []byte) string {
	var b strings.Builder
	b.Grow(len(rawJSON))
	inString := false
	for i := 0; i < len(rawJSON); {
		c := rawJSON[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			b.WriteByte(c)
			i++
			continue
		}
		if c == '"' {
			inString = false
			b.WriteByte(c)
			i++
			continue
		}
		if c == '\\' && i+1 < len(rawJSON) {
			b.WriteByte(c)
			b.WriteByte(rawJSON[i+1])
			i += 2
			continue
		}
		if c < 0x7f {
			if c < 0x20 {
				_, _ = fmt.Fprintf(&b, "\\u%04x", c)
			} else {
				b.WriteByte(c)
			}
			i++
			continue
		}
		r, width := utf8.DecodeRune(rawJSON[i:])
		if (r != utf8.RuneError || width != 1) && unicode.IsPrint(r) {
			b.Write(rawJSON[i : i+width])
		} else if r <= 0xffff {
			_, _ = fmt.Fprintf(&b, "\\u%04x", r)
		} else {
			r1, r2 := utf16.EncodeRune(r)
			_, _ = fmt.Fprintf(&b, "\\u%04x\\u%04x", r1, r2)
		}
		i += width
	}
	return b.String()
}

func sanitizeTarListingName(name string) string {
	return SanitizePrintableText(name)
}

func ListTarGzContents(filename string, limits ...*archiveio.Limits) (string, error) {
	// Open the tar.gz file
	file, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	defer func(file *os.File) {
		_ = file.Close()
	}(file)

	return ListTarGzContentsReader(file, limits...)
}

func ListTarGzContentsAt(source RootedDir, name string, limits ...*archiveio.Limits) (string, error) {
	listing, _, err := ListTarGzContentsAtWithStats(source, name, limits...)
	return listing, err
}

func ListTarGzContentsAtWithStats(source RootedDir, name string, limits ...*archiveio.Limits) (string, archiveio.Stats, error) {
	f, err := source.OpenRegular(name)
	if err != nil {
		return "", archiveio.Stats{}, err
	}
	defer func() { _ = f.Close() }()
	return ListTarGzContentsReaderWithStats(f, limits...)
}

func ListTarGzContentsReader(input io.Reader, limits ...*archiveio.Limits) (string, error) {
	listing, _, err := ListTarGzContentsReaderWithStats(input, limits...)
	return listing, err
}

func ListTarGzContentsReaderWithStats(input io.Reader, limits ...*archiveio.Limits) (string, archiveio.Stats, error) {
	reader, err := archiveio.New(input, limits...)
	if err != nil {
		return "", archiveio.Stats{}, err
	}
	defer func() { _ = reader.Close() }()
	var sb strings.Builder
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return sb.String(), reader.Stats(), nil
		}
		if err != nil {
			return "", reader.Stats(), err
		}
		safeName := sanitizeTarListingName(header.Name)
		if err := reader.ReserveListing(int64(len(safeName)) + 1); err != nil {
			return "", reader.Stats(), err
		}
		sb.WriteString(safeName)
		sb.WriteByte('\n')
	}
}

func LoadArchiveYaml(source RootedDir, name string, limits *archiveio.Limits, targets ...interface{}) error {
	file, err := source.OpenRegular(name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	data, err := archiveio.ReadMetadata(file, info.Size(), limits)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if err := YamlDecode(string(data), target); err != nil {
			return err
		}
	}
	return nil
}
