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
package rolestore_test

import (
	"fmt"
	"strings"
	"testing"

	"kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/rolestore"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var (
	requester    = types.NamespacedName{Namespace: "apps", Name: "demo"}
	dependencies = []string{"ingress", "storage"}
)

// clusterRoles is a list of one Config that declares the cluster roles given.
func clusterRoles(roles ...string) *v1alpha1.ConfigList {
	return &v1alpha1.ConfigList{Items: []v1alpha1.Config{{
		ObjectMeta: metav1.ObjectMeta{Name: "conf", Namespace: "kubocd"},
		Spec:       v1alpha1.ConfigSpec{ClusterRoles: roles},
	}}}
}

func loadedStore(t *testing.T, list *v1alpha1.ConfigList) configstore.ConfigStore {
	t.Helper()
	store := configstore.New()
	if err := store.AddConfigs(list, "kubocd"); err != nil {
		t.Fatal(err)
	}
	return store
}

// publishingOnce publishes next on the store it wraps once the configuration
// in effect has been read, by Current or by a first IsClusterRole, as the
// Config controller can do during a check.
type publishingOnce struct {
	configstore.ConfigStore
	t         *testing.T
	next      *v1alpha1.ConfigList
	published bool
}

func (s *publishingOnce) publish() {
	if s.published {
		return
	}
	s.published = true
	if err := s.AddConfigs(s.next, "kubocd"); err != nil {
		s.t.Fatal(err)
	}
}

func (s *publishingOnce) Current() configstore.Configuration {
	configuration := s.ConfigStore.Current()
	s.publish()
	return configuration
}

func (s *publishingOnce) IsClusterRole(role string) bool {
	answer := s.ConfigStore.IsClusterRole(role)
	s.publish()
	return answer
}

func TestADependencyCheckReadsOneConfiguration(t *testing.T) {
	a, b := clusterRoles("ingress"), clusterRoles("storage")
	if got := rolestore.New(loadedStore(t, a), logr.Discard()).MissingDependency(requester, dependencies); got != "storage" {
		t.Fatalf("got %q missing with the cluster role ingress, want storage", got)
	}
	if got := rolestore.New(loadedStore(t, b), logr.Discard()).MissingDependency(requester, dependencies); got != "ingress" {
		t.Fatalf("got %q missing with the cluster role storage, want ingress", got)
	}
	switching := &publishingOnce{ConfigStore: loadedStore(t, a), t: t, next: b}
	got := rolestore.New(switching, logr.Discard()).MissingDependency(requester, dependencies)
	if !switching.published || got != "storage" {
		t.Fatalf("got %q missing with the cluster role storage published during the check (published: %v), want storage, as "+
			"with the cluster role ingress alone", got, switching.published)
	}
}

func TestDependencyChecksDuringPublicationsReadOneConfigurationEach(t *testing.T) {
	a, b := clusterRoles("ingress"), clusterRoles("storage")
	store := loadedStore(t, a)
	roles := rolestore.New(store, logr.Discard())
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			next := a
			if i%2 == 1 {
				next = b
			}
			if err := store.AddConfigs(next, "kubocd"); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 2000 {
		if missing := roles.MissingDependency(requester, dependencies); missing != "storage" && missing != "ingress" {
			t.Errorf("got %q missing, the answer of neither configuration", missing)
			break
		}
	}
	close(stop)
	<-done
}

func TestRoleStoreIsolatesRolesByNamespaceAndHonorsTrustedRoleNamespaces(t *testing.T) {
	store := loadedStore(t, &v1alpha1.ConfigList{Items: []v1alpha1.Config{{
		ObjectMeta: metav1.ObjectMeta{Name: "conf", Namespace: "kubocd"},
		Spec: v1alpha1.ConfigSpec{
			ClusterRoles:          []string{"cluster-dns"},
			TrustedRoleNamespaces: v1alpha1.AllowedNamespaces{"platform"},
		},
	}}})
	roles := rolestore.New(store, logr.Discard())

	// Same-namespace provider satisfies same-namespace requester.
	roles.RegisterRelease(types.NamespacedName{Namespace: "tenant-a", Name: "pg"}, []string{"postgres"})
	// Foreign untrusted namespace provider attempts to spoof a role.
	roles.RegisterRelease(types.NamespacedName{Namespace: "tenant-evil", Name: "spoof"}, []string{"vault", "postgres"})
	// Trusted platform namespace provider advertises a shared role.
	roles.RegisterRelease(types.NamespacedName{Namespace: "platform", Name: "sso"}, []string{"oidc"})

	reqA := types.NamespacedName{Namespace: "tenant-a", Name: "app"}
	reqB := types.NamespacedName{Namespace: "tenant-b", Name: "app"}

	if got := roles.MissingDependency(reqA, []string{"postgres", "oidc", "cluster-dns"}); got != "" {
		t.Fatalf("tenant-a missing %q, want none (local + trusted + clusterRole)", got)
	}
	if got := roles.MissingDependency(reqA, []string{"vault"}); got != "vault" {
		t.Fatalf("foreign untrusted namespace spoofed role 'vault': got missing=%q", got)
	}
	if got := roles.MissingDependency(reqB, []string{"postgres"}); got != "postgres" {
		t.Fatalf("tenant-a role leaked to tenant-b: got missing=%q", got)
	}
	if got := roles.MissingDependency(reqB, []string{"oidc", "cluster-dns"}); got != "" {
		t.Fatalf("tenant-b missing %q, want none (trusted + clusterRole)", got)
	}

	// Revoking trustedRoleNamespaces immediately hides platform roles from other namespaces.
	if err := store.AddConfigs(&v1alpha1.ConfigList{Items: []v1alpha1.Config{{
		ObjectMeta: metav1.ObjectMeta{Name: "conf", Namespace: "kubocd"},
		Spec:       v1alpha1.ConfigSpec{},
	}}}, "kubocd"); err != nil {
		t.Fatal(err)
	}
	if got := roles.MissingDependency(reqA, []string{"oidc"}); got != "oidc" {
		t.Fatalf("revoked trustedRoleNamespaces still satisfied 'oidc': got missing=%q", got)
	}
	if got := roles.MissingDependency(types.NamespacedName{Namespace: "platform", Name: "consumer"}, []string{"oidc"}); got != "" {
		t.Fatalf("same-namespace role in platform failed: got missing=%q", got)
	}
}

func TestConfigStoreRejectsInvalidTrustedRoleNamespaces(t *testing.T) {
	const canary = "CANARY_BAD_NS"
	for _, bad := range []string{"*", "BAD", "a/b", canary} {
		store := configstore.New()
		err := store.AddConfigs(&v1alpha1.ConfigList{Items: []v1alpha1.Config{{
			ObjectMeta: metav1.ObjectMeta{Name: "conf", Namespace: "kubocd"},
			Spec:       v1alpha1.ConfigSpec{TrustedRoleNamespaces: v1alpha1.AllowedNamespaces{bad}},
		}}}, "kubocd")
		if err == nil {
			t.Errorf("AddConfigs accepted invalid trustedRoleNamespaces entry %q", bad)
			continue
		}
		if bad == canary && strings.Contains(err.Error(), canary) {
			t.Errorf("AddConfigs error %q leaked invalid entry value", err.Error())
		}
	}
}

func TestRoleStoreBoundsValidationAndDefensiveClamping(t *testing.T) {
	// Positive: empty and MaxReleaseRoles valid entries pass.
	if err := rolestore.ValidateRoleList("roles", nil, rolestore.MaxReleaseRoles); err != nil {
		t.Fatalf("empty roles rejected: %v", err)
	}
	exact := make([]string, rolestore.MaxReleaseRoles, rolestore.MaxReleaseRoles+1)
	for i := range exact {
		exact[i] = fmt.Sprintf("role-%03d", i)
	}
	if err := rolestore.ValidateRoleList("roles", exact, rolestore.MaxReleaseRoles); err != nil {
		t.Fatalf("exact max roles rejected: %v", err)
	}

	// Negative: count > MaxReleaseRoles, empty item, and oversized item fail.
	over := append(exact, "role-extra")
	if err := rolestore.ValidateRoleList("roles", over, rolestore.MaxReleaseRoles); err == nil {
		t.Fatal("expected roles > MaxReleaseRoles to fail")
	}
	if err := rolestore.ValidateRoleList("roles", []string{""}, rolestore.MaxReleaseRoles); err == nil {
		t.Fatal("expected empty role name to fail")
	}
	if err := rolestore.ValidateRoleList("roles", []string{strings.Repeat("r", rolestore.MaxRoleNameLength+1)}, rolestore.MaxReleaseRoles); err == nil {
		t.Fatal("expected oversized role name to fail")
	}

	// Defensive clamping in RegisterRelease prevents legacy oversized status.roles from OOMing RoleStore.
	store := loadedStore(t, &v1alpha1.ConfigList{})
	rs := rolestore.New(store, logr.Discard())
	legacyRoles := make([]string, rolestore.MaxReleaseRoles+100)
	for i := range legacyRoles {
		legacyRoles[i] = fmt.Sprintf("r-%04d", i)
	}
	rs.RegisterRelease(types.NamespacedName{Namespace: "ns", Name: "rel"}, legacyRoles)
	if got := rs.MissingDependency(types.NamespacedName{Namespace: "ns", Name: "other"}, []string{"r-0000"}); got != "" {
		t.Fatalf("expected retained role r-0000 to be registered, got missing=%q", got)
	}
	lastRole := fmt.Sprintf("r-%04d", rolestore.MaxReleaseRoles+50)
	if got := rs.MissingDependency(types.NamespacedName{Namespace: "ns", Name: "other"}, []string{lastRole}); got != lastRole {
		t.Fatalf("expected clamped role %q to be omitted, got missing=%q", lastRole, got)
	}
}
