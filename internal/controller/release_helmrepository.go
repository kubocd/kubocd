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
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// waitHelmRepository is the message of a Release that waits for its HelmRepository.
const waitHelmRepository = "Wait Helm Repository"

// packageRevisionAnnotation holds, on a HelmRepository, the revision of the
// package whose charts it serves.
const packageRevisionAnnotation = "kubocd.kubotal.io/package-revision"

// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=helmrepositories,verbs=get;list;watch;create;patch;delete

// handleHelmRepository returns the HelmRepository of the Release once ready,
// or otherwise the message of the wait. A HelmRepository that serves another
// revision of the package is deleted, and created again by a later pass, so
// that Flux reads the new index at once.
func (r *ReleaseReconciler) handleHelmRepository(op *releaseOperation, revision string, repoUrl string) (*sourcev1.HelmRepository, string, ReconcileError) {
	// Fetch associated HelmRepository
	helmRepository := &sourcev1.HelmRepository{}
	err := r.Get(op.ctx, types.NamespacedName{Name: op.helmRepositoryName, Namespace: op.release.Namespace}, helmRepository)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, "", NewReconcileError(fmt.Errorf("could not get HelmRepository '%s': %s", op.helmRepositoryName, apiError(err)), false, "HelmRepositoryAccess")
		}
		// Must create it
		op.logger.V(0).Info("Will create associated HelmRepository", "name", op.helmRepositoryName, "namespace", op.release.Namespace)
		err := r.createHelmRepository(op, revision, repoUrl)
		if err != nil {
			return nil, "", NewReconcileError(err, false, "HelmRepositoryCreateFailed")
		}
		r.Event(op.release, "Normal", "HelmRepositoryCreated", fmt.Sprintf("Created HelmRepository %q", op.helmRepositoryName))
		// Caller will Requeue
		return nil, waitHelmRepository, nil
	}
	if !metav1.IsControlledBy(helmRepository, op.release) {
		return nil, "", NewReconcileError(fmt.Errorf("HelmRepository '%s' exists and is not controlled by this Release", op.helmRepositoryName),
			false, "HelmRepositoryOwner")
	}
	// Helm repo exists
	if !helmRepository.DeletionTimestamp.IsZero() {
		// Its deletion, once Flux removes its finalizer, reconciles the Release again
		return nil, waitHelmRepository, nil
	}
	if helmRepository.GetAnnotations()[packageRevisionAnnotation] != revision {
		op.logger.V(0).Info("Will delete associated HelmRepository as content have changed", "name", op.helmRepositoryName, "namespace", op.release.Namespace)
		err := r.Delete(op.ctx, helmRepository, client.Preconditions{UID: &helmRepository.UID})
		if apierrors.IsNotFound(err) {
			// Deleted by an earlier pass, which the cache does not show yet
			return nil, waitHelmRepository, nil
		}
		if err != nil {
			return nil, "", NewReconcileError(fmt.Errorf("error while deleting HelmRepository '%s': %s", op.helmRepositoryName, apiError(err)), false, "HelmRepositoryDeleteFailed")
		}
		r.Event(op.release, "Normal", "HelmRepositoryDeleted", fmt.Sprintf("Delete HelmRepository %q for content change", op.helmRepositoryName))
		//
		// Caller will Requeue,
		return nil, waitHelmRepository, nil
	}

	changed, err := r.patchHelmRepository(op, helmRepository, repoUrl)
	if err != nil {
		return nil, "", NewReconcileError(err, false, "HelmRepositoryPatchFailed")
	}
	if changed {
		op.logger.V(0).Info("Helm repository updated", "name", op.helmRepositoryName, "namespace", op.release.Namespace)
	} else {
		op.logger.V(1).Info("Helm repository unchanged", "name", op.ociRepositoryName, "namespace", op.release.Namespace)
	}

	statusByType := buildConditionStatusByType(helmRepository.Status.Conditions, "HelmRepository", op.helmRepositoryName, op.logger)
	if staleReady(helmRepository.Status.Conditions, helmRepository.Status.ObservedGeneration, helmRepository.Generation) {
		delete(statusByType, "Ready")
	}

	if statusByType["Ready"] != metav1.ConditionTrue {
		readyCondition, ok := statusByType["Ready"]
		if !ok || readyCondition == metav1.ConditionUnknown {
			//  Caller will requeue, waiting for Helm
			return nil, waitHelmRepository, nil
		}
		if readyCondition == metav1.ConditionFalse {
			// Flux retries on its own, and its change of status reconciles the Release
			return nil, notReadySource("HelmRepository", op.helmRepositoryName, helmRepository.Status.Conditions), nil
		}
		// Something wrong with Helm repo
		return nil, "", NewReconcileError(fmt.Errorf("invalid status '%s' for Ready condition on HelmRepository '%s'", statusByType["Ready"], op.helmRepositoryName), true, "HelmRepositoryNotReady")
	}
	if helmRepository.Status.Artifact == nil {
		//return nil, NewReconcileError(fmt.Errorf("null status.artifact on HelmRepository '%s'", name), false, "HelmRepositoryNotReady")
		//  Caller will requeue, waiting for Helm
		return nil, waitHelmRepository, nil
	}
	return helmRepository, "", nil
}

func PopulateHelmRepository(helmRepository *sourcev1.HelmRepository, release *kv1alpha1.Release, repoUrl string) {
	// As helmRepository is rebuild on change, we don't need a short value. So take the package one.
	helmRepository.Spec.Interval = clampMinInterval(release.Spec.Package.Interval.MetaV1())
	helmRepository.Spec.URL = repoUrl
}

func (r *ReleaseReconciler) createHelmRepository(op *releaseOperation, revision string, repoUrl string) error {
	helmRepository := &sourcev1.HelmRepository{}
	helmRepository.SetName(op.helmRepositoryName)
	helmRepository.SetNamespace(op.release.Namespace)
	helmRepository.SetAnnotations(map[string]string{packageRevisionAnnotation: revision})
	PopulateHelmRepository(helmRepository, op.release, repoUrl)
	err := ctrl.SetControllerReference(op.release, helmRepository, r.Scheme())
	if err != nil {
		return fmt.Errorf("unable to set owner reference on HelmRepository '%s': %w", op.helmRepositoryName, err)
	}
	if err = r.Create(op.ctx, helmRepository); err != nil {
		return fmt.Errorf("error while creating associated HelmRepository '%s': %s", op.helmRepositoryName, apiError(err))
	}
	return nil
}

func (r *ReleaseReconciler) patchHelmRepository(op *releaseOperation, helmRepository *sourcev1.HelmRepository, repoUrl string) (bool, error) {
	originalGeneration := helmRepository.Generation
	patch := mergeFromWithUID(helmRepository)
	PopulateHelmRepository(helmRepository, op.release, repoUrl)
	err := r.Patch(op.ctx, helmRepository, patch)
	if err != nil {
		return false, fmt.Errorf("error while patching HelmRepository '%s': %s", helmRepository.Name, apiError(err))
	}
	return originalGeneration != helmRepository.Generation, nil
}
