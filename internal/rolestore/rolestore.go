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

package rolestore

import (
	"fmt"
	"kubocd/internal/configstore"
	"slices"
	"sync"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// MaxReleaseRoles caps distinct roles a single Release may register in RoleStore.
	MaxReleaseRoles = 256
	// MaxReleaseDependencies caps distinct role dependencies a single Release may declare.
	MaxReleaseDependencies = 256
	// MaxRoleNameLength caps the byte length of a single role or dependency name.
	MaxRoleNameLength = 253
)

// ValidateRoleList enforces count and per-entry length bounds on role or dependency lists.
func ValidateRoleList(field string, items []string, maxItems int) error {
	if len(items) > maxItems {
		return fmt.Errorf("%s exceeds the maximum of %d entries", field, maxItems)
	}
	for _, item := range items {
		if len(item) == 0 || len(item) > MaxRoleNameLength {
			return fmt.Errorf("%s entries must be between 1 and %d bytes", field, MaxRoleNameLength)
		}
	}
	return nil
}

type RoleStore interface {
	MissingDependency(requester types.NamespacedName, dependencies []string) string
	RegisterRelease(namespacedName types.NamespacedName, roles []string)
	UnRegisterRelease(namespacedName types.NamespacedName)
}

type roleStore struct {
	mutex           sync.Mutex
	rolesByRelease  map[types.NamespacedName][]string
	providersByRole map[string]map[string]map[string]struct{}
	configStore     configstore.ConfigStore
	logger          logr.Logger
}

var _ RoleStore = &roleStore{}

func New(configStore configstore.ConfigStore, logger logr.Logger) RoleStore {
	return &roleStore{
		configStore:     configStore,
		logger:          logger,
		rolesByRelease:  make(map[types.NamespacedName][]string),
		providersByRole: make(map[string]map[string]map[string]struct{}),
	}
}

func hasProviderExcluding(providers map[string]struct{}, excludeSelf bool, selfName string) bool {
	if len(providers) == 0 {
		return false
	}
	if !excludeSelf {
		return true
	}
	if _, hasSelf := providers[selfName]; !hasSelf {
		return true
	}
	return len(providers) > 1
}

func (store *roleStore) isDependencyOK(configuration configstore.Configuration, requester types.NamespacedName, dependency string) bool {
	if configuration.IsClusterRole(dependency) {
		store.logger.V(1).Info("dependency OK (cluster role)", "dependency", dependency, "requester", requester.String())
		return true
	}
	byNamespace := store.providersByRole[dependency]
	if len(byNamespace) == 0 {
		return false
	}
	if hasProviderExcluding(byNamespace[requester.Namespace], true, requester.Name) {
		store.logger.V(1).Info("dependency OK (same namespace)", "dependency", dependency, "namespace", requester.Namespace, "requester", requester.String())
		return true
	}
	for _, ns := range configuration.GetTrustedRoleNamespaces() {
		if hasProviderExcluding(byNamespace[ns], ns == requester.Namespace, requester.Name) {
			store.logger.V(1).Info("dependency OK (trusted namespace)", "dependency", dependency, "namespace", ns, "requester", requester.String())
			return true
		}
	}
	return false
}

// MissingDependency returns the first of the dependencies that neither a
// cluster role of the configuration nor a READY Release fulfills, and "" when
// none is missing. One check reads one configuration.
func (store *roleStore) MissingDependency(requester types.NamespacedName, dependencies []string) string {
	configuration := store.configStore.Current()
	store.mutex.Lock()
	defer store.mutex.Unlock()
	for _, dependency := range dependencies {
		if !store.isDependencyOK(configuration, requester, dependency) {
			store.logger.V(1).Info("dependency missing", "dependency", dependency, "requester", requester.String())
			return dependency
		}
	}
	return ""
}

func (store *roleStore) removeProviderLocked(namespacedName types.NamespacedName) {
	oldRoles, exists := store.rolesByRelease[namespacedName]
	if !exists {
		return
	}
	for _, role := range oldRoles {
		byNS := store.providersByRole[role]
		if byNS == nil {
			continue
		}
		providers := byNS[namespacedName.Namespace]
		delete(providers, namespacedName.Name)
		if len(providers) == 0 {
			delete(byNS, namespacedName.Namespace)
		}
		if len(byNS) == 0 {
			delete(store.providersByRole, role)
		}
	}
	delete(store.rolesByRelease, namespacedName)
}

func (store *roleStore) RegisterRelease(namespacedName types.NamespacedName, roles []string) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.removeProviderLocked(namespacedName)
	cloned := make([]string, 0, min(len(roles), MaxReleaseRoles))
	truncated := false
	for _, role := range roles {
		if len(role) == 0 || len(role) > MaxRoleNameLength {
			truncated = true
			continue
		}
		cloned = append(cloned, role)
	}
	slices.Sort(cloned)
	cloned = slices.Compact(cloned)
	if len(cloned) > MaxReleaseRoles {
		cloned = slices.Clone(cloned[:MaxReleaseRoles])
		truncated = true
	} else if cap(cloned) > MaxReleaseRoles {
		cloned = slices.Clone(cloned)
	}
	if truncated {
		store.logger.Info("clamped oversized or invalid release role list", "release", namespacedName, "kept", len(cloned))
	}
	store.rolesByRelease[namespacedName] = cloned
	for _, role := range cloned {
		byNS := store.providersByRole[role]
		if byNS == nil {
			byNS = make(map[string]map[string]struct{})
			store.providersByRole[role] = byNS
		}
		providers := byNS[namespacedName.Namespace]
		if providers == nil {
			providers = make(map[string]struct{})
			byNS[namespacedName.Namespace] = providers
		}
		providers[namespacedName.Name] = struct{}{}
	}
	store.logger.V(1).Info("registered release role(s)", "release", namespacedName, "roles", cloned)
}

func (store *roleStore) UnRegisterRelease(namespacedName types.NamespacedName) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.removeProviderLocked(namespacedName)
	store.logger.V(1).Info("un-registered release role(s)", "release", namespacedName)
}
