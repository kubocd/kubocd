/*
Copyright 2026 CGI France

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

package cmd

import (
	"bytes"
	"encoding/json"
	"kubocd/internal/global"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

const exampleMediaType = "application/vnd.example.config.v1+json"

func TestPushImageSetsTheConfigAndTheArtifactType(t *testing.T) {
	cases := map[string]imageConfig{
		"groomed package": packageImage,
		"config file":     {file: "config.json", mediaType: exampleMediaType, artifactType: exampleMediaType},
	}
	for name, image := range cases {
		t.Run(name, func(t *testing.T) {
			f := newOCIRegistryFixture(t)
			installOCIFixture(t, f, "")
			dir := ociPushAssembly(t)
			config := []byte(`{"name":"podinfo"}`)
			if err := os.WriteFile(filepath.Join(dir, image.file), config, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := pushImage(dir, ociTestRepo, ociTestTag, false, image); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			var m v1.Manifest
			if err := json.Unmarshal(f.pushed, &m); err != nil {
				t.Fatalf("no manifest pushed: %v", err)
			}
			if m.Config.MediaType != image.mediaType || m.Config.Digest != digest.FromBytes(config) ||
				m.ArtifactType != image.artifactType {
				t.Errorf("got the config %+v and the artifact type %q", m.Config, m.ArtifactType)
			}
			if !bytes.Equal(f.blobs[m.Config.Digest.String()], config) {
				t.Errorf("the config is not pushed")
			}
			if len(m.Layers) != 1 || m.Layers[0].MediaType != global.PackageContentMediaType {
				t.Errorf("got the layers %+v", m.Layers)
			}
		})
	}
}

func TestPackSetsConfigAndConfigMediaTypeTogether(t *testing.T) {
	defer func(config, mediaType string) {
		packageParams.config, packageParams.configMediaType = config, mediaType
	}(packageParams.config, packageParams.configMediaType)
	for _, c := range [][2]string{{"config.json", ""}, {"", exampleMediaType}} {
		packageParams.config, packageParams.configMediaType = c[0], c[1]
		if err := pack("package.yaml"); err == nil || !strings.Contains(err.Error(), "--configMediaType") {
			t.Errorf("%v: got %v", c, err)
		}
	}
}

func TestReadBoundedConfigFileRejectsOversizedAndSymlink(t *testing.T) {
	dir := t.TempDir()
	okFile := filepath.Join(dir, "ok.json")
	if err := os.WriteFile(okFile, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readBoundedConfigFile(okFile, 64)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("expected regular config read to succeed, got %q err=%v", got, err)
	}

	tooBig := filepath.Join(dir, "big.json")
	if err := os.WriteFile(tooBig, bytes.Repeat([]byte("a"), 129), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedConfigFile(tooBig, 128); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("expected oversized config rejection, got %v", err)
	}

	linkPath := filepath.Join(dir, "link.json")
	if err := os.Symlink(okFile, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedConfigFile(linkPath, 64); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected symlink config rejection, got %v", err)
	}
}
