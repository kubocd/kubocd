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

//nolint:goconst // adversarial security test fixtures are clearer inline
package main

import (
	"context"
	"io"
	kubocdv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/controller"
	"kubocd/internal/global"
	"kubocd/internal/rolestore"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// TestATK1B05ChartServerStrictPathAllowlist verifies that helmRepositoryHandler serves ONLY
// verified /hr/<ns>/<rel>/<digest>/(index.yaml|*.tgz) files and returns 404 for metadata,
// dotfiles, non-chart files, directory listings, and traversal attempts.
func TestATK1B05ChartServerStrictPathAllowlist(t *testing.T) {
	root := t.TempDir()
	pubDir := filepath.Join(root, "hr", "apps", "demo", "0123456789abcdef")
	metaDir := filepath.Join(root, "meta", "apps", "demo")
	for _, dir := range []string{pubDir, metaDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(pubDir, "index.yaml"):     "apiVersion: v1\nentries: {}\n",
		filepath.Join(pubDir, "demo-1.0.0.tgz"): "tgz-payload",
		filepath.Join(pubDir, "original.yaml"):  "secret-package-manifest",
		filepath.Join(pubDir, "status.yaml"):    "secret-status",
		filepath.Join(pubDir, "manifest.json"):  "secret-manifest",
		filepath.Join(pubDir, ".transient"):     "dotfile",
		filepath.Join(metaDir, "original.yaml"): "meta-secret",
	}
	for p, content := range files {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	srv := httptest.NewServer(helmRepositoryHandler(root, logr.Discard()))
	defer srv.Close()

	cases := []struct {
		method string
		path   string
		status int
	}{
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/index.yaml", http.StatusOK},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/demo-1.0.0.tgz", http.StatusOK},
		{http.MethodHead, "/hr/apps/demo/0123456789abcdef/demo-1.0.0.tgz", http.StatusOK},
		{http.MethodPost, "/hr/apps/demo/0123456789abcdef/index.yaml", http.StatusMethodNotAllowed},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/original.yaml", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/status.yaml", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/manifest.json", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/.transient", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/0123456789abcdef/", http.StatusNotFound},
		{http.MethodGet, "/hr/apps/demo/not-a-digest/index.yaml", http.StatusNotFound},
		{http.MethodGet, "/meta/apps/demo/original.yaml", http.StatusNotFound},
		{http.MethodGet, "/hr/../../meta/apps/demo/original.yaml", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.method+"_"+tc.path, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("%s %s: status=%d, want %d", tc.method, tc.path, resp.StatusCode, tc.status)
			}
		})
	}
}

// TestATK1B13ControllerLeaderElectChartServerGuard verifies K12 startup guard.
func TestATK1B13ControllerLeaderElectChartServerGuard(t *testing.T) {
	if err := validateLeaderElectChartServer(true, ":9090", false); err == nil {
		t.Fatal("expected --leaderElect=true with active chart server to fail fast")
	}
	if err := validateLeaderElectChartServer(false, ":9090", false); err != nil {
		t.Fatalf("single-replica --leaderElect=false must succeed: %v", err)
	}
	if err := validateLeaderElectChartServer(true, "0", false); err != nil {
		t.Fatalf("--leaderElect=true with disabled chart server must succeed: %v", err)
	}
	if err := validateLeaderElectChartServer(true, ":9090", true); err != nil {
		t.Fatalf("--leaderElect=true with explicit opt-in must succeed: %v", err)
	}
}

