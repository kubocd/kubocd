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

package tgz

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"kubocd/internal/archiveio"
	"kubocd/internal/misc"
	"os"
	"time"
)

func UnmarshalDataFromTgz(tgzPath string, fileName string, data interface{},
	limits ...*archiveio.Limits) error {
	ba, err := ExtractDataFromTgz(tgzPath, fileName, limits...)
	if err != nil {
		return err
	}
	return misc.YamlDecode(string(ba), data)
}

// ExtractAllFromTgz writes the regular files of the archive under targetPath, created if missing. It fails on an
// entry whose name is not a relative path inside targetPath, and prevents archive paths from escaping targetPath,
// including through existing symbolic links.
func ExtractAllFromTgz(tgzPath string, targetPath string, limits ...*archiveio.Limits) error {
	tgzFile, err := os.Open(tgzPath)
	if err != nil {
		return err
	}
	defer func() { _ = tgzFile.Close() }()
	target, err := misc.OpenRootedDir(targetPath)
	if err != nil {
		return err
	}
	defer func() { _ = target.Root.Close() }()
	return ExtractAllFromReader(tgzFile, target, limits...)
}

func ExtractAllAt(source misc.RootedDir, name string, target misc.RootedDir, limits ...*archiveio.Limits) error {
	_, err := ExtractAllAtWithStats(source, name, target, limits...)
	return err
}

func ExtractAllAtWithStats(
	source misc.RootedDir, name string, target misc.RootedDir, limits ...*archiveio.Limits,
) (archiveio.Stats, error) {
	f, err := source.OpenRegular(name)
	if err != nil {
		return archiveio.Stats{}, err
	}
	defer func() { _ = f.Close() }()
	return ExtractAllFromReaderWithStats(f, target, limits...)
}

func ExtractAllFromReader(input io.Reader, target misc.RootedDir, limits ...*archiveio.Limits) error {
	_, err := ExtractAllFromReaderWithStats(input, target, limits...)
	return err
}

func ExtractAllFromReaderWithStats(
	input io.Reader, target misc.RootedDir, limits ...*archiveio.Limits,
) (archiveio.Stats, error) {
	if err := target.MkdirAll(".", 0o700); err != nil {
		return archiveio.Stats{}, err
	}
	root := target.Root
	if target.Rel != "." {
		subRoot, err := target.Root.OpenRoot(target.Rel)
		if err != nil {
			return archiveio.Stats{}, err
		}
		defer func() { _ = subRoot.Close() }()
		root = subRoot
	}
	return archiveio.ExtractToRootWithStats(context.Background(), input, root, limits...)
}

func ExtractFromTgz(tgzPath string, fileName string, writer io.Writer, limits ...*archiveio.Limits) error {
	// Open the .tgz file
	tgzFile, err := os.Open(tgzPath)
	if err != nil {
		return err
	}
	defer func() { _ = tgzFile.Close() }()

	return ExtractFromReader(tgzFile, fileName, writer, limits...)
}

func ExtractFromReader(input io.Reader, fileName string, writer io.Writer, limits ...*archiveio.Limits) error {
	return archiveio.ExtractExactFile(context.Background(), input, fileName, writer, limits...)
}

// ExtractChartMetadataAt validates the chart archive name under source and returns
// its top-level "<chartDir>/Chart.yaml".
func ExtractChartMetadataAt(source misc.RootedDir, name string, limits ...*archiveio.Limits) ([]byte, error) {
	f, err := source.OpenRegular(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return archiveio.ExtractChartMetadata(context.Background(), f, limits...)
}

// ExtractChartMetadataFromTgz validates the chart archive at tgzPath and returns its top-level "<chartDir>/Chart.yaml".
func ExtractChartMetadataFromTgz(tgzPath string, limits ...*archiveio.Limits) ([]byte, error) {
	f, err := os.Open(tgzPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return archiveio.ExtractChartMetadata(context.Background(), f, limits...)
}

func ExtractDataFromTgz(tgzPath string, fileName string, limits ...*archiveio.Limits) ([]byte, error) {
	bb := &bytes.Buffer{}
	err := ExtractFromTgz(tgzPath, fileName, bb, limits...)
	if err != nil {
		return nil, err
	}
	return bb.Bytes(), nil
}

func ExtractDataAt(source misc.RootedDir, name, fileName string, limits ...*archiveio.Limits) ([]byte, error) {
	f, err := source.OpenRegular(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	bb := &bytes.Buffer{}
	if err := ExtractFromReader(f, fileName, bb, limits...); err != nil {
		return nil, err
	}
	return bb.Bytes(), nil
}

func UnmarshalDataAt(source misc.RootedDir, name, fileName string, data interface{},
	limits ...*archiveio.Limits) error {
	ba, err := ExtractDataAt(source, name, fileName, limits...)
	if err != nil {
		return err
	}
	return misc.YamlDecode(string(ba), data)
}

func AddToArchiveAt(tw *tar.Writer, source misc.RootedDir, name, inArchiveName string) error {
	f, err := source.OpenRegular(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	header, err := tar.FileInfoHeader(info, info.Name())
	if err != nil {
		return err
	}
	header.Name = inArchiveName
	header.Mode = 0o644
	header.Uid = 0
	header.Gid = 0
	header.Uname = ""
	header.Gname = ""
	header.ModTime = time.Time{}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}
