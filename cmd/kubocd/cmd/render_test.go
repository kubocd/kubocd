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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	kapi "kubocd/api/v1alpha1"
	"kubocd/internal/controller"
	"kubocd/internal/kubopackage"
	"kubocd/internal/tmpl"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"
)

const renderCanary = "s3cr3t-SEC1-canary"

// lookupPackage has the inputs given, rendered from the Context.
const lookupPackage = `
apiVersion: v1alpha1
name: demo
tag: 0.1.0
inputs: |
%s
modules:
  - name: main
    source:
      helmRepository:
        url: https://example.com/charts
        chart: demo
        version: 1.0.0
`

// renderedInputs renders the inputs given with namespace as the Release namespace.
func renderedInputs(t *testing.T, inputs string, namespace string) []*kubopackage.InputRendered {
	t.Helper()
	pck := &kubopackage.Package{}
	if err := yaml.UnmarshalStrict([]byte(fmt.Sprintf(lookupPackage, inputs)), pck); err != nil {
		t.Fatalf("invalid test manifest: %v", err)
	}
	container := &kubopackage.PckContainer{}
	err := container.SetPackage(pck, nil, "0.1.0@sha256:0123456789abcdef", nil, tmpl.PackageFunctions(false))
	if err != nil {
		t.Fatalf("invalid test package: %v", err)
	}
	model := map[string]interface{}{"Context": map[string]interface{}{"ns": namespace}}
	rendered, err := container.Package.RenderInputs(model, namespace)
	if err != nil {
		t.Fatal(err)
	}
	return rendered
}

// unreachedAPIServer is a client that sends nothing for an invalid namespace:
// client-go refuses it while it builds the request, and quotes it.
func unreachedAPIServer(t *testing.T) client.Client {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(kapi.GroupVersion.WithKind(string(kapi.KindConnection)), meta.RESTScopeNamespace)
	mapper.Add(kapi.GroupVersion.WithKind("Release"), meta.RESTScopeNamespace)
	c, err := client.New(&rest.Config{Host: "http://127.0.0.1:1"}, client.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// refusingAPIServer refuses every list, as RBAC would, quoting the namespace.
func refusingAPIServer(namespace string) func(*testing.T) client.Client {
	return func(*testing.T) client.Client {
		other := &kapi.Release{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "other", UID: types.UID("uid-other")},
		}
		return interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(other).Build(), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				listOptions := client.ListOptions{}
				listOptions.ApplyOptions(opts)
				resource := schema.GroupResource{Group: kapi.GroupVersion.Group, Resource: "connections"}
				scope := fmt.Sprintf("in the namespace %q", listOptions.Namespace)
				refusal := fmt.Errorf("User \"operator\" cannot list resource %q in API group %q %s",
					resource.Resource, resource.Group, scope)
				return apierrors.NewForbidden(resource, "", refusal)
			},
		})
	}
}

func TestRenderGivesARefusedInputLookupWithoutTheRequest(t *testing.T) {
	const (
		byRelease = `  - contract: database
    releaseRef:
      name: other
      namespace: "{{ .Context.ns }}"`
		byContract = `  - contract: database
    connectionRef:
      namespace: "{{ .Context.ns }}"`
		connections = "input#1: could not list the Connections: "
		releaseGet  = "input#1: could not get the Release: "
		failed      = "the request to the API server failed, message withheld, as it can quote the object"
		answered    = "the API server answered Forbidden, message withheld, as it can quote the object"
	)
	cases := map[string]struct {
		inputs    string
		namespace string
		client    func(*testing.T) client.Client
		want      string
	}{
		"lookup by Release, namespace refused by client-go": {
			byRelease, renderCanary + "/x", unreachedAPIServer, releaseGet + failed},
		"lookup by contract, namespace refused by client-go": {
			byContract, renderCanary + "/x", unreachedAPIServer, connections + failed},
		"lookup by Release, refused by the API server": {
			byRelease, renderCanary, refusingAPIServer(renderCanary), connections + answered},
		"lookup by contract, refused by the API server": {
			byContract, renderCanary, refusingAPIServer(renderCanary), connections + answered},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			k8sClient := c.client(t)
			raw := k8sClient.List(context.Background(), &kapi.ConnectionList{}, client.InNamespace(c.namespace))
			if raw == nil || !strings.Contains(raw.Error(), renderCanary) {
				t.Fatalf("the refusal %v does not quote the namespace", raw)
			}
			helper := &buildInputModelHelper{Client: k8sClient}
			inputs := renderedInputs(t, c.inputs, c.namespace)
			_, err := controller.BuildInputModel(context.Background(), helper, c.namespace, inputs)
			if err == nil || err.Error() != c.want {
				t.Fatalf("got error %v, want %q", err, c.want)
			}
		})
	}
}

