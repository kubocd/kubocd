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
package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/cmd/kubocd/cmd/cmn"
	"kubocd/internal/archiveio"
	"kubocd/internal/controller"
	"kubocd/internal/misc"
	"kubocd/internal/testarchive"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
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

func TestBuildPackageChartIndexAndConnectionsOutput(t *testing.T) {
	t.Run("buildPackageChartIndexAt ignores values.yaml alias bomb and rejects Chart.yaml alias bomb", func(t *testing.T) {
		assembly, err := misc.OpenRootedDir(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = assembly.Root.Close() }()

		var bomb strings.Builder
		bomb.WriteString("a0: &a0 [\"x\",\"x\",\"x\",\"x\",\"x\",\"x\",\"x\",\"x\"]\n")
		for i := 1; i <= 20; i++ {
			bomb.WriteString("a")
			bomb.WriteString(strings.Repeat("", 0))
			bomb.WriteString(string(rune('a' + (i % 26))))
		}
		// Classic exponential YAML alias chain inside values.yaml.
		aliasValues := `
l0: &l0 ["boom","boom","boom","boom","boom","boom","boom","boom"]
l1: &l1 [*l0,*l0,*l0,*l0,*l0,*l0,*l0,*l0]
l2: &l2 [*l1,*l1,*l1,*l1,*l1,*l1,*l1,*l1]
l3: &l3 [*l2,*l2,*l2,*l2,*l2,*l2,*l2,*l2]
l4: &l4 [*l3,*l3,*l3,*l3,*l3,*l3,*l3,*l3]
l5: &l5 [*l4,*l4,*l4,*l4,*l4,*l4,*l4,*l4]
l6: &l6 [*l5,*l5,*l5,*l5,*l5,*l5,*l5,*l5]
l7: &l7 [*l6,*l6,*l6,*l6,*l6,*l6,*l6,*l6]
`
		validChartTgz := testarchive.Gzip(t, testarchive.Raw(t,
			testarchive.Entry{Name: "demo/Chart.yaml", Data: "apiVersion: v2\nname: demo\nversion: 1.2.3\n"},
			testarchive.Entry{Name: "demo/values.yaml", Data: aliasValues},
		))
		if err := assembly.WriteFile("demo-1.2.3.tgz", validChartTgz, 0o600); err != nil {
			t.Fatal(err)
		}
		lim := archiveio.Defaults()
		idx, err := buildPackageChartIndexAt(assembly, []cmn.ArchiveInfo{{Name: "demo-1.2.3.tgz"}}, &lim)
		if err != nil {
			t.Fatalf("buildPackageChartIndexAt failed on chart with values.yaml aliases: %v", err)
		}
		if len(idx.Entries["demo"]) != 1 || idx.Entries["demo"][0].Version != "1.2.3" {
			t.Fatalf("unexpected indexed chart entries: %+v", idx.Entries)
		}

		// Alias bomb or colliding keys inside Chart.yaml itself is rejected fail-closed by CheckYAMLKeys.
		badChartTgz := testarchive.Gzip(t, testarchive.Raw(t,
			testarchive.Entry{Name: "demo/Chart.yaml", Data: "apiVersion: v2\nname: demo\nversion: 1.0.0\n" + aliasValues},
		))
		if err := assembly.WriteFile("bad-1.0.0.tgz", badChartTgz, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := buildPackageChartIndexAt(assembly, []cmn.ArchiveInfo{{Name: "bad-1.0.0.tgz"}}, &lim); err == nil {
			t.Fatal("expected Chart.yaml YAML alias bomb to be rejected by buildPackageChartIndexAt")
		}
	})

	t.Run("connections verifies Release controller owner and escapes terminal sequences", func(t *testing.T) {
		sch := runtime.NewScheme()
		_ = kv1alpha1.AddToScheme(sch)
		isCtrl := true
		relConn := kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps",
				Name:      "pg-rel",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: kv1alpha1.GroupVersion.String(),
					Kind:       "Release",
					Name:       "provider-rel",
					Controller: &isCtrl,
				}},
			},
			Spec: kv1alpha1.ConnectionSpec{Contract: "pg\u00a0\x1b]52;c;X\x07\u202e"},
		}
		spoofConn := kv1alpha1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "apps",
				Name:      "pg-spoof",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "v1",
					Kind:       "ConfigMap",
					Name:       "not-a-release",
					Controller: &isCtrl,
				}},
			},
			Spec: kv1alpha1.ConnectionSpec{Contract: "postgres\u00a0v1"},
		}
		k8sCl := fake.NewClientBuilder().WithScheme(sch).WithObjects(&relConn, &spoofConn).Build()
		origParams := connectionsParams
		t.Cleanup(func() { connectionsParams = origParams })
		connectionsParams.allNamespaces = true
		connectionsParams.unused = true
		connectionsParams.showConnection = true
		connectionsParams.contract = ""

		links, err := buildLinks(context.Background(), k8sCl, "")
		if err != nil {
			t.Fatalf("buildLinks failed: %v", err)
		}
		if len(links) != 2 {
			t.Fatalf("expected 2 links, got %d", len(links))
		}
		for _, lk := range links {
			if lk.Connection.Name == "pg-spoof" && lk.SourceRelease.Name != "" {
				t.Fatalf("non-Release controller owner wrongly attributed as SourceRelease: %+v", lk)
			}
			if lk.Connection.Name == "pg-rel" && lk.SourceRelease.Name != "provider-rel" {
				t.Fatalf("Release controller owner missing from SourceRelease: %+v", lk)
			}
		}

		for _, fmtMode := range []string{"table", "yaml", "json"} {
			connectionsParams.output = fmtMode
			origStdout := os.Stdout
			rPipe, wPipe, perr := os.Pipe()
			if perr != nil {
				t.Fatal(perr)
			}
			os.Stdout = wPipe
			derr := displayLinks(links)
			_ = wPipe.Close()
			os.Stdout = origStdout
			if derr != nil {
				t.Fatalf("displayLinks(%s) failed: %v", fmtMode, derr)
			}
			var outBuf [2048]byte
			n, _ := rPipe.Read(outBuf[:])
			_ = rPipe.Close()
			rendered := string(outBuf[:n])
			if strings.ContainsRune(rendered, '\x1b') || strings.ContainsRune(rendered, '\u202e') {
				t.Fatalf("displayLinks(%s) leaked raw ANSI/BiDi rune: %q", fmtMode, rendered)
			}
			if fmtMode == "json" {
				if strings.ContainsRune(rendered, '\u00a0') {
					t.Fatalf("displayLinks(json) leaked raw U+00A0 instead of \\u00a0: %q", rendered)
				}
				var parsed []Link
				if uerr := json.Unmarshal([]byte(rendered), &parsed); uerr != nil || len(parsed) != 2 {
					t.Fatalf("displayLinks(json) emitted invalid JSON: %v\n%s", uerr, rendered)
				}
			}
			if fmtMode == "yaml" {
				var parsed []Link
				if uerr := yaml.Unmarshal([]byte(rendered), &parsed); uerr != nil || len(parsed) != 2 {
					t.Fatalf("displayLinks(yaml) emitted invalid YAML: %v\n%s", uerr, rendered)
				}
				if parsed[0].Contract != "postgres\u00a0v1" {
					t.Fatalf("displayLinks(yaml) corrupted U+00A0 value: got %q", parsed[0].Contract)
				}
			}
		}
	})
}

