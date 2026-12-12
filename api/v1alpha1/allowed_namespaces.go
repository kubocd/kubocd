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

package v1alpha1

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// MaxAllowedNamespaces bounds the number of entries in an AllowedNamespaces list.
	MaxAllowedNamespaces = 256
	// MaxOutputAllowedNamespaces bounds the number of outputs configured in Release.spec.outputAllowedNamespaces.
	MaxOutputAllowedNamespaces = 64
)

// ErrInvalidConnectionRef reports a malformed connection reference without quoting its value.
var ErrInvalidConnectionRef = errors.New("invalid connection reference: expected '<name>' or '<namespace>/<name>'")

// AllowedNamespaces lists the namespaces allowed to consume a resource across namespaces.
// When omitted or empty, only consumers in the resource's own namespace may access it.
// +kubebuilder:validation:MaxItems=256
// +kubebuilder:validation:items:MinLength=1
// +kubebuilder:validation:items:MaxLength=63
// +kubebuilder:validation:items:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
// +listType=set
type AllowedNamespaces []string

// ValidateAllowedNamespaces checks that namespaces is within bounds and that every entry is a valid DNS-1123 label.
// Error messages never quote entry values.
func ValidateAllowedNamespaces(namespaces []string) error {
	if len(namespaces) > MaxAllowedNamespaces {
		return fmt.Errorf("allowedNamespaces exceeds the maximum of %d entries", MaxAllowedNamespaces)
	}
	for i, ns := range namespaces {
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return fmt.Errorf("allowedNamespaces[%d] is not a valid namespace name", i)
		}
	}
	return nil
}

// NormalizeAllowedNamespaces validates namespaces and returns a sorted, deduplicated copy.
// It returns nil for an empty slice.
func NormalizeAllowedNamespaces(namespaces []string) (AllowedNamespaces, error) {
	if err := ValidateAllowedNamespaces(namespaces); err != nil {
		return nil, err
	}
	if len(namespaces) == 0 {
		return nil, nil
	}
	out := slices.Clone(namespaces)
	slices.Sort(out)
	out = slices.Compact(out)
	return AllowedNamespaces(out), nil
}

// AllowsNamespace reports whether consumerNamespace may access a resource owned by ownerNamespace.
// Same-namespace access is always permitted. Cross-namespace access fails closed when any entry is invalid.
func (a AllowedNamespaces) AllowsNamespace(ownerNamespace, consumerNamespace string) bool {
	if ownerNamespace == "" || consumerNamespace == "" {
		return false
	}
	if ownerNamespace == consumerNamespace {
		return true
	}
	if len(a) == 0 {
		return false
	}
	if err := ValidateAllowedNamespaces(a); err != nil {
		return false
	}
	return slices.Contains(a, consumerNamespace)
}

// ParseConnectionRef parses a connection reference in '<name>' or '<namespace>/<name>' form.
// Unqualified references default to defaultNamespace. Error messages never quote raw.
func ParseConnectionRef(raw, defaultNamespace string) (string, string, error) {
	if raw == "" {
		return "", "", ErrInvalidConnectionRef
	}
	if strings.Contains(raw, "/") {
		ns, name, _ := strings.Cut(raw, "/")
		if strings.Contains(name, "/") {
			return "", "", ErrInvalidConnectionRef
		}
		if len(validation.IsDNS1123Label(ns)) > 0 {
			return "", "", ErrInvalidConnectionRef
		}
		if len(validation.IsDNS1123Subdomain(name)) > 0 {
			return "", "", ErrInvalidConnectionRef
		}
		return ns, name, nil
	}
	if len(validation.IsDNS1123Label(defaultNamespace)) > 0 {
		return "", "", ErrInvalidConnectionRef
	}
	if len(validation.IsDNS1123Subdomain(raw)) > 0 {
		return "", "", ErrInvalidConnectionRef
	}
	return defaultNamespace, raw, nil
}
