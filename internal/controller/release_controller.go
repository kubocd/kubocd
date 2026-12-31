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
	"bytes"
	"context"
	"errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/cache"
	"kubocd/internal/configstore"
	"kubocd/internal/global"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/rolestore"
	"kubocd/internal/tmpl"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const OciRepositoryNameFormat = "kcd-%s"  // parameter: releaseName
const HelmRepositoryNameFormat = "kcd-%s" // parameter: releaseName
const HelmReleaseNameFormat = "%s-%s"     // parameters: releaseName, moduleName

// ReleaseReconciler reconciles a Release object
type ReleaseReconciler struct {
	client.Client
	record.EventRecorder
	Logger          logr.Logger
	Fetcher         *PackageFetcher
	ServerRoot      string
	HelmRepoAdvAddr string
	PackageCache    cache.Cache
	ConfigStore     configstore.ConfigStore
	RoleStore       rolestore.RoleStore
	AllowDNSLookups bool
	AllowDebugDumps bool
	ConnectionsGate bool // On when the controllers that check connections run
	// APIReader reads the child HelmReleases, Claims, Connections and Flux sources around the
	// cache during a deletion. The Client reads them when it is nil.
	APIReader      client.Reader
	statusFailures statusFailures

	// OCIRepositoryOptions controls the package source policy and uniform execution identity.
	OCIRepositoryOptions OCIRepositoryOptions
	// MaxServerPublishedBytes overrides DefaultMaxServerPublishedBytes when positive.
	MaxServerPublishedBytes int64
	// publishMu serializes stageAndPublishPackage so at most one transient staging
	// extraction runs at a time and hr+meta storage accounting cannot race.
	publishMu sync.Mutex
	// SeedRoleStore enables lazy one-time RoleStore seeding from the synced informer cache
	// on the first Reconcile (after cache sync and leader election).
	SeedRoleStore   bool
	roleStoreSeedMu sync.Mutex
	roleStoreSeeded bool
	// SeedConfigStore enables lazy one-time ConfigStore resynchronization from the synced
	// informer cache on the first Reconcile (after cache sync and leader election) so Config
	// deletions or edits during startup or standby failover take effect immediately.
	SeedConfigStore   bool
	MyPodNamespace    string
	ConfigPublished   chan<- event.GenericEvent
	configStoreSeedMu sync.Mutex
	configStoreSeeded bool
}

func (r *ReleaseReconciler) seedConfigStoreOnce(ctx context.Context) error {
	if !r.SeedConfigStore || r.ConfigStore == nil || r.Client == nil || r.MyPodNamespace == "" {
		return nil
	}
	r.configStoreSeedMu.Lock()
	defer r.configStoreSeedMu.Unlock()
	if r.configStoreSeeded {
		return nil
	}
	changed, err := r.ConfigStore.SyncFrom(ctx, r.Client, r.MyPodNamespace)
	if err != nil {
		if errors.Is(err, configstore.ErrConfigList) {
			return fmt.Errorf("could not sync config store from Config cache: %s", apiError(err))
		}
		return err
	}
	r.configStoreSeeded = true
	if r.ConfigPublished != nil && changed {
		select {
		case r.ConfigPublished <- event.GenericEvent{Object: &kv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Namespace: r.MyPodNamespace, Name: "resync"}}}:
		default:
		}
	}
	return nil
}

func (r *ReleaseReconciler) seedRoleStoreOnce(ctx context.Context) error {
	if !r.SeedRoleStore || r.RoleStore == nil || r.Client == nil {
		return nil
	}
	r.roleStoreSeedMu.Lock()
	defer r.roleStoreSeedMu.Unlock()
	if r.roleStoreSeeded {
		return nil
	}
	list := &kv1alpha1.ReleaseList{}
	if err := r.List(ctx, list); err != nil {
		return fmt.Errorf("could not seed role store from Release cache: %s", apiError(err))
	}
	for i := range list.Items {
		rel := &list.Items[i]
		if rel.DeletionTimestamp.IsZero() && !rel.Spec.Suspended &&
			rel.Status.Phase == kv1alpha1.ReleasePhaseReady &&
			rel.Status.ObservedGeneration == rel.Generation && len(rel.Status.Roles) > 0 {
			r.RoleStore.RegisterRelease(client.ObjectKeyFromObject(rel), rel.Status.Roles)
		}
	}
	r.roleStoreSeeded = true
	return nil
}

// statusFailures holds the Releases whose last status update failed.
type statusFailures struct {
	mutex    sync.Mutex
	releases map[types.NamespacedName]bool
}

// fail records a failed status update of the Release, and tells whether its
// previous one failed too.
func (s *statusFailures) fail(release types.NamespacedName) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.releases == nil {
		s.releases = make(map[types.NamespacedName]bool)
	}
	again := s.releases[release]
	s.releases[release] = true
	return again
}

func (s *statusFailures) clear(release types.NamespacedName) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	delete(s.releases, release)
}

var _ reconcile.Reconciler = &ReleaseReconciler{}
var _ BuildInputModelHelper = &ReleaseReconciler{}

// Just a container to avoid messy parameters passing
type releaseOperation struct {
	request                     ctrl.Request
	ctx                         context.Context
	logger                      logr.Logger
	release                     *kv1alpha1.Release
	pckContainer                *kubopackage.PckContainer
	ociRepositoryName           string
	helmRepositoryName          string
	helmReleaseStates           map[string]kv1alpha1.HelmReleaseState        // To collect values for user display
	outputConnectionByName      map[string]kv1alpha1.ReleaseOutputConnection // To collect values for user display
	outputConnectionK8sName     map[string]struct{}                          // To prevent orphan deletion
	claimNames                  map[string]struct{}                          // To prevent orphan deletion
	helmReleaseNameByModuleName map[string]string
	roles                       []string
	dependencies                []string
	config                      configstore.Configuration
	hasEvaluatedRevision        bool
	steadyReadyRevision         bool
}

func (r *ReleaseReconciler) opConfig(op *releaseOperation) configstore.Configuration {
	if op != nil && op.config != nil {
		return op.config
	}
	return configstore.Snapshot(r.ConfigStore)
}

// ReconcileError is a specialized error. Will allow to:
// - Specify if error is recoverable or not (fatal). If fatal, there will be no retry (return ctrlResult, nil)
// - Specify we want to generate a Warning event.
type ReconcileError interface {
	Error() string
	IsFatal() bool
	GetEventReason() string
	GetBaseError() error
}

type reconcileErrorImpl struct {
	error       error
	fatal       bool
	eventReason string
}

var _ ReconcileError = &reconcileErrorImpl{}

func (e reconcileErrorImpl) IsFatal() bool {
	return e.fatal
}

func (e reconcileErrorImpl) GetEventReason() string {
	return e.eventReason
}

// Behave like a standard error
func (e reconcileErrorImpl) Error() string {
	return e.error.Error()
}

func (e reconcileErrorImpl) GetBaseError() error {
	return e.error
}

func (e reconcileErrorImpl) Unwrap() error {
	return e.error
}

// NewReconcileError Generate a specialized error.
// - fatal: Error is on our own. No need to retry
// - eventReason != "" -> Generate an event
func NewReconcileError(err error, fatal bool, eventReason string) ReconcileError {
	return &reconcileErrorImpl{
		error:       err,
		fatal:       fatal,
		eventReason: eventReason,
	}
}

// atPlace returns rErr with place, such as output[0], before its message.
func atPlace(place string, rErr ReconcileError) ReconcileError {
	return NewReconcileError(fmt.Errorf("%s: %w", place, rErr.GetBaseError()), rErr.IsFatal(), rErr.GetEventReason())
}

// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=releases,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=releases/status,verbs=update
// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=releases/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// ValidateReleaseSpecStatic validates static Release spec bounds shared between
// ReleaseReconciler and offline CLI rendering (kubocd render).
func ValidateReleaseSpecStatic(release *kv1alpha1.Release) ReconcileError {
	if release.Name != "" && !strings.ContainsAny(release.Name, "/\\") && release.Name != "." && release.Name != ".." {
		ociName := fmt.Sprintf(OciRepositoryNameFormat, release.Name)
		if errs := validation.IsDNS1123Subdomain(ociName); len(errs) > 0 {
			return NewReconcileError(
				fmt.Errorf("derived OCIRepository name '%s' is not a valid DNS-1123 subdomain: %s",
					ociName, strings.Join(errs, ", ")),
				true, "InvalidName")
		}
		hrRepoName := fmt.Sprintf(HelmRepositoryNameFormat, release.Name)
		if errs := validation.IsDNS1123Subdomain(hrRepoName); len(errs) > 0 {
			return NewReconcileError(
				fmt.Errorf("derived HelmRepository name '%s' is not a valid DNS-1123 subdomain: %s",
					hrRepoName, strings.Join(errs, ", ")),
				true, "InvalidName")
		}
	}
	if err := release.Spec.ValidateDurations(); err != nil {
		return NewReconcileError(err, true, "InvalidDuration")
	}
	if len(release.Spec.Contexts) > MaxReleaseContexts {
		return NewReconcileError(
			fmt.Errorf("spec.contexts exceeds maximum of %d entries", MaxReleaseContexts),
			true, "TooManyContexts")
	}
	if err := rolestore.ValidateRoleList("spec.roles", release.Spec.Roles, rolestore.MaxReleaseRoles); err != nil {
		return NewReconcileError(err, true, "InvalidRoles")
	}
	if err := rolestore.ValidateRoleList("spec.dependencies", release.Spec.Dependencies, rolestore.MaxReleaseDependencies); err != nil {
		return NewReconcileError(err, true, "InvalidDependencies")
	}
	if err := ValidateOutputAllowedNamespacesSyntax(release); err != nil {
		return NewReconcileError(err, true, "InvalidOutputAllowedNamespaces")
	}
	for _, ovr := range release.Spec.ModuleOverrides {
		if ovr.SpecPatch == nil {
			continue
		}
		if len(ovr.SpecPatch.Raw) > MaxSpecPatchRawBytes {
			return NewReconcileError(
				fmt.Errorf("moduleOverrides specPatch for module '%s' exceeds maximum size of %d bytes", ovr.Module, MaxSpecPatchRawBytes),
				true, "InvalidSpecPatch")
		}
		if err := misc.CheckJSONBounds(ovr.SpecPatch.Raw, MaxCRDJSONDepth, MaxCRDJSONNodes); err != nil {
			return NewReconcileError(
				fmt.Errorf("moduleOverrides specPatch for module '%s' %w", ovr.Module, err),
				true, "InvalidSpecPatch")
		}
	}
	return nil
}

// ValidateReleaseDerivedPackageNames verifies that all static child HelmRelease
// names derived from Release.Name and package module names fit Kubernetes
// DNS-1123 subdomain rules before child reconciliation begins. Rendered output
// Connection names are intentionally left to API server creation so SEC1
// redaction in apiError withholds confidential .Context/.Inputs data.
func ValidateReleaseDerivedPackageNames(
	release *kv1alpha1.Release,
	pck *kubopackage.Package,
) error {
	if release == nil || release.Name == "" || pck == nil {
		return nil
	}
	for _, module := range pck.Modules {
		if module == nil {
			continue
		}
		hrName := BuildHelmReleaseName(release.Name, module.Name)
		if errs := validation.IsDNS1123Subdomain(hrName); len(errs) > 0 {
			return fmt.Errorf("derived HelmRelease name '%s' for module '%s' is not a valid DNS-1123 subdomain: %s",
				hrName, module.Name, strings.Join(errs, ", "))
		}
	}
	return nil
}

