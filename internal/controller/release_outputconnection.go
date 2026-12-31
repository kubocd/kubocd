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
	"encoding/json"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kubopackage"
	"maps"
	"slices"

	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// syncOwnedOutputConnectionGrants monotonically shrinks spec.allowedNamespaces on every Connection
// controlled by op.release against op.release.Spec.OutputAllowedNamespaces. It runs early in
// reconciliation so revocations and manually widened drift take effect immediately even when the
// Release is suspended, terminating, or failing, while never widening grants on stale spec.values
// before handleOutputConnection atomically refreshes values and grants together.
// Invalid allowlist entries fail closed by revoking grants to nil on the owned Connection.
func (r *ReleaseReconciler) syncOwnedOutputConnectionGrants(op *releaseOperation) ReconcileError {
	if !r.ConnectionsGate {
		return nil
	}
	listReader := client.Reader(r.Client)
	if !op.release.DeletionTimestamp.IsZero() {
		listReader = r.reader()
	}
	if listReader == nil {
		return nil
	}
	connections := &kv1alpha1.ConnectionList{}
	if err := listReader.List(op.ctx, connections, client.InNamespace(op.release.Namespace)); err != nil {
		if apierrors.IsNotFound(err) || absentKind(err) {
			return nil
		}
		return NewReconcileError(fmt.Errorf("could not list its Connections: %s", apiError(err)), false, "ConnectionAccess")
	}
	for i := range connections.Items {
		connection := &connections.Items[i]
		if !metav1.IsControlledBy(connection, op.release) {
			continue
		}
		if len(connection.Spec.AllowedNamespaces) == 0 {
			continue
		}
		var desired kv1alpha1.AllowedNamespaces
		if connection.Spec.OutputName != "" && len(op.release.Spec.OutputAllowedNamespaces) <= kv1alpha1.MaxOutputAllowedNamespaces {
			if raw, ok := op.release.Spec.OutputAllowedNamespaces[connection.Spec.OutputName]; ok {
				normalized, err := kv1alpha1.NormalizeAllowedNamespaces(raw)
				if err != nil {
					// Fail closed under stale CRDs: clear existing grants immediately.
					desired = nil
				} else {
					desired = normalized
				}
			}
		}
		var shrunk kv1alpha1.AllowedNamespaces
		if len(desired) > 0 {
			existing := make(map[string]struct{}, len(connection.Spec.AllowedNamespaces))
			for _, ns := range connection.Spec.AllowedNamespaces {
				existing[ns] = struct{}{}
			}
			for _, ns := range desired {
				if _, ok := existing[ns]; ok {
					shrunk = append(shrunk, ns)
				}
			}
		}
		if slices.Equal(connection.Spec.AllowedNamespaces, shrunk) {
			continue
		}
		patch := mergeFromWithUIDAndResourceVersion(connection)
		connection.Spec.AllowedNamespaces = shrunk
		if err := r.Patch(op.ctx, connection, patch); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return NewReconcileError(fmt.Errorf("error while syncing Connection grants: %s", apiError(err)), false, "ConnectionPatch")
		}
		op.logger.V(0).Info("Shrunk output Connection allowedNamespaces", "name", connection.Name, "output", connection.Spec.OutputName)
	}
	return nil
}

// ValidateOutputAllowedNamespacesSyntax validates Release.spec.outputAllowedNamespaces syntax and bounds.
func ValidateOutputAllowedNamespacesSyntax(release *kv1alpha1.Release) error {
	if len(release.Spec.OutputAllowedNamespaces) > kv1alpha1.MaxOutputAllowedNamespaces {
		return fmt.Errorf("spec.outputAllowedNamespaces exceeds the maximum of %d entries", kv1alpha1.MaxOutputAllowedNamespaces)
	}
	for _, outputName := range slices.Sorted(maps.Keys(release.Spec.OutputAllowedNamespaces)) {
		if err := kv1alpha1.ValidateAllowedNamespaces(release.Spec.OutputAllowedNamespaces[outputName]); err != nil {
			return fmt.Errorf("spec.outputAllowedNamespaces[%q]: %w", outputName, err)
		}
	}
	return nil
}

