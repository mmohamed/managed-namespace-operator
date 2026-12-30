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

package v1alpha1

import (
	"context"

	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
	"github.com/mmohamed/managed-namespace/internal/validation"
)

// nolint:unused
// log is for logging in this package.
var managednamespaceconfigurationlog = logf.Log.WithName("managednamespaceconfiguration-resource")

// SetupManagedNamespaceConfigurationWebhookWithManager registers the webhook for ManagedNamespaceConfiguration in the manager.
func SetupManagedNamespaceConfigurationWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &operatorv1alpha1.ManagedNamespaceConfiguration{}).
		WithValidator(&ManagedNamespaceConfigurationCustomValidator{}).
		Complete()
}

// TODO(user): EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: If you want to customise the 'path', use the flags '--defaulting-path' or '--validation-path'.
// +kubebuilder:webhook:path=/validate-operator-medinvention-io-v1alpha1-managednamespaceconfiguration,mutating=false,failurePolicy=fail,sideEffects=None,groups=operator.medinvention.io,resources=managednamespaceconfigurations,verbs=create;update,versions=v1alpha1,name=vmanagednamespaceconfiguration-v1alpha1.kb.io,admissionReviewVersions=v1

// ManagedNamespaceConfigurationCustomValidator struct is responsible for validating the ManagedNamespaceConfiguration resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type ManagedNamespaceConfigurationCustomValidator struct {
	// TODO(user): Add more fields as needed for validation
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type ManagedNamespaceConfiguration.
func (v *ManagedNamespaceConfigurationCustomValidator) ValidateCreate(_ context.Context, obj *operatorv1alpha1.ManagedNamespaceConfiguration) (admission.Warnings, error) {
	managednamespaceconfigurationlog.Info("Validation for ManagedNamespaceConfiguration upon creation", "name", obj.GetName())

	// Non-blocking security warnings for privilege-sensitive resource kinds
	// (RBAC, webhooks, tokens, secrets): the operator applies configuration
	// content with its own identity, so MNC-create permission delegates its
	// RBAC to the creator.
	return admission.Warnings(validation.DangerousResourceWarnings(obj.Spec)),
		validation.ToAggregate(validation.ValidateConfiguration(obj.Spec))
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type ManagedNamespaceConfiguration.
func (v *ManagedNamespaceConfigurationCustomValidator) ValidateUpdate(_ context.Context, oldObj, newObj *operatorv1alpha1.ManagedNamespaceConfiguration) (admission.Warnings, error) {
	managednamespaceconfigurationlog.Info("Validation for ManagedNamespaceConfiguration upon update", "name", newObj.GetName())

	// A configuration admitted by an older operator can violate rules that were
	// tightened since. It must still be possible to suspend it, otherwise this
	// webhook would reject the controller's own auto-suspension.
	if onlySuspends(oldObj, newObj) {
		return nil, nil
	}

	return admission.Warnings(validation.DangerousResourceWarnings(newObj.Spec)),
		validation.ToAggregate(validation.ValidateConfiguration(newObj.Spec))
}

// onlySuspends reports whether an update leaves the configuration suspended
// without changing anything else in its spec. Such an update is safe whatever
// the content is: a suspended configuration is never applied, and resuming it
// or editing its content goes through the full validation.
func onlySuspends(oldObj, newObj *operatorv1alpha1.ManagedNamespaceConfiguration) bool {
	if !newObj.Spec.Suspended {
		return false
	}
	expected := oldObj.Spec.DeepCopy()
	expected.Suspended = true
	return equality.Semantic.DeepEqual(*expected, newObj.Spec)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type ManagedNamespaceConfiguration.
func (v *ManagedNamespaceConfigurationCustomValidator) ValidateDelete(_ context.Context, obj *operatorv1alpha1.ManagedNamespaceConfiguration) (admission.Warnings, error) {
	managednamespaceconfigurationlog.Info("Validation for ManagedNamespaceConfiguration upon deletion", "name", obj.GetName())

	return nil, nil
}
