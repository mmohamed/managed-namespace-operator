/*
Copyright 2026.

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
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
	"github.com/mmohamed/managed-namespace/internal/validation"
)

// ManagedNamespaceConfigurationReconciler reconciles a ManagedNamespaceConfiguration object
type ManagedNamespaceConfigurationReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// Definitions to manage status conditions
const (
	// typeAvailableManagedNamespaceConfiguration represents the status of the ManagedNamespaceConfiguration reconciliation
	typeAvailableManagedNamespaceConfiguration = "Available"
	// typeDegradedManagedNamespaceConfiguration represents the status used when the ManagedNamespaceConfiguration has encountered an error
	typeDegradedManagedNamespaceConfiguration = "Degraded"
)

// +kubebuilder:rbac:groups=operator.medinvention.io,resources=managednamespaceconfigurations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=operator.medinvention.io,resources=managednamespaceconfigurations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=operator.medinvention.io,resources=managednamespaceconfigurations/finalizers,verbs=update

func (r *ManagedNamespaceConfigurationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reconcileTotal.WithLabelValues(controllerManagedNamespaceConfiguration).Inc()
	err := r.reconcile(ctx, req)
	if err != nil {
		reconcileErrors.WithLabelValues(controllerManagedNamespaceConfiguration).Inc()
	}
	return ctrl.Result{}, err
}

func (r *ManagedNamespaceConfigurationReconciler) reconcile(ctx context.Context, req ctrl.Request) error {
	log := logf.FromContext(ctx)
	log.Info("Starting reconciliation")

	// Fetch the ManagedNamespaceConfiguration instance
	var managedNamespaceConfiguration operatorv1alpha1.ManagedNamespaceConfiguration
	if err := r.Get(ctx, req.NamespacedName, &managedNamespaceConfiguration); err != nil {
		if apierrors.IsNotFound(err) {
			log.Error(err, "ManagedNamespaceConfiguration not found, Ignoring...")
			return client.IgnoreNotFound(err)
		}
		log.Error(err, "Failed to get ManagedNamespaceConfiguration")
		return err
	}

	if managedNamespaceConfiguration.Spec.Suspended {
		return nil
	}

	// validate the configuration using the shared validation rules
	// (same rules enforced by the validating webhook at admission time)
	if errs := validation.ValidateConfiguration(managedNamespaceConfiguration.Spec); len(errs) > 0 {
		log.Error(validation.ToAggregate(errs), "Invalid ManagedNamespaceConfiguration", "name", req.NamespacedName)

		// Suspend the invalid configuration first so the ManagedNamespace
		// controller stops applying it, then record the status. Suspending
		// first and re-fetching before the status write avoids a
		// resourceVersion conflict between the spec patch and the status
		// update, which previously could leave an invalid configuration
		// un-suspended (e.g. a configuration that became invalid only after an
		// operator upgrade that tightened the validation rules).
		if specErr := r.Patch(ctx, &managedNamespaceConfiguration, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"suspended": true}}`))); specErr != nil {
			log.Error(specErr, "Failed to suspend invalid ManagedNamespaceConfiguration")
			return specErr
		}
		// re-fetch to pick up the new resourceVersion before the status write
		if err := r.Get(ctx, req.NamespacedName, &managedNamespaceConfiguration); err != nil {
			log.Error(err, "Failed to re-fetch ManagedNamespaceConfiguration")
			return err
		}

		// Update status condition to reflect the error. Following Kubernetes
		// API conventions, a problem-type condition is True when present.
		meta.SetStatusCondition(&managedNamespaceConfiguration.Status.Conditions, metav1.Condition{
			Type:    typeDegradedManagedNamespaceConfiguration,
			Status:  metav1.ConditionTrue,
			Reason:  "ReconciliationError",
			Message: fmt.Sprintf("Invalid ManagedNamespaceConfiguration %s resources, check logs", req.NamespacedName),
		})
		// A configuration that became invalid may still carry a stale Available
		// condition from a previous valid generation: remove it so the status
		// is not self-contradictory (Available=True alongside Degraded=True).
		meta.RemoveStatusCondition(&managedNamespaceConfiguration.Status.Conditions, typeAvailableManagedNamespaceConfiguration)
		managedNamespaceConfiguration.Status.ObservedGeneration = managedNamespaceConfiguration.Generation
		managedNamespaceConfiguration.Status.LastSyncTime = metav1.Now()
		if statusErr := r.Status().Update(ctx, &managedNamespaceConfiguration); statusErr != nil {
			log.Error(statusErr, "Failed to update ManagedNamespaceConfiguration status")
			return statusErr
		}
		return nil
	}

	// Consolidate the status in a single write.
	meta.SetStatusCondition(&managedNamespaceConfiguration.Status.Conditions, metav1.Condition{
		Type:    typeAvailableManagedNamespaceConfiguration,
		Status:  metav1.ConditionTrue,
		Reason:  "Available",
		Message: "Reconciling done with success",
	})
	managedNamespaceConfiguration.Status.ObservedGeneration = managedNamespaceConfiguration.Generation
	managedNamespaceConfiguration.Status.LastSyncTime = metav1.Now()
	if err := r.Status().Update(ctx, &managedNamespaceConfiguration); err != nil {
		log.Error(err, "Failed to update ManagedNamespaceConfiguration status")
		return err
	}

	log.Info(fmt.Sprintf("ManagedNamespaceConfiguration '%s' is valid", req.NamespacedName))

	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ManagedNamespaceConfigurationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithEventFilter(predicate.GenerationChangedPredicate{}).
		For(&operatorv1alpha1.ManagedNamespaceConfiguration{}).
		Named(controllerManagedNamespaceConfiguration).
		Complete(r)
}