func TestCheckRenderVerificationEscapesTerminalSequences(t *testing.T) {
	var warn bytes.Buffer
	ociRepo := &sourcev1.OCIRepository{
		Spec: sourcev1.OCIRepositorySpec{
			URL:       "oci://registry.example/org/pkg",
			Reference: &sourcev1.OCIRepositoryRef{Tag: "1.0.0\x1b]52;c;X\x07\u202e"},
			Verify:    &sourcev1.OCIRepositoryVerification{Provider: "cosign"},
		},
	}
	if err := checkRenderVerification(ociRepo, true, &warn); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(warn.String(), '\x1b') || strings.ContainsRune(warn.String(), '\u202e') {
		t.Fatalf("checkRenderVerification leaked raw terminal/BiDi rune: %q", warn.String())
	}
}

func TestDigFolderForFilePrefersTopLevelChartOverEarlierSubfolder(t *testing.T) {
	base := t.TempDir()
	topChart := filepath.Join(base, "demo")
	subDecoy := filepath.Join(topChart, "A")
	if err := os.MkdirAll(subDecoy, 0o700); err != nil {
		t.Fatal(err)
	}
	topYAML := []byte("apiVersion: v2\nname: demo\nversion: 1.0.0\n")
	decoyYAML := []byte("apiVersion: v2\nname: decoy\nversion: 1.0.0\n")
	if err := os.WriteFile(filepath.Join(topChart, "Chart.yaml"), topYAML, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDecoy, "Chart.yaml"), decoyYAML, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := DigFolderForFile(base, "Chart.yaml")
	if err != nil {
		t.Fatalf("DigFolderForFile failed: %v", err)
	}
	if filepath.Clean(got) != filepath.Clean(topChart) {
		t.Fatalf("DigFolderForFile selected %q instead of top-level %q", got, topChart)
	}
}