func (r *ReleaseReconciler) validateReleaseSpecInputs(release *kv1alpha1.Release) ReconcileError {
	if rerr := ValidateReleaseSpecStatic(release); rerr != nil {
		return rerr
	}
	if !r.ConnectionsGate && len(release.Spec.OutputAllowedNamespaces) > 0 {
		return NewReconcileError(
			errors.New("spec.outputAllowedNamespaces requires the connections feature gate to be enabled"),
			true, "ConnectionsGateDisabled")
	}
	return nil
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.20.0/pkg/reconcile
func (r *ReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := r.Logger.WithValues("namespace", req.Namespace, "name", req.Name)
	logger.V(1).Info("vv--------------vv")
	result, err := r.reconcile2(ctx, req, logger)
	//logger.V(1).Info("^^--------------^^", "result", result, "error", err)
	logger.V(1).Info("^^--------------^^", "result", result)
	return result, err
}

func (r *ReleaseReconciler) reconcile2(ctx context.Context, req ctrl.Request, logger logr.Logger) (ctrl.Result, error) {
	if err := r.seedConfigStoreOnce(ctx); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.seedRoleStoreOnce(ctx); err != nil {
		return ctrl.Result{}, err
	}
	// We don't use logger provided by the manager, as it is quite verbose
	//logger := log.FromContext(ctx)
	release := &kv1alpha1.Release{}
	err := r.Get(ctx, req.NamespacedName, release)
	if err != nil {
		if apierrors.IsNotFound(err) {
			if r.RoleStore != nil {
				r.RoleStore.UnRegisterRelease(req.NamespacedName)
			}
			r.statusFailures.clear(req.NamespacedName)
			if r.ServerRoot != "" && (r.APIReader == nil || apierrors.IsNotFound(r.reader().Get(ctx, req.NamespacedName, &kv1alpha1.Release{}))) {
				r.cleanupReleaseServerDirs(
					logger,
					path.Join(r.ServerRoot, "hr", req.Namespace, req.Name),
					path.Join(r.ServerRoot, "meta", req.Namespace, req.Name),
				)
			}
		}
		logger.V(1).Info("Unable to fetch resource. Seems deleted")
		// we'll ignore not-found errors, since they can't be fixed by an immediate requeue
		// (we'll need to wait for a new notification), and we can get them on deleted requests.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	op := &releaseOperation{
		request:            req,
		ctx:                ctx,
		logger:             logger,
		release:            release,
		ociRepositoryName:  fmt.Sprintf(OciRepositoryNameFormat, release.Name),
		helmRepositoryName: fmt.Sprintf(HelmRepositoryNameFormat, release.Name),
		config:             configstore.Snapshot(r.ConfigStore),
	}

	// NB: path and folder are specific to this release.
	helmRepositoryPath := path.Join("hr", op.release.Namespace, op.release.Name)
	helmRepositoryFolder := path.Join(r.ServerRoot, helmRepositoryPath)
	metaFolder := path.Join(r.ServerRoot, "meta", op.release.Namespace, op.release.Name)

	// As we want Status to be explicit about provided information, we don't use 'omitempty' in its definition.
	// This means we must set some empty default value, otherwise status write will fail.
	ensureReleaseStatusDefaults(&release.Status)

	// Scrub stale debug dumps immediately whenever dumps are disabled globally or on the Release,
	// so early returns (DELETING, Suspended, validation errors, WAIT_*) never leave dumps in etcd.
	forceUpdate := false
	debugRequested := op.release.Spec.Debug != nil && (op.release.Spec.Debug.DumpContext || op.release.Spec.Debug.DumpParameters)
	dumpContextAllowed := r.AllowDebugDumps && op.release.Spec.Debug != nil && op.release.Spec.Debug.DumpContext
	dumpParametersAllowed := r.AllowDebugDumps && op.release.Spec.Debug != nil && op.release.Spec.Debug.DumpParameters
	if !dumpContextAllowed && op.release.Status.Context != nil {
		op.release.Status.Context = nil
		forceUpdate = true
	}
	if !dumpParametersAllowed && op.release.Status.Parameters != nil {
		op.release.Status.Parameters = nil
		forceUpdate = true
	}
	if debugRequested && !r.AllowDebugDumps && r.EventRecorder != nil &&
		(op.release.Status.ObservedGeneration != op.release.Generation || forceUpdate) {
		r.Event(op.release, "Warning", "DebugDumpsDisabled", "Debug dumps are disabled by controller configuration")
	}

	// Capture the prior protection snapshot before clearing stale markers on generation bumps
	// so suspended Releases pinned to an active served revision can restore fail-safe protection.
	prevPhase := release.Status.Phase
	prevObservedGen := release.Status.ObservedGeneration
	prevProtected := release.Status.Protected
	prevPrintProtected := release.Status.PrintProtected
	prevProtectedRevision := release.Status.ProtectedRevision

	// Clear stale package protection markers whenever a new spec generation has not been
	// evaluated yet so early returns cannot leave an outdated "-" paired with the new generation.
	if release.DeletionTimestamp.IsZero() && release.Generation != release.Status.ProtectedGeneration &&
		(op.release.Status.PrintProtected != "" || op.release.Status.ProtectedGeneration != 0 || op.release.Status.ProtectedRevision != "") {
		op.release.Status.PrintProtected = ""
		op.release.Status.ProtectedGeneration = 0
		op.release.Status.ProtectedRevision = ""
		forceUpdate = true
	}

	if !release.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(release, global.FinalizerName) {
		if r.RoleStore != nil {
			r.RoleStore.UnRegisterRelease(req.NamespacedName)
		}
		var retryErr error
		if rerr := r.syncOwnedOutputConnectionGrants(op); rerr != nil && !rerr.IsFatal() {
			retryErr = rerr
		}
		if rerr := r.syncOwnedOciRepositoryPolicy(op); rerr != nil && !rerr.IsFatal() && retryErr == nil {
			retryErr = rerr
		}
		if rerr := r.syncOwnedHelmReleaseExecutionIdentity(op); rerr != nil && !rerr.IsFatal() && retryErr == nil {
			retryErr = rerr
		}
		if retryErr != nil {
			return ctrl.Result{}, retryErr
		}
		if r.ServerRoot != "" {
			r.cleanupReleaseServerDirs(logger, helmRepositoryFolder, metaFolder)
		}
		r.statusFailures.clear(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	// Sync output Connection grants and executionIdentity before deletion, finalizer,
	// validation, Suspended, or WAIT_* returns so revocations and drift corrections
	// propagate immediately without one transient error blocking sibling guards.
	// OCIRepository policy sanitization runs only on early-exit paths before handleOciRepository;
	// on normal paths, handleOciRepository reconciles and sanitizes the OCIRepository atomically
	// so routine redirected tag upgrades never strip and suspend the active source mid-upgrade.
	var earlySyncErr ReconcileError
	if reconcileError := r.syncOwnedOutputConnectionGrants(op); reconcileError != nil {
		earlySyncErr = reconcileError
	}
	if !release.DeletionTimestamp.IsZero() {
		if reconcileError := r.syncOwnedOciRepositoryPolicy(op); reconcileError != nil && earlySyncErr == nil {
			earlySyncErr = reconcileError
		}
		if earlySyncErr != nil {
			return r.reportError(op, earlySyncErr, forceUpdate)
		}
		if r.RoleStore != nil {
			r.RoleStore.UnRegisterRelease(req.NamespacedName)
		}
		return r.reconcileDelete(op, helmRepositoryFolder, metaFolder, forceUpdate)
	}
	if reconcileError := r.syncOwnedHelmReleaseExecutionIdentity(op); reconcileError != nil && earlySyncErr == nil {
		earlySyncErr = reconcileError
	}
	if earlySyncErr != nil {
		if reconcileError := r.syncOwnedOciRepositoryPolicy(op); reconcileError != nil && earlySyncErr.IsFatal() {
			return r.reportError(op, reconcileError, forceUpdate)
		}
		return r.reportError(op, earlySyncErr, forceUpdate)
	}

	// Not under deletion. Add a finalizer if not already set.
	if !controllerutil.ContainsFinalizer(release, global.FinalizerName) {
		if reconcileError := r.syncOwnedOciRepositoryPolicy(op); reconcileError != nil {
			return r.reportError(op, reconcileError, forceUpdate)
		}
		logger.V(1).Info("Add finalizer")
		controllerutil.AddFinalizer(release, global.FinalizerName)
		logger.V(1).Info(">-> Update resource (Add finalizer)")
		if err := r.Update(ctx, release); err != nil {
			return ctrl.Result{}, fmt.Errorf("could not add the finalizer to the Release: %s", apiError(err))
		}
		return ctrl.Result{}, nil // we reschedule, to avoid an 'object has been modified' on next status update
	}

	// Validate user durations, context/role/dependency bounds, and output allowlists before reconciliation
	if rerr := r.validateReleaseSpecInputs(release); rerr != nil {
		if reconcileError := r.syncOwnedOciRepositoryPolicy(op); reconcileError != nil {
			return r.reportError(op, reconcileError, forceUpdate)
		}
		return r.reportError(op, rerr, forceUpdate)
	}
	GroomRelease(release, logger, op.config)

	// ----------------------------------------------------------Setup our companion OCIRepository and wait its readiness
	ociRepository, waitMessage, reconcileError := r.handleOciRepository(op)
	if reconcileError != nil {
		return r.reportError(op, reconcileError, forceUpdate)
	}
	if ociRepository == nil {
		// If the companion HelmRepository is already Ready on an active revision while
		// the next OCI revision is unavailable/broken, prune superseded digest dirs so
		// a broken tag cannot pin 2x /works storage indefinitely.
		r.pruneSupersededWhenHelmRepoReady(op, helmRepositoryFolder, metaFolder)
		// set phase to WAIT_OCI
		// No need to requeue, as we should be notified when the OCI repo status will change
		return r.updateStatus(op, kv1alpha1.ReleasePhaseWaitOci, waitMessage, forceUpdate)
	}

	// ---------------------------------- Validate revision and stage/verify/publish before HelmRepository
	ociArtifact := ociRepository.Status.Artifact
	revision := ociArtifact.Revision
	// When suspended after an active revision was already served, keep the served HelmRepository,
	// delete protection, and any still-present /works emptyDir chart directory bound to the active
	// frozen revision instead of staging or evaluating an unserved floating-tag revision.
	if op.release.Spec.Suspended {
		servedRev, servedErr := r.activeServedRevision(op, metaFolder)
		if servedErr != nil {
			return r.reportError(op, NewReconcileError(fmt.Errorf("failed to inspect served HelmRepository: %w", servedErr), false, "HelmRepository"), forceUpdate)
		}
		if servedRev != "" && servedRev != revision {
			if protected, ok := r.resolveSuspendedProtection(
				op, metaFolder, servedRev, prevProtected, prevPrintProtected, prevProtectedRevision,
			); ok {
				printProtected := misc.Ternary(protected, "X", "-")
				if protected != op.release.Status.Protected ||
					printProtected != op.release.Status.PrintProtected ||
					op.release.Status.ProtectedGeneration != op.release.Generation ||
					op.release.Status.ProtectedRevision != servedRev {
					op.release.Status.Protected = protected
					op.release.Status.PrintProtected = printProtected
					op.release.Status.ProtectedGeneration = op.release.Generation
					op.release.Status.ProtectedRevision = servedRev
					forceUpdate = true
				}
			}
			r.pruneSupersededWhenHelmRepoReady(op, helmRepositoryFolder, metaFolder)
			return r.updateStatus(op, kv1alpha1.ReleasePhaseSuspended, "", forceUpdate)
		}
	}
	if op.release.Status.ProtectedRevision != "" && op.release.Status.ProtectedRevision != revision {
		if op.release.Spec.Protected == nil {
			// Durably clear cached package protection markers in etcd before staging or
			// updating HelmRepository/HelmRelease on a same-generation floating-tag move.
			if err := r.clearStaleProtection(
				op, kv1alpha1.ReleasePhaseWaitHelmRepo, "Waiting for HelmRepository to serve updated package revision",
			); err != nil {
				return r.reportError(op, NewReconcileError(err, false, "StatusUpdateFailed"), forceUpdate)
			}
		} else {
			op.release.Status.PrintProtected = ""
			op.release.Status.ProtectedGeneration = 0
			op.release.Status.ProtectedRevision = ""
			forceUpdate = true
		}
	}
	_, revisionDigest, err := kubopackage.ExtractRevisionDigest(revision)
	if err != nil {
		return r.reportError(op, NewReconcileError(fmt.Errorf("invalid OCI artifact revision: %w", err), true, "OCIImage"), forceUpdate)
	}
	op.hasEvaluatedRevision = true
	op.steadyReadyRevision = prevPhase == kv1alpha1.ReleasePhaseReady &&
		prevObservedGen == op.release.Generation &&
		prevProtectedRevision != "" &&
		prevProtectedRevision == revision
	publishedDir := filepath.Join(helmRepositoryFolder, revisionDigest)
	publishedIndex := filepath.Join(publishedDir, "index.yaml")
	revisionFile := filepath.Join(metaFolder, "revision.txt")

	published := false
	if revisionCached, err := os.ReadFile(revisionFile); err == nil && string(revisionCached) == revision {
		if info, err := os.Stat(publishedIndex); err == nil && info.Mode().IsRegular() {
			published = true
		}
	} else if err != nil && !os.IsNotExist(err) {
		op.logger.Error(err, "Failed to read revision file")
	}

	var configVersion uint64
	if r.ConfigStore != nil {
		configVersion = r.ConfigStore.Version()
		if op.config != nil && op.config.Version() != configVersion {
			configVersion = op.config.Version()
		}
	} else if op.config != nil {
		configVersion = op.config.Version()
	}
	packageKey := fmt.Sprintf("%s/%s/%s#%s#%d", op.release.Namespace, op.release.Name, op.release.UID, revision, configVersion)
	if !published {
		stagedContainer, metaSize, stageErr := r.stageAndPublishPackage(op, ociArtifact, revision, helmRepositoryFolder, metaFolder, publishedDir)
		if stageErr != nil {
			return r.reportError(op, stageErr, forceUpdate)
		}
		op.pckContainer = stagedContainer
		if r.PackageCache != nil && (r.ConfigStore == nil || r.ConfigStore.Version() == configVersion) {
			r.PackageCache.Set(packageKey, op.pckContainer, op.pckContainer.CacheWeight(metaSize))
		}
	} else {
		logger.V(1).Info("Use already existing published package artifact")
	}

	// ----------------------------------------------------------Setup our companion HelmRepository and wait its readiness
	repoURLPath := path.Join(helmRepositoryPath, revisionDigest)
	repoUrl := fmt.Sprintf("http://%s/%s", r.HelmRepoAdvAddr, repoURLPath)
	helmRepository, waitMessage, reconcileError := r.handleHelmRepository(op, revision, repoUrl)
	if reconcileError != nil {
		return r.reportError(op, reconcileError, forceUpdate)
	}
	if helmRepository == nil {
		// set phase to WAIT_HELM_REPO
		// No need to requeue, as we should be notified when the Helm repo status will change
		return r.updateStatus(op, kv1alpha1.ReleasePhaseWaitHelmRepo, waitMessage, forceUpdate)
	}
	// Record the actively served revision and prune older digest directories only after HelmRepository is ready.
	if rerr := r.markServedRevisionAndPrune(helmRepositoryFolder, metaFolder, revision, revisionDigest); rerr != nil {
		return r.reportError(op, rerr, forceUpdate)
	}

	// ---------------------------------------------------------- Retrieve package from cache, or load from unserved meta
	if op.pckContainer == nil {
		var pckObj interface{}
		if r.PackageCache != nil {
			pckObj = r.PackageCache.Get(packageKey)
		}
		if pckObj != nil {
			var ok bool
			op.pckContainer, ok = pckObj.(*kubopackage.PckContainer)
			if !ok {
				panic("Not an pckContainer in cache!")
			}
		} else {
			pck := &kubopackage.Package{}
			originalSizes, err := r.Fetcher.LoadFile(metaFolder, "original.yaml", pck)
			if err != nil {
				return r.reportError(op, NewReconcileError(fmt.Errorf("error while parsing package original.yaml file: %w", err), true, "OCIImage"), forceUpdate)
			}
			status := &kubopackage.Status{}
			statusSizes, err := r.Fetcher.LoadFile(metaFolder, "status.yaml", status)
			if err != nil {
				return r.reportError(op, NewReconcileError(fmt.Errorf("error while parsing status.yaml file: %w", err), true, "OCIImage"), forceUpdate)
			}
			op.pckContainer = &kubopackage.PckContainer{}
			err = op.pckContainer.SetPackage(pck, status, revision, op.config, tmpl.PackageFunctions(r.AllowDNSLookups))
			if err != nil {
				return r.reportError(op, NewReconcileError(fmt.Errorf("error while loading package from image: %w", err), true, "OCIImage"), forceUpdate)
			}
			if r.PackageCache != nil && (r.ConfigStore == nil || r.ConfigStore.Version() == configVersion) {
				r.PackageCache.Set(packageKey, op.pckContainer, op.pckContainer.CacheWeight(originalSizes.CacheWeight+statusSizes.CacheWeight))
			}
		}
	}
	// Store protected in status (the deletion webhook validates protectedGeneration,
	// while the controller clears stale protection when protectedRevision changes).
	protected := op.pckContainer.Package.Protected
	if op.release.Spec.Protected != nil {
		protected = *op.release.Spec.Protected
	}
	// The deletion webhook reads an empty printProtected or mismatched protectedGeneration as not computed yet
	printProtected := misc.Ternary(protected, "X", "-")
	if protected != op.release.Status.Protected ||
		printProtected != op.release.Status.PrintProtected ||
		op.release.Status.ProtectedGeneration != op.release.Generation ||
		op.release.Status.ProtectedRevision != revision {
		op.release.Status.Protected = protected
		op.release.Status.PrintProtected = printProtected
		op.release.Status.ProtectedGeneration = op.release.Generation
		op.release.Status.ProtectedRevision = revision
		forceUpdate = true
	}
	// ---------------------------------------------------------- Compute context
	theContext, contextList, reconcileError := ComputeContext(op.ctx, r, op.release, op.config, op.pckContainer.DefaultContext)
	if reconcileError != nil {
		return r.reportError(op, reconcileError, forceUpdate)
	}
	ctxList := misc.FlattenNamespacedNames(contextList)
	if ctxList != op.release.Status.PrintContexts {
		op.release.Status.PrintContexts = ctxList
		forceUpdate = true
	}
	if dumpContextAllowed {
		ba, err := json.Marshal(&theContext)
		if err != nil {
			return r.reportError(op, NewReconcileError(fmt.Errorf("unable to marshal context"), false, "ContextError"), forceUpdate)
		}
		if len(ba) > MaxReleaseDebugDumpBytes {
			ba = []byte(`{"truncated":true}`)
		}
		if op.release.Status.Context == nil || !bytes.Equal(op.release.Status.Context.Raw, ba) {
			op.release.Status.Context = &apiextensionsv1.JSON{
				Raw: ba,
			}
			forceUpdate = true
		}
	}
	// ------------------------------------------------------ Validate context
	err = op.pckContainer.ValidateContext(theContext)
	if err != nil {
		return r.reportError(op, NewReconcileError(fmt.Errorf("error while validating context: %w", err), true, "Context"), forceUpdate)
	}
	if len(op.pckContainer.ContextConnectionDecls) > 0 {
		// The in-place substitution of resolved connections needs an owned
		// copy (the merged context can share subtrees with cached defaults)
		theContext = DeepCopyTree(theContext)
	}
	// ----------------------------------------------------------------------- Handle parameters
	parameters, err := HandleParametersWithOptions(release, theContext, op.config, op.pckContainer, !r.AllowDebugDumps)
	if err != nil {
		return r.reportError(op, NewReconcileError(err, true, "Parameters"), forceUpdate)
	}
	if dumpParametersAllowed {
		ba, err := json.Marshal(&parameters)
		if err != nil {
			return r.reportError(op, NewReconcileError(fmt.Errorf("unable to marshal parameters"), false, "ParametersError"), forceUpdate)
		}
		if len(ba) > MaxReleaseDebugDumpBytes {
			ba = []byte(`{"truncated":true}`)
		}
		if op.release.Status.Parameters == nil || !bytes.Equal(op.release.Status.Parameters.Raw, ba) {
			op.release.Status.Parameters = &apiextensionsv1.JSON{
				Raw: ba,
			}
			forceUpdate = true
		}
	}
	// -------------------------------------------------------------------- Build model without input
	model, err := BuildModel(theContext, parameters, release, op.config)
	if err != nil {
		return r.reportError(op, NewReconcileError(err, true, "Model"), forceUpdate)
	}
	if op.release.Spec.Suspended {
		return r.updateStatus(op, kv1alpha1.ReleasePhaseSuspended, "", forceUpdate)
	}

	// -------------------------------------------------------------------- Render inputs
	inputs, err := op.pckContainer.Package.RenderInputs(model, release.Namespace)
	if err != nil {
		reason := "Inputs"
		if errors.Is(err, kubopackage.ErrNamespaceBoundary) {
			reason = "NamespaceBoundary"
		}
		return r.reportError(op, NewReconcileError(err, r.isRenderInputsErrorFatal(err), reason), forceUpdate)
	}
	if !r.ConnectionsGate {
		if len(inputs) > 0 || len(op.pckContainer.ParamConnectionDecls) > 0 ||
			len(op.pckContainer.ContextConnectionDecls) > 0 || len(op.pckContainer.ParamClaimDecls) > 0 {
			return r.reportError(op, NewReconcileError(
				errors.New("package connections and claims require the connections feature gate to be enabled"),
				true, "ConnectionsGateDisabled"), forceUpdate)
		}
		if len(release.Status.WatchedInputConnections) > 0 {
			release.Status.WatchedInputConnections = make([]kv1alpha1.InputConnectionReference, 0)
			forceUpdate = true
		}
		if len(release.Status.EffectiveInputConnections) > 0 {
			release.Status.EffectiveInputConnections = make([]kv1alpha1.InputConnectionReference, 0)
			forceUpdate = true
		}
		model["Inputs"] = make(map[string]interface{})
		model["InputLists"] = make(map[string]interface{})
	} else {
		// ------------------------------------------- Generate inputs from connection parameters
		generatedInputs, refBindings, err := GenerateRefInputs(op.pckContainer.ParamConnectionDecls, op.pckContainer.ContextConnectionDecls, parameters, theContext, release.Namespace, inputs)
		if err != nil {
			return r.reportError(op, NewReconcileError(err, true, "ConnectionParameters"), forceUpdate)
		}
		inputs = append(inputs, generatedInputs...)
		if len(inputs) > MaxWatchedInputConnections {
			return r.reportError(op, NewReconcileError(
				fmt.Errorf("package inputs exceed the maximum of %d entries", MaxWatchedInputConnections),
				true, "InputTooLarge"), forceUpdate)
		}
		// --------------------------------- Create the claims, and generate the inputs of the bound ones
		claimInputs, claimBindings, claimMessages, reconcileError := r.handleClaims(op, parameters, inputs)
		if reconcileError != nil {
			return r.reportError(op, reconcileError, forceUpdate)
		}
		if len(claimMessages) > 0 {
			return r.waitForClaims(op, claimMessages, forceUpdate)
		}
		inputs = append(inputs, claimInputs...)
		refBindings = append(refBindings, claimBindings...)
		// -------------------------------------------------------------------- Enrich model with inputs
		buildInputModelResult, reconcileError := BuildInputModel(op.ctx, r, op.release.Namespace, inputs)
		if buildInputModelResult != nil &&
			!reflect.DeepEqual(buildInputModelResult.WatchedInputConnections, release.Status.WatchedInputConnections) {
			release.Status.WatchedInputConnections = buildInputModelResult.WatchedInputConnections
			forceUpdate = true
		}
		if reconcileError != nil {
			if reconcileError.GetEventReason() == "" {
				reconcileError = NewReconcileError(reconcileError.GetBaseError(), reconcileError.IsFatal(), "Inputs")
			}
			return r.reportError(op, reconcileError, forceUpdate)
		}
		if len(buildInputModelResult.ClaimMessages) > 0 {
			return r.waitForClaims(op, buildInputModelResult.ClaimMessages, forceUpdate)
		}
		if !reflect.DeepEqual(buildInputModelResult.EffectiveInputConnections, release.Status.EffectiveInputConnections) {
			release.Status.EffectiveInputConnections = buildInputModelResult.EffectiveInputConnections
			forceUpdate = true
		}
		if len(buildInputModelResult.Messages) > 0 {
			joined := truncateStatusMessage(strings.Join(buildInputModelResult.Messages, " - "))
			if op.release.Status.Phase != kv1alpha1.ReleasePhaseWaitInputConnections || op.release.Status.Message != joined {
				for _, message := range buildInputModelResult.Messages {
					r.Event(op.release, "Warning", "MissingConnections", truncateStatusMessage(message))
				}
			}
			r, err := r.updateStatus(op, kv1alpha1.ReleasePhaseWaitInputConnections, joined, forceUpdate)
			if err != nil {
				return ctrl.Result{}, err
			}
			if r.RequeueAfter > 0 {
				// It is a Requeue due to update status error
				return r, nil
			}
			return ctrl.Result{
				RequeueAfter: time.Second * 5,
			}, nil
		}
		// ------------------------------ Substitute resolved connections in place
		// (.Parameters.x / .Context.y) and keep .Inputs for the stanza only
		err = ApplyRefBindings(refBindings, buildInputModelResult.InputModel, parameters, theContext)
		if err != nil {
			return r.reportError(op, NewReconcileError(err, false, "ConnectionParameters"), forceUpdate)
		}
		model["Inputs"] = buildInputModelResult.InputModel
		model["InputLists"] = buildInputModelResult.InputListModel
	}
	// -------------------------------------------------------------------- Render all values
	rendered, err := op.pckContainer.Package.Render(model, release)
	if err != nil {
		if errors.Is(err, kubopackage.ErrNamespaceBoundary) {
			return r.reportError(op, NewReconcileError(fmt.Errorf("error on rendering: %w", err), true, "NamespaceBoundary"), forceUpdate)
		}
		return r.reportError(op, NewReconcileError(fmt.Errorf("error on rendering: %w", err), r.isRenderErrorFatal(err), "Rendering"),
			forceUpdate)
	}
	if !r.ConnectionsGate {
		if len(rendered.Outputs) > 0 {
			return r.reportError(op, NewReconcileError(
				errors.New("package outputs require the connections feature gate to be enabled"),
				true, "ConnectionsGateDisabled"), forceUpdate)
		}
		if len(rendered.Provisioners) > 0 {
			return r.reportError(op, NewReconcileError(
				errors.New("package provisioners require the connections feature gate to be enabled"),
				true, "ConnectionsGateDisabled"), forceUpdate)
		}
		if len(op.release.Status.Provisioners) > 0 {
			op.release.Status.Provisioners = nil
			forceUpdate = true
		}
	}
	if err := ValidateOutputAllowedNamespacesAgainstOutputs(release, rendered.Outputs); err != nil {
		return r.reportError(op, NewReconcileError(err, true, "InvalidOutputAllowedNamespaces"), forceUpdate)
	}
	if err := ValidateReleaseDerivedPackageNames(release, op.pckContainer.Package); err != nil {
		return r.reportError(op, NewReconcileError(err, true, "InvalidName"), forceUpdate)
	}
	// --------------------------------------------------- Store some rendered values to status
	cappedUsage := capUsageMap(rendered.Usage, maxStatusUsageTotalBytes)
	if !reflect.DeepEqual(cappedUsage, op.release.Status.Usage) {
		op.release.Status.Usage = cappedUsage
		forceUpdate = true
	}
	description := op.release.Spec.Description
	if description == "" {
		description = rendered.Description
	}
	description = truncateUTF8(description, maxStatusDescriptionBytes)
	if description != op.release.Status.PrintDescription {
		op.release.Status.PrintDescription = description
		forceUpdate = true
	}

	// --------------------------------------------------------------------- compute roles/dependencies
	// Roles will be registered at the end, only if status is READY
	op.roles = misc.RemoveDuplicates(append(rendered.Roles, release.Spec.Roles...))
	if err := rolestore.ValidateRoleList("roles", op.roles, rolestore.MaxReleaseRoles); err != nil {
		return r.reportError(op, NewReconcileError(err, true, "InvalidRoles"), forceUpdate)
	}
	op.dependencies = misc.RemoveDuplicates(append(rendered.Dependencies, release.Spec.Dependencies...))
	if err := rolestore.ValidateRoleList("dependencies", op.dependencies, rolestore.MaxReleaseDependencies); err != nil {
		return r.reportError(op, NewReconcileError(err, true, "InvalidDependencies"), forceUpdate)
	}
	if !reflect.DeepEqual(op.roles, op.release.Status.Roles) {
		op.release.Status.Roles = op.roles
		forceUpdate = true
	}
	if !reflect.DeepEqual(op.dependencies, op.release.Status.Dependencies) {
		op.release.Status.Dependencies = op.dependencies
		forceUpdate = true
	}
	if !sameProvisioners(rendered.Provisioners, op.release.Status.Provisioners) &&
		len(rendered.Provisioners)+len(op.release.Status.Provisioners) > 0 {
		op.release.Status.Provisioners = rendered.Provisioners
		forceUpdate = true
	}

	// --------------------------------------- Build a map of module by name for intra-package dependencies handling.
	op.helmReleaseNameByModuleName = make(map[string]string)
	for _, module := range op.pckContainer.Package.Modules {
		op.helmReleaseNameByModuleName[module.Name] = BuildHelmReleaseName(op.release.Name, module.Name)
	}

	// ---------------------------------------------------------- Test if our dependencies are OK. If not, set status and loop back after 5s
	var missing string
	if r.RoleStore != nil {
		missing = r.RoleStore.MissingDependency(req.NamespacedName, op.dependencies)
	}
	if missing != "" {
		message := "Waiting for a required role dependency to be ready"
		if op.release.Status.Phase != kv1alpha1.ReleasePhaseWaitDependencies || op.release.Status.Message != message {
			r.Event(op.release, "Normal", "MissingDependency", truncateStatusMessage(message))
		}
		r, err := r.updateStatus(op, kv1alpha1.ReleasePhaseWaitDependencies, message, forceUpdate)
		if err != nil {
			return ctrl.Result{}, err
		}
		if r.RequeueAfter > 0 {
			// It is a Requeue due to update status error
			return r, nil
		}
		return ctrl.Result{
			RequeueAfter: time.Second * 5,
		}, nil
	}

	// -------------------------------------------------------- Now, we are ready to spawn the helmRelease(s)
	op.helmReleaseStates = make(map[string]kv1alpha1.HelmReleaseState)
	enabledHelmReleases := make(map[string]struct{}, len(op.pckContainer.Package.Modules))
	for _, module := range op.pckContainer.Package.Modules {
		helmReleaseName := BuildHelmReleaseName(op.release.Name, module.Name)
		if rendered.ModuleRenderedByName[module.Name].Enabled {
			enabledHelmReleases[helmReleaseName] = struct{}{}
		}
		_, reconcileError := r.handleHelmRelease(op, rendered, helmReleaseName, module)
		if reconcileError != nil {
			return r.reportError(op, reconcileError, forceUpdate)
		}
	}
	orphanHelmReleases, reconcileError := r.deleteOrphanHelmReleases(op, enabledHelmReleases)
	if reconcileError != nil {
		return r.reportError(op, reconcileError, forceUpdate)
	}
	// -------------------------------------------------------- Adjust helmReleases status
	// And store helmReleases status
	readyReleases, allReady := computeReadyHelmReleases(op)
	if readyReleases != op.release.Status.ReadyReleases {
		op.release.Status.ReadyReleases = readyReleases
		forceUpdate = true
	}

	// Events generation and update setting are performed only if not already done
	if !reflect.DeepEqual(op.helmReleaseStates, op.release.Status.HelmReleaseStates) {
		op.release.Status.HelmReleaseStates = op.helmReleaseStates
		forceUpdate = true
		for _, k := range slices.Sorted(maps.Keys(op.helmReleaseStates)) {
			v := op.helmReleaseStates[k]
			if v.Status != "" {
				r.Event(op.release, misc.Ternary(v.Ready == "True", "Normal", "Warning"), fmt.Sprintf("HelmRelease:%s", k), v.Status)
			}
		}
	}

	var message string

	// Another loop to set the user error message in every reconciliation (idempotency)
	for _, k := range slices.Sorted(maps.Keys(op.helmReleaseStates)) {
		v := op.helmReleaseStates[k]
		if v.Ready != metav1.ConditionTrue && message == "" {
			status := v.Status
			if status == "" {
				status = "Deploying..."
			}
			if k == "noname" {
				message = fmt.Sprintf("HelmRelease: %s", status)
			} else {
				message = fmt.Sprintf("HelmRelease %s: %s", k, status)
			}
		}
	}

	if len(orphanHelmReleases) > 0 {
		allReady = false
		if message == "" {
			message = fmt.Sprintf("Waiting for the deletion of the HelmReleases %s", strings.Join(orphanHelmReleases, ", "))
		}
	}
	if !allReady {
		res, err := r.updateStatus(op, kv1alpha1.ReleasePhaseWaitHelmReleases, message, forceUpdate)
		if err != nil {
			return ctrl.Result{}, err
		}
		if res.RequeueAfter > 0 {
			return res, nil
		}
		if len(orphanHelmReleases) > 0 {
			return ctrl.Result{RequeueAfter: DeletionRequeueDelay}, nil
		}
		return res, nil
	}

	// --------------------------------------------------------------------------- We can now manage output connection
	/*
		NB: Output connection are updated only when helmRelease are OK. This will ensure
		- Output connection will be created only when the provider is ready.
		- If, later, one or several Helm releases are in error (failing update, ...), then existing connection are left untouched.
		  This is coherent with the fact the helmRelease update preserve the running, older, pods, so the service is still alive.
		  So the consumer services should not be notified in this case. So, don't touch connections.
	*/
	op.outputConnectionByName = make(map[string]kv1alpha1.ReleaseOutputConnection)
	op.outputConnectionK8sName = make(map[string]struct{})
	if r.ConnectionsGate {
		for idx, outputRendered := range rendered.Outputs {
			connectionName := BuildConnectionName(op.release.Name, outputRendered.Name)
			_, reconcileError := r.handleOutputConnection(op, connectionName, outputRendered)
			if reconcileError != nil {
				return r.reportError(op, atPlace(fmt.Sprintf("output[%d]", idx), reconcileError), forceUpdate)
			}
		}
	}

	// ----------------------------------------------------------- adjust Connection status
	// And store outputConnection status
	readyOutputConnections, allOutputConnectionReady := computeReadyConnection(op)
	if readyOutputConnections != op.release.Status.ReadyOutputConnections {
		op.release.Status.ReadyOutputConnections = readyOutputConnections
		forceUpdate = true
	}

	// Events generation and update setting are performed only if not already done
	if !reflect.DeepEqual(op.outputConnectionByName, op.release.Status.OutputConnectionByName) {
		op.release.Status.OutputConnectionByName = op.outputConnectionByName
		forceUpdate = true
		for _, k := range slices.Sorted(maps.Keys(op.outputConnectionByName)) {
			v := op.outputConnectionByName[k]
			if v.Phase != "" {
				eventMessage := fmt.Sprintf("Connection '%s' ready", k)
				if v.Phase != kv1alpha1.ConnectionPhaseReady {
					eventMessage = truncateStatusMessage(v.Message)
				}
				r.Event(op.release, misc.Ternary(v.Phase == kv1alpha1.ConnectionPhaseReady, "Normal", "Warning"), fmt.Sprintf("connection:%s", k), eventMessage)
			}
		}
	}

	// Another loop to set the user error message in every reconciliation (idempotency). A connection in a phase other
	// than READY comes before a connection that no controller checked yet.
	outputs := slices.Sorted(maps.Keys(op.outputConnectionByName))
	for _, k := range outputs {
		if v := op.outputConnectionByName[k]; v.Phase != "" && v.Phase != kv1alpha1.ConnectionPhaseReady && message == "" {
			message = fmt.Sprintf("Connection '%s': %s", k, v.Message)
		}
	}
	for _, k := range outputs {
		if v := op.outputConnectionByName[k]; v.Phase == "" && message == "" {
			if v.Message != "" {
				message = fmt.Sprintf("Connection '%s': %s", k, v.Message)
			} else {
				message = fmt.Sprintf("Connection '%s': %s", k, r.uncheckedConnection())
			}
		}
	}

	// phase is kv1alpha1.ReleasePhaseReady
	if !allOutputConnectionReady {
		return r.updateStatus(op, kv1alpha1.ReleasePhaseWaitOutputConnections, message, forceUpdate)
	}
	if r.ConnectionsGate {
		// ---------------------------------------------------------- Find orphan connection, and delete them
		outputConnections, listErr := r.FindOutputConnectionsFromRelease(ctx, release)
		if listErr != nil {
			return r.reportError(op, NewReconcileError(fmt.Errorf("could not list its Connections: %s", apiError(listErr.GetBaseError())), false,
				"ConnectionAccess"), forceUpdate)
		}
		for i := range outputConnections {
			connection := &outputConnections[i]
			if !metav1.IsControlledBy(connection, release) || !connection.DeletionTimestamp.IsZero() {
				continue
			}
			_, ok := op.outputConnectionK8sName[connection.Name]
			if !ok {
				// Connection controlled by this Release, but no longer declared. Delete it.
				logger.V(0).Info("Deleting orphan connection", "name", connection.Name)
				err := r.Delete(ctx, connection, deletePreconditions(connection))
				if err != nil && !apierrors.IsNotFound(err) {
					apiMsg := apiError(err)
					logger.Error(errors.New(apiMsg), "unable to delete connection", "connection", connection.Name)
					return r.reportError(op, NewReconcileError(
						fmt.Errorf("unable to delete orphan Connection '%s': %s", connection.Name, apiMsg),
						false, "ConnectionDelete"), forceUpdate)
				}
			}
		}
		// ---------------------------------------------------------- Find orphan claims, and delete them
		if reconcileError := r.deleteOrphanClaims(op); reconcileError != nil {
			return r.reportError(op, reconcileError, forceUpdate)
		}
	}
	// Final return
	return r.updateStatus(op, kv1alpha1.ReleasePhaseReady, "", forceUpdate)
}

func computeReadyConnection(op *releaseOperation) (string, bool) {
	cnt := 0
	for _, outputConnectionState := range op.outputConnectionByName {
		if outputConnectionState.Phase == kv1alpha1.ConnectionPhaseReady {
			cnt++
		}
	}
	return fmt.Sprintf("%d/%d", cnt, len(op.outputConnectionByName)), cnt == len(op.outputConnectionByName)
}

func (r *ReleaseReconciler) resolveSuspendedProtection(
	op *releaseOperation,
	metaFolder, servedRev string,
	prevProtected bool,
	prevPrintProtected, prevProtectedRevision string,
) (bool, bool) {
	if op.release.Spec.Protected != nil {
		return *op.release.Spec.Protected, true
	}
	if r.Fetcher != nil && metaFolder != "" {
		r.publishMu.Lock()
		revRaw, revErr := os.ReadFile(filepath.Join(metaFolder, "revision.txt"))
		var pck kubopackage.Package
		var loadErr error
		matched := revErr == nil && strings.TrimSpace(string(revRaw)) == servedRev
		if matched {
			_, loadErr = r.Fetcher.LoadFile(metaFolder, "original.yaml", &pck)
		}
		r.publishMu.Unlock()
		if matched && loadErr == nil {
			return pck.Protected, true
		}
	}
	// After an emptyDir wipe where original.yaml is unavailable, preserve an already-proven
	// protected ("X") state fail-safely, but never fabricate "-" without authoritative metadata
	// in case spec.protected was removed from false to nil on a package with protected: true.
	if prevProtectedRevision == servedRev && prevProtected && prevPrintProtected == "X" {
		return true, true
	}
	return false, false
}

func (r *ReleaseReconciler) isRenderInputsErrorFatal(err error) bool {
	return !r.AllowDNSLookups || !errors.Is(err, tmpl.ErrDNSTimeout)
}

func (r *ReleaseReconciler) isRenderErrorFatal(err error) bool {
	if errors.Is(err, tmpl.ErrLimit) {
		return true
	}
	if errors.Is(err, tmpl.ErrRenderTimeout) || errors.Is(err, tmpl.ErrDNSTimeout) {
		return !r.AllowDNSLookups || !errors.Is(err, tmpl.ErrDNSTimeout)
	}
	return false
}

// If error is 'fatal', this means it is due to something which can't be fixed with retry (i.e: invalid image).
// In such case, set status.phase = ERROR, log and don't retry
func (r *ReleaseReconciler) reportError(op *releaseOperation, rErr ReconcileError, forceUpdate bool) (ctrl.Result, error) {
	msg := truncateStatusMessage(rErr.Error())
	statusChanged := op.release.Status.Phase != kv1alpha1.ReleasePhaseError || op.release.Status.Message != msg
	ctrlResult, err2 := r.updateStatus(op, kv1alpha1.ReleasePhaseError, msg, forceUpdate)
	if err2 != nil {
		return ctrl.Result{}, rErr // Will retry
	}
	if rErr.GetEventReason() != "" && rErr.GetBaseError() != nil && (rErr.GetEventReason() != "ContextNotFound" || statusChanged) {
		r.Event(op.release, "Warning", rErr.GetEventReason(), msg)
	}
	if rErr.IsFatal() {
		op.logger.Error(rErr, "Wait for this to be fixed")
		return ctrlResult, nil
	}
	return ctrl.Result{}, rErr
}

func (r *ReleaseReconciler) waitForClaims(op *releaseOperation, claimMessages []string, forceUpdate bool) (ctrl.Result, error) {
	joined := truncateStatusMessage(strings.Join(claimMessages, " - "))
	r.Event(op.release, "Warning", "UnboundClaim", joined)
	res, err := r.updateStatus(op, kv1alpha1.ReleasePhaseWaitClaims, joined, forceUpdate)
	if err != nil {
		return ctrl.Result{}, err
	}
	if res.RequeueAfter > 0 {
		return res, nil
	}
	return ctrl.Result{RequeueAfter: time.Second * 5}, nil
}

func (r *ReleaseReconciler) updateStatus(op *releaseOperation, phase kv1alpha1.ReleasePhase, message string, force bool) (ctrl.Result, error) {
	message = truncateStatusMessage(message)
	if phase != kv1alpha1.ReleasePhaseReady && r.RoleStore != nil {
		r.RoleStore.UnRegisterRelease(op.request.NamespacedName)
	}
	if (phase == kv1alpha1.ReleasePhaseError || phase == kv1alpha1.ReleasePhaseSuspended) && len(op.release.Status.Provisioners) > 0 {
		op.release.Status.Provisioners = nil
		force = true
	}
	observed := op.release.Status.ObservedGeneration == op.release.Generation &&
		readyConditionUpToDate(op.release.Status.Conditions, phase, message, op.release.Generation)
	if op.release.Status.Phase == phase && op.release.Status.Message == message && observed && !force {
		if phase == kv1alpha1.ReleasePhaseReady && r.RoleStore != nil {
			r.RoleStore.RegisterRelease(op.request.NamespacedName, op.roles)
		}
		op.logger.V(1).Info("Release phase and message are already up-to-date", "phase", phase, "message", message)
		return ctrl.Result{}, nil
	}
	op.logger.V(1).Info("Updating status", "newPhase", phase, "oldPhase", op.release.Status.Phase, "newMessage", message, "force", force)
	op.release.Status.Phase = phase
	op.release.Status.Message = message
	op.release.Status.ObservedGeneration = op.release.Generation
	apimeta.SetStatusCondition(&op.release.Status.Conditions, readyCondition(phase, message, op.release.Generation))
	err := r.Status().Update(op.ctx, op.release)
	if err != nil {
		//fmt.Printf("***********************: %s    (%T)\n", phase, err)
		if r.statusFailures.fail(op.request.NamespacedName) {
			return ctrl.Result{}, fmt.Errorf("could not update the Release status: %s", apiError(err))
		}
		op.logger.V(1).Info("Error updating status. Hidden as first one", "phase", phase)
		return ctrl.Result{RequeueAfter: time.Millisecond * 200}, nil
	}
	if phase == kv1alpha1.ReleasePhaseReady && r.RoleStore != nil {
		r.RoleStore.RegisterRelease(op.request.NamespacedName, op.roles)
	}
	r.statusFailures.clear(op.request.NamespacedName)
	return ctrl.Result{}, err
}

const ReleaseIndexOnOutputConnection = "releaseIndexOnOutputConnection"

// OutputConnectionReleaseKeys returns the keys of a Connection in the index
// ReleaseIndexOnOutputConnection: the UID of the Release that controls it.
func OutputConnectionReleaseKeys(connection *kv1alpha1.Connection) []string {
	owner := metav1.GetControllerOf(connection)
	if owner == nil || owner.APIVersion != kv1alpha1.GroupVersion.String() || owner.Kind != "Release" || owner.UID == "" {
		return []string{}
	}
	return []string{string(owner.UID)}
}

func (r *ReleaseReconciler) FindOutputConnectionsFromRelease(ctx context.Context, release *kv1alpha1.Release) ([]kv1alpha1.Connection, ReconcileError) {
	connections := kv1alpha1.ConnectionList{}
	listOps := &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(ReleaseIndexOnOutputConnection, string(release.UID)),
		Namespace:     release.Namespace,
	}
	err := r.List(ctx, &connections, listOps)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, NewReconcileError(fmt.Errorf("FindOutputConnectionFromRelease(): Unable to find release bindings: %w", err), false, "")
		}
		return []kv1alpha1.Connection{}, nil
	}
	owned := make([]kv1alpha1.Connection, 0, len(connections.Items))
	for i := range connections.Items {
		if metav1.IsControlledBy(&connections.Items[i], release) {
			owned = append(owned, connections.Items[i])
		}
	}
	return owned, nil
}

