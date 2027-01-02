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

package controller

import (
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"kubocd/internal/misc"
	"reflect"
	"strings"

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// waitOciRepository is the message of a Release that waits for its OCIRepository.
const waitOciRepository = "Wait OCI repository"

// releaseInsecureSourceError identifies a Release source rejected by transport policy.
type releaseInsecureSourceError struct{}

// Error returns the fixed API-field diagnostic without package data.
func (*releaseInsecureSourceError) Error() string {
	return "Release.spec.package.insecure is not allowed without a matching packageRedirect"
}

// errReleaseInsecureSource is the sentinel for Release-controlled HTTP transport without a redirect.
var errReleaseInsecureSource = &releaseInsecureSourceError{}

// releaseImplicitInsecureSourceError identifies an unredirected Release OCI registry
// authority for which Flux enables implicit plain-HTTP fallback even when insecure is false.
type releaseImplicitInsecureSourceError struct{}

// Error returns the fixed policy diagnostic without leaking repository data.
func (*releaseImplicitInsecureSourceError) Error() string {
	return "OCI package registry uses implicit plain-HTTP fallback in Flux and is not allowed without a matching packageRedirect or --allowReleaseInsecureSource"
}

// errReleaseImplicitInsecureSource is the sentinel for unredirected implicit-HTTP registry hosts.
var errReleaseImplicitInsecureSource = &releaseImplicitInsecureSourceError{}

// packageSourceNotAllowedError identifies an OCI package source rejected by allowedPackageSources.
type packageSourceNotAllowedError struct{}

// Error returns the fixed policy diagnostic without leaking repository data.
func (*packageSourceNotAllowedError) Error() string {
	return "OCI package repository is not allowed by platform allowedPackageSources policy"
}

// errPackageSourceNotAllowed is the sentinel for disallowed package repositories under --restrictPackageSources.
var errPackageSourceNotAllowed = &packageSourceNotAllowedError{}

// releaseProviderNotAllowedError identifies a cloud OCI provider rejected under uniform execution identity.
type releaseProviderNotAllowedError struct{}

// Error returns the fixed policy diagnostic without leaking repository data.
func (*releaseProviderNotAllowedError) Error() string {
	return "Release.spec.package.provider must be empty or 'generic' without a matching packageRedirect when executionIdentity is set"
}

// errReleaseProviderNotAllowed is the sentinel for unredirected non-generic OCI providers when executionIdentity is set.
var errReleaseProviderNotAllowed = &releaseProviderNotAllowedError{}

// releaseCustomTransportNotAllowedError identifies Release-defined TLS or proxy transport overrides
// rejected under --restrictPackageSources without a matching packageRedirect.
type releaseCustomTransportNotAllowedError struct{}

// Error returns the fixed policy diagnostic without leaking repository or secret data.
func (*releaseCustomTransportNotAllowedError) Error() string {
	return "release-defined certSecretRef and proxySecretRef are not permitted when --restrictPackageSources is enabled without a matching packageRedirect"
}

// errReleaseCustomTransportNotAllowed is the sentinel for unredirected certSecretRef or proxySecretRef under --restrictPackageSources.
var errReleaseCustomTransportNotAllowed = &releaseCustomTransportNotAllowedError{}

// invalidPackageSourceError wraps malformed package repository or tag values so reconciliation
// fails closed without infinite retry loops.
type invalidPackageSourceError struct {
	err error
}

func (e *invalidPackageSourceError) Error() string { return e.err.Error() }
func (e *invalidPackageSourceError) Unwrap() error { return e.err }

func newInvalidPackageSourceError(format string, err error) error {
	return &invalidPackageSourceError{err: fmt.Errorf(format, err)}
}

func ociRepositoryPolicyError(err error) ReconcileError {
	var invalidSrc *invalidPackageSourceError
	switch {
	case errors.As(err, &invalidSrc):
		return NewReconcileError(invalidSrc, true, "InvalidPackageSource")
	case errors.Is(err, errReleaseInsecureSource):
		return NewReconcileError(errReleaseInsecureSource, true, "ReleaseInsecureSource")
	case errors.Is(err, errReleaseImplicitInsecureSource):
		return NewReconcileError(errReleaseImplicitInsecureSource, true, "ReleaseInsecureSource")
	case errors.Is(err, errReleaseProviderNotAllowed):
		return NewReconcileError(errReleaseProviderNotAllowed, true, "ReleaseProviderNotAllowed")
	case errors.Is(err, errReleaseCustomTransportNotAllowed):
		return NewReconcileError(errReleaseCustomTransportNotAllowed, true, "ReleaseCustomTransportNotAllowed")
	case errors.Is(err, errPackageSourceNotAllowed):
		return NewReconcileError(errPackageSourceNotAllowed, true, "PackageSourceNotAllowed")
	default:
		return nil
	}
}

// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=ocirepositories,verbs=get;list;watch;create;patch;delete

// handleOciRepository returns the OCIRepository of the Release once ready, or
// otherwise the message of the wait.
func (r *ReleaseReconciler) handleOciRepository(op *releaseOperation) (*sourcev1.OCIRepository, string, ReconcileError) {
	// Fetch associated OCIRepository
	ociRepository := &sourcev1.OCIRepository{}
	err := r.Get(op.ctx, types.NamespacedName{Name: op.ociRepositoryName, Namespace: op.release.Namespace}, ociRepository)
	if err != nil {
		//logger.V(1).Info("Unable to fetch OCI Repository", "error", err.Error())
		if !apierrors.IsNotFound(err) {
			return nil, "", NewReconcileError(fmt.Errorf("could not get OCIRepository '%s': %s", op.ociRepositoryName, apiError(err)), false, "OCIRepositoryAccess")
		}
		// Must create it
		op.logger.V(0).Info("Will create associated OCIRepository", "name", op.ociRepositoryName, "namespace", op.release.Namespace)
		err := r.createOciRepository(op, global.PackageContentMediaType, sourcev1.OCILayerExtract)
		if err != nil {
			if policyErr := ociRepositoryPolicyError(err); policyErr != nil {
				return nil, "", policyErr
			}
			return nil, "", NewReconcileError(err, false, "OCIRepositoryCreateFailed")
		}
		r.Event(op.release, "Normal", "OCIRepositoryCreated", fmt.Sprintf("Created OCIRepository %q", op.ociRepositoryName))
		// Caller will Requeue, waiting for OCI
		return nil, waitOciRepository, nil
	} else {
		if !metav1.IsControlledBy(ociRepository, op.release) {
			return nil, "", NewReconcileError(fmt.Errorf("OCIRepository '%s' exists and is not controlled by this Release", op.ociRepositoryName),
				false, "OCIRepositoryOwner")
		}
		if !ociRepository.DeletionTimestamp.IsZero() {
			// Its deletion, once Flux removes its finalizer, reconciles the Release again
			return nil, waitOciRepository, nil
		}
		changed, err := r.patchOciRepository(op, ociRepository, global.PackageContentMediaType, sourcev1.OCILayerExtract)
		if err != nil {
			if policyErr := ociRepositoryPolicyError(err); policyErr != nil {
				return nil, "", policyErr
			}
			return nil, "", NewReconcileError(err, false, "OCIRepositoryPatchFailed")
		}
		if changed {
			op.logger.V(0).Info("OCI repository updated", "name", op.ociRepositoryName, "namespace", op.release.Namespace)
		} else {
			op.logger.V(1).Info("OCI repository unchanged", "name", op.ociRepositoryName, "namespace", op.release.Namespace)
		}
	}
	statusByType := buildConditionStatusByType(ociRepository.Status.Conditions, "OCIRepository", op.ociRepositoryName, op.logger)
	if staleReady(ociRepository.Status.Conditions, ociRepository.Status.ObservedGeneration, ociRepository.Generation) {
		delete(statusByType, "Ready")
	}

	if statusByType["Ready"] != metav1.ConditionTrue {
		readyCondition, ok := statusByType["Ready"]
		if !ok || readyCondition == metav1.ConditionUnknown {
			//  Caller will requeue, waiting for OCI
			return nil, waitOciRepository, nil
		}
		if readyCondition == metav1.ConditionFalse {
			// Flux retries on its own, and its change of status reconciles the Release
			return nil, notReadySource("OCIRepository", op.ociRepositoryName, ociRepository.Status.Conditions), nil
		}
		// Something wrong with OCI repo
		return nil, "", NewReconcileError(fmt.Errorf("invalid status '%s' for Ready condition on OCIRepository '%s'", statusByType["Ready"], op.ociRepositoryName), true, "OCIRepositoryNotReady")
	}
	if ociRepository.Status.Artifact == nil {
		//return nil, NewReconcileError(fmt.Errorf("null status.artifact on OCIRepository '%s'", name), false, "OCIRepositoryNotReady")
		//  Caller will requeue, waiting for OCI
		return nil, waitOciRepository, nil
	}
	return ociRepository, "", nil
}

// maxConditionReasonLen bounds condition reason strings copied into Release status and events.
const maxConditionReasonLen = 64

// sanitizeConditionReason returns reason when it is a short ASCII identifier
// suitable for Kubernetes status conditions and events, and empty otherwise.
func sanitizeConditionReason(reason string) string {
	if len(reason) == 0 || len(reason) > maxConditionReasonLen {
		return ""
	}
	for i := 0; i < len(reason); i++ {
		c := reason[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit && c != '_' && c != '-' && c != '.' {
			return ""
		}
	}
	return reason
}

// notReadySource is the message of a Release whose Flux source, of the kind
// and the name given, is not ready, with its sanitized Ready condition reason.
func notReadySource(kind string, name string, conditions []metav1.Condition) string {
	message := fmt.Sprintf("%s '%s' is not ready", kind, name)
	if ready := apimeta.FindStatusCondition(conditions, "Ready"); ready != nil {
		if reason := sanitizeConditionReason(ready.Reason); reason != "" {
			message += ": " + reason
		}
	}
	return message
}

// OCIRepositoryOptions controls how package sources populate OCIRepository specifications.
// Its zero value preserves Release verification through redirects and refuses direct insecure Release sources.
type OCIRepositoryOptions struct {
	// AllowRedirectVerifyDrop lets a matching redirect without verify remove Release verification.
	AllowRedirectVerifyDrop bool
	// AllowReleaseInsecureSource permits Release-controlled HTTP transport without a matching redirect.
	AllowReleaseInsecureSource bool
	// RestrictPackageSources enforces Config.spec.allowedPackageSources on the final OCI repository URL.
	RestrictPackageSources bool
	// ExecutionIdentity restricts unredirected package sources to empty or generic OCI provider when non-empty.
	ExecutionIdentity string
}

// PopulateOciRepository fills the source specification using a matching redirect or the Release package.
func PopulateOciRepository(
	ociRepository *sourcev1.OCIRepository,
	release *kv1alpha1.Release,
	mediaType, ociOperation string,
	configStore configstore.Configuration,
	options OCIRepositoryOptions,
) error {
	if err := ValidateExecutionIdentity(options.ExecutionIdentity); err != nil {
		return err
	}
	cfg := configstore.Snapshot(configStore)
	normRepo, packageRedirectSpec, newUrl, err := resolvePackageRedirect(release, cfg)
	if err != nil {
		return err
	}
	candidate := ociRepository.Spec
	if packageRedirectSpec != nil {
		normRedirectRepo, tag, digest, err := parseRedirectTarget(newUrl)
		if err != nil {
			return err
		}
		if isUnanchoredPassThroughRedirect(packageRedirectSpec) &&
			!packageRedirectSpec.Insecure &&
			!options.AllowReleaseInsecureSource &&
			kv1alpha1.HasImplicitPlainHTTPInFlux(normRedirectRepo) {
			return errReleaseImplicitInsecureSource
		}
		candidate.URL = fmt.Sprintf("oci://%s", normRedirectRepo)
		candidate.Reference = &sourcev1.OCIRepositoryRef{
			Tag:    tag,
			Digest: digest,
		}
		candidate.Provider = packageRedirectSpec.Provider
		candidate.SecretRef = packageRedirectSpec.SecretRef
		candidate.Verify = packageRedirectSpec.Verify
		if candidate.Verify == nil && !options.AllowRedirectVerifyDrop {
			candidate.Verify = release.Spec.Package.Verify
		}
		candidate.ServiceAccountName = packageRedirectSpec.ServiceAccountName
		candidate.CertSecretRef = packageRedirectSpec.CertSecretRef
		candidate.ProxySecretRef = packageRedirectSpec.ProxySecretRef
		if packageRedirectSpec.Interval.Duration <= 0 {
			candidate.Interval = clampMinInterval(release.Spec.Package.Interval.MetaV1())
		} else {
			candidate.Interval = clampMinInterval(packageRedirectSpec.Interval.MetaV1())
		}
		candidate.Timeout = packageRedirectSpec.Timeout.MetaV1Ptr()
		candidate.Ignore = packageRedirectSpec.Ignore
		candidate.Insecure = packageRedirectSpec.Insecure
		candidate.Suspend = packageRedirectSpec.Suspend
	} else {
		if release.Spec.Package.Insecure && !options.AllowReleaseInsecureSource {
			return errReleaseInsecureSource
		}
		if kv1alpha1.HasImplicitPlainHTTPInFlux(normRepo) && !options.AllowReleaseInsecureSource {
			return errReleaseImplicitInsecureSource
		}
		if options.ExecutionIdentity != "" && release.Spec.Package.Provider != "" && release.Spec.Package.Provider != sourcev1.GenericOCIProvider {
			return errReleaseProviderNotAllowed
		}
		if options.RestrictPackageSources && (release.Spec.Package.CertSecretRef != nil || release.Spec.Package.ProxySecretRef != nil) {
			return errReleaseCustomTransportNotAllowed
		}
		candidate.URL = fmt.Sprintf("oci://%s", normRepo)
		candidate.Reference = &sourcev1.OCIRepositoryRef{
			Tag: release.Spec.Package.Tag,
		}
		candidate.Provider = release.Spec.Package.Provider
		candidate.SecretRef = release.Spec.Package.SecretRef
		candidate.Verify = release.Spec.Package.Verify
		candidate.ServiceAccountName = release.Spec.Package.ServiceAccountName
		candidate.CertSecretRef = release.Spec.Package.CertSecretRef
		candidate.ProxySecretRef = release.Spec.Package.ProxySecretRef
		candidate.Interval = clampMinInterval(release.Spec.Package.Interval.MetaV1())
		candidate.Timeout = release.Spec.Package.Timeout.MetaV1Ptr()
		candidate.Ignore = release.Spec.Package.Ignore
		candidate.Insecure = release.Spec.Package.Insecure
		candidate.Suspend = release.Spec.Package.Suspend
	}
	if options.RestrictPackageSources {
		finalRepo := strings.TrimPrefix(candidate.URL, "oci://")
		if cfg == nil || !cfg.IsPackageSourceAllowedForTransport(finalRepo, candidate.Insecure) {
			return errPackageSourceNotAllowed
		}
	}
	candidate.LayerSelector = &sourcev1.OCILayerSelector{
		MediaType: mediaType,
		Operation: ociOperation,
	}
	ociRepository.Spec = candidate
	return nil
}

func resolvePackageRedirect(
	release *kv1alpha1.Release, store configstore.Configuration,
) (normRepo string, redirectSpec *kv1alpha1.PackageRedirectSpec, newUrl string, err error) {
	normRepo, err = kv1alpha1.NormalizePackageSource(release.Spec.Package.Repository)
	if err != nil {
		return "", nil, "", newInvalidPackageSourceError("invalid OCI package repository: %w", err)
	}
	if err := kv1alpha1.ValidateOCITag(release.Spec.Package.Tag); err != nil {
		return "", nil, "", newInvalidPackageSourceError("invalid OCI package tag: %w", err)
	}
	if _, _, _, err := misc.DecodeOCIReference(normRepo + ":" + release.Spec.Package.Tag); err != nil {
		return "", nil, "", newInvalidPackageSourceError("invalid OCI package repository: %w", err)
	}
	newUrl = normRepo + ":" + release.Spec.Package.Tag
	if store != nil {
		redirectSpec, newUrl = store.GetPackageRedirectForTransport(newUrl, release.Spec.Package.Insecure)
	}
	return normRepo, redirectSpec, newUrl, nil
}

func parseRedirectTarget(newUrl string) (normRepo, tag, digest string, err error) {
	repo, tag, digest, err := misc.DecodeOCIReference(newUrl)
	if err != nil {
		return "", "", "", newInvalidPackageSourceError("invalid OCI repository URL: %w", err)
	}
	normRepo, err = kv1alpha1.NormalizePackageSource(repo)
	if err != nil {
		return "", "", "", newInvalidPackageSourceError("invalid redirected OCI repository URL: %w", err)
	}
	if tag != "" {
		if err := kv1alpha1.ValidateOCITag(tag); err != nil {
			return "", "", "", newInvalidPackageSourceError("invalid redirected OCI tag: %w", err)
		}
	}
	return normRepo, tag, digest, nil
}

// redirectAppliesToExisting verifies that existing actually points to the resolved redirect
// target repository, transport (Insecure), tag, and digest (with no competing SemVer selector)
// before exempting redirect-granted transport, provider, or insecure settings during early sanitization.
func redirectAppliesToExisting(
	release *kv1alpha1.Release, store configstore.Configuration, existing *sourcev1.OCIRepository,
) (matched *kv1alpha1.PackageRedirectSpec, activeRedirectDisallowsInsecure bool) {
	_, redirectSpec, newUrl, err := resolvePackageRedirect(release, configstore.Snapshot(store))
	if err != nil || redirectSpec == nil {
		return nil, false
	}
	activeRedirectDisallowsInsecure = !redirectSpec.Insecure
	if existing.Spec.Insecure != redirectSpec.Insecure {
		return nil, activeRedirectDisallowsInsecure
	}
	normRedirectRepo, tag, digest, err := parseRedirectTarget(newUrl)
	if err != nil {
		return nil, activeRedirectDisallowsInsecure
	}
	existingRepo := kv1alpha1.StripOCIScheme(existing.Spec.URL)
	if kv1alpha1.CanonicalizeOCIHostForTransport(existingRepo, existing.Spec.Insecure) !=
		kv1alpha1.CanonicalizeOCIHostForTransport(normRedirectRepo, redirectSpec.Insecure) {
		return nil, activeRedirectDisallowsInsecure
	}
	if existing.Spec.Reference == nil ||
		existing.Spec.Reference.Tag != tag ||
		existing.Spec.Reference.Digest != digest ||
		existing.Spec.Reference.SemVer != "" ||
		existing.Spec.Reference.SemverFilter != "" {
		return nil, activeRedirectDisallowsInsecure
	}
	return redirectSpec, activeRedirectDisallowsInsecure
}

func isUnanchoredPassThroughRedirect(spec *kv1alpha1.PackageRedirectSpec) bool {
	return spec != nil &&
		kv1alpha1.StripOCIScheme(spec.OldPrefix) == "" &&
		kv1alpha1.StripOCIScheme(spec.NewPrefix) == ""
}

func localObjRefEqual(a, b *fluxmeta.LocalObjectReference) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name == b.Name
}

type ociSanitization struct {
	clearInsecure bool
	clearCert     bool
	clearProxy    bool
	setSuspend    bool
}

func (s ociSanitization) needed() bool {
	return s.clearInsecure || s.clearCert || s.clearProxy || s.setSuspend
}

func isPopulatePolicyFailure(populateErr error) bool {
	return errors.Is(populateErr, errPackageSourceNotAllowed) ||
		errors.Is(populateErr, errReleaseProviderNotAllowed) ||
		errors.Is(populateErr, errReleaseCustomTransportNotAllowed) ||
		errors.Is(populateErr, errReleaseImplicitInsecureSource)
}

func shouldClearCustomTransportRef(
	existingRef *fluxmeta.LocalObjectReference,
	redirectSpec *kv1alpha1.PackageRedirectSpec,
	redirectRef *fluxmeta.LocalObjectReference,
	restrict bool,
	populateErr error,
) bool {
	if existingRef == nil {
		return false
	}
	if errors.Is(populateErr, errReleaseCustomTransportNotAllowed) {
		return true
	}
	return restrict && (redirectSpec == nil || !localObjRefEqual(existingRef, redirectRef))
}

func isExistingSourceDisallowed(
	opts OCIRepositoryOptions,
	store configstore.Configuration,
	existing *sourcev1.OCIRepository,
	clearInsecure bool,
) bool {
	if !opts.RestrictPackageSources {
		return false
	}
	cfg := configstore.Snapshot(store)
	if cfg == nil {
		return true
	}
	repo := kv1alpha1.StripOCIScheme(existing.Spec.URL)
	if _, _, _, err := misc.DecodeOCIReference(repo); err != nil {
		return true
	}
	if !cfg.IsPackageSourceAllowedForTransport(repo, existing.Spec.Insecure) {
		return true
	}
	return clearInsecure && !cfg.IsPackageSourceAllowedForTransport(repo, existing.Spec.Insecure && !clearInsecure)
}

func evaluateOciSanitization(
	opts OCIRepositoryOptions,
	store configstore.Configuration,
	existing *sourcev1.OCIRepository,
	redirectSpec *kv1alpha1.PackageRedirectSpec,
	activeRedirectDisallowsInsecure bool,
	populateErr error,
) ociSanitization {
	redirectInsecure := redirectSpec != nil && redirectSpec.Insecure
	clearInsecure := existing.Spec.Insecure &&
		((!opts.AllowReleaseInsecureSource && !redirectInsecure) ||
			activeRedirectDisallowsInsecure ||
			errors.Is(populateErr, errReleaseInsecureSource))

	disallowedProvider := opts.ExecutionIdentity != "" &&
		existing.Spec.Provider != "" && existing.Spec.Provider != sourcev1.GenericOCIProvider &&
		(redirectSpec == nil || redirectSpec.Provider != existing.Spec.Provider)

	disallowedImplicitInsecure := !opts.AllowReleaseInsecureSource &&
		(redirectSpec == nil || (isUnanchoredPassThroughRedirect(redirectSpec) && !redirectSpec.Insecure)) &&
		kv1alpha1.HasImplicitPlainHTTPInFlux(kv1alpha1.StripOCIScheme(existing.Spec.URL))

	disallowedSource := isExistingSourceDisallowed(opts, store, existing, clearInsecure)

	var redirectCert, redirectProxy *fluxmeta.LocalObjectReference
	if redirectSpec != nil {
		redirectCert = redirectSpec.CertSecretRef
		redirectProxy = redirectSpec.ProxySecretRef
	}
	clearCert := shouldClearCustomTransportRef(
		existing.Spec.CertSecretRef, redirectSpec, redirectCert, opts.RestrictPackageSources, populateErr,
	)
	clearProxy := shouldClearCustomTransportRef(
		existing.Spec.ProxySecretRef, redirectSpec, redirectProxy, opts.RestrictPackageSources, populateErr,
	)

	policyFailure := isPopulatePolicyFailure(populateErr) ||
		disallowedImplicitInsecure || disallowedProvider || disallowedSource || clearCert || clearProxy

	return ociSanitization{
		clearInsecure: clearInsecure,
		clearCert:     clearCert,
		clearProxy:    clearProxy,
		setSuspend:    !existing.Spec.Suspend && policyFailure,
	}
}

// sanitizeDisallowedOciRepository suspends or strips disallowed transport fields on a
// Release-controlled OCIRepository whenever its stored spec violates current platform policy
// or populateErr indicates a rejected transport, provider, or package source.
func (r *ReleaseReconciler) sanitizeDisallowedOciRepository(op *releaseOperation, existing *sourcev1.OCIRepository, populateErr error) error {
	return r.sanitizeDisallowedOciRepositoryWithConfig(op, r.opConfig(op), existing, populateErr)
}

func (r *ReleaseReconciler) sanitizeDisallowedOciRepositoryWithConfig(
	op *releaseOperation, cfg configstore.Configuration, existing *sourcev1.OCIRepository, populateErr error,
) error {
	if !metav1.IsControlledBy(existing, op.release) || !existing.DeletionTimestamp.IsZero() {
		return nil
	}
	snap := configstore.Snapshot(cfg)
	redirectSpec, activeRedirectDisallowsInsecure := redirectAppliesToExisting(op.release, snap, existing)
	act := evaluateOciSanitization(
		r.OCIRepositoryOptions, snap, existing, redirectSpec, activeRedirectDisallowsInsecure, populateErr)
	if !act.needed() {
		return nil
	}
	if act.clearInsecure && op.release.DeletionTimestamp.IsZero() {
		if err := r.clearStaleProtectionBeforeSourceChange(op); err != nil {
			return err
		}
	}
	base := existing.DeepCopy()
	base.UID = ""
	secured := existing.DeepCopy()
	if act.clearInsecure {
		secured.Spec.Insecure = false
	}
	if act.clearCert {
		secured.Spec.CertSecretRef = nil
	}
	if act.clearProxy {
		secured.Spec.ProxySecretRef = nil
	}
	if act.setSuspend {
		secured.Spec.Suspend = true
	}
	if patchErr := r.Patch(op.ctx, secured, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); patchErr != nil {
		if apierrors.IsNotFound(patchErr) && populateErr == nil {
			return nil
		}
		if act.setSuspend {
			return errors.New("could not suspend disallowed associated OCIRepository")
		}
		if act.clearCert || act.clearProxy {
			return errors.New("could not clear disallowed custom transport on associated OCIRepository")
		}
		return errors.New("could not disable insecure transport on associated OCIRepository")
	}
	return nil
}

// syncOwnedOciRepositoryPolicy enforces platform OCIRepository transport, provider, and
// source policies early in reconciliation so early returns such as validation errors,
// disabled feature gates, Suspended, or pending deletion cannot leave a non-compliant
// owned OCIRepository polling.
func (r *ReleaseReconciler) syncOwnedOciRepositoryPolicy(op *releaseOperation) ReconcileError {
	if op.ociRepositoryName == "" {
		return nil
	}
	getReader := client.Reader(r.Client)
	if !op.release.DeletionTimestamp.IsZero() {
		getReader = r.reader()
	}
	if getReader == nil {
		return nil
	}
	existing := &sourcev1.OCIRepository{}
	err := getReader.Get(op.ctx, types.NamespacedName{Name: op.ociRepositoryName, Namespace: op.release.Namespace}, existing)
	if err != nil {
		if apierrors.IsNotFound(err) || absentKind(err) {
			return nil
		}
		return NewReconcileError(fmt.Errorf("could not get OCIRepository '%s': %s", op.ociRepositoryName, apiError(err)), false, "OCIRepositoryAccess")
	}
	if err := r.sanitizeDisallowedOciRepository(op, existing, nil); err != nil {
		return NewReconcileError(err, false, "OCIRepositoryPatchFailed")
	}
	return nil
}

// clearStaleProtectionBeforeSourceChange durably clears cached package protection
// markers in etcd before creating or retargeting the companion OCIRepository so a
// subsequent Status().Update conflict, stale informer cache, or Pod restart cannot
// leave a stale "-" valid for Delete admission while Flux pulls the new source.
func (r *ReleaseReconciler) clearStaleProtectionBeforeSourceChange(op *releaseOperation) error {
	return r.clearStaleProtection(op, kv1alpha1.ReleasePhaseWaitOci, waitOciRepository)
}

func (r *ReleaseReconciler) clearStaleProtection(
	op *releaseOperation, phase kv1alpha1.ReleasePhase, message string,
) error {
	statusSource := op.release
	if statusSource.Status.PrintProtected == "" &&
		statusSource.Status.ProtectedGeneration == 0 &&
		statusSource.Status.ProtectedRevision == "" {
		reader := r.reader()
		if reader == nil {
			return nil
		}
		live := &kv1alpha1.Release{}
		if err := reader.Get(op.ctx, client.ObjectKeyFromObject(op.release), live); err != nil {
			return fmt.Errorf("could not verify Release protection status before updating package source: %s", apiError(err))
		}
		if live.UID != op.release.UID || live.Generation != op.release.Generation || !live.DeletionTimestamp.IsZero() {
			return errors.New("release changed while checking protection status before updating package source")
		}
		if live.Status.PrintProtected == "" &&
			live.Status.ProtectedGeneration == 0 &&
			live.Status.ProtectedRevision == "" {
			return nil
		}
		statusSource = live
	}
	releaseKey := client.ObjectKeyFromObject(op.release)
	if r.RoleStore != nil {
		r.RoleStore.UnRegisterRelease(releaseKey)
	}
	statusObj := statusSource.DeepCopy()
	ensureReleaseStatusDefaults(&statusObj.Status)
	if !r.AllowDebugDumps || statusObj.Spec.Debug == nil || !statusObj.Spec.Debug.DumpContext {
		statusObj.Status.Context = nil
	}
	if !r.AllowDebugDumps || statusObj.Spec.Debug == nil || !statusObj.Spec.Debug.DumpParameters {
		statusObj.Status.Parameters = nil
	}
	statusObj.Status.PrintProtected = ""
	statusObj.Status.ProtectedGeneration = 0
	statusObj.Status.ProtectedRevision = ""
	statusObj.Status.Phase = phase
	statusObj.Status.Message = message
	statusObj.Status.ObservedGeneration = op.release.Generation
	apimeta.SetStatusCondition(&statusObj.Status.Conditions, readyCondition(phase, message, op.release.Generation))
	if err := r.Status().Update(op.ctx, statusObj); err != nil {
		return fmt.Errorf("could not clear stale protection status before updating package source: %s", apiError(err))
	}
	op.release.ResourceVersion = statusObj.ResourceVersion
	op.release.Status = statusObj.Status
	r.statusFailures.clear(releaseKey)
	return nil
}

func (r *ReleaseReconciler) createOciRepository(op *releaseOperation, mediaType string, ociOperation string) error {
	ociRepository := &sourcev1.OCIRepository{}
	ociRepository.SetName(op.ociRepositoryName)
	ociRepository.SetNamespace(op.release.Namespace)
	err := PopulateOciRepository(ociRepository, op.release, mediaType, ociOperation, r.opConfig(op), r.OCIRepositoryOptions)
	if err != nil {
		return fmt.Errorf("error while creating associated OCIRepository '%s': %w", op.ociRepositoryName, err)
	}
	err = ctrl.SetControllerReference(op.release, ociRepository, r.Scheme())
	if err != nil {
		return fmt.Errorf("unable to set owner reference on OCIRepository '%s': %w", op.ociRepositoryName, err)
	}
	if err := r.clearStaleProtectionBeforeSourceChange(op); err != nil {
		return err
	}
	if err = r.Create(op.ctx, ociRepository); err != nil {
		return fmt.Errorf("error while creating associated OCIRepository '%s': %s", op.ociRepositoryName, apiError(err))
	}
	return nil
}

func (r *ReleaseReconciler) patchOciRepository(op *releaseOperation, ociRepository *sourcev1.OCIRepository, mediaType string, ociOperation string) (bool, error) {
	originalGeneration := ociRepository.Generation
	existing := ociRepository.DeepCopy()
	patch := mergeFromWithUID(ociRepository)
	opts := r.OCIRepositoryOptions
	cfg := r.opConfig(op)
	err := PopulateOciRepository(ociRepository, op.release, mediaType, ociOperation, cfg, opts)
	if err != nil {
		if repairErr := r.sanitizeDisallowedOciRepositoryWithConfig(op, cfg, existing, err); repairErr != nil {
			return false, repairErr
		}
		return false, fmt.Errorf("error while patching OCIRepository '%s': %w", ociRepository.Name, err)
	}
	sourceChanged := existing.Spec.URL != ociRepository.Spec.URL ||
		existing.Spec.Insecure != ociRepository.Spec.Insecure ||
		!reflect.DeepEqual(existing.Spec.Reference, ociRepository.Spec.Reference)
	if sourceChanged {
		if err := r.clearStaleProtectionBeforeSourceChange(op); err != nil {
			return false, err
		}
	}
	err = r.Patch(op.ctx, ociRepository, patch)
	if err != nil {
		return false, fmt.Errorf("error while patching OCIRepository '%s': %s", ociRepository.Name, apiError(err))
	}
	return originalGeneration != ociRepository.Generation, nil
}
