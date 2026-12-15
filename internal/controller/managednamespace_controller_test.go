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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.yaml.in/yaml/v2"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// callbackServer is a local HTTP server used by the callback tests instead of
// an external endpoint, so the test suite is hermetic and deterministic.
var callbackServer *httptest.Server

// permissiveTransport bypasses the callback SSRF filter (which blocks
// loopback) so the callback tests can reach the local callbackServer.
var permissiveTransport = &http.Transport{Proxy: http.ProxyFromEnvironment}

// minimalResourceContent is a minimal valid resource content used by several
// tests (the applied content is merged into the managed object).
const minimalResourceContent = "data:\n  key: value\n"

var _ = Describe("ManagedNamespace Controller", Ordered, func() {
	BeforeAll(func() {
		callbackServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	})
	AfterAll(func() {
		if callbackServer != nil {
			callbackServer.Close()
		}
	})

	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"
		const resourceAnnotation = "test-annotation"
		const resourceLabel = "test-label"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name: resourceName,
		}
		managednamespaceconfiguration := &operatorv1alpha1.ManagedNamespaceConfiguration{}
		managednamespace := &operatorv1alpha1.ManagedNamespace{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind ManagedNamespace and ManagedNamespaceConfiguration")

			err := k8sClient.Get(ctx, typeNamespacedName, managednamespaceconfiguration)
			if err != nil && errors.IsNotFound(err) {

				resourceRoleBindingContent, _ := yaml.Marshal(map[string]any{
					"roleRef": map[string]any{
						"kind":     "ClusterRole",
						"name":     "cluster-admin",
						"apiGroup": "rbac.authorization.k8s.io",
					},
					"subjects": []map[string]any{
						{
							"kind": "Group",
							"name": "project-group",
						},
					},
				})

				resourceConfigMapContent, _ := yaml.Marshal(map[string]any{
					"metadata": map[string]any{
						"annotations": map[string]any{
							"annotations/description": "annotation-content",
						},
						"labels": map[string]any{
							"labels/description": "labels-content",
						},
					},
					"data": map[string]any{
						"dbname": "dbname-__TARGET__",
						"path":   "/",
					},
				})

				resourceClusterRoleContent, _ := yaml.Marshal(map[string]any{
					"metadata": map[string]any{
						"labels": map[string]any{
							"labels/description": "labels-content",
						},
					},
					"rules": []map[string]any{
						{
							"apiGroups": []string{""},
							"resources": []string{"nodes"},
							"verbs":     []string{"get"},
						},
					},
				})
				resourceConfig := &operatorv1alpha1.ManagedNamespaceConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: resourceName,
					},
					Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
						Suspended: false,
						PSS: operatorv1alpha1.PSSConfiguration{
							Enforce:     "restricted",
							WarnVersion: "latest",
						},
						Resources: []operatorv1alpha1.Resources{
							{
								Resource: operatorv1alpha1.Resource{
									Kind:       "RoleBinding",
									ApiVersion: "rbac.authorization.k8s.io/v1",
									Name:       "admin-rolebiding",
								},
								Content: string(resourceRoleBindingContent),
							},
							{
								Resource: operatorv1alpha1.Resource{
									Kind:       "ConfigMap",
									ApiVersion: "v1",
									Name:       "mn-configmap",
									Namespace:  "default",
								},
								Content: string(resourceConfigMapContent),
							},
							{
								Resource: operatorv1alpha1.Resource{
									Kind:       "ClusterRole",
									ApiVersion: "rbac.authorization.k8s.io/v1",
									Name:       "mn-node-cluster-role",
								},
								Content: string(resourceClusterRoleContent),
							},
						},
						Callbacks: []operatorv1alpha1.Callbacks{
							{
								URI:          callbackServer.URL + "?target=__TARGET__",
								Method:       "GET",
								SuccessCodes: []int{200, 201},
								Headers: []operatorv1alpha1.HTTPHeader{
									{
										Name:  "CUSTOM_HTTP_HEADER",
										Value: "custom-http-header-value",
									},
									{
										Name:  "CUSTOM_HTTP_HEADER_WITH_TARGET",
										Value: "custom-http-header-value-__TARGET__",
									},
								},
							},
						},
					},
				}
				Expect(k8sClient.Create(ctx, resourceConfig)).To(Succeed())
			}

			err = k8sClient.Get(ctx, typeNamespacedName, managednamespace)
			if err != nil && errors.IsNotFound(err) {
				resource := &operatorv1alpha1.ManagedNamespace{
					ObjectMeta: metav1.ObjectMeta{
						Name:        resourceName,
						Labels:      map[string]string{resourceLabel: resourceName, "pod-security.kubernetes.io/audit": "baseline"},
						Annotations: map[string]string{resourceAnnotation: resourceName},
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resourceConfig := &operatorv1alpha1.ManagedNamespaceConfiguration{}
			err := k8sClient.Get(ctx, typeNamespacedName, resourceConfig)
			Expect(err).NotTo(HaveOccurred())

			resource := &operatorv1alpha1.ManagedNamespace{}
			err = k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance ManagedNamespace and ManagedNamespaceConfiguration")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			controllerReconciler := &ManagedNamespaceReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				CallbackTransport: permissiveTransport,
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// check namespace creation
			namespace := &corev1.Namespace{}
			errNS := k8sClient.Get(ctx, typeNamespacedName, namespace)
			Expect(errNS).NotTo(HaveOccurred())

			refferedTo, found := namespace.Annotations[referredAnnotation]
			Expect(found).To(BeTrue())
			Expect(refferedTo).To(Equal(resourceName))

			namespaceAnnotation, found := namespace.Annotations[resourceAnnotation]
			Expect(found).To(BeTrue())
			Expect(namespaceAnnotation).To(Equal(resourceName))

			namespaceLabel, found := namespace.Labels[resourceLabel]
			Expect(found).To(BeTrue())
			Expect(namespace.Labels).To(HaveLen(5))
			Expect(namespace.Labels).To(HaveKeyWithValue(managedNamespaceUserNamespaceLabel, "true"))
			Expect(namespace.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/enforce", "restricted"))
			Expect(namespace.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/warn-version", "latest"))
			Expect(namespace.Labels).NotTo(HaveKey("pod-security.kubernetes.io/audit"))
			Expect(namespaceLabel).To(Equal(resourceName))

			rolebinding := &rbac.RoleBinding{}
			errRB := k8sClient.Get(ctx, types.NamespacedName{
				Name:      "admin-rolebiding-" + resourceName,
				Namespace: resourceName,
			}, rolebinding)
			Expect(errRB).NotTo(HaveOccurred())

			managedNamespaceAnnotationContent, found := rolebinding.Annotations[managedNamespaceAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceAnnotationContent).To(Equal(resourceName))

			managedNamespaceConfigurationAnnotationContent, found := rolebinding.Annotations[managedNamespaceConfigurationAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceConfigurationAnnotationContent).To(Equal(resourceName))

			managedNamespaceResourceAnnotationContent, found := rolebinding.Annotations[managedNamespaceResourceAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceResourceAnnotationContent).To(Equal("rbac.authorization.k8s.io/v1/RoleBinding/admin-rolebiding"))

			Expect(rolebinding.RoleRef.Kind).To(Equal("ClusterRole"))
			Expect(rolebinding.RoleRef.Name).To(Equal("cluster-admin"))
			Expect(rolebinding.RoleRef.APIGroup).To(Equal("rbac.authorization.k8s.io"))

			// check owner ref
			Expect(rolebinding.GetOwnerReferences()).To(HaveLen(1))
			Expect(rolebinding.GetOwnerReferences()[0].Kind).To(Equal("ManagedNamespace"))
			Expect(rolebinding.GetOwnerReferences()[0].Name).To(Equal(resourceName))

			// check configmap in default namespace
			configmap := &corev1.ConfigMap{}
			errCM := k8sClient.Get(ctx, types.NamespacedName{
				Name:      "mn-configmap-" + resourceName,
				Namespace: "default",
			}, configmap)
			Expect(errCM).NotTo(HaveOccurred())

			managedNamespaceAnnotationContent, found = configmap.Annotations[managedNamespaceAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceAnnotationContent).To(Equal(resourceName))

			managedNamespaceConfigurationAnnotationContent, found = configmap.Annotations[managedNamespaceConfigurationAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceConfigurationAnnotationContent).To(Equal(resourceName))

			managedNamespaceResourceAnnotationContent, found = configmap.Annotations[managedNamespaceResourceAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceResourceAnnotationContent).To(Equal("v1/ConfigMap/mn-configmap"))

			// check owner ref
			Expect(configmap.GetOwnerReferences()).To(HaveLen(1))
			Expect(configmap.GetOwnerReferences()[0].Kind).To(Equal("ManagedNamespace"))
			Expect(configmap.GetOwnerReferences()[0].Name).To(Equal(resourceName))

			// check data
			Expect(configmap.Data["dbname"]).To(Equal("dbname-" + resourceName))

			// check clusterrole
			clusterrole := &rbac.ClusterRole{}
			errCR := k8sClient.Get(ctx, types.NamespacedName{
				Name: "mn-node-cluster-role-" + resourceName,
			}, clusterrole)
			Expect(errCR).NotTo(HaveOccurred())

			managedNamespaceAnnotationContent, found = clusterrole.Annotations[managedNamespaceAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceAnnotationContent).To(Equal(resourceName))

			managedNamespaceConfigurationAnnotationContent, found = clusterrole.Annotations[managedNamespaceConfigurationAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceConfigurationAnnotationContent).To(Equal(resourceName))

			managedNamespaceResourceAnnotationContent, found = clusterrole.Annotations[managedNamespaceResourceAnnotation]
			Expect(found).To(BeTrue())
			Expect(managedNamespaceResourceAnnotationContent).To(Equal("rbac.authorization.k8s.io/v1/ClusterRole/mn-node-cluster-role"))

			// check status
			resource := &operatorv1alpha1.ManagedNamespace{}
			err = k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			Expect(resource.Status.Conditions).To(HaveLen(1))
			var conditions []metav1.Condition
			Expect(resource.Status.Conditions).To(ContainElement(
				HaveField("Type", Equal("Available")), &conditions))
			Expect(conditions).To(HaveLen(1))
			Expect(conditions[0].Status).To(Equal(metav1.ConditionTrue))
			Expect(conditions[0].Reason).To(Equal("Available"))

			// check new status fields
			Expect(resource.Status.ObservedGeneration).To(Equal(resource.Generation))
			Expect(resource.Status.ResourcesReady).NotTo(BeNil())
			Expect(*resource.Status.ResourcesReady).To(Equal(int32(3)))
			Expect(resource.Status.LastSyncTime.Time.IsZero()).To(BeFalse())

			resourceConfig := &operatorv1alpha1.ManagedNamespaceConfiguration{}
			err = k8sClient.Get(ctx, typeNamespacedName, resourceConfig)
			Expect(err).NotTo(HaveOccurred())
			// only managed namespace are reconciled
			Expect(resourceConfig.Status.Conditions).To(BeEmpty())

			// Update config
			resourceConfigMapContent, _ := yaml.Marshal(map[string]any{
				"data": map[string]any{
					"dbname": "dbname",
					"path":   "/",
				},
			})
			resourceConfig.Spec.Resources[1].Content = string(resourceConfigMapContent)

			Expect(k8sClient.Update(ctx, resourceConfig)).To(Succeed())

			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			errCM = k8sClient.Get(ctx, types.NamespacedName{
				Name:      "mn-configmap-" + resourceName,
				Namespace: "default",
			}, configmap)
			Expect(errCM).NotTo(HaveOccurred())

			// check data
			Expect(configmap.Data["dbname"]).To(Equal("dbname"))
		})
	})

	Context("When a managed namespace misses the user-namespace label", func() {
		const convergenceResourceName = "convergence-label-resource"

		It("should re-apply the label on the existing namespace", func() {
			ctx := context.Background()
			nsName := types.NamespacedName{Name: convergenceResourceName}

			By("pre-creating the namespace without the operator label (as an older version would have left it)")
			namespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: convergenceResourceName,
					Annotations: map[string]string{
						referredAnnotation: convergenceResourceName,
					},
				},
			}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())

			By("creating the ManagedNamespace and reconciling it")
			managedNamespace := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: convergenceResourceName,
				},
			}
			Expect(k8sClient.Create(ctx, managedNamespace)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				CallbackTransport: permissiveTransport,
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: nsName,
			})
			Expect(err).NotTo(HaveOccurred())

			By("checking the label has been re-applied on the namespace")
			reFetched := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, nsName, reFetched)).To(Succeed())
			Expect(reFetched.Labels).To(HaveKeyWithValue(managedNamespaceUserNamespaceLabel, "true"))

			By("cleaning up")
			Expect(k8sClient.Delete(ctx, managedNamespace)).To(Succeed())
			Expect(k8sClient.Delete(ctx, reFetched)).To(Succeed())
		})
	})

	Context("When the ManagedNamespace name matches an existing unmanaged namespace", func() {
		It("should surface the conflict as a Degraded condition on the ManagedNamespace", func() {
			ctx := context.Background()
			// unique per spec: envtest has no namespace controller, so a deleted
			// namespace stays Terminating and cannot be re-created under the
			// same name
			const shadowedName = "shadowed-conflict-resource"
			shadowedTypeName := types.NamespacedName{Name: shadowedName}

			By("pre-creating a namespace with the ManagedNamespace name (not managed)")
			foreign := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: shadowedName},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			By("creating the ManagedNamespace and reconciling it")
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: shadowedName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				CallbackTransport: permissiveTransport,
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: shadowedTypeName})
			Expect(err).To(HaveOccurred())

			By("checking the Degraded condition reports the conflicting namespace")
			reFetched := &operatorv1alpha1.ManagedNamespace{}
			Expect(k8sClient.Get(ctx, shadowedTypeName, reFetched)).To(Succeed())
			degraded := meta.FindStatusCondition(reFetched.Status.Conditions, typeDegradedManagedNamespace)
			Expect(degraded).NotTo(BeNil())
			Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
			Expect(degraded.Reason).To(Equal("ReconciliationError"))
			Expect(degraded.Message).To(ContainSubstring(shadowedName))
			// the conflict must not be reported as Available
			Expect(meta.FindStatusCondition(reFetched.Status.Conditions, typeAvailableManagedNamespace)).To(BeNil())

			By("checking the foreign namespace was left untouched")
			foreignNow := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, shadowedTypeName, foreignNow)).To(Succeed())
			Expect(foreignNow.Labels).NotTo(HaveKey(managedNamespaceUserNamespaceLabel))
			Expect(foreignNow.Annotations).NotTo(HaveKey(referredAnnotation))

			By("cleaning up")
			Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
			Expect(k8sClient.Delete(ctx, foreign)).To(Succeed())
		})

		It("should not delete the foreign namespace when the shadowing ManagedNamespace is deleted", func() {
			ctx := context.Background()
			// unique per spec: envtest has no namespace controller, so a deleted
			// namespace stays Terminating and cannot be re-created under the
			// same name
			const shadowedName = "shadowed-guard-resource"
			shadowedTypeName := types.NamespacedName{Name: shadowedName}

			By("pre-creating a foreign namespace and a shadowing ManagedNamespace")
			foreign := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: shadowedName},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: shadowedName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				CallbackTransport: permissiveTransport,
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: shadowedTypeName})
			Expect(err).To(HaveOccurred())

			By("deleting the ManagedNamespace and reconciling it (finalize path)")
			Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: shadowedTypeName})
			Expect(err).NotTo(HaveOccurred())

			By("checking the ManagedNamespace is gone (finalizer removed)")
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, shadowedTypeName, &operatorv1alpha1.ManagedNamespace{}))
			}, 10*time.Second, 250*time.Millisecond).Should(BeTrue())

			By("checking the foreign namespace survived")
			foreignNow := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, shadowedTypeName, foreignNow)).To(Succeed())
		})
	})

	Context("When deleting a ManagedNamespace whose namespace is managed", func() {
		const managedNSName = "managed-ns-finalize-resource"
		managedNSTypeName := types.NamespacedName{Name: managedNSName}

		AfterEach(func() {
			mn := &operatorv1alpha1.ManagedNamespace{}
			if err := k8sClient.Get(ctx, managedNSTypeName, mn); err == nil {
				Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
			}
			ns := &corev1.Namespace{}
			if err := k8sClient.Get(ctx, managedNSTypeName, ns); err == nil {
				Expect(k8sClient.Delete(ctx, ns)).To(Succeed())
			}
		})

		It("should delete the managed namespace and initiate its deletion", func() {
			ctx := context.Background()

			By("creating the ManagedNamespace and reconciling it (the controller creates the namespace)")
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: managedNSName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				CallbackTransport: permissiveTransport,
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: managedNSTypeName})
			Expect(err).NotTo(HaveOccurred())

			By("checking the namespace was created as managed")
			ns := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, managedNSTypeName, ns)).To(Succeed())
			Expect(ns.Annotations).To(HaveKeyWithValue(referredAnnotation, managedNSName))

			By("deleting the ManagedNamespace and reconciling it (finalize path)")
			Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: managedNSTypeName})
			Expect(err).NotTo(HaveOccurred())

			By("checking the ManagedNamespace is gone and the namespace deletion was initiated")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, managedNSTypeName, &operatorv1alpha1.ManagedNamespace{})
				return errors.IsNotFound(err)
			}, 10*time.Second, 250*time.Millisecond).Should(BeTrue())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, managedNSTypeName, ns)
				return errors.IsNotFound(err) || !ns.DeletionTimestamp.IsZero()
			}, 10*time.Second, 250*time.Millisecond).Should(BeTrue())
		})
	})

	Context("When merging PSS labels from multiple configurations", func() {
		It("should keep the strictest level per category and ignore suspended configurations", func() {
			configurations := operatorv1alpha1.ManagedNamespaceConfigurationList{
				Items: []operatorv1alpha1.ManagedNamespaceConfiguration{
					{
						Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
							PSS: operatorv1alpha1.PSSConfiguration{
								Enforce: "privileged",
								Audit:   "restricted",
							},
						},
					},
					{
						Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
							PSS: operatorv1alpha1.PSSConfiguration{
								Enforce: "restricted",
								Audit:   "baseline",
								Warn:    "privileged",
							},
						},
					},
					{
						Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
							Suspended: true,
							PSS: operatorv1alpha1.PSSConfiguration{
								Enforce: "privileged",
								Warn:    "privileged",
							},
						},
					},
				},
			}
			labels := getPSSLabelsFromActivesConfigurations(configurations)
			// strictest wins: restricted > privileged for enforce
			Expect(labels).To(HaveKeyWithValue("pod-security.kubernetes.io/enforce", "restricted"))
			// audit: only the first configuration defines it
			Expect(labels).To(HaveKeyWithValue("pod-security.kubernetes.io/audit", "restricted"))
			// warn: only privileged defined by active configurations
			Expect(labels).To(HaveKeyWithValue("pod-security.kubernetes.io/warn", "privileged"))
		})
	})

	Context("When executing callbacks", func() {
		const callbackMNName = "callback-test-resource"
		const callbackConfigName = "callback-test-config"
		callbackTypeName := types.NamespacedName{Name: callbackMNName}
		callbackConfigTypeName := types.NamespacedName{Name: callbackConfigName}

		AfterEach(func() {
			mn := &operatorv1alpha1.ManagedNamespace{}
			if err := k8sClient.Get(ctx, callbackTypeName, mn); err == nil {
				Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
				// The controller is not running in unit tests: remove the
				// finalizer manually so the next test can recreate an object
				// with the same name.
				patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))
				_ = k8sClient.Patch(ctx, mn, patch)
			}
			config := &operatorv1alpha1.ManagedNamespaceConfiguration{}
			if err := k8sClient.Get(ctx, callbackConfigTypeName, config); err == nil {
				Expect(k8sClient.Delete(ctx, config)).To(Succeed())
			}
		})

		setupCallbackMN := func() {
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: callbackMNName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())
		}

		setupCallbackConfig := func(callbacks []operatorv1alpha1.Callbacks) {
			configMapContent := minimalResourceContent
			config := &operatorv1alpha1.ManagedNamespaceConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: callbackConfigName},
				Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
					Resources: []operatorv1alpha1.Resources{
						{
							Resource: operatorv1alpha1.Resource{
								Kind:       "ConfigMap",
								ApiVersion: "v1",
								Name:       "mn-callback-cm",
							},
							Content: configMapContent,
						},
					},
					Callbacks: callbacks,
				},
			}
			Expect(k8sClient.Create(ctx, config)).To(Succeed())
		}

		It("should retry failing callbacks and succeed when the endpoint recovers", func() {
			var attempts int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if atomic.AddInt32(&attempts, 1) <= 2 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			setupCallbackMN()
			retries := int32(3)
			setupCallbackConfig([]operatorv1alpha1.Callbacks{
				{URI: server.URL, Method: "GET", Retries: &retries},
			})

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: callbackTypeName})
			Expect(err).NotTo(HaveOccurred())
			Expect(atomic.LoadInt32(&attempts)).To(Equal(int32(3)))
		})

		It("should return an error when callback retries are exhausted", func() {
			var attempts int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&attempts, 1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()

			setupCallbackMN()
			retries := int32(1)
			setupCallbackConfig([]operatorv1alpha1.Callbacks{
				{URI: server.URL, Method: "GET", Retries: &retries},
			})

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: callbackTypeName})
			Expect(err).To(HaveOccurred())
			// 1 initial attempt + 1 retry
			Expect(atomic.LoadInt32(&attempts)).To(Equal(int32(2)))
		})

		It("should execute the callback only once when OnlyOnChange is enabled", func() {
			var hits int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&hits, 1)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			setupCallbackMN()
			setupCallbackConfig([]operatorv1alpha1.Callbacks{
				{URI: server.URL, Method: "GET", OnlyOnChange: true},
			})

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: callbackTypeName})
			Expect(err).NotTo(HaveOccurred())
			Expect(atomic.LoadInt32(&hits)).To(Equal(int32(1)))

			// The fingerprint of the callback must be recorded on the ManagedNamespace
			mn := &operatorv1alpha1.ManagedNamespace{}
			Expect(k8sClient.Get(ctx, callbackTypeName, mn)).To(Succeed())
			Expect(mn.Annotations).To(HaveKey(callbackStateAnnotationKey(callbackConfigName, 0)))

			// Second reconciliation: the callback must be skipped
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: callbackTypeName})
			Expect(err).NotTo(HaveOccurred())
			Expect(atomic.LoadInt32(&hits)).To(Equal(int32(1)))
		})
	})

	Context("When a resource declares ignoreOnError", func() {
		const ignoreMNName = "ignore-on-error-resource"
		const ignoreConfigName = "ignore-on-error-config"
		ignoreTypeName := types.NamespacedName{Name: ignoreMNName}
		ignoreConfigTypeName := types.NamespacedName{Name: ignoreConfigName}

		ctx := context.Background()

		AfterEach(func() {
			mn := &operatorv1alpha1.ManagedNamespace{}
			if err := k8sClient.Get(ctx, ignoreTypeName, mn); err == nil {
				Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
				// The controller is not running in unit tests: remove the
				// finalizer manually so the next test can recreate an object
				// with the same name.
				patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))
				_ = k8sClient.Patch(ctx, mn, patch)
			}
			config := &operatorv1alpha1.ManagedNamespaceConfiguration{}
			if err := k8sClient.Get(ctx, ignoreConfigTypeName, config); err == nil {
				Expect(k8sClient.Delete(ctx, config)).To(Succeed())
			}
		})

		setupIgnoreMN := func() {
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: ignoreMNName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())
		}

		// setupIgnoreConfig creates a configuration with one valid resource
		// (ConfigMap) and one resource whose kind does not exist in the
		// cluster (Widget): applying it always fails with a "no matches for
		// kind" error.
		setupIgnoreConfig := func(ignoreOnError bool) {
			configMapContent := minimalResourceContent
			config := &operatorv1alpha1.ManagedNamespaceConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: ignoreConfigName},
				Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
					Resources: []operatorv1alpha1.Resources{
						{
							Resource: operatorv1alpha1.Resource{
								Kind:       "ConfigMap",
								ApiVersion: "v1",
								Name:       "mn-ignore-cm",
							},
							Content: configMapContent,
						},
						{
							Resource: operatorv1alpha1.Resource{
								Kind:       "Widget",
								ApiVersion: "acme.example.com/v1",
								Name:       "mn-widget",
							},
							Content:       configMapContent,
							IgnoreOnError: ignoreOnError,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, config)).To(Succeed())
		}

		It("should absorb the apply error, keep the ManagedNamespace Available and emit a Warning event", func() {
			setupIgnoreMN()
			setupIgnoreConfig(true)

			fakeRecorder := record.NewFakeRecorder(10)
			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: fakeRecorder, CallbackTransport: permissiveTransport}

			res, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: ignoreTypeName})
			Expect(err).NotTo(HaveOccurred())
			// The ignored resource is retried at the next requeue.
			Expect(res.RequeueAfter).To(Equal(ignoreRetryDelay))

			mn := &operatorv1alpha1.ManagedNamespace{}
			Expect(k8sClient.Get(ctx, ignoreTypeName, mn)).To(Succeed())
			available := meta.FindStatusCondition(mn.Status.Conditions, typeAvailableManagedNamespace)
			Expect(available).NotTo(BeNil())
			Expect(available.Status).To(Equal(metav1.ConditionTrue))
			Expect(meta.IsStatusConditionTrue(mn.Status.Conditions, typeDegradedManagedNamespace)).To(BeFalse())
			// resourcesReady counts only the resources actually applied: the
			// ignored Widget is not counted. Other MNCs created by previous
			// contexts may also contribute, hence the lower bound.
			Expect(*mn.Status.ResourcesReady).To(BeNumerically(">=", 1))

			// The valid resource was applied...
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "mn-ignore-cm-" + ignoreMNName, Namespace: ignoreMNName}, cm)).To(Succeed())

			// ...and a Warning event was emitted for the ignored one.
			select {
			case event := <-fakeRecorder.Events:
				Expect(event).To(ContainSubstring("ResourceIgnored"))
			default:
				Fail("expected a Warning ResourceIgnored event")
			}
		})

		It("should fail the reconciliation and mark the ManagedNamespace Degraded when ignoreOnError is disabled", func() {
			setupIgnoreMN()
			setupIgnoreConfig(false)

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: ignoreTypeName})
			Expect(err).To(HaveOccurred())

			mn := &operatorv1alpha1.ManagedNamespace{}
			Expect(k8sClient.Get(ctx, ignoreTypeName, mn)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(mn.Status.Conditions, typeDegradedManagedNamespace)).To(BeTrue())
		})
	})

	Context("When a ManagedNamespace is deleted", func() {
		const deletedMNName = "deleted-test-resource"
		deletedTypeName := types.NamespacedName{Name: deletedMNName}

		It("should clean up the namespace and remove the finalizer", func() {
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: deletedMNName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: deletedTypeName})
			Expect(err).NotTo(HaveOccurred())

			// the namespace has been created and the finalizer added
			namespace := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, deletedTypeName, namespace)).To(Succeed())
			Expect(k8sClient.Get(ctx, deletedTypeName, mn)).To(Succeed())
			Expect(mn.Finalizers).To(ContainElement(managedNamespaceFinalizer))

			// delete the ManagedNamespace: the finalizer keeps it around
			Expect(k8sClient.Delete(ctx, mn)).To(Succeed())

			// trigger the finalization: the controller removes the finalizer
			// and best-effort deletes the associated namespace
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: deletedTypeName})
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, deletedTypeName, &operatorv1alpha1.ManagedNamespace{})
				return err != nil
			}, time.Minute, time.Second).Should(BeTrue(), "ManagedNamespace should be removed after finalization")

			// The associated namespace deletion has been triggered. Note: in
			// envtest the namespace controller (kube-controller-manager) does
			// not run, so a deleted namespace stays in "Terminating" phase
			// forever. We therefore assert that deletion was initiated
			// (deletionTimestamp set), which is what the finalizer guarantees.
			// On a real cluster (e2e/kind) the namespace is fully removed.
			Eventually(func() bool {
				ns := &corev1.Namespace{}
				err := k8sClient.Get(ctx, deletedTypeName, ns)
				if err != nil {
					return true
				}
				return ns.DeletionTimestamp != nil
			}, time.Minute, time.Second).Should(BeTrue(), "Namespace deletion should be triggered by finalization")
		})
	})

	Context("When a resource managed by the operator is tampered with", func() {
		const tamperedMNName = "tampered-test-resource"
		tamperedTypeName := types.NamespacedName{Name: tamperedMNName}

		AfterEach(func() {
			mn := &operatorv1alpha1.ManagedNamespace{}
			if err := k8sClient.Get(ctx, tamperedTypeName, mn); err == nil {
				Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
			}
		})

		It("should fail when an existing resource is no longer managed", func() {
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: tamperedMNName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())

			configMapContent := minimalResourceContent
			config := &operatorv1alpha1.ManagedNamespaceConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "tampered-test-config"},
				Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
					Resources: []operatorv1alpha1.Resources{
						{
							Resource: operatorv1alpha1.Resource{
								Kind:       "ConfigMap",
								ApiVersion: "v1",
								Name:       "mn-tampered-cm",
							},
							Content: configMapContent,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, config)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: tamperedTypeName})
			Expect(err).NotTo(HaveOccurred())

			// simulate tampering: remove the management annotation from the resource
			cm := &corev1.ConfigMap{}
			cmName := types.NamespacedName{Name: "mn-tampered-cm-" + tamperedMNName, Namespace: tamperedMNName}
			Expect(k8sClient.Get(ctx, cmName, cm)).To(Succeed())
			cm.Annotations = nil
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			// the next reconciliation must detect the unmanaged resource
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: tamperedTypeName})
			Expect(err).To(HaveOccurred())

			// cleanup the tampered configuration
			Expect(k8sClient.Delete(ctx, config)).To(Succeed())
		})
	})

	Context("When a configuration content declares its own metadata.name", func() {
		const renamedMNName = "renamed-content-resource"
		renamedTypeName := types.NamespacedName{Name: renamedMNName}

		AfterEach(func() {
			mn := &operatorv1alpha1.ManagedNamespace{}
			if err := k8sClient.Get(ctx, renamedTypeName, mn); err == nil {
				Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
			}
		})

		It("should enforce the canonical resource name and converge on re-reconciliation", func() {
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: renamedMNName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())

			// The content declares a metadata.name different from the canonical
			// <name>-<namespace> convention. The operator must enforce the
			// canonical name: otherwise the existence check (keyed by the
			// canonical name) and the Create (keyed by the content name)
			// disagree and every reconciliation fails with AlreadyExists.
			config := &operatorv1alpha1.ManagedNamespaceConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "renamed-content-config"},
				Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
					Resources: []operatorv1alpha1.Resources{
						{
							Resource: operatorv1alpha1.Resource{
								Kind:       "ConfigMap",
								ApiVersion: "v1",
								Name:       "renamed-cm",
							},
							Content: "metadata:\n  name: custom-name\ndata:\n  key: value\n",
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, config)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: renamedTypeName})
			Expect(err).NotTo(HaveOccurred())

			// the resource exists under the canonical name
			cm := &corev1.ConfigMap{}
			canonicalName := types.NamespacedName{Name: "renamed-cm-" + renamedMNName, Namespace: renamedMNName}
			Expect(k8sClient.Get(ctx, canonicalName, cm)).To(Succeed())

			// repeated reconciliations converge (no AlreadyExists loop)
			for range 3 {
				_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: renamedTypeName})
				Expect(err).NotTo(HaveOccurred())
			}

			Expect(k8sClient.Delete(ctx, config)).To(Succeed())
		})
	})

	Context("When one configuration fails to apply", func() {
		const isolatedMNName = "isolation-test-resource"
		isolatedTypeName := types.NamespacedName{Name: isolatedMNName}

		AfterEach(func() {
			mn := &operatorv1alpha1.ManagedNamespace{}
			if err := k8sClient.Get(ctx, isolatedTypeName, mn); err == nil {
				Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
			}
		})

		It("should still apply sibling configurations and mark the namespace Degraded", func() {
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: isolatedMNName},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())

			// A poisoned configuration (invalid YAML content) must not prevent
			// sibling configurations from being applied: configurations apply
			// cluster-wide, one failing configuration would otherwise block
			// convergence of every managed namespace.
			poison := &operatorv1alpha1.ManagedNamespaceConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "aaa-poison"},
				Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
					Resources: []operatorv1alpha1.Resources{
						{
							Resource: operatorv1alpha1.Resource{
								Kind:       "ConfigMap",
								ApiVersion: "v1",
								Name:       "poison-cm",
							},
							Content: "a=b\nc=d\n: :",
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, poison)).To(Succeed())

			healthy := &operatorv1alpha1.ManagedNamespaceConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "zzz-healthy"},
				Spec: operatorv1alpha1.ManagedNamespaceConfigurationSpec{
					Resources: []operatorv1alpha1.Resources{
						{
							Resource: operatorv1alpha1.Resource{
								Kind:       "ConfigMap",
								ApiVersion: "v1",
								Name:       "healthy-cm",
							},
							Content: minimalResourceContent,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, healthy)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: isolatedTypeName})
			Expect(err).To(HaveOccurred())

			// the healthy configuration's resource was applied anyway
			cm := &corev1.ConfigMap{}
			healthyName := types.NamespacedName{Name: "healthy-cm-" + isolatedMNName, Namespace: isolatedMNName}
			Expect(k8sClient.Get(ctx, healthyName, cm)).To(Succeed())

			// the ManagedNamespace is marked Degraded
			mnOut := &operatorv1alpha1.ManagedNamespace{}
			Expect(k8sClient.Get(ctx, isolatedTypeName, mnOut)).To(Succeed())
			var degraded bool
			for _, condition := range mnOut.Status.Conditions {
				if condition.Type == "Degraded" && condition.Status == metav1.ConditionTrue {
					degraded = true
				}
			}
			Expect(degraded).To(BeTrue())

			Expect(k8sClient.Delete(ctx, poison)).To(Succeed())
			Expect(k8sClient.Delete(ctx, healthy)).To(Succeed())
		})
	})

	Context("When a third party labels the managed namespace", func() {
		const labeledMNName = "third-party-labels-resource"
		labeledTypeName := types.NamespacedName{Name: labeledMNName}

		AfterEach(func() {
			mn := &operatorv1alpha1.ManagedNamespace{}
			if err := k8sClient.Get(ctx, labeledTypeName, mn); err == nil {
				Expect(k8sClient.Delete(ctx, mn)).To(Succeed())
			}
		})

		It("should preserve foreign labels and annotations across reconciliations", func() {
			mn := &operatorv1alpha1.ManagedNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: labeledMNName, Labels: map[string]string{"team": "platform"}},
			}
			Expect(k8sClient.Create(ctx, mn)).To(Succeed())

			controllerReconciler := &ManagedNamespaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CallbackTransport: permissiveTransport}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: labeledTypeName})
			Expect(err).NotTo(HaveOccurred())

			// a third party (another controller, user convention) labels the
			// managed namespace
			ns := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: labeledMNName}, ns)).To(Succeed())
			if ns.Labels == nil {
				ns.Labels = map[string]string{}
			}
			ns.Labels["foreign-label"] = "kept"
			if ns.Annotations == nil {
				ns.Annotations = map[string]string{}
			}
			ns.Annotations["foreign-annotation"] = "kept"
			Expect(k8sClient.Update(ctx, ns)).To(Succeed())

			// the next reconciliation must preserve the foreign keys while
			// keeping the operator-managed ones
			_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: labeledTypeName})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: labeledMNName}, ns)).To(Succeed())
			Expect(ns.Labels).To(HaveKeyWithValue("foreign-label", "kept"))
			Expect(ns.Labels).To(HaveKeyWithValue("team", "platform"))
			Expect(ns.Labels).To(HaveKeyWithValue(managedNamespaceUserNamespaceLabel, "true"))
			Expect(ns.Annotations).To(HaveKeyWithValue("foreign-annotation", "kept"))
			Expect(ns.Annotations).To(HaveKey(referredAnnotation))
		})
	})
})
