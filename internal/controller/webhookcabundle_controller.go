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
	"slices"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/mmohamed/managed-namespace/internal/certs"
)

// WebhookValidationPath is the admission path served by the manager for
// ManagedNamespaceConfiguration validation. It must match the
// +kubebuilder:webhook marker in internal/webhook/v1alpha1.
const WebhookValidationPath = "/validate-operator-medinvention-io-v1alpha1-managednamespaceconfiguration"

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingwebhookconfigurations,verbs=get;list;watch;update;patch

// WebhookCABundleReconciler injects the manager's self-signed CA into
// ValidatingWebhookConfigurations declaring the operator's validating webhook.
//
// It is only registered when the manager runs in self-signed mode (no external
// webhook certificates, e.g. no cert-manager): in that mode the manager
// generates its own CA at startup, serves the webhook with the matching leaf
// certificate and keeps the caBundle of its ValidatingWebhookConfiguration in
// sync. When certificates are provided (cert-manager mode), cert-manager's
// cainjector owns the caBundle and this controller is not registered.
type WebhookCABundleReconciler struct {
	client.Client
	Holder *certs.Holder
}

// isOurWebhook reports whether the given webhook entry belongs to this
// operator (matched by its validation path, carried by the service reference).
func isOurWebhook(wh admissionregistrationv1.ValidatingWebhook) bool {
	return wh.ClientConfig.Service != nil &&
		wh.ClientConfig.Service.Path != nil &&
		*wh.ClientConfig.Service.Path == WebhookValidationPath
}

// WebhookServiceDNSNames returns the DNS names the API server uses to reach
// the webhook served by the given ValidatingWebhookConfiguration: the
// <service>.<namespace>.svc and <service>.<namespace>.svc.cluster.local names
// of the webhook's clientConfig.service reference.
func WebhookServiceDNSNames(vwc *admissionregistrationv1.ValidatingWebhookConfiguration) []string {
	var names []string
	for _, wh := range vwc.Webhooks {
		if !isOurWebhook(wh) {
			continue
		}
		svc, ns := wh.ClientConfig.Service.Name, wh.ClientConfig.Service.Namespace
		if svc == "" || ns == "" {
			continue
		}
		names = append(names,
			fmt.Sprintf("%s.%s.svc", svc, ns),
			fmt.Sprintf("%s.%s.svc.cluster.local", svc, ns),
		)
	}
	return names
}

// Reconcile lists the ValidatingWebhookConfigurations, ensures the self-signed
// serving certificate covers the webhook service DNS names and injects the CA
// into the caBundle of every configuration declaring our webhook.
func (r *WebhookCABundleReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	log := logf.Log.WithName("webhookcabundle")

	var vwcList admissionregistrationv1.ValidatingWebhookConfigurationList
	if err := r.List(ctx, &vwcList); err != nil {
		log.Error(err, "Unable to list ValidatingWebhookConfigurations")
		return ctrl.Result{}, err
	}

	patched := 0
	for i := range vwcList.Items {
		vwc := &vwcList.Items[i]

		// Derive the DNS names the API server will use from this
		// configuration and make sure the serving certificate covers them.
		dnsNames := WebhookServiceDNSNames(vwc)
		ours := slices.ContainsFunc(vwc.Webhooks, isOurWebhook)
		if !ours {
			continue
		}

		bundle, err := r.Holder.Ensure(dnsNames, nil, certs.DefaultValidity)
		if err != nil {
			log.Error(err, "Unable to ensure self-signed webhook certificate",
				"validatingwebhookconfiguration", vwc.Name)
			return ctrl.Result{}, err
		}

		changed := false
		for j := range vwc.Webhooks {
			wh := &vwc.Webhooks[j]
			if !isOurWebhook(*wh) {
				continue
			}
			if string(wh.ClientConfig.CABundle) != string(bundle.CAPEM) {
				wh.ClientConfig.CABundle = bundle.CAPEM
				changed = true
			}
		}
		if !changed {
			continue
		}
		if err := r.Update(ctx, vwc); err != nil {
			log.Error(err, "Unable to inject CA bundle",
				"validatingwebhookconfiguration", vwc.Name)
			return ctrl.Result{}, err
		}
		patched++
		log.Info("Injected self-signed CA bundle into ValidatingWebhookConfiguration",
			"validatingwebhookconfiguration", vwc.Name)
	}

	_ = patched
	return ctrl.Result{}, nil
}

// SetupWithManager registers the reconciler with the manager.
func (r *WebhookCABundleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&admissionregistrationv1.ValidatingWebhookConfiguration{}).
		Named("webhookcabundle").
		Complete(r)
}
