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
	"crypto/x509"
	"encoding/pem"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/mmohamed/managed-namespace/internal/certs"
)

var _ = Describe("WebhookCABundleReconciler", func() {
	var (
		reconciler *WebhookCABundleReconciler
		holder     *certs.Holder
	)

	BeforeEach(func() {
		holder = certs.NewHolder(nil)
		reconciler = &WebhookCABundleReconciler{
			Client: k8sClient,
			Holder: holder,
		}
	})

	afterEach := func(vwcName string) {
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		vwc.Name = vwcName
		_ = k8sClient.Delete(context.Background(), vwc)
	}

	It("should inject the self-signed CA into a ValidatingWebhookConfiguration", func() {
		vwcName := "test-ca-injection"
		webhookPath := WebhookValidationPath
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: vwcName},
			Webhooks: []admissionregistrationv1.ValidatingWebhook{{
				Name:                    "test.kb.io",
				AdmissionReviewVersions: []string{"v1"},
				SideEffects: func() *admissionregistrationv1.SideEffectClass {
					s := admissionregistrationv1.SideEffectClassNone
					return &s
				}(),
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Name:      "managed-namespace-webhook-service",
						Namespace: "managed-namespace-system",
						Path:      &webhookPath,
					},
				},
				FailurePolicy: func() *admissionregistrationv1.FailurePolicyType { p := admissionregistrationv1.Fail; return &p }(),
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"operator.medinvention.io"},
						APIVersions: []string{"v1alpha1"},
						Resources:   []string{"managednamespaceconfigurations"},
					},
				}},
			}},
		}
		Expect(k8sClient.Create(context.Background(), vwc)).To(Succeed())
		defer afterEach(vwcName)

		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())

		// The caBundle must have been injected with the holder's CA.
		Eventually(func() string {
			var got admissionregistrationv1.ValidatingWebhookConfiguration
			if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(vwc), &got); err != nil {
				return ""
			}
			if len(got.Webhooks) == 0 {
				return ""
			}
			return string(got.Webhooks[0].ClientConfig.CABundle)
		}).Should(Equal(string(holder.Current().CAPEM)))

		// The injected CA must actually validate the served leaf certificate
		// for the webhook service DNS names.
		bundle := holder.Current()
		leaf, err := x509.ParseCertificate(bundle.Leaf.Certificate[0])
		Expect(err).NotTo(HaveOccurred())
		caBlock, _ := pem.Decode(bundle.CAPEM)
		Expect(caBlock).NotTo(BeNil())
		caCert, err := x509.ParseCertificate(caBlock.Bytes)
		Expect(err).NotTo(HaveOccurred())
		pool := x509.NewCertPool()
		pool.AddCert(caCert)
		_, err = leaf.Verify(x509.VerifyOptions{
			DNSName: "managed-namespace-webhook-service.managed-namespace-system.svc",
			Roots:   pool,
		})
		Expect(err).NotTo(HaveOccurred())
	})

	It("should leave foreign ValidatingWebhookConfigurations untouched", func() {
		vwcName := "test-ca-foreign"
		failurePolicy := admissionregistrationv1.Fail
		sideEffects := admissionregistrationv1.SideEffectClassNone
		foreignPath := "/validate-other-example-com-v1-foo"
		vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: vwcName},
			Webhooks: []admissionregistrationv1.ValidatingWebhook{{
				Name:                    "foreign.kb.io",
				AdmissionReviewVersions: []string{"v1"},
				SideEffects:             &sideEffects,
				FailurePolicy:           &failurePolicy,
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					Service: &admissionregistrationv1.ServiceReference{
						Name:      "other-service",
						Namespace: "other-namespace",
						Path:      &foreignPath,
					},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{{
					Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{"other.example.com"},
						APIVersions: []string{"v1"},
						Resources:   []string{"foos"},
					},
				}},
			}},
		}
		Expect(k8sClient.Create(context.Background(), vwc)).To(Succeed())
		defer afterEach(vwcName)

		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{})
		Expect(err).NotTo(HaveOccurred())

		var got admissionregistrationv1.ValidatingWebhookConfiguration
		Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(vwc), &got)).To(Succeed())
		Expect(got.Webhooks[0].ClientConfig.CABundle).To(BeEmpty())
	})
})
