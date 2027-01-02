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

package archiveio

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// MaxPathLevels is the maximum number of directory/file path segments allowed for an archive entry.
const MaxPathLevels = 32

// MaxPathBytes is the maximum byte length allowed for an archive entry path.
const MaxPathBytes = 4096

func parentTarDir(clean string) string {
	idx := strings.LastIndexByte(clean, '/')
	if idx <= 0 {
		return "."
	}
	return clean[:idx]
}

// IsLocalEntryName reports whether name is a relative slash path without parent traversal or backslashes.
func IsLocalEntryName(name string) bool {
	return filepath.IsLocal(name) && !strings.Contains(name, `\`) && !slices.Contains(strings.Split(name, "/"), "..")
}

func validateEntryHeader(header *tar.Header, seenFiles, seenDirs map[string]struct{}) (string, error) {
	if header.Typeflag == tar.TypeXGlobalHeader {
		return ".", nil
	}
	if !IsLocalEntryName(header.Name) {
		return "", fmt.Errorf("archive entry %q is not a relative path inside the target folder", header.Name)
	}
	clean := path.Clean(header.Name)
	if clean != "." && strings.Count(clean, "/") >= MaxPathLevels {
		return "", &limitError{message: fmt.Sprintf("archive entry exceeds %d path levels", MaxPathLevels)}
	}
	switch header.Typeflag {
	case tar.TypeDir:
		if clean == "." {
			return clean, nil
		}
		if _, exists := seenFiles[clean]; exists {
			return "", fmt.Errorf("archive entry %q conflicts with a file", clean)
		}
		for dir := parentTarDir(clean); dir != "." && dir != "/"; dir = parentTarDir(dir) {
			if _, exists := seenFiles[dir]; exists {
				return "", fmt.Errorf("archive entry %q conflicts with parent file %q", clean, dir)
			}
			seenDirs[dir] = struct{}{}
		}
		seenDirs[clean] = struct{}{}
		return clean, nil
	case tar.TypeReg:
		if clean == "." {
			return "", fmt.Errorf("archive entry %q is not a valid file path", header.Name)
		}
		if _, exists := seenFiles[clean]; exists {
			return "", fmt.Errorf("archive contains duplicate entry %q", clean)
		}
		if _, exists := seenDirs[clean]; exists {
			return "", fmt.Errorf("archive entry %q conflicts with a directory", clean)
		}
		for dir := parentTarDir(clean); dir != "." && dir != "/"; dir = parentTarDir(dir) {
			if _, exists := seenFiles[dir]; exists {
				return "", fmt.Errorf("archive entry %q conflicts with parent file %q", clean, dir)
			}
			seenDirs[dir] = struct{}{}
		}
		seenFiles[clean] = struct{}{}
		return clean, nil
	default:
		return "", fmt.Errorf("archive contains unsupported entry type %q for %q", header.Typeflag, clean)
	}
}

// ExtractToRoot extracts a gzipped tar archive into root with strict path, entry type, duplicate, and budget checks.
// Only directories (mode 0700) and regular files (mode 0600) are permitted. Symlinks, hardlinks, special files,
// duplicate regular file paths, and trailing data after the tar end marker are rejected.
func ExtractToRoot(ctx context.Context, input io.Reader, root *os.Root, options ...*Limits) error {
	_, err := ExtractToRootWithStats(ctx, input, root, options...)
	return err
}

// ExtractToRootWithStats behaves like ExtractToRoot and also returns the archive stream,
// content, and entry statistics consumed during extraction.
func ExtractToRootWithStats(ctx context.Context, input io.Reader, root *os.Root, options ...*Limits) (Stats, error) {
	reader, err := NewWithContext(ctx, input, options...)
	if err != nil {
		return Stats{}, err
	}
	defer func() { _ = reader.Close() }()

	seenFiles := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return reader.Stats(), nil
		}
		if err != nil {
			return reader.Stats(), err
		}
		clean, err := validateEntryHeader(header, seenFiles, seenDirs)
		if err != nil {
			return reader.Stats(), err
		}
		if clean == "." {
			continue
		}
		rel := filepath.FromSlash(clean)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(rel, 0o700); err != nil {
				return reader.Stats(), err
			}
		case tar.TypeReg:
			if dir := filepath.Dir(rel); dir != "." {
				if err := root.MkdirAll(dir, 0o700); err != nil {
					return reader.Stats(), err
				}
			}
			out, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return reader.Stats(), err
			}
			_, copyErr := io.Copy(out, reader)
			closeErr := out.Close()
			if copyErr != nil {
				return reader.Stats(), copyErr
			}
			if closeErr != nil {
				return reader.Stats(), closeErr
			}
		}
	}
}

// ExtractExactFile validates the entire gzipped tar archive under the same rules as ExtractToRoot
// and copies the single regular file whose cleaned root-relative path equals targetPath into dst.
func ExtractExactFile(ctx context.Context, input io.Reader, targetPath string, dst io.Writer, options ...*Limits) error {
	if !IsLocalEntryName(targetPath) {
		return fmt.Errorf("target path %q is not a relative path", targetPath)
	}
	want := path.Clean(targetPath)
	if want == "." {
		return fmt.Errorf("target path %q is not a valid file path", targetPath)
	}
	reader, err := NewWithContext(ctx, input, options...)
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()

	seenFiles := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	var staged bytes.Buffer
	found := false
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		clean, err := validateEntryHeader(header, seenFiles, seenDirs)
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeReg && clean == want {
			if err := reader.CopyMetadata(&staged); err != nil {
				return err
			}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("file '%s' not found in archive", want)
	}
	_, err = io.Copy(dst, &staged)
	return err
}

// ExtractChartMetadata validates an entire Helm chart .tgz archive under the same rules as ExtractToRoot
// and returns the contents of its unique top-level "<chartDir>/Chart.yaml" manifest.
func ExtractChartMetadata(ctx context.Context, input io.Reader, options ...*Limits) ([]byte, error) {
	data, _, err := ExtractChartMetadataWithStats(ctx, input, options...)
	return data, err
}

// ExtractChartMetadataWithStats behaves like ExtractChartMetadata and also returns the
// cumulative stream bytes, content bytes, and entry count consumed while validating the archive.
func ExtractChartMetadataWithStats(ctx context.Context, input io.Reader, options ...*Limits) ([]byte, Stats, error) {
	reader, err := NewWithContext(ctx, input, options...)
	if err != nil {
		return nil, Stats{}, err
	}
	defer func() { _ = reader.Close() }()

	seenFiles := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	var buf bytes.Buffer
	topDir := ""
	found := false
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, reader.Stats(), err
		}
		clean, err := validateEntryHeader(header, seenFiles, seenDirs)
		if err != nil {
			return nil, reader.Stats(), err
		}
		if clean == "." {
			continue
		}
		if header.Typeflag == tar.TypeReg &&
			strings.Count(clean, "/") == 1 && path.Base(clean) == "Chart.yaml" {
			if found {
				return nil, reader.Stats(), fmt.Errorf("chart archive contains multiple top-level Chart.yaml files")
			}
			if err := reader.CopyMetadata(&buf); err != nil {
				return nil, reader.Stats(), err
			}
			found = true
		}
		first, _, hasSlash := strings.Cut(clean, "/")
		if !hasSlash && header.Typeflag != tar.TypeDir {
			return nil, reader.Stats(), fmt.Errorf("chart archive entry %q must be inside a top-level chart directory", clean)
		}
		if topDir == "" {
			topDir = first
		} else if first != topDir {
			return nil, reader.Stats(), fmt.Errorf("chart archive contains multiple top-level directories (%q and %q)", topDir, first)
		}
	}
	if !found {
		return nil, reader.Stats(), fmt.Errorf("file 'Chart.yaml' not found in archive")
	}
	return buf.Bytes(), reader.Stats(), nil
}