type renderSanitizeTransport struct {
	chartIndex []byte
	chartTgz   []byte
	gitHandler http.Handler
}

func (rt renderSanitizeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Hostname() {
	case "fixture.invalid":
		return (sourceConfigTransport{}).RoundTrip(req)
	case "charts.example.test":
		w := httptest.NewRecorder()
		switch req.URL.Path {
		case "/repo/index.yaml":
			_, _ = w.Write(rt.chartIndex)
		case "/repo/demo-0.1.0.tgz":
			_, _ = w.Write(rt.chartTgz)
		default:
			http.NotFound(w, req)
		}
		resp := w.Result()
		resp.Request = req
		return resp, nil
	case "git.example.test":
		w := httptest.NewRecorder()
		rt.gitHandler.ServeHTTP(w, req)
		resp := w.Result()
		resp.Request = req
		return resp, nil
	default:
		return nil, fmt.Errorf("unexpected HTTP request to %s", req.URL)
	}
}

func TestRenderSanitizeProcess(t *testing.T) {
	encoded := os.Getenv("KUBOCD_RENDER_SANITIZE_ARGS")
	if encoded == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(encoded), &args); err != nil {
		t.Fatal(err)
	}
	gitRoot := os.Getenv("KUBOCD_RENDER_SANITIZE_GIT_ROOT")
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	var chartBuf bytes.Buffer
	gz := gzip.NewWriter(&chartBuf)
	tw := tar.NewWriter(gz)
	chartYAML := []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n")
	if err := tw.WriteHeader(&tar.Header{Name: "demo/Chart.yaml", Mode: 0o644, Size: int64(len(chartYAML))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(chartYAML); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	index := fmt.Sprintf(
		"apiVersion: v1\nentries:\n  demo:\n  - apiVersion: v2\n    name: demo\n    version: 0.1.0\n"+
			"    digest: %x\n    urls:\n    - demo-0.1.0.tgz\n",
		sha256.Sum256(chartBuf.Bytes()))

	http.DefaultTransport = renderSanitizeTransport{
		chartIndex: []byte(index),
		chartTgz:   chartBuf.Bytes(),
		gitHandler: &cgi.Handler{
			Path: gitBin,
			Args: []string{"http-backend"},
			Root: "/",
			Env:  []string{"GIT_PROJECT_ROOT=" + gitRoot, "GIT_HTTP_EXPORT_ALL=1"},
		},
	}
	rootCmd.SetArgs(args)
	Execute()
}

func TestRenderSanitizesPackageURLCredentials(t *testing.T) {
	base := t.TempDir()
	srcRepo := filepath.Join(base, "src-repo")
	if err := os.MkdirAll(filepath.Join(srcRepo, "chart"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRepo, "chart", "Chart.yaml"),
		[]byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "--initial-branch=main"},
		{"add", "."},
		{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "init"},
	} {
		cmd := exec.Command("git", append([]string{"-C", srcRepo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	gitRoot := filepath.Join(base, "git-root")
	if err := os.MkdirAll(gitRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	bareRepo := filepath.Join(gitRoot, "repo.git")
	if out, err := exec.Command("git", "clone", "--bare", srcRepo, bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git clone --bare failed: %v\n%s", err, out)
	}

	binDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "helm"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	kubeconfig := filepath.Join(base, "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters:
- name: fixture
  cluster:
    server: http://fixture.invalid
contexts:
- name: fixture
  context:
    cluster: fixture
    user: fixture
current-context: fixture
users:
- name: fixture
  user: {}
`), 0o600); err != nil {
		t.Fatal(err)
	}

	releaseFile := filepath.Join(base, "release.yaml")
	if err := os.WriteFile(releaseFile, []byte(`apiVersion: kubocd.kubotal.io/v1alpha1
kind: Release
metadata:
  name: demo
  namespace: default
spec:
  package:
    repository: registry.invalid/demo
    tag: 0.1.0
`), 0o600); err != nil {
		t.Fatal(err)
	}

	pkgFile := filepath.Join(base, "package.yaml")
	if err := os.WriteFile(pkgFile, []byte(`apiVersion: v1alpha1
name: demo
tag: 0.1.0
modules:
  - name: gitmod
    source:
      git:
        url: https://ghp_renderPatSecret99@git.example.test/repo.git
        branch: main
        path: chart
  - name: helmmod
    source:
      helmRepository:
        url: https://bob:render-helm-secret@charts.example.test/repo
        chart: demo
        version: 0.1.0
`), 0o600); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(base, "out")
	tmpRoot := filepath.Join(base, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal([]string{"render", releaseFile, pkgFile, "--output", outDir})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRenderSanitizeProcess$")
	child.Env = []string{
		"HOME=",
		"TMPDIR=" + tmpRoot,
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"KUBECONFIG=" + kubeconfig,
		"KUBERNETES_SERVICE_HOST=",
		"KUBOCD_RENDER_SANITIZE_ARGS=" + string(encoded),
		"KUBOCD_RENDER_SANITIZE_GIT_ROOT=" + gitRoot,
	}
	out, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("render failed: %v\n%s", err, out)
	}

	dumpedPkg, err := os.ReadFile(filepath.Join(outDir, "demo", "package.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	pkgText := string(dumpedPkg)
	for _, secret := range []string{"ghp_renderPatSecret99", "bob", "render-helm-secret"} {
		if strings.Contains(pkgText, secret) || strings.Contains(string(out), secret) {
			t.Fatalf("render leaked URL credential %q in package.yaml or stdout", secret)
		}
	}
	for _, clean := range []string{"https://git.example.test/repo.git", "https://charts.example.test/repo"} {
		if !strings.Contains(pkgText, clean) {
			t.Fatalf("render lost clean URL %q in package.yaml:\n%s", clean, pkgText)
		}
	}
	entries, err := os.ReadDir(tmpRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "kubocd-work-") {
			t.Fatalf("temporary work directory leaked in TMPDIR: %s", entry.Name())
		}
	}
}

func TestOCIReferencePrioritizesDigestOverMutableTag(t *testing.T) {
	const pinnedDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if got := ociReference(nil); got != "" {
		t.Fatalf("ociReference(nil) = %q, want empty", got)
	}
	if got := ociReference(&sourcev1.OCIRepositoryRef{Tag: "1.0.0"}); got != "1.0.0" {
		t.Fatalf("ociReference(tag) = %q, want 1.0.0", got)
	}
	if got := ociReference(&sourcev1.OCIRepositoryRef{Digest: pinnedDigest}); got != pinnedDigest {
		t.Fatalf("ociReference(digest) = %q, want %s", got, pinnedDigest)
	}
	if got := ociReference(&sourcev1.OCIRepositoryRef{Tag: "1.0.0", Digest: pinnedDigest}); got != pinnedDigest {
		t.Fatalf("ociReference(tag+digest) = %q, want immutable digest %s", got, pinnedDigest)
	}

	var warn bytes.Buffer
	ociRepo := &sourcev1.OCIRepository{
		Spec: sourcev1.OCIRepositorySpec{
			URL:       "oci://mirror.internal/kubocd/demo",
			Reference: &sourcev1.OCIRepositoryRef{Tag: "1.0.0", Digest: pinnedDigest},
			Verify:    &sourcev1.OCIRepositoryVerification{Provider: "cosign"},
		},
	}
	if err := checkRenderVerification(ociRepo, true, &warn); err != nil {
		t.Fatalf("checkRenderVerification failed: %v", err)
	}
	if want := "oci://mirror.internal/kubocd/demo@" + pinnedDigest; !strings.Contains(warn.String(), want) {
		t.Fatalf("warning %q missing %q", warn.String(), want)
	}
}