// ValidateOutputAllowedNamespacesAgainstOutputs validates syntax, bounds, and that every configured
// key matches a rendered package output name (including rejecting any key when renderedOutputs is nil or empty).
func ValidateOutputAllowedNamespacesAgainstOutputs(release *kv1alpha1.Release, renderedOutputs []*kubopackage.OutputRendered) error {
	if err := ValidateOutputAllowedNamespacesSyntax(release); err != nil {
		return err
	}
	declared := make(map[string]struct{}, len(renderedOutputs))
	for _, out := range renderedOutputs {
		declared[out.Name] = struct{}{}
	}
	for _, outputName := range slices.Sorted(maps.Keys(release.Spec.OutputAllowedNamespaces)) {
		if _, ok := declared[outputName]; !ok {
			return fmt.Errorf("spec.outputAllowedNamespaces: unknown output '%s'", outputName)
		}
	}
	return nil
}

func desiredOutputAllowedNamespaces(release *kv1alpha1.Release, outputName string) (kv1alpha1.AllowedNamespaces, error) {
	raw, ok := release.Spec.OutputAllowedNamespaces[outputName]
	if !ok {
		return nil, nil
	}
	return kv1alpha1.NormalizeAllowedNamespaces(raw)
}

func (r *ReleaseReconciler) handleOutputConnection(op *releaseOperation, connectionName string, outputRendered *kubopackage.OutputRendered) (*kv1alpha1.Connection, ReconcileError) {
	allowedNamespaces, err := desiredOutputAllowedNamespaces(op.release, outputRendered.Name)
	if err != nil {
		return nil, NewReconcileError(err, true, "InvalidOutputAllowedNamespaces")
	}
	connection := &kv1alpha1.Connection{}
	err = r.Get(op.ctx, types.NamespacedName{Name: connectionName, Namespace: op.release.Namespace}, connection)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, NewReconcileError(fmt.Errorf("could not get its Connection: %s", apiError(err)), false, "ConnectionAccess")
		}
		// Must create it
		op.outputConnectionK8sName[connectionName] = struct{}{} // Mark as non-orphan
		created, err := r.createConnection(op, outputRendered, allowedNamespaces, connectionName)
		if err != nil {
			return nil, NewReconcileError(err, false, "ConnectionCreate")
		}
		op.logger.V(0).Info("Created connection", "name", connectionName, "namespace", op.release.Namespace, "output", outputRendered.Name)
		r.Event(op.release, "Normal", "ConnectionCreated", fmt.Sprintf("Created Connection %q", connectionName))
		op.outputConnectionByName[outputRendered.Name] = kv1alpha1.ReleaseOutputConnection{
			Kind:      created.GetKind(),
			Name:      created.Name,
			Namespace: created.Namespace,
			Phase:     "",
			Message:   "",
		}
		return created, nil
	}
	if !metav1.IsControlledBy(connection, op.release) {
		//nolint:staticcheck // Kubernetes Kind name starts the message
		return nil, NewReconcileError(fmt.Errorf("Connection '%s' exists and is not controlled by this Release", connectionName), false, "ConnectionOwner")
	}
	// Connection exists and is controlled by this Release. Update if needed unless terminating.
	op.outputConnectionK8sName[connectionName] = struct{}{} // Mark as non-orphan
	if !connection.DeletionTimestamp.IsZero() {
		op.outputConnectionByName[outputRendered.Name] = kv1alpha1.ReleaseOutputConnection{
			Kind:      connection.GetKind(),
			Name:      connection.Name,
			Namespace: connection.Namespace,
			Phase:     "",
			Message:   "being removed",
		}
		return connection, nil
	}
	changed, err := patchConnection(r, op, connection, outputRendered, allowedNamespaces)
	if err != nil {
		return nil, NewReconcileError(err, false, "ConnectionPatch")
	}
	if changed {
		op.logger.V(0).Info("Connection updated", "name", connectionName, "namespace", op.release.Namespace, "output", outputRendered.Name)
	} else {
		op.logger.V(1).Info("Connection unchanged", "name", connectionName, "namespace", op.release.Namespace, "output", outputRendered.Name)
	}
	phase := connection.Status.Phase
	if phase == kv1alpha1.ConnectionPhaseReady && !connection.IsReady() {
		phase = ""
	}
	op.outputConnectionByName[outputRendered.Name] = kv1alpha1.ReleaseOutputConnection{
		Kind:      connection.GetKind(),
		Name:      connection.Name,
		Namespace: connection.Namespace,
		Phase:     phase,
		Message:   truncateStatusMessage(r.outputConnectionMessage(op, connection)),
	}
	return connection, nil
}

