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
	"encoding/json"
	stderrors "errors"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/misc"
	"math/big"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// ContextReconciler reconciles a Context object
type ContextReconciler struct {
	client.Client
	//Scheme *runtime.Scheme
	record.EventRecorder
	Logger logr.Logger
}

// Just a container to avoid messy parameters passing
type contextOperation struct {
	ctx        context.Context
	logger     logr.Logger
	kcontext   *kv1alpha1.Context
	prevStatus *kv1alpha1.ContextStatus
}

// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=contexts,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubocd.kubotal.io,resources=contexts/status,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.20.0/pkg/reconcile
func (r *ContextReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := r.Logger.WithValues("namespace", req.Namespace, "name", req.Name)
	logger.V(1).Info(fmt.Sprintf("vv..............vv  %s:%s", req.NamespacedName.Namespace, req.NamespacedName.Name))
	result, err := r.reconcile2(ctx, req, logger)
	// result := ctrl.Result{}
	// var err error = nil
	logger.V(1).Info("^^..............^^", "result", result)
	return result, err
}

func (r *ContextReconciler) reconcile2(ctx context.Context, req ctrl.Request, logger logr.Logger) (ctrl.Result, error) {
	// We don't use logger provided by the manager, as it is quite verbose
	//logger := log.FromContext(ctx)
	kcontext := &kv1alpha1.Context{}
	err := r.Get(ctx, req.NamespacedName, kcontext)
	if err != nil {
		logger.V(1).Info("Unable to fetch resource. Seems deleted")
		// we'll ignore not-found errors, since they can't be fixed by an immediate requeue
		// (we'll need to wait for a new notification), and we can get them on deleted requests.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	read := kcontext.Status.DeepCopy()

	op := &contextOperation{
		ctx:        ctx,
		logger:     logger,
		kcontext:   kcontext,
		prevStatus: read,
	}

	// We have nothing to cleanup with this kind. So no need to setup a finalizer
	rErr := groomContext(kcontext, logger)
	if rErr != nil {
		kcontext.Status.Parents = ""
		return r.reportError(op, rErr)
	}
	if len(kcontext.Spec.Parents) == 0 {
		// Must ensure status is empty
		if kcontext.Status.Context != nil || kcontext.Status.Parents != "" {
			kcontext.Status.Context = nil
			kcontext.Status.Parents = ""
			return ctrl.Result{}, r.updatePhase(op, kv1alpha1.ContextPhaseReady, true)
		}
		return ctrl.Result{}, r.updatePhase(op, kv1alpha1.ContextPhaseReady, false)
	} else {
		// -------Build a displayable Parents list
		parents := make([]string, len(kcontext.Spec.Parents))
		for i := range kcontext.Spec.Parents {
			parents[i] = kcontext.Spec.Parents[i].String()
		}
		kcontext.Status.Parents = truncateUTF8(strings.Join(parents, ","), maxStatusMessageBytes)

		cycle, fetchedParents, walkErr := parentCycle(ctx, r, kcontext)
		if walkErr != nil {
			reason := "GetParent"
			if stderrors.Is(walkErr, errContextParentLimit) {
				reason = "ParentDepth"
			}
			return r.reportError(op, NewReconcileError(walkErr, false, reason))
		}
		if cycle != "" {
			return r.reportError(op, NewReconcileError(fmt.Errorf("parents form a cycle: %s", cycle), true, "ParentCycle"))
		}

		// ------ And now, build the current context
		base := make(map[string]interface{})
		budget := newContextMergeBudget(MaxContextRawBytes, MaxMergedContextBytes, MaxMergedContextNodes)
		for _, parent := range kcontext.Spec.Parents {
			parentContext, ok := fetchedParents[parent]
			if ok && parentContext == nil {
				// Negatively cached NotFound from parentCycle.
				return r.reportError(op, NewReconcileError(fmt.Errorf("parent '%s' not found or not accessible", parent.String()), true, "MissingParent"))
			}
			if !ok {
				parentContext = &kv1alpha1.Context{}
				err = r.Get(ctx, parent.ToObjectKey(), parentContext)
				if err != nil {
					if errors.IsNotFound(err) {
						// Not retried: the watch of the parents reconciles the child when the parent comes
						return r.reportError(op, NewReconcileError(fmt.Errorf("parent '%s' not found or not accessible", parent.String()), true, "MissingParent"))
					}
					return r.reportError(op, NewReconcileError(fmt.Errorf("could not get parent '%s': %s", parent.String(), apiError(err)), false, "GetParent"))
				}
			}
			if !parentContext.AllowsNamespace(kcontext.Namespace) {
				return r.reportError(op, NewReconcileError(fmt.Errorf("parent '%s' not found or not accessible", parent.String()), true, "MissingParent"))
			}
			if !parentContext.IsReady() {
				return r.reportError(op, NewReconcileError(fmt.Errorf("parent '%s' is in error", parent.String()), false, "ParentError"))
			}
			// OK. Merge our info on top of our parent
			ctx := parentContext.Status.Context
			if ctx == nil {
				ctx = parentContext.Spec.Context
			}
			base, err = budget.merge(base, ctx)
			if err != nil {
				reason := "ContextError"
				if stderrors.Is(err, errContextTooLarge) {
					reason = reasonContextTooLarge
				}
				return r.reportError(op, NewReconcileError(fmt.Errorf("unable to merge context from '%s': %w", parent.String(), err), true, reason))
			}
		}
		// And merge out own content
		base, err = budget.merge(base, kcontext.Spec.Context)
		if err != nil {
			reason := "ContextError"
			if stderrors.Is(err, errContextTooLarge) {
				reason = "ContextTooLarge"
			}
			return r.reportError(op, NewReconcileError(fmt.Errorf("unable to merge our own context values: %w", err), true, reason))
		}
		// And store in status
		ba, err := json.Marshal(&base)
		if err != nil {
			return r.reportError(op, NewReconcileError(fmt.Errorf("unable to marshal result"), false, "ContextError")) // Should not occurs
		}
		specBytes := 0
		if kcontext.Spec.Context != nil {
			specBytes = len(kcontext.Spec.Context.Raw)
		}
		if len(ba) > MaxContextStatusBytes {
			return r.reportError(op, NewReconcileError(
				fmt.Errorf("%w: merged status context exceeds %d bytes", errContextTooLarge, MaxContextStatusBytes),
				true, reasonContextTooLarge))
		}
		if specBytes+len(ba) > MaxContextObjectPayloadBytes {
			return r.reportError(op, NewReconcileError(
				fmt.Errorf("%w: combined spec and merged status context exceeds %d bytes",
					errContextTooLarge, MaxContextObjectPayloadBytes),
				true, reasonContextTooLarge))
		}
		if _, err := misc.CountJSONBounds(ba, MaxCRDJSONDepth, MaxCRDJSONNodes); err != nil {
			return r.reportError(op, NewReconcileError(
				fmt.Errorf("%w: merged status context %w", errContextTooLarge, err),
				true, reasonContextTooLarge))
		}
		kcontext.Status.Context = &apiextensionsv1.JSON{
			Raw: ba,
		}
		changed := kcontext.Status.Parents != read.Parents || !sameJSON(kcontext.Status.Context, read.Context)
		return ctrl.Result{}, r.updatePhase(op, kv1alpha1.ContextPhaseReady, changed)
	}
}

const (
	// MaxContextParents caps Context.spec.parents entries to bound graph walks and field indexing.
	MaxContextParents      = 256
	maxContextParentDepth  = 32
	maxContextVisitedNodes = MaxContextParents + 1
)

const (
	colorUnvisited uint8 = 0
	colorVisiting  uint8 = 1
	colorVisited   uint8 = 2
)

// parentCycle follows the parents of the Context using a bounded 3-color DFS with a single
// mutable path slice (avoiding O(D^2) copies), returning the cycle path (such as
// "apps:a -> apps:b -> apps:a"), the fetched parent objects for reuse during merge, and any
// depth/visited limit error.
var errContextParentLimit = stderrors.New("context parent graph limit")

func parentCycle(ctx context.Context, reader client.Reader, kcontext *kv1alpha1.Context) (string, map[kv1alpha1.NamespacedName]*kv1alpha1.Context, error) {
	self := kv1alpha1.NamespacedName{Namespace: kcontext.Namespace, Name: kcontext.Name}
	colors := map[kv1alpha1.NamespacedName]uint8{self: colorVisiting}
	fetched := make(map[kv1alpha1.NamespacedName]*kv1alpha1.Context)
	path := []kv1alpha1.NamespacedName{self}
	visitedCount := 1

	var cycle []kv1alpha1.NamespacedName
	var walkErr error
	maxBelow := make(map[kv1alpha1.NamespacedName]int)

	var walk func(depth int, childNamespace string, parents []kv1alpha1.NamespacedName) (bool, int)
	walk = func(depth int, childNamespace string, parents []kv1alpha1.NamespacedName) (bool, int) {
		if len(parents) == 0 {
			return false, 0
		}
		if depth > maxContextParentDepth {
			walkErr = fmt.Errorf("parent chain exceeds maximum depth of %d: %w", maxContextParentDepth, errContextParentLimit)
			return true, 0
		}
		bestHeight := 0
		seenInStep := make(map[kv1alpha1.NamespacedName]bool, len(parents))
		for _, parent := range parents {
			if seenInStep[parent] {
				continue
			}
			seenInStep[parent] = true
			if parent == self {
				if kcontext.AllowsNamespace(childNamespace) {
					cycle = append(slices.Clone(path), parent)
					return true, 0
				}
				continue
			}
			switch colors[parent] {
			case colorVisited:
				cachedCtx := fetched[parent]
				if cachedCtx == nil || !cachedCtx.AllowsNamespace(childNamespace) {
					continue
				}
				subHeight := maxBelow[parent]
				if depth+subHeight > maxContextParentDepth {
					walkErr = fmt.Errorf("parent chain exceeds maximum depth of %d: %w", maxContextParentDepth, errContextParentLimit)
					return true, 0
				}
				if branchHeight := 1 + subHeight; branchHeight > bestHeight {
					bestHeight = branchHeight
				}
				continue
			case colorVisiting:
				// Cycle among ancestors (not involving self): stop this branch, ancestor reconciles its own cycle
				continue
			}
			parentContext, cached := fetched[parent]
			if !cached {
				visitedCount++
				if visitedCount > maxContextVisitedNodes {
					walkErr = fmt.Errorf("parent graph exceeds maximum of %d visited contexts: %w", maxContextVisitedNodes, errContextParentLimit)
					return true, 0
				}
				parentContext = &kv1alpha1.Context{}
				if err := reader.Get(ctx, parent.ToObjectKey(), parentContext); err != nil {
					if errors.IsNotFound(err) {
						fetched[parent] = nil
						colors[parent] = colorVisited
						continue
					}
					walkErr = fmt.Errorf("could not get parent '%s': %s", parent.String(), apiError(err))
					return true, 0
				}
				fetched[parent] = parentContext
			}
			if parentContext == nil || !parentContext.AllowsNamespace(childNamespace) {
				continue
			}
			if len(parentContext.Spec.Parents) > MaxContextParents {
				walkErr = fmt.Errorf("parent '%s' exceeds maximum of %d parents: %w", parent.String(), MaxContextParents, errContextParentLimit)
				return true, 0
			}
			colors[parent] = colorVisiting
			path = append(path, parent)
			grandParents := slices.Clone(parentContext.Spec.Parents)
			for i := range grandParents {
				if grandParents[i].Namespace == "" {
					grandParents[i].Namespace = parentContext.Namespace
				}
			}
			stopped, subHeight := walk(depth+1, parentContext.Namespace, grandParents)
			path = path[:len(path)-1]
			colors[parent] = colorVisited
			maxBelow[parent] = subHeight
			if stopped {
				return true, 0
			}
			if branchHeight := 1 + subHeight; branchHeight > bestHeight {
				bestHeight = branchHeight
			}
		}
		return false, bestHeight
	}

	_, _ = walk(1, kcontext.Namespace, kcontext.Spec.Parents)
	if walkErr != nil {
		return "", fetched, walkErr
	}
	if len(cycle) == 0 {
		return "", fetched, nil
	}
	names := make([]string, len(cycle))
	for i := range cycle {
		names[i] = cycle[i].String()
	}
	return strings.Join(names, " -> "), fetched, nil
}

func groomContext(kcontext *kv1alpha1.Context, logger logr.Logger) ReconcileError {
	if err := kv1alpha1.ValidateAllowedNamespaces(kcontext.Spec.AllowedNamespaces); err != nil {
		return NewReconcileError(err, true, "InvalidAllowedNamespaces")
	}
	if len(kcontext.Spec.Parents) > MaxContextParents {
		return NewReconcileError(fmt.Errorf("spec.parents exceeds maximum of %d entries", MaxContextParents), true, "TooManyParents")
	}
	for i := range kcontext.Spec.Parents {
		child := &kcontext.Spec.Parents[i]
		if child.Namespace == "" {
			logger.V(1).Info("Set namespace for child", "childName", child.Name, "childNamespace", kcontext.ObjectMeta.Namespace)
			child.Namespace = kcontext.ObjectMeta.Namespace
		}
		if len(validation.IsDNS1123Subdomain(child.Name)) > 0 || len(validation.IsDNS1123Label(child.Namespace)) > 0 {
			return NewReconcileError(
				fmt.Errorf("spec.parents[%d] has an invalid name or namespace", i),
				true, "InvalidParents")
		}
	}
	// Check context is a valid map. A Context without one merges nothing.
	if kcontext.Spec.Context == nil {
		return nil
	}
	if len(kcontext.Spec.Context.Raw) > MaxContextRawBytes {
		return NewReconcileError(
			fmt.Errorf("%w: single context exceeds %d bytes", errContextTooLarge, MaxContextRawBytes),
			true, reasonContextTooLarge)
	}
	if err := misc.CheckJSONBounds(kcontext.Spec.Context.Raw, MaxCRDJSONDepth, MaxCRDJSONNodes); err != nil {
		return NewReconcileError(
			fmt.Errorf("%w: %w", errContextTooLarge, err),
			true, reasonContextTooLarge)
	}
	kuboContext := make(map[string]interface{})
	err := yaml.UnmarshalStrict(kcontext.Spec.Context.Raw, &kuboContext)
	if err != nil {
		return NewReconcileError(fmt.Errorf("unable to unmarshal kubo context: %w", contextDecodeError()), false, "InvalidContext")
	}
	return nil
}

// If error is 'fatal', this means it is due to something which can't be fixed with retry (i.e: invalid image).
// In such case, set status.phase = ERROR, clear any stale merged status.context, log and don't retry.
func (r *ContextReconciler) reportError(op *contextOperation, rErr ReconcileError) (ctrl.Result, error) {
	statusChanged := op.prevStatus == nil ||
		op.prevStatus.Phase != kv1alpha1.ContextPhaseError ||
		op.prevStatus.ObservedGeneration != op.kcontext.Generation ||
		op.prevStatus.Parents != op.kcontext.Status.Parents ||
		op.prevStatus.Context != nil
	force := op.kcontext.Status.Context != nil ||
		(op.prevStatus != nil && op.prevStatus.Parents != op.kcontext.Status.Parents)
	if op.kcontext.Status.Context != nil {
		op.kcontext.Status.Context = nil
	}
	err2 := r.updatePhase(op, kv1alpha1.ContextPhaseError, force)
	if err2 != nil {
		return ctrl.Result{}, rErr // Will retry
	}
	if rErr.GetEventReason() != "" && rErr.GetBaseError() != nil && (rErr.GetEventReason() != "MissingParent" || statusChanged) {
		r.Event(op.kcontext, "Warning", rErr.GetEventReason(), truncateStatusMessage(rErr.Error()))
	}
	if rErr.IsFatal() {
		op.logger.Error(rErr, "Wait for this to be fixed")
		return ctrl.Result{}, nil
	} else {
		return ctrl.Result{}, rErr
	}
}

// sameJSON tells whether a and b hold the same JSON value, numbers compared
// by their value. The API server can encode a value it stores differently
// from the controller.
func sameJSON(a, b *apiextensionsv1.JSON) bool {
	if a == nil || b == nil {
		return a == b
	}
	aValue, aErr := decodeJSON(a.Raw)
	bValue, bErr := decodeJSON(b.Raw)
	return aErr == nil && bErr == nil && sameValue(aValue, bValue)
}

// decodeJSON decodes raw, its numbers kept as written.
func decodeJSON(raw []byte) (interface{}, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	err := decoder.Decode(&value)
	return value, err
}

// sameValue tells whether two decoded JSON values are the same, numbers
// compared by their exact value, so that 1, 1.0 and 1e0 are one.
func sameValue(a, b interface{}) bool {
	switch a := a.(type) {
	case json.Number:
		b, ok := b.(json.Number)
		if !ok {
			return false
		}
		if !misc.IsBoundedJSONNumber(a.String()) || !misc.IsBoundedJSONNumber(b.String()) {
			return a == b
		}
		x, xOk := new(big.Rat).SetString(a.String())
		y, yOk := new(big.Rat).SetString(b.String())
		return xOk && yOk && x.Cmp(y) == 0
	case map[string]interface{}:
		b, ok := b.(map[string]interface{})
		if !ok || len(a) != len(b) {
			return false
		}
		for key, value := range a {
			if other, ok := b[key]; !ok || !sameValue(value, other) {
				return false
			}
		}
		return true
	case []interface{}:
		b, ok := b.([]interface{})
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !sameValue(a[i], b[i]) {
				return false
			}
		}
		return true
	}
	return a == b
}

func (r *ContextReconciler) updatePhase(op *contextOperation, phase kv1alpha1.ContextPhase, force bool) error {
	if op.kcontext.Status.Phase == phase && op.kcontext.Status.ObservedGeneration == op.kcontext.Generation && !force {
		op.logger.V(1).Info("Context phase is already up-to-date", "phase", phase)
		return nil
	}
	op.logger.V(1).Info("Updating phase", "newPhase", phase, "oldPhase", op.kcontext.Status.Phase, "force", force)
	op.kcontext.Status.Phase = phase
	op.kcontext.Status.ObservedGeneration = op.kcontext.Generation
	if err := r.Status().Update(op.ctx, op.kcontext); err != nil {
		return fmt.Errorf("could not update the Context status: %s", apiError(err))
	}
	return nil
}
