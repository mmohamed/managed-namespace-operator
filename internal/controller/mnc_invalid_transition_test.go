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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
)

var _ = Describe("ManagedNamespaceConfiguration becoming invalid", func() {
	It("suspends it, reports Degraded and clears the stale Available condition", func() {
		ctx := context.Background()
		const name = "transition-config"
		key := types.NamespacedName{Name: name}

		r := &ManagedNamespaceConfigurationReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}

		By("creating a valid configuration and reconciling it to Available")
		cfg := &operatorv1alpha1.ManagedNamespaceConfiguration{ObjectMeta: metav1.ObjectMeta{Name: name}}
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cfg) })
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, cfg)).To(Succeed())
		Expect(meta.FindStatusCondition(cfg.Status.Conditions, "Available")).NotTo(BeNil())

		By("mutating its spec so it becomes invalid under the validation rules")
		cfg.Spec.PSS = operatorv1alpha1.PSSConfiguration{Enforce: "rootless"} // not a valid PSS level
		Expect(k8sClient.Update(ctx, cfg)).To(Succeed())

		By("reconciling the now-invalid configuration")
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, key, cfg)).To(Succeed())
		Expect(cfg.Spec.Suspended).To(BeTrue(), "an invalid configuration must be auto-suspended")
		Expect(meta.FindStatusCondition(cfg.Status.Conditions, "Degraded")).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(cfg.Status.Conditions, "Degraded")).To(BeTrue())
		Expect(meta.FindStatusCondition(cfg.Status.Conditions, "Available")).
			To(BeNil(), "the stale Available condition must be cleared when the configuration is invalid")
	})
})