// outputConnectionMessage gives the reason why the output connection is not
// ready, computed again as its controller does, and nothing when its phase
// is READY (for its current generation) or empty. The message of its status
// is not read: it is free text, which can name properties of the values.
func (r *ReleaseReconciler) outputConnectionMessage(op *releaseOperation, connection *kv1alpha1.Connection) string {
	if connection.Status.Phase == "" || connection.IsReady() {
		return ""
	}
	if connection.Status.Phase == kv1alpha1.ConnectionPhaseReady {
		return ""
	}
	if err := kv1alpha1.ValidateAllowedNamespaces(connection.Spec.AllowedNamespaces); err != nil {
		return err.Error()
	}
	contract, err := findContract(op.ctx, r, connection)
	if err != nil {
		return err.Error()
	}
	if err := connectionError(contract, connection); err != nil {
		return err.Error()
	}
	return r.uncheckedConnection()
}

// uncheckedConnection is the message of an output connection that no
// controller checked against its contract yet.
func (r *ReleaseReconciler) uncheckedConnection() string {
	if r.ConnectionsGate {
		return "not checked yet"
	}
	return "not checked, as the connections feature gate is off"
}

func patchConnection(r *ReleaseReconciler, op *releaseOperation, connection *kv1alpha1.Connection, outputRendered *kubopackage.OutputRendered, allowedNamespaces kv1alpha1.AllowedNamespaces) (bool, error) {
	// Store original generation to detect changes
	originalGeneration := connection.Generation

	base := connection.DeepCopy()
	if len(allowedNamespaces) == 0 && len(base.Spec.AllowedNamespaces) == 0 {
		base.Spec.AllowedNamespaces = kv1alpha1.AllowedNamespaces{"_"}
	}
	patch := mergeFromWithUID(base)

	err := PopulateConnection(connection, outputRendered, allowedNamespaces)
	if err != nil {
		return false, fmt.Errorf("failed to populate its Connection: %w", err)
	}

	err = r.Patch(op.ctx, connection, patch)
	if err != nil {
		return false, fmt.Errorf("error while patching its Connection: %s", apiError(err))
	}
	return originalGeneration != connection.Generation, nil
}

func (r *ReleaseReconciler) createConnection(op *releaseOperation, outputRendered *kubopackage.OutputRendered, allowedNamespaces kv1alpha1.AllowedNamespaces, connectionName string) (*kv1alpha1.Connection, error) {
	connection := &kv1alpha1.Connection{}
	connection.SetName(connectionName)
	connection.SetNamespace(op.release.Namespace)
	err := PopulateConnection(connection, outputRendered, allowedNamespaces)
	if err != nil {
		return nil, fmt.Errorf("failed to populate its Connection: %w", err)
	}
	err = ctrl.SetControllerReference(op.release, connection, r.Scheme())
	if err != nil {
		return nil, fmt.Errorf("unable to set the owner reference of its Connection: %w", err)
	}
	if err = r.Create(op.ctx, connection); err != nil {
		return nil, fmt.Errorf("error while creating its Connection: %s", apiError(err))
	}
	return connection, nil
}

func PopulateConnection(connection *kv1alpha1.Connection, outputRendered *kubopackage.OutputRendered, allowedNamespaces kv1alpha1.AllowedNamespaces) error {
	valuesTxt, err := json.Marshal(outputRendered.Values)
	if err != nil {
		return fmt.Errorf("could not encode the values: %w", err)
	}
	connection.Spec.Values = &v1.JSON{Raw: valuesTxt}
	connection.Spec.Contract = outputRendered.Contract
	connection.Spec.Description = outputRendered.Description
	connection.Spec.Priority = outputRendered.Priority
	connection.Spec.OutputName = outputRendered.Name
	connection.Spec.AllowedNamespaces = slices.Clone(allowedNamespaces)
	return nil
}

func BuildConnectionName(releaseName, outputName string) string {
	return fmt.Sprintf("kcd-%s-%s", releaseName, outputName)
}