// TestATK1B13ControllerStartsUnderConnectionsFalseRBAC proves on a real kube-apiserver (envtest)
// that kubocd-ctrl impersonating the exact 30-tuple connections=false ServiceAccount starts,
// syncs its informer cache with zero 403s, reconciles and deletes a Release, and ignores foreign Configs.
func TestATK1B13ControllerStartsUnderConnectionsFalseRBAC(t *testing.T) {
	server := startAPIServer(t, []string{"kubocd", "apps"},
		fluxCRD(sourcev1.GroupVersion.Group, sourcev1.GroupVersion.Version, sourcev1.OCIRepositoryKind, "ocirepositories"),
		fluxCRD(sourcev1.GroupVersion.Group, sourcev1.GroupVersion.Version, sourcev1.HelmRepositoryKind, "helmrepositories"),
		fluxCRD(fluxv2.GroupVersion.Group, fluxv2.GroupVersion.Version, fluxv2.HelmReleaseKind, "helmreleases"))
	for _, add := range []func(*runtime.Scheme) error{sourcev1.AddToScheme, fluxv2.AddToScheme} {
		if err := add(server.scheme); err != nil {
			t.Fatal(err)
		}
	}

	// Install the exact connections=false Helm chart RBAC (30-tuple ClusterRole + namespaced Config/Lease Roles).
	docs := renderRelease(t, "kubocd-ctrl", "rbac-min", "kubocd", func(v map[string]interface{}) {
		gates := v["controller"].(map[string]interface{})["featureGates"].(map[string]interface{})
		gates["connections"] = false
	})
	installControllerRBAC(t, server, docs)

	impersonatedCfg := rest.CopyConfig(server.cfg)
	impersonatedCfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:kubocd:rbac-min-controller",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kubocd", "system:authenticated"},
	}

	ctx := context.Background()
	store := configstore.New()
	skipNameValidation := true
	mgr, err := ctrl.NewManager(impersonatedCfg, ctrl.Options{
		Scheme:                 server.scheme,
		HealthProbeBindAddress: "0",
		Metrics:                metricsserver.Options{BindAddress: "0"},
		Controller:             crconfig.Controller{SkipNameValidation: &skipNameValidation},
		Cache: ctrlcache.Options{
			ByObject: map[client.Object]ctrlcache.ByObject{
				&kubocdv1alpha1.Config{}: {
					Namespaces: map[string]ctrlcache.Config{
						"kubocd": {},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := indexReleases(mgr.GetFieldIndexer(), false); err != nil {
		t.Fatal(err)
	}
	impersonatedDirectClient, err := client.New(impersonatedCfg, client.Options{Scheme: server.scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Init(ctx, impersonatedDirectClient, "kubocd"); err != nil {
		t.Fatalf("ConfigStore.Init failed under connections=false RBAC: %v", err)
	}

	published := make(chan event.GenericEvent, 1)
	cfgRec := &controller.ConfigReconciler{
		Client:         mgr.GetClient(),
		EventRecorder:  record.NewFakeRecorder(50),
		Logger:         logr.Discard(),
		ConfigStore:    store,
		MyPodNamespace: "kubocd",
		Published:      published,
	}
	err = ctrl.NewControllerManagedBy(mgr).
		For(&kubocdv1alpha1.Config{}).
		Named("kubocd-config-min").
		Complete(cfgRec)
	if err != nil {
		t.Fatal(err)
	}

	relRec := &controller.ReleaseReconciler{
		Client:          mgr.GetClient(),
		APIReader:       mgr.GetAPIReader(),
		EventRecorder:   record.NewFakeRecorder(50),
		Logger:          logr.Discard(),
		ConfigStore:     store,
		RoleStore:       rolestore.New(store, logr.Discard()),
		ServerRoot:      t.TempDir(),
		HelmRepoAdvAddr: "127.0.0.1:9090",
		ConnectionsGate: false,
	}
	if err := releaseController(mgr, relRec, store, published, "kubocd", false, logr.Discard()); err != nil {
		t.Fatal(err)
	}

	var synced atomic.Bool
	if err := mgr.Add(&cacheSyncRunnable{cache: mgr.GetCache(), synced: &synced}); err != nil {
		t.Fatal(err)
	}

	mgrCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := mgr.Start(mgrCtx); err != nil {
			t.Errorf("impersonated manager failed: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	// 1. Informer cache MUST sync under 30-tuple RBAC (proving zero Connection/Claim/Contract/cluster-Config watches).
	eventually(t, "impersonated cache sync", 20*time.Second, synced.Load)

	// 2. Creating a Config in foreign namespace "apps" must NOT bump ConfigStore version.
	baseVersion := store.Version()
	foreignCfg := &kubocdv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "foreign-cfg"},
		Spec:       kubocdv1alpha1.ConfigSpec{ClusterRoles: []string{"spoofed"}},
	}
	if err := server.client.Create(ctx, foreignCfg); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if store.Version() != baseVersion {
		t.Fatalf("foreign Config bumped ConfigStore version from %d to %d", baseVersion, store.Version())
	}

	// 3. Creating a Release in "apps" must acquire finalizer and create OCIRepository cleanly under 30-tuple RBAC.
	rel := releaseOf("apps", "min-app")
	if err := server.client.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Release finalizer and OCIRepository created under 30-tuple RBAC", 20*time.Second, func() bool {
		gotRel := &kubocdv1alpha1.Release{}
		if err := server.client.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "min-app"}, gotRel); err != nil {
			return false
		}
		if len(gotRel.Finalizers) == 0 || gotRel.Finalizers[0] != global.FinalizerName {
			return false
		}
		ociObj := &sourcev1.OCIRepository{}
		return server.client.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "kcd-min-app"}, ociObj) == nil
	})

	// 4. Deleting the Release must clean up OCIRepository and remove finalizer cleanly under 30-tuple RBAC.
	if err := server.client.Delete(ctx, rel); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Release fully deleted under 30-tuple RBAC", 20*time.Second, func() bool {
		err := server.client.Get(ctx, types.NamespacedName{Namespace: "apps", Name: "min-app"}, &kubocdv1alpha1.Release{})
		return apierrors.IsNotFound(err)
	})
}
