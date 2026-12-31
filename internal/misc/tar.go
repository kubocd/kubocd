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
	f, err := source.OpenRegular(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return ListTarGzContentsReader(f, limits...)
}

func ListTarGzContentsReader(input io.Reader, limits ...*archiveio.Limits) (string, error) {
	reader, err := archiveio.New(input, limits...)
	if err != nil {
		return "", err
	}
	defer func() { _ = reader.Close() }()
	var sb strings.Builder
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return sb.String(), nil
		}
		if err != nil {
			return "", err
		}
		safeName := sanitizeTarListingName(header.Name)
		if err := reader.ReserveListing(int64(len(safeName)) + 1); err != nil {
			return "", err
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