const ContractIndexOnConnection = "contractIndexOnConnection"

func (r *ReleaseReconciler) FindConnectionsFromContract(ctx context.Context, namespace string, contract string) ([]kv1alpha1.Connection, ReconcileError) {
	connections := &kv1alpha1.ConnectionList{}
	listOps := &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(ContractIndexOnConnection, contract),
		Namespace:     namespace,
	}
	err := r.List(ctx, connections, listOps)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, NewReconcileError(fmt.Errorf("FindConnectionsFromContract(): Unable to find contract bindings: %w", err), false, "")
		}
	}
	return connections.Items, nil
}

func ensureReleaseStatusDefaults(status *kv1alpha1.ReleaseStatus) {
	if status.HelmReleaseStates == nil {
		status.HelmReleaseStates = make(map[string]kv1alpha1.HelmReleaseState)
	}
	if status.Dependencies == nil {
		status.Dependencies = make([]string, 0)
	}
	if status.Roles == nil {
		status.Roles = make([]string, 0)
	}
	if status.WatchedInputConnections == nil {
		status.WatchedInputConnections = make([]kv1alpha1.InputConnectionReference, 0)
	}
	if status.EffectiveInputConnections == nil {
		status.EffectiveInputConnections = make([]kv1alpha1.InputConnectionReference, 0)
	}
}
