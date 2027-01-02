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

package configstore

import (
	"context"
	"errors"
	"fmt"
	"kubocd/api/v1alpha1"
	"kubocd/internal/misc"
	"reflect"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// Configuration reads a configuration that the Configs set.
type Configuration interface {
	IsClusterRole(role string) bool
	IsTrustedRoleNamespace(namespace string) bool
	GetTrustedRoleNamespaces() []string
	IsPackageSourceAllowed(repository string) bool
	IsPackageSourceAllowedForTransport(repository string, insecure bool) bool
	GetPackageRedirect(oldUrl string) (packageRedirectSpec *v1alpha1.PackageRedirectSpec, newUrl string)
	GetPackageRedirectForTransport(oldUrl string, insecure bool) (packageRedirectSpec *v1alpha1.PackageRedirectSpec, newUrl string)
	GetImageRedirects() []*v1alpha1.ImageRedirectSpec
	GetDefaultContexts() []v1alpha1.NamespacedName
	ObjectMap() map[string]interface{} // Get a map to dump as yaml in debug
	GetDefaultNamespaceContexts() []string
	GetOnFailureStrategy(name string) map[string]interface{}
	GetDefaultOnFailureStrategy() map[string]interface{}
	GetDefaultHelmTimeout() time.Duration
	GetDefaultHelmInterval() time.Duration
	GetSpecPatch() *apiextensionsv1.JSON
	GetDefaultPackageInterval() time.Duration
	// Version numbers the configuration, each one that AddConfigs publishes
	// getting the next number.
	Version() uint64
}

// ErrConfigList identifies a Config list error returned by ConfigStore.SyncFrom
// as distinct from a Config validation or normalization error.
var ErrConfigList = errors.New("list Configs")

// ConfigStore holds the configuration that the Configs set. Its methods of
// Configuration read, at each call, the configuration published last.
type ConfigStore interface {
	Configuration
	Init(ctx context.Context, kubeClient client.Client, myPodNamespace string) error
	AddConfigs(configs *v1alpha1.ConfigList, defaultNamespace string) error
	// SyncFrom lists all Config objects in namespace from reader and publishes them
	// atomically under the publication lock, returning whether the published version changed.
	SyncFrom(ctx context.Context, reader client.Reader, namespace string) (bool, error)
	// Current returns the configuration published last, which the later
	// publications leave as it is.
	Current() Configuration
}

// configuration holds what the Configs set. Once published, it is never
// modified: the readers return copies of its slices, maps and pointers.
type configuration struct {
	version                  uint64
	clusterRoles             map[string]bool
	trustedRoleNamespaces    map[string]bool
	trustedRoleNamespaceList []string
	allowedPackageSources    []string
	rawAllowedPackageSources []string
	packageRedirects         []*v1alpha1.PackageRedirectSpec
	imageRedirects           []*v1alpha1.ImageRedirectSpec
	defaultContexts          []v1alpha1.NamespacedName
	defaultNamespaceContexts []string
	defaultOnFailureStrategy string
	onFailureStrategyByName  map[string]map[string]interface{}
	defaultHelmTimeout       time.Duration
	defaultHelmInterval      time.Duration
	defaultPackageInterval   time.Duration
	specPatch                *apiextensionsv1.JSON
}

type configStore struct {
	addMutex sync.Mutex
	current  atomic.Pointer[configuration]
}

var _ ConfigStore = &configStore{}
var _ Configuration = &configuration{}

func New() ConfigStore {
	store := &configStore{}
	store.current.Store(&configuration{})
	return store
}

func (c *configStore) Current() Configuration {
	return c.current.Load()
}

// Snapshot returns an immutable Configuration snapshot when cfg implements
// Current() Configuration (such as ConfigStore), or cfg itself when it is
// already an immutable snapshot (or nil).
func Snapshot(cfg Configuration) Configuration {
	if cfg == nil {
		return nil
	}
	if store, ok := cfg.(interface{ Current() Configuration }); ok {
		return store.Current()
	}
	return cfg
}

func (c *configStore) IsClusterRole(role string) bool {
	return c.current.Load().IsClusterRole(role)
}

func (c *configStore) IsTrustedRoleNamespace(namespace string) bool {
	return c.current.Load().IsTrustedRoleNamespace(namespace)
}

func (c *configStore) GetTrustedRoleNamespaces() []string {
	return c.current.Load().GetTrustedRoleNamespaces()
}

func (c *configStore) IsPackageSourceAllowed(repository string) bool {
	return c.current.Load().IsPackageSourceAllowed(repository)
}

func (c *configStore) IsPackageSourceAllowedForTransport(repository string, insecure bool) bool {
	return c.current.Load().IsPackageSourceAllowedForTransport(repository, insecure)
}

func (c *configStore) GetPackageRedirect(oldUrl string) (packageRedirectSpec *v1alpha1.PackageRedirectSpec, newUrl string) {
	return c.current.Load().GetPackageRedirect(oldUrl)
}

func (c *configStore) GetPackageRedirectForTransport(oldUrl string, insecure bool) (packageRedirectSpec *v1alpha1.PackageRedirectSpec, newUrl string) {
	return c.current.Load().GetPackageRedirectForTransport(oldUrl, insecure)
}

func (c *configStore) GetImageRedirects() []*v1alpha1.ImageRedirectSpec {
	return c.current.Load().GetImageRedirects()
}

func (c *configStore) GetDefaultContexts() []v1alpha1.NamespacedName {
	return c.current.Load().GetDefaultContexts()
}

func (c *configStore) GetDefaultNamespaceContexts() []string {
	return c.current.Load().GetDefaultNamespaceContexts()
}

func (c *configStore) ObjectMap() map[string]interface{} {
	return c.current.Load().ObjectMap()
}

func (c *configStore) GetOnFailureStrategy(name string) map[string]interface{} {
	return c.current.Load().GetOnFailureStrategy(name)
}

func (c *configStore) GetDefaultOnFailureStrategy() map[string]interface{} {
	return c.current.Load().GetDefaultOnFailureStrategy()
}

func (c *configStore) GetDefaultHelmTimeout() time.Duration {
	return c.current.Load().GetDefaultHelmTimeout()
}

func (c *configStore) GetDefaultHelmInterval() time.Duration {
	return c.current.Load().GetDefaultHelmInterval()
}

func (c *configStore) GetDefaultPackageInterval() time.Duration {
	return c.current.Load().GetDefaultPackageInterval()
}

func (c *configStore) GetSpecPatch() *apiextensionsv1.JSON {
	return c.current.Load().GetSpecPatch()
}

func (c *configStore) Version() uint64 {
	return c.current.Load().Version()
}

func (cfg *configuration) IsClusterRole(role string) bool {
	return cfg.clusterRoles[role]
}

func (cfg *configuration) IsTrustedRoleNamespace(namespace string) bool {
	return cfg.trustedRoleNamespaces[namespace]
}

func (cfg *configuration) GetTrustedRoleNamespaces() []string {
	return slices.Clone(cfg.trustedRoleNamespaceList)
}

func (cfg *configuration) IsPackageSourceAllowed(repository string) bool {
	return cfg.IsPackageSourceAllowedForTransport(repository, false)
}

func (cfg *configuration) IsPackageSourceAllowedForTransport(repository string, insecure bool) bool {
	return v1alpha1.MatchAllowedPackageSourceForTransport(repository, insecure, cfg.rawAllowedPackageSources)
}

// GetPackageRedirect returns the matching redirect specification and rewritten
// OCI reference without scheme for HTTPS inputs.
func (cfg *configuration) GetPackageRedirect(oldUrl string) (packageRedirectSpec *v1alpha1.PackageRedirectSpec, newUrl string) {
	return cfg.GetPackageRedirectForTransport(oldUrl, false)
}

// GetPackageRedirectForTransport returns the matching redirect specification and
// rewritten OCI reference without scheme, canonicalizing registry host ports for
// the input transport (insecure=true uses default port :80, insecure=false uses :443).
// When a redirect preserves the original URL (NewPrefix == "") across a transport
// change (redirect.Insecure != insecure), the target transport must also match so
// an explicit :443 or :80 port is never silently folded into the opposite protocol.
func (cfg *configuration) GetPackageRedirectForTransport(oldUrl string, insecure bool) (packageRedirectSpec *v1alpha1.PackageRedirectSpec, newUrl string) {
	prepared := v1alpha1.PrepareOCIRedirectTarget(oldUrl, insecure)
	var (
		strippedOld       string
		targetPrepared    v1alpha1.PreparedOCIRedirectTarget
		targetPreparedSet bool
		exactPrepared     v1alpha1.PreparedOCIRedirectTarget
		exactPreparedSet  bool
	)
	ensureTargetPrepared := func(targetInsecure bool) {
		if !targetPreparedSet {
			strippedOld = v1alpha1.StripDefaultOCIPortForTransport(oldUrl, insecure)
			targetPrepared = v1alpha1.PrepareOCIRedirectTarget(strippedOld, targetInsecure)
			targetPreparedSet = true
		}
	}
	ensureExactPrepared := func(targetInsecure bool) {
		if !exactPreparedSet {
			exactPrepared = v1alpha1.PrepareOCIRedirectTargetExactPort(oldUrl, targetInsecure)
			exactPreparedSet = true
		}
	}
	for _, redirect := range cfg.packageRedirects {
		if redirect.NewPrefix == "" {
			if redirect.Insecure == insecure {
				if matched, _ := prepared.MatchPrefix(redirect.OldPrefix); !matched {
					continue
				}
				return redirect.DeepCopy(), v1alpha1.LowercaseOCIHost(oldUrl)
			}
			if v1alpha1.OCIPrefixRequiresExactCrossTransportPort(redirect.OldPrefix, redirect.Insecure) {
				ensureExactPrepared(redirect.Insecure)
				if matched, _ := exactPrepared.MatchPrefix(redirect.OldPrefix); !matched {
					continue
				}
				return redirect.DeepCopy(), v1alpha1.LowercaseOCIHost(oldUrl)
			}
			ensureTargetPrepared(redirect.Insecure)
			if matched, _ := targetPrepared.MatchPrefix(redirect.OldPrefix); !matched {
				continue
			}
			return redirect.DeepCopy(), strippedOld
		}
		matched, suffix := prepared.MatchPrefix(redirect.OldPrefix)
		if !matched && redirect.Insecure != insecure {
			if v1alpha1.OCIPrefixRequiresExactCrossTransportPort(redirect.OldPrefix, redirect.Insecure) {
				ensureExactPrepared(redirect.Insecure)
				matched, suffix = exactPrepared.MatchPrefix(redirect.OldPrefix)
			} else {
				ensureTargetPrepared(redirect.Insecure)
				matched, suffix = targetPrepared.MatchPrefix(redirect.OldPrefix)
			}
		}
		if !matched {
			continue
		}
		rewritten, err := v1alpha1.ApplyOCIRedirectPrefix(redirect.OldPrefix, redirect.NewPrefix, suffix)
		if err != nil {
			return redirect.DeepCopy(), ""
		}
		return redirect.DeepCopy(), rewritten
	}
	return nil, oldUrl
}

// GetImageRedirects returns a copy of the image redirects of all Configs, in
// Config name order.
func (cfg *configuration) GetImageRedirects() []*v1alpha1.ImageRedirectSpec {
	redirects := make([]*v1alpha1.ImageRedirectSpec, len(cfg.imageRedirects))
	for i, redirect := range cfg.imageRedirects {
		redirects[i] = redirect.DeepCopy()
	}
	return redirects
}

func (cfg *configuration) GetDefaultContexts() []v1alpha1.NamespacedName {
	return slices.Clone(cfg.defaultContexts)
}

func (cfg *configuration) GetDefaultNamespaceContexts() []string {
	return slices.Clone(cfg.defaultNamespaceContexts)
}

// AddConfigs replaces the configuration with the one that the Configs of
// configList set, applied in name order. On error, the previous configuration
// stays. When the normalized configuration equals the currently published one,
// the version is not incremented so callers avoid spurious cache invalidations.
func (c *configStore) AddConfigs(configList *v1alpha1.ConfigList, defaultNamespace string) error {
	c.addMutex.Lock()
	defer c.addMutex.Unlock()
	_, err := c.addConfigsLocked(configList, defaultNamespace)
	return err
}

func (c *configStore) addConfigsLocked(configList *v1alpha1.ConfigList, defaultNamespace string) (bool, error) {
	cfg, err := newConfiguration(configList, defaultNamespace)
	if err != nil {
		return false, err
	}
	prev := c.current.Load()
	if prev.version > 0 && configurationsEqual(prev, cfg) {
		return false, nil
	}
	cfg.version = prev.version + 1
	c.current.Store(cfg)
	return true, nil
}

// SyncFrom lists all Config objects in namespace from reader and publishes them
// under addMutex so concurrent callers cannot overwrite a newer Config snapshot
// with an older List result. It reports whether the published version advanced.
func (c *configStore) SyncFrom(ctx context.Context, reader client.Reader, namespace string) (bool, error) {
	c.addMutex.Lock()
	defer c.addMutex.Unlock()
	configs := &v1alpha1.ConfigList{}
	if err := reader.List(ctx, configs, client.InNamespace(namespace)); err != nil {
		return false, fmt.Errorf("%w: %w", ErrConfigList, err)
	}
	return c.addConfigsLocked(configs, namespace)
}

func configurationsEqual(a, b *configuration) bool {
	if a.defaultOnFailureStrategy != b.defaultOnFailureStrategy ||
		a.defaultHelmTimeout != b.defaultHelmTimeout ||
		a.defaultHelmInterval != b.defaultHelmInterval ||
		a.defaultPackageInterval != b.defaultPackageInterval {
		return false
	}
	if !reflect.DeepEqual(a.clusterRoles, b.clusterRoles) ||
		!reflect.DeepEqual(a.trustedRoleNamespaces, b.trustedRoleNamespaces) ||
		!reflect.DeepEqual(a.allowedPackageSources, b.allowedPackageSources) ||
		!slices.Equal(a.rawAllowedPackageSources, b.rawAllowedPackageSources) ||
		!reflect.DeepEqual(a.packageRedirects, b.packageRedirects) ||
		!reflect.DeepEqual(a.imageRedirects, b.imageRedirects) ||
		!reflect.DeepEqual(a.defaultContexts, b.defaultContexts) ||
		!reflect.DeepEqual(a.defaultNamespaceContexts, b.defaultNamespaceContexts) ||
		!reflect.DeepEqual(a.onFailureStrategyByName, b.onFailureStrategyByName) {
		return false
	}
	if (a.specPatch == nil) != (b.specPatch == nil) {
		return false
	}
	if a.specPatch != nil && string(a.specPatch.Raw) != string(b.specPatch.Raw) {
		return false
	}
	return true
}

func newConfiguration(configList *v1alpha1.ConfigList, defaultNamespace string) (*configuration, error) {
	configs := configList.DeepCopy()
	sort.Slice(configs.Items, func(i, j int) bool {
		return configs.Items[i].Name < configs.Items[j].Name
	})
	cfg := &configuration{
		clusterRoles:             make(map[string]bool),
		trustedRoleNamespaces:    make(map[string]bool),
		allowedPackageSources:    make([]string, 0),
		rawAllowedPackageSources: make([]string, 0),
		packageRedirects:         make([]*v1alpha1.PackageRedirectSpec, 0, 10),
		imageRedirects:           make([]*v1alpha1.ImageRedirectSpec, 0, 10),
		defaultContexts:          make([]v1alpha1.NamespacedName, 0, 10),
		defaultNamespaceContexts: make([]string, 0, 10),
		onFailureStrategyByName:  make(map[string]map[string]interface{}),
		defaultHelmTimeout:       time.Minute * 2,
		defaultHelmInterval:      time.Minute * 30,
		defaultPackageInterval:   time.Minute * 30,
	}
	for _, config := range configs.Items {
		if err := config.Spec.ValidateDurations(); err != nil {
			return nil, fmt.Errorf("config '%s': %w", config.Name, err)
		}
		for _, role := range config.Spec.ClusterRoles {
			cfg.clusterRoles[role] = true
		}
		if err := v1alpha1.ValidateAllowedNamespaces(config.Spec.TrustedRoleNamespaces); err != nil {
			return nil, fmt.Errorf("config '%s': trustedRoleNamespaces: %w", config.Name, err)
		}
		for _, ns := range config.Spec.TrustedRoleNamespaces {
			cfg.trustedRoleNamespaces[ns] = true
		}
		if err := v1alpha1.ValidateAllowedPackageSources(config.Spec.AllowedPackageSources); err != nil {
			return nil, fmt.Errorf("config '%s': %w", config.Name, err)
		}
		for _, src := range config.Spec.AllowedPackageSources {
			norm, err := v1alpha1.NormalizePackageSource(src)
			if err != nil {
				return nil, fmt.Errorf("config '%s': %w", config.Name, err)
			}
			cfg.allowedPackageSources = append(cfg.allowedPackageSources, norm)
			cfg.rawAllowedPackageSources = append(cfg.rawAllowedPackageSources, src)
		}
		for idx, redirect := range config.Spec.PackageRedirects {
			if redirect == nil {
				return nil, fmt.Errorf("config '%s': packageRedirects[%d] cannot be null", config.Name, idx)
			}
			cfg.packageRedirects = append(cfg.packageRedirects, redirect)
		}
		for idx, redirect := range config.Spec.ImageRedirects {
			if redirect == nil {
				return nil, fmt.Errorf("config '%s': imageRedirects[%d] cannot be null", config.Name, idx)
			}
			cfg.imageRedirects = append(cfg.imageRedirects, redirect)
		}
		cfg.defaultContexts = append(cfg.defaultContexts, config.Spec.DefaultContexts...)
		cfg.defaultNamespaceContexts = append(cfg.defaultNamespaceContexts, config.Spec.DefaultNamespaceContexts...)
		if config.Spec.OnFailureStrategies != nil {
			for idx, strategy := range config.Spec.OnFailureStrategies {
				if strategy == nil {
					return nil, fmt.Errorf("config '%s': onFailureStrategies[%d] cannot be null", config.Name, idx)
				}
				if strategy.Strategy != nil {
					v := make(map[string]interface{})
					err := yaml.Unmarshal(strategy.Strategy.Raw, &v)
					if err != nil {
						return nil, fmt.Errorf("OnFailureStrategy '%s' failed to unmarshal value: %v", strategy.Name, err)
					}
					cfg.onFailureStrategyByName[strategy.Name] = v
				}
			}
		}
		if config.Spec.DefaultOnFailureStrategy != "" {
			if cfg.defaultOnFailureStrategy != "" && cfg.defaultOnFailureStrategy != config.Spec.DefaultOnFailureStrategy {
				return nil, fmt.Errorf("DefaultOnFailureStrategy is defined multiple times (%s and %s", cfg.defaultOnFailureStrategy, config.Spec.DefaultOnFailureStrategy)
			}
			cfg.defaultOnFailureStrategy = config.Spec.DefaultOnFailureStrategy
		}
		if config.Spec.DefaultHelmTimeout != nil {
			cfg.defaultHelmTimeout = config.Spec.DefaultHelmTimeout.Duration
		}
		if config.Spec.DefaultHelmInterval != nil {
			cfg.defaultHelmInterval = config.Spec.DefaultHelmInterval.Duration
		}
		if config.Spec.DefaultPackageInterval != nil {
			cfg.defaultPackageInterval = config.Spec.DefaultPackageInterval.Duration
		}
		if config.Spec.SpecPatch != nil {
			cfg.specPatch = config.Spec.SpecPatch
		}
	}
	for idx := range cfg.defaultContexts {
		if cfg.defaultContexts[idx].Namespace == "" {
			cfg.defaultContexts[idx].Namespace = defaultNamespace
		}
	}
	if len(cfg.trustedRoleNamespaces) > 0 {
		cfg.trustedRoleNamespaceList = make([]string, 0, len(cfg.trustedRoleNamespaces))
		for ns := range cfg.trustedRoleNamespaces {
			cfg.trustedRoleNamespaceList = append(cfg.trustedRoleNamespaceList, ns)
		}
		slices.Sort(cfg.trustedRoleNamespaceList)
	}
	if cfg.defaultOnFailureStrategy != "" && cfg.onFailureStrategyByName[cfg.defaultOnFailureStrategy] == nil {
		return nil, fmt.Errorf("OnFailureStrategy '%s' is not defined while defined as defaut", cfg.defaultOnFailureStrategy)
	}
	return cfg, nil
}

func (cfg *configuration) ObjectMap() map[string]interface{} {
	m := map[string]interface{}{
		"packageRedirects":         deepCopies(cfg.packageRedirects),
		"imageRedirects":           deepCopies(cfg.imageRedirects),
		"defaultContexts":          slices.Clone(cfg.defaultContexts),
		"defaultNamespaceContexts": slices.Clone(cfg.defaultNamespaceContexts),
		"defaultOnFailureStrategy": cfg.defaultOnFailureStrategy,
		"defaultHelmTimeout":       cfg.defaultHelmTimeout.String(),
		"defaultHelmInterval":      cfg.defaultHelmInterval.String(),
		"defaultPackageInterval":   cfg.defaultPackageInterval.String(),
		"specPatch":                cfg.specPatch.DeepCopy(),
	}
	// ---------------------------------------------------------
	onFailureStrategies := make([]map[string]interface{}, 0, len(cfg.onFailureStrategyByName))
	for name, strategy := range cfg.onFailureStrategyByName {
		item := make(map[string]interface{})
		item["name"] = name
		item["strategy"] = misc.DeepCopyMap(strategy)
		onFailureStrategies = append(onFailureStrategies, item)
	}
	m["onFailureStrategies"] = onFailureStrategies
	// ---------------------------------------------------------
	clusterRoles := make([]string, 0, len(cfg.clusterRoles))
	for role := range cfg.clusterRoles {
		clusterRoles = append(clusterRoles, role)
	}
	m["clusterRoles"] = clusterRoles
	trustedRoleNamespaces := make([]string, 0, len(cfg.trustedRoleNamespaces))
	for ns := range cfg.trustedRoleNamespaces {
		trustedRoleNamespaces = append(trustedRoleNamespaces, ns)
	}
	slices.Sort(trustedRoleNamespaces)
	m["trustedRoleNamespaces"] = trustedRoleNamespaces
	m["allowedPackageSources"] = slices.Clone(cfg.allowedPackageSources)
	return m
}

// deepCopies returns a deep copy of each item, and nil for nil.
func deepCopies[T interface{ DeepCopy() T }](items []T) []T {
	if items == nil {
		return nil
	}
	copies := make([]T, len(items))
	for i, item := range items {
		copies[i] = item.DeepCopy()
	}
	return copies
}

func (c *configStore) Init(ctx context.Context, kubeClient client.Client, myPodNamespace string) error {
	_, err := c.SyncFrom(ctx, kubeClient, myPodNamespace)
	return err
}

func (cfg *configuration) GetOnFailureStrategy(name string) map[string]interface{} {
	// We need to DeepCopy the result, as this result may be modified by the caller. See release_helmrelease.deleteFailureConf()
	return misc.DeepCopyMap(cfg.onFailureStrategyByName[name])
}

func (cfg *configuration) GetDefaultOnFailureStrategy() map[string]interface{} {
	if cfg.defaultOnFailureStrategy == "" {
		return nil
	}
	return misc.DeepCopyMap(cfg.onFailureStrategyByName[cfg.defaultOnFailureStrategy])
}

func (cfg *configuration) GetDefaultHelmTimeout() time.Duration {
	return cfg.defaultHelmTimeout
}

func (cfg *configuration) GetDefaultHelmInterval() time.Duration {
	return cfg.defaultHelmInterval
}

func (cfg *configuration) GetDefaultPackageInterval() time.Duration {
	return cfg.defaultPackageInterval
}

func (cfg *configuration) GetSpecPatch() *apiextensionsv1.JSON {
	return cfg.specPatch.DeepCopy()
}

func (cfg *configuration) Version() uint64 {
	return cfg.version
}
