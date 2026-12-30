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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
	"github.com/mmohamed/managed-namespace/internal/controller"
)

// These specs replay an operator upgrade that tightens the validation rules:
// configurations admitted by the previous version are already stored when the
// manager starts. They use a real manager on purpose. Its cached client and the
// admission webhook both take part in the auto-suspension, and a reconciler
// called directly with an uncached client exercises neither.
var _ = Describe("Configurations that became invalid after an upgrade", func() {
	const (
		count   = 10
		timeout = 20 * time.Second
	)

	newLegacy := func(name string) *operatorv1alpha1.ManagedNamespaceConfiguration {
		return &operatorv1alpha1.ManagedNamespaceConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
				Callbacks: []operatorv1alpha1.Callbacks{{URI: "https://example.com/hook", Timeout: "2m"}}, // above the 60s cap
			},
		}
	}
	dryRunCreate := func() error {
		return k8sClient.Create(ctx, newLegacy("probe"), client.DryRunAll)
	}

	DescribeTable("are suspended and reported as Degraded only",
		func(prefix string, webhookEnabled bool) {
			By("storing invalid configurations while the webhook is not registered")
			var registered admissionv1.ValidatingWebhookConfigurationList
			Expect(k8sClient.List(ctx, &registered)).To(Succeed())
			Expect(registered.Items).To(HaveLen(1))
			restore := func() {
				webhookConfiguration := registered.Items[0].DeepCopy()
				webhookConfiguration.ResourceVersion = ""
				webhookConfiguration.UID = ""
				Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, webhookConfiguration))).To(Succeed())
				Eventually(dryRunCreate, timeout).ShouldNot(Succeed())
			}
			Expect(k8sClient.Delete(ctx, registered.Items[0].DeepCopy())).To(Succeed())
			DeferCleanup(restore)
			Eventually(dryRunCreate, timeout).Should(Succeed())

			for i := range count {
				legacy := newLegacy(fmt.Sprintf("%s-%d", prefix, i))
				Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, legacy) })
				meta.SetStatusCondition(&legacy.Status.Conditions, metav1.Condition{
					Type: "Available", Status: metav1.ConditionTrue, Reason: "Available",
				})
				legacy.Status.LastSyncTime = metav1.Now()
				Expect(k8sClient.Status().Update(ctx, legacy)).To(Succeed())
			}
			if webhookEnabled {
				restore()
			}

			By("starting the upgraded configuration controller")
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:  scheme.Scheme,
				Metrics: metricsserver.Options{BindAddress: "0"},
				// each entry starts its own controller under the same name
				Controller: config.Controller{SkipNameValidation: new(true)},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect((&controller.ManagedNamespaceConfigurationReconciler{
				Client: mgr.GetClient(),
				Scheme: mgr.GetScheme(),
			}).SetupWithManager(mgr)).To(Succeed())
			mgrCtx, stop := context.WithCancel(ctx)
			stopped := make(chan error, 1)
			go func() { stopped <- mgr.Start(mgrCtx) }()
			DeferCleanup(func() {
				stop()
				Eventually(stopped, timeout).Should(Receive(BeNil()))
			})

			for i := range count {
				name := fmt.Sprintf("%s-%d", prefix, i)
				Eventually(func(g Gomega) {
					var got operatorv1alpha1.ManagedNamespaceConfiguration
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &got)).To(Succeed())
					g.Expect(got.Spec.Suspended).To(BeTrue(), "must be suspended")
					g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, "Degraded")).To(BeTrue(), "must be Degraded")
					g.Expect(meta.FindStatusCondition(got.Status.Conditions, "Available")).To(BeNil(), "must not stay Available")
				}, timeout, 200*time.Millisecond).Should(Succeed(), name)
			}
		},
		Entry("with the validating webhook enabled", "legacy-webhook", true),
		Entry("with the validating webhook disabled", "legacy-no-webhook", false),
	)
})
