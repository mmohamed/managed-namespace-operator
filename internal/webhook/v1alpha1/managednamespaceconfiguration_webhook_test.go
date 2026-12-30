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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
)

var _ = Describe("ManagedNamespaceConfiguration Webhook", func() {
	var (
		obj       *operatorv1alpha1.ManagedNamespaceConfiguration
		oldObj    *operatorv1alpha1.ManagedNamespaceConfiguration
		validator ManagedNamespaceConfigurationCustomValidator
	)

	BeforeEach(func() {
		obj = &operatorv1alpha1.ManagedNamespaceConfiguration{}
		oldObj = &operatorv1alpha1.ManagedNamespaceConfiguration{}
		validator = ManagedNamespaceConfigurationCustomValidator{}
		Expect(validator).NotTo(BeNil(), "Expected validator to be initialized")
		Expect(oldObj).NotTo(BeNil(), "Expected oldObj to be initialized")
		Expect(obj).NotTo(BeNil(), "Expected obj to be initialized")
	})

	Context("When creating or updating ManagedNamespaceConfiguration under Validating Webhook", func() {
		It("Should admit creation when the configuration is valid", func() {
			obj.Spec = operatorv1alpha1.ManagedNamespaceConfigurationSpec{
				Resources: []operatorv1alpha1.Resources{
					{
						Resource: operatorv1alpha1.Resource{
							Kind:       "ConfigMap",
							ApiVersion: "v1",
							Name:       "test",
						},
						Content: "data:\n  key: value\n",
					},
				},
				PSS: operatorv1alpha1.PSSConfiguration{
					Enforce: "restricted",
				},
				Callbacks: []operatorv1alpha1.Callbacks{
					{
						URI:    "https://example.com/hook",
						Method: "POST",
					},
				},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("Should warn but admit creation when the configuration contains privilege-sensitive kinds", func() {
			obj.Spec = operatorv1alpha1.ManagedNamespaceConfigurationSpec{
				Resources: []operatorv1alpha1.Resources{
					{
						Resource: operatorv1alpha1.Resource{
							Kind:       "ClusterRoleBinding",
							ApiVersion: "rbac.authorization.k8s.io/v1",
							Name:       "test",
						},
						Content: "roleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: ClusterRole\n  name: cluster-admin\nsubjects: []\n",
					},
				},
			}
			warnings, err := validator.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).NotTo(BeEmpty())
		})

		It("Should deny creation when a resource content is not valid YAML", func() {
			obj.Spec = operatorv1alpha1.ManagedNamespaceConfigurationSpec{
				Resources: []operatorv1alpha1.Resources{
					{
						Resource: operatorv1alpha1.Resource{
							Kind:       "ConfigMap",
							ApiVersion: "v1",
							Name:       "test",
						},
						Content: "a=b\n: :\n",
					},
				},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
		})

		It("Should deny creation when a PSS level is invalid", func() {
			obj.Spec = operatorv1alpha1.ManagedNamespaceConfigurationSpec{
				PSS: operatorv1alpha1.PSSConfiguration{
					Enforce: "rootless",
				},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
		})

		It("Should deny creation when a callback URI scheme is not http(s)", func() {
			obj.Spec = operatorv1alpha1.ManagedNamespaceConfigurationSpec{
				Callbacks: []operatorv1alpha1.Callbacks{
					{
						URI: "ftp://example.com/hook",
					},
				},
			}
			_, err := validator.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
		})

		It("Should deny update when the configuration becomes invalid", func() {
			obj.Spec = operatorv1alpha1.ManagedNamespaceConfigurationSpec{
				PSS: operatorv1alpha1.PSSConfiguration{
					Audit: "not-a-level",
				},
			}
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
		})

		It("Should let an invalid configuration be suspended, but not edited or resumed", func() {
			invalid := operatorv1alpha1.ManagedNamespaceConfigurationSpec{
				PSS: operatorv1alpha1.PSSConfiguration{Enforce: "rootless"},
			}
			oldObj.Spec = *invalid.DeepCopy()
			obj.Spec = *invalid.DeepCopy()

			By("suspending it without any other change")
			obj.Spec.Suspended = true
			_, err := validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())

			By("updating its metadata while it stays suspended")
			oldObj.Spec.Suspended = true
			_, err = validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).NotTo(HaveOccurred())

			By("changing its content while it is suspended")
			obj.Spec.PSS.Audit = "not-a-level"
			_, err = validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())

			By("resuming it while it is still invalid")
			obj.Spec = *invalid.DeepCopy()
			_, err = validator.ValidateUpdate(ctx, oldObj, obj)
			Expect(err).To(HaveOccurred())
		})

		It("Should allow deletion", func() {
			_, err := validator.ValidateDelete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
