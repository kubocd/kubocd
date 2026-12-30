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

package cmd

import (
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/controller"
	"kubocd/internal/misc"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// The registry address is closed, and the credentials come from the
// environment, so that no credential helper runs.
func TestAPushWithoutManifestJSONNamesIt(t *testing.T) {
	assembly := t.TempDir()
	if err := os.WriteFile(filepath.Join(assembly, "assembly.tgz"), []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KCD_OCI_127_0_0_1_1_HOST", "127.0.0.1:1")
	t.Setenv("KCD_OCI_127_0_0_1_1_USER", "user")
	t.Setenv("KCD_OCI_127_0_0_1_1_SECRET", "secret")
	err := pushImage(assembly, "127.0.0.1:1/kubocd/packages/demo", "0.1.0", true, packageImage)
	want := "failed to add manifest.json to the OCI file system: "
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("got %v, want an error that starts with %q", err, want)
	}
}

func TestKubocdPackageTakesOneManifest(t *testing.T) {
	cases := map[string]struct {
		args []string
		ok   bool
	}{
		"one manifest":  {[]string{"podinfo-p01.yaml"}, true},
		"no manifest":   {[]string{}, false},
		"two manifests": {[]string{"podinfo-p01.yaml", "redis-p01.yaml"}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := packageCmd.Args(packageCmd, c.args)
			if (err == nil) != c.ok {
				t.Fatalf("got error %v for the arguments %q, want accepted: %v", err, c.args, c.ok)
			}
		})
	}
}

func TestPackValidatesSetPackageSchemasAndStripsOCISchemeAndWarnsManifestSize(t *testing.T) {
	t.Run("rejects invalid claim schema before fetching or pushing", func(t *testing.T) {
		dir := t.TempDir()
		manifest := filepath.Join(dir, "pkg.yaml")
		// Invalid x-kubocd-claim declaration: missing contract field (validated by SetPackage, skipped by Groom alone).
		content := `apiVersion: v1alpha1
name: demo
tag: 1.0.0
schema:
  parameters:
    $schema: http://json-schema.org/schema#
    type: object
    properties:
      db:
        type: object
        x-kubocd-claim:
          requirements:
            id: "#bad-fragment"
modules:
  - name: main
    source:
      oci:
        repository: registry.example/org/chart
        tag: 1.0.0
`
		if err := os.WriteFile(manifest, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		origPrefix := packageParams.ociRepoPrefix
		packageParams.ociRepoPrefix = "oci://registry.example/org/pkgs"
		t.Cleanup(func() { packageParams.ociRepoPrefix = origPrefix })
		err := pack(manifest)
		if err == nil {
			t.Fatal("pack() accepted invalid x-kubocd-claim schema, want validation error")
		}
	})

	t.Run("warns when original.yaml or status.yaml exceeds controller ManifestSize", func(t *testing.T) {
		dir, err := misc.OpenRootedDir(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dir.Root.Close() }()
		oversized := make([]byte, controller.DefaultPackageLimits.ManifestSize+16)
		for i := range oversized {
			oversized[i] = 'a'
		}
		if err := dir.WriteFile("original.yaml", oversized, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := dir.WriteFile("status.yaml", oversized, 0o600); err != nil {
			t.Fatal(err)
		}
		warnFile, err := os.CreateTemp(t.TempDir(), "warn")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = warnFile.Close() }()
		warnIfPackageExceedsControllerDefaults(dir, nil, warnFile)
		out, err := os.ReadFile(warnFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out), "original.yaml") || !strings.Contains(string(out), "status.yaml") ||
			!strings.Contains(string(out), "--maxPackageManifestSize") {
			t.Fatalf("expected ManifestSize warnings for original.yaml and status.yaml, got %q", string(out))
		}
	})

	t.Run("strips oci:// prefix cleanly before path.Join", func(t *testing.T) {
		if got := path.Join(kv1alpha1.StripOCIScheme("oci://quay.io/org/pkgs"), "demo"); got != "quay.io/org/pkgs/demo" {
			t.Fatalf("stripped repo join = %q, want quay.io/org/pkgs/demo", got)
		}
	})
}
