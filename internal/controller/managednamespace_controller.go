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
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
	mergemap "github.com/mmohamed/managed-namespace/internal/utils"
	"github.com/mmohamed/managed-namespace/internal/validation"
)

// ManagedNamespaceReconciler reconciles a ManagedNamespace object
type ManagedNamespaceReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// CallbackTransport optionally replaces the HTTP transport used for
	// webhook callbacks. When nil, a transport is used that refuses callback
	// destinations resolving to reserved ranges (loopback, link-local, cloud
	// metadata) — SSRF protection. Tests reaching a local test server may
	// inject http.DefaultTransport here.
	CallbackTransport *http.Transport
}

// Definitions to manage status conditions
const (
	// typeAvailableManagedNamespace represents the status of the ManagedNamespace reconciliation
	typeAvailableManagedNamespace = "Available"
	// typeDegradedManagedNamespace represents the status used when the ManagedNamespace has encountered an error
	typeDegradedManagedNamespace = "Degraded"
)

const (
	annotationPrefix                        = "managednamespace.operator.medinvention.io/"
	referredAnnotation                      = annotationPrefix + "referred-to"
	managedNamespaceConfigurationAnnotation = annotationPrefix + "managednamespaceconfiguration"
	managedNamespaceAnnotation              = annotationPrefix + "managednamespace"
	managedNamespaceResourceAnnotation      = annotationPrefix + "managednamespaceresource"
	managedNamespaceCallbackStateAnnotation = annotationPrefix + "callback-state"
	managedNamespaceFinalizer               = annotationPrefix + "finalizer"
	targetSlug                              = "__TARGET__"

	// managedNamespaceUserNamespaceLabel is set on every namespace created by
	// the ManagedNamespace controller. The operator's NetworkPolicy (see the
	// Helm chart and config/default/networkpolicy.yaml) denies ingress from
	// namespaces carrying this label, protecting the operator from pods running
	// in user namespaces. The label value is always "true".
	managedNamespaceUserNamespaceLabel = annotationPrefix + "user-namespace"
)

// Callback execution defaults
const (
	defaultCallbackTimeout = 30 * time.Second
	defaultCallbackRetries = 3
	callbackBackoffBase    = 1 * time.Second
	callbackBackoffMax     = 30 * time.Second
)

// ignoreRetryDelay is the delay after which the controller re-reconciles a
// ManagedNamespace when at least one resource was ignored thanks to
// ignoreOnError, so that the resource is retried (and applied as soon as its
// type becomes available in the cluster).
const ignoreRetryDelay = 1 * time.Minute

// +kubebuilder:rbac:groups=operator.medinvention.io,resources=managednamespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=operator.medinvention.io,resources=managednamespaces/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=operator.medinvention.io,resources=managednamespaces/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces/status,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *ManagedNamespaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	reconcileTotal.WithLabelValues(controllerManagedNamespace).Inc()
	res, err := r.reconcile(ctx, req)
	if err != nil {
		reconcileErrors.WithLabelValues(controllerManagedNamespace).Inc()
	}
	return res, err
}

func (r *ManagedNamespaceReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Info("Starting reconciliation")

	// Fetch the ManagedNamespace instance
	var managedNamespace operatorv1alpha1.ManagedNamespace
	if err := r.Get(ctx, req.NamespacedName, &managedNamespace); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("ManagedNamespace not found, Ignoring...")
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		log.Error(err, "Failed to get ManagedNamespace")
		return ctrl.Result{}, err
	}

	// Handle deletion: best-effort cleanup of the associated namespace,
	// then always remove the finalizer so deletion never gets stuck.
	if !managedNamespace.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &managedNamespace)
	}

	// Ensure the finalizer is present
	if !controllerutil.ContainsFinalizer(&managedNamespace, managedNamespaceFinalizer) {
		controllerutil.AddFinalizer(&managedNamespace, managedNamespaceFinalizer)
		if err := r.Update(ctx, &managedNamespace); err != nil {
			log.Error(err, "Failed to add finalizer to ManagedNamespace")
			return ctrl.Result{}, err
		}
		// re-fetch to resynchronize the resource version
		if err := r.Get(ctx, req.NamespacedName, &managedNamespace); err != nil {
			log.Error(err, "Failed to re-fetch ManagedNamespace")
			return ctrl.Result{}, err
		}
	}

	var namespace corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: req.Name}, &namespace); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info(fmt.Sprintf("Namespace '%s' not found, Creating...", req.Name))
			// copy annotations from managed namespace
			annotations := map[string]any{}
			for k, v := range managedNamespace.Annotations {
				annotations[k] = v
			}
			annotations[referredAnnotation] = req.Name
			// Label the namespace so the operator's NetworkPolicy can deny
			// ingress from user namespaces (see managedNamespaceUserNamespaceLabel).
			labels := copyLabels(&managedNamespace)
			labels[managedNamespaceUserNamespaceLabel] = "true"
			ns := &unstructured.Unstructured{}
			ns.Object = map[string]any{
				"metadata": map[string]any{
					"name":        req.Name,
					"annotations": annotations,
					"labels":      labels,
				},
				"spec": map[string]any{},
			}
			// Set the GVK and the owner reference before creation so garbage
			// collection works even if the controller is unavailable right
			// after creation.
			ns.SetGroupVersionKind(schema.GroupVersionKind{
				Kind:    "Namespace",
				Version: "v1",
			})
			if err := ctrl.SetControllerReference(&managedNamespace, ns, r.Scheme); err != nil {
				log.Error(err, "Failed to set the OwnerRef on namespace")
				return ctrl.Result{}, err
			}
			if err := r.Create(ctx, ns); err != nil {
				log.Error(err, fmt.Sprintf("Failed to create Namespace '%s' !", req.Name))
				// Update status condition to reflect the error
				if statusErr := r.markDegraded(ctx, &managedNamespace, fmt.Sprintf("Failed to create Namespace: %s, %v", req.Name, err)); statusErr != nil {
					log.Error(statusErr, "Failed to update ManagedNamespace status")
				}
				return ctrl.Result{}, err
			}
			// refresh
			if err := r.Get(ctx, client.ObjectKey{Name: req.Name}, &namespace); err != nil {
				log.Error(err, "Failed to re-fetch namespace")
				return ctrl.Result{}, err
			}
		} else {
			log.Error(err, fmt.Sprintf("Failed to get Namespace: %s", req.Name))
			return ctrl.Result{}, err
		}
	}
	refferedTo, ok := namespace.Annotations[referredAnnotation]
	if !ok || refferedTo != req.Name {
		log.Error(nil, fmt.Sprintf("Found Namespace %s but not managed by ManagedNamespace controller", req.Name))
		// Surface the conflict on the ManagedNamespace status and fail the
		// reconciliation so it is retried with backoff: the condition is
		// resolved as soon as the foreign namespace is removed or adopted.
		conflictErr := fmt.Errorf("namespace %q already exists and is not managed by the ManagedNamespace controller", req.Name)
		if statusErr := r.markDegraded(ctx, &managedNamespace, conflictErr.Error()); statusErr != nil {
			log.Error(statusErr, "Failed to update ManagedNamespace status")
		}
		return ctrl.Result{}, conflictErr
	}
	log.Info(fmt.Sprintf("Namespace '%s' found, updating resources...", req.Name))

	var configurations operatorv1alpha1.ManagedNamespaceConfigurationList
	if err := r.List(ctx, &configurations); err != nil {
		log.Error(err, "Unable to list ManagedNamespaceConfiguration")
		return ctrl.Result{}, err
	}
	// The informer cache does not guarantee list ordering: sort configurations
	// by name so that application order (and thus conflict resolution) is
	// deterministic across reconciliations.
	slices.SortStableFunc(configurations.Items, func(a, b operatorv1alpha1.ManagedNamespaceConfiguration) int {
		return strings.Compare(a.Name, b.Name)
	})

	// copy annotations from managed namespace
	copyAnnotations := map[string]string{}
	maps.Copy(copyAnnotations, managedNamespace.Annotations)
	copyAnnotations[referredAnnotation] = req.Name
	// copy labels from managed namespace (ignore PSS labels)
	labels := copyLabels(&managedNamespace)
	// the controller's own label marks the namespace as a user namespace: it
	// is the selector key of the operator's NetworkPolicy, so it must always
	// be present (this also converges namespaces created by older versions).
	labels[managedNamespaceUserNamespaceLabel] = "true"
	// merge with PSS labels from active configurations (strictest level wins)
	maps.Copy(labels, getPSSLabelsFromActivesConfigurations(configurations))
	// SetLabels/SetAnnotations replace the whole map: merge explicitly so
	// labels/annotations set by third parties (other controllers, user
	// conventions) on the managed namespace are preserved. Operator-managed
	// keys always win. Note: PSS labels previously applied by a configuration
	// that has since been deleted are retained (fail-safe: never weaker than
	// the last enforced level).
	mergedLabels := make(map[string]string, len(namespace.Labels)+len(labels))
	maps.Copy(mergedLabels, namespace.Labels)
	maps.Copy(mergedLabels, labels)
	mergedAnnotations := make(map[string]string, len(namespace.Annotations)+len(copyAnnotations))
	maps.Copy(mergedAnnotations, namespace.Annotations)
	maps.Copy(mergedAnnotations, copyAnnotations)
	namespace.SetLabels(mergedLabels)
	namespace.SetAnnotations(mergedAnnotations)

	if err := r.Update(ctx, &namespace); err != nil {
		log.Error(err, "Failed to copy labels / annotations to namespace")
		return ctrl.Result{}, err
	}

	resourcesReady := int32(0)
	ignoredResources := int32(0)
	// Apply every configuration independently: configurations apply
	// cluster-wide, so a single permanently failing configuration must not
	// prevent the others from being applied on any managed namespace (a
	// poisoned configuration would otherwise block convergence platform-wide).
	var configurationErrs []error
	for _, configuration := range configurations.Items {
		applied, ignored, err := r.ApplyConfiguration(ctx, &managedNamespace, &configuration, &namespace)
		resourcesReady += applied
		ignoredResources += ignored
		if err != nil {
			log.Error(err, fmt.Sprintf("Unable to apply ManagedNamespaceConfiguration %s", configuration.Name))
			configurationErrs = append(configurationErrs, fmt.Errorf("configuration %q: %w", configuration.Name, err))
			continue
		}
		log.Info(fmt.Sprintf("Configuration '%s' applied to namespace '%s'", configuration.Name, req.Name))
	}
	if len(configurationErrs) > 0 {
		// Update status condition to reflect the errors
		if statusErr := r.markDegraded(ctx, &managedNamespace, fmt.Sprintf("Unable to apply %d ManagedNamespaceConfiguration(s), check logs", len(configurationErrs))); statusErr != nil {
			log.Error(statusErr, "Failed to update ManagedNamespace status")
		}
		return ctrl.Result{}, errors.Join(configurationErrs...)
	}

	// Consolidate the status in a single write: conditions, observed
	// generation, ready resources count and last sync time.
	if err := r.updateStatus(ctx, req.NamespacedName, typeAvailableManagedNamespace, "Available",
		"Reconciling done with success", resourcesReady); err != nil {
		log.Error(err, "Failed to update ManagedNamespace status")
		return ctrl.Result{}, err
	}

	log.Info(fmt.Sprintf("All configuration are applied to namespace '%s'", req.Name))

	if ignoredResources > 0 {
		// At least one resource was ignored thanks to ignoreOnError: retry at
		// the next requeue so that it is applied as soon as its type becomes
		// available in the cluster (e.g. the CRD is installed later on).
		log.Info("Some resources could not be applied and were ignored per ignoreOnError; requeuing",
			"namespace", req.Name, "ignored", ignoredResources)
		return ctrl.Result{RequeueAfter: ignoreRetryDelay}, nil
	}

	return ctrl.Result{}, nil
}

// markDegraded sets the Degraded condition on the ManagedNamespace.
// Following Kubernetes API conventions, a problem-type condition is True
// when the problem is present.
func (r *ManagedNamespaceReconciler) markDegraded(ctx context.Context, managedNamespace *operatorv1alpha1.ManagedNamespace, message string) error {
	meta.SetStatusCondition(&managedNamespace.Status.Conditions, metav1.Condition{
		Type:    typeDegradedManagedNamespace,
		Status:  metav1.ConditionTrue,
		Reason:  "ReconciliationError",
		Message: message,
	})
	return r.Status().Update(ctx, managedNamespace)
}

// updateStatus performs a single status write consolidating the Available
// condition, the observed generation, the ready resources count and the
// last sync time.
func (r *ManagedNamespaceReconciler) updateStatus(ctx context.Context, name types.NamespacedName, conditionType, reason, message string, resourcesReady int32) error {
	// re-fetch to avoid resource version conflicts
	var managedNamespace operatorv1alpha1.ManagedNamespace
	if err := r.Get(ctx, name, &managedNamespace); err != nil {
		return err
	}
	meta.SetStatusCondition(&managedNamespace.Status.Conditions, metav1.Condition{
		Type:    conditionType,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
	// A successful reconciliation clears any stale Degraded condition so the
	// status does not keep reporting a past error after recovery.
	meta.RemoveStatusCondition(&managedNamespace.Status.Conditions, typeDegradedManagedNamespace)
	managedNamespace.Status.ObservedGeneration = managedNamespace.Generation
	managedNamespace.Status.LastSyncTime = metav1.Now()
	managedNamespace.Status.ResourcesReady = new(resourcesReady)
	return r.Status().Update(ctx, &managedNamespace)
}

// finalize performs the best-effort cleanup when a ManagedNamespace is deleted.
func (r *ManagedNamespaceReconciler) finalize(ctx context.Context, managedNamespace *operatorv1alpha1.ManagedNamespace) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Info("Running finalization", "name", managedNamespace.Name)

	// Best-effort deletion of the associated namespace — only when it is
	// actually managed by this ManagedNamespace (the referred-to annotation
	// matches, same criterion as the reconciliation). A namespace that merely
	// shares its name with the ManagedNamespace (shadowing) must never be
	// deleted here. Owner references already guarantee garbage collection for
	// managed namespaces; this makes cleanup immediate and independent from
	// the garbage collector.
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: managedNamespace.Name}, ns); err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(err, "Failed to get namespace during finalization", "namespace", managedNamespace.Name)
		}
	} else if ns.Annotations[referredAnnotation] != managedNamespace.Name {
		log.Info("Namespace exists but is not managed by this ManagedNamespace; leaving it in place",
			"namespace", managedNamespace.Name)
	} else if err := r.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "Failed to delete namespace during finalization", "namespace", managedNamespace.Name)
	}

	// Always remove the finalizer so the ManagedNamespace deletion never
	// gets stuck (even if the namespace cleanup failed).
	controllerutil.RemoveFinalizer(managedNamespace, managedNamespaceFinalizer)
	if err := r.Update(ctx, managedNamespace); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to remove finalizer from ManagedNamespace", "name", managedNamespace.Name)
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func copyLabels(managedNamespace *operatorv1alpha1.ManagedNamespace) map[string]string {
	labels := map[string]string{}
	for k, v := range managedNamespace.Labels {
		if !strings.Contains(k, "pod-security.kubernetes.io") {
			labels[k] = v
		}
	}
	return labels
}

// getPSSLabelsFromActivesConfigurations merges the Pod Security Standards
// labels defined in all active (non suspended) configurations. When several
// configurations define the same PSS category (enforce/audit/warn) with
// different levels, the strictest level wins. Version labels are applied as
// defined (last active configuration wins), preserving previous behavior.
func getPSSLabelsFromActivesConfigurations(configurations operatorv1alpha1.ManagedNamespaceConfigurationList) map[string]string {
	labels := map[string]string{}
	bestRank := map[string]int{}

	applyLevel := func(category, level string) {
		if level == "" {
			return
		}
		rank := validation.PSSLevelRank(level)
		if rank < 0 {
			// Unknown levels are rejected by the validating webhook and by
			// the configuration controller; ignore them here.
			return
		}
		if rank >= bestRank[category] {
			bestRank[category] = rank
			labels["pod-security.kubernetes.io/"+category] = level
		}
	}
	applyVersion := func(category, version string) {
		if version != "" {
			labels["pod-security.kubernetes.io/"+category+"-version"] = version
		}
	}

	for _, configuration := range configurations.Items {
		if configuration.Spec.Suspended {
			continue
		}
		pss := configuration.Spec.PSS
		applyLevel("enforce", pss.Enforce)
		applyLevel("audit", pss.Audit)
		applyLevel("warn", pss.Warn)
		applyVersion("enforce", pss.EnforceVersion)
		applyVersion("audit", pss.AuditVersion)
		applyVersion("warn", pss.WarnVersion)
	}
	return labels
}

// ApplyConfiguration applies the resources and callbacks of a configuration to
// the target namespace. It returns the number of resources successfully
// applied, the number of resources ignored thanks to ignoreOnError, and the
// first error encountered, if any.
func (r *ManagedNamespaceReconciler) ApplyConfiguration(ctx context.Context, managedNamespace *operatorv1alpha1.ManagedNamespace, configuration *operatorv1alpha1.ManagedNamespaceConfiguration, namespace *corev1.Namespace) (int32, int32, error) {
	log := logf.FromContext(ctx)
	var applied, ignored int32
	// not ressource to apply
	if configuration.Spec.Suspended {
		return applied, ignored, nil
	}
	for _, resource := range configuration.Spec.Resources {
		if err := r.applyResource(ctx, managedNamespace, configuration, namespace, &resource); err != nil {
			if resource.IgnoreOnError {
				log.Error(err, "Could not apply resource; ignored per ignoreOnError",
					"resource", resource.Resource.Name,
					"kind", resource.Resource.Kind,
					"configuration", configuration.Name,
					"namespace", namespace.Name)
				if r.Recorder != nil {
					r.Recorder.Eventf(managedNamespace, corev1.EventTypeWarning, "ResourceIgnored",
						"Ignored error applying resource %s (%s) of configuration %s: %v",
						resource.Resource.Name, resource.Resource.Kind, configuration.Name, err)
				}
				ignored++
				continue
			}
			return applied, ignored, err
		}
		applied++
	}
	// callbacks
	for i, callback := range configuration.Spec.Callbacks {
		if err := r.ExecuteCallback(ctx, managedNamespace, &callback, configuration, namespace, i); err != nil {
			return applied, ignored, err
		}
	}
	return applied, ignored, nil
}

// applyResource applies a single managed resource of a configuration to the
// target namespace. Any error encountered while decoding, checking, creating
// or updating the resource is returned to the caller.
func (r *ManagedNamespaceReconciler) applyResource(ctx context.Context, managedNamespace *operatorv1alpha1.ManagedNamespace, configuration *operatorv1alpha1.ManagedNamespaceConfiguration, namespace *corev1.Namespace, resource *operatorv1alpha1.Resources) error {
	log := logf.FromContext(ctx)
	type Data map[string]any
	out := Data{}
	if err := yaml.Unmarshal([]byte(strings.ReplaceAll(resource.Content, targetSlug, namespace.Name)), &out); err != nil {
		log.Error(err, fmt.Sprintf("Unable to decode YAML content of resource %s of configuration %s", resource.Resource.Name, configuration.Name))
		return err
	}
	rs := &unstructured.Unstructured{}
	rs.SetGroupVersionKind(schema.GroupVersionKind{
		Kind:    resource.Resource.Kind,
		Version: resource.Resource.ApiVersion,
	})

	rsName := fmt.Sprintf("%s-%s", resource.Resource.Name, namespace.Name)
	rsSelector := client.ObjectKey{Namespace: namespace.Name, Name: rsName}
	if len(resource.Resource.Namespace) > 0 {
		rsSelector = client.ObjectKey{Namespace: resource.Resource.Namespace, Name: rsName}
	} else if resource.Resource.ClusterResource {
		rsSelector = client.ObjectKey{Name: rsName}
	}
	newOne := false
	// check if exist
	if err := r.Get(ctx, rsSelector, rs); err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(err, fmt.Sprintf("Unable to get resource %s of configuration %s", resource.Resource.Name, configuration.Name))
			return err
		} else {
			newOne = true
		}
	}
	// found, check management
	if !newOne {
		// Safely extract the annotations: a resource may legitimately have
		// no metadata.annotations, which must be treated as unmanaged
		// instead of panicking on a nil interface conversion.
		metadata, _ := rs.Object["metadata"].(map[string]any)
		annotations, _ := metadata["annotations"].(map[string]any)
		unmanaged := false

		managedNamespaceConfigurationAnnotationContent, ok := annotations[managedNamespaceConfigurationAnnotation]
		unmanaged = !ok || managedNamespaceConfigurationAnnotationContent != configuration.Name
		managedNamespaceAnnotationContent, ok := annotations[managedNamespaceAnnotation]
		unmanaged = unmanaged || !ok || managedNamespaceAnnotationContent != namespace.Name
		managedNamespaceResourceAnnotationContent, ok := annotations[managedNamespaceResourceAnnotation]
		unmanaged = unmanaged || !ok || managedNamespaceResourceAnnotationContent != fmt.Sprintf("%s/%s/%s", resource.Resource.ApiVersion, resource.Resource.Kind, resource.Resource.Name)

		if unmanaged {
			log.Error(nil, fmt.Sprintf("Unmanaged resource %s of configuration %s already found !", resource.Resource.Name, configuration.Name))
			return fmt.Errorf("unmanaged resource %s of configuration %s already found", resource.Resource.Name, configuration.Name)
		}
	} else {
		rs.Object = map[string]any{
			"metadata": map[string]any{
				"name": rsName,
				"annotations": map[string]any{
					managedNamespaceConfigurationAnnotation: configuration.Name,
					managedNamespaceAnnotation:              namespace.Name,
					managedNamespaceResourceAnnotation:      fmt.Sprintf("%s/%s/%s", resource.Resource.ApiVersion, resource.Resource.Kind, resource.Resource.Name),
				},
			},
		}
	}

	rs.Object = mergemap.Merge(rs.Object, out)

	// Enforce the canonical name (<resource name>-<namespace>): the content's
	// metadata.name must not override it. Otherwise the existence check (keyed
	// by rsName) and the Create (keyed by the content name) disagree and every
	// subsequent reconciliation fails forever with AlreadyExists.
	metadata, _ := rs.Object["metadata"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
		rs.Object["metadata"] = metadata
	}
	metadata["name"] = rsName

	// set namespace
	if len(resource.Resource.Namespace) > 0 {
		rs.Object["metadata"].(map[string]any)["namespace"] = resource.Resource.Namespace
	} else if !resource.Resource.ClusterResource {
		rs.Object["metadata"].(map[string]any)["namespace"] = namespace.Name
	}

	// Set ownerRef
	if err := ctrl.SetControllerReference(managedNamespace, rs, r.Scheme); err != nil {
		log.Error(err, fmt.Sprintf("Failed to set the OwnerRef on resource %s of configuration %s", resource.Resource.Name, configuration.Name))
		return err
	}

	rs.SetGroupVersionKind(schema.GroupVersionKind{
		Kind:    resource.Resource.Kind,
		Version: resource.Resource.ApiVersion,
	})

	if newOne {
		if err := r.Create(ctx, rs); err != nil {
			log.Error(err, fmt.Sprintf("Unable to create resource %s of configuration %s", resource.Resource.Name, configuration.Name))
			return err
		}
	} else {
		originalRS := &unstructured.Unstructured{}
		originalRS.SetGroupVersionKind(schema.GroupVersionKind{
			Kind:    resource.Resource.Kind,
			Version: resource.Resource.ApiVersion,
		})
		if err := r.Get(ctx, rsSelector, originalRS); err != nil {
			if !apierrors.IsNotFound(err) {
				log.Error(err, fmt.Sprintf("Unable to get resource %s of configuration %s for updating", resource.Resource.Name, configuration.Name))
				return err
			}
		}
		originalRS.Object = mergemap.Merge(originalRS.Object, rs.Object)
		if err := r.Update(ctx, originalRS); err != nil {
			log.Error(err, fmt.Sprintf("Unable to update resource %s of configuration %s", resource.Resource.Name, configuration.Name))
			return err
		}
	}
	return nil
}

// callbackStateAnnotationKey returns the annotation key used to store the
// fingerprint of a callback definition on the ManagedNamespace.
//
// The name segment of an annotation key (after the "/") must be a valid label
// name: at most 63 characters. "callback-state-<configuration>-<index>" exceeds
// that for long configuration names, which made the fingerprint patch rejected
// by the API server and silently broke onlyOnChange (the callback fired on
// every reconciliation). When the segment would overflow, the configuration
// name is replaced by a short, stable sha256 digest so the key stays valid and
// unique while short names keep their readable form.
func callbackStateAnnotationKey(configurationName string, index int) string {
	const maxNameSegment = 63
	segment := fmt.Sprintf("callback-state-%s-%d", configurationName, index)
	if len(segment) > maxNameSegment {
		sum := sha256.Sum256([]byte(configurationName))
		segment = fmt.Sprintf("callback-state-%s-%d", hex.EncodeToString(sum[:])[:16], index)
	}
	return annotationPrefix + segment
}

// callbackFingerprint returns a stable fingerprint (sha256 hex) of a callback
// definition, used to detect changes when OnlyOnChange is enabled.
func callbackFingerprint(callback *operatorv1alpha1.Callbacks) (string, error) {
	data, err := json.Marshal(callback)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// ExecuteCallback executes a single callback with timeout, retries and
// optional change detection (OnlyOnChange). When OnlyOnChange is enabled, the
// callback is skipped if its definition fingerprint matches the one stored in
// the ManagedNamespace annotations.
func (r *ManagedNamespaceReconciler) ExecuteCallback(ctx context.Context, managedNamespace *operatorv1alpha1.ManagedNamespace, callback *operatorv1alpha1.Callbacks, configuration *operatorv1alpha1.ManagedNamespaceConfiguration, namespace *corev1.Namespace, index int) error {
	log := logf.FromContext(ctx)

	fingerprint, err := callbackFingerprint(callback)
	if err != nil {
		log.Error(err, "Failed to compute callback fingerprint")
		return err
	}

	// Change detection: skip when the callback definition did not change.
	if callback.OnlyOnChange {
		if stored, ok := managedNamespace.Annotations[callbackStateAnnotationKey(configuration.Name, index)]; ok && stored == fingerprint {
			log.Info("Skipping unchanged callback", "uri", callback.URI, "configuration", configuration.Name)
			return nil
		}
	}

	// execute with retries and exponential backoff
	attempts := defaultCallbackRetries + 1
	if callback.Retries != nil {
		attempts = int(*callback.Retries) + 1
	}
	backoff := callbackBackoffBase
	var lastErr error
	for attempt := range attempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			if backoff < callbackBackoffMax {
				backoff *= 2
			}
		}
		lastErr = r.doCallbackRequest(ctx, callback, namespace)
		if lastErr == nil {
			break
		}
		log.Error(lastErr, "Callback failed", "uri", callback.URI, "configuration", configuration.Name, "attempt", attempt+1, "of", attempts)
	}
	if lastErr != nil {
		callbackErrorsTotal.WithLabelValues(controllerManagedNamespace).Inc()
		return lastErr
	}
	callbacksTotal.WithLabelValues(controllerManagedNamespace).Inc()

	// Record the fingerprint so future reconciliations can skip this callback.
	if callback.OnlyOnChange {
		patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, callbackStateAnnotationKey(configuration.Name, index), fingerprint)
		if err := r.Patch(ctx, managedNamespace, client.RawPatch(types.MergePatchType, patch)); err != nil {
			log.Error(err, "Failed to record callback fingerprint on ManagedNamespace")
			return err
		}
	}
	return nil
}

// doCallbackRequest performs a single callback HTTP request.
func (r *ManagedNamespaceReconciler) doCallbackRequest(ctx context.Context, callback *operatorv1alpha1.Callbacks, namespace *corev1.Namespace) error {
	// timeout configuration
	timeout := defaultCallbackTimeout
	if callback.Timeout != "" {
		if d, err := time.ParseDuration(callback.Timeout); err == nil && d > 0 {
			timeout = d
		}
	}
	// init http client
	// The callback client uses a shared transport that refuses destinations
	// resolving to reserved ranges (SSRF protection: cloud metadata, loopback,
	// link-local). The transport is reused across callbacks so idle connections
	// are pooled and reclaimed (IdleConnTimeout) instead of leaking one
	// transport - and its connections - per call. r.CallbackTransport can
	// replace it (tests).
	transport := r.callbackTransport()
	if len(callback.CACert) > 0 {
		// A per-callback CA must not mutate the shared transport (data race,
		// and it would leak the CA to other callbacks): clone it, scope the
		// custom roots to this request and drop its connections afterwards.
		transport = transport.Clone()
		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM([]byte(callback.CACert))
		transport.TLSClientConfig = &tls.Config{
			RootCAs: caCertPool,
		}
		defer transport.CloseIdleConnections()
	}
	callbaclClient := &http.Client{Timeout: timeout, Transport: transport}
	// build request
	method := "GET"
	if len(callback.Method) > 0 {
		method = callback.Method
	}
	uri := strings.ReplaceAll(callback.URI, targetSlug, namespace.Name)
	request, err := http.NewRequestWithContext(ctx, method, uri, nil)
	if err != nil {
		return err
	}
	// http headers
	for _, header := range callback.Headers {
		request.Header.Add(header.Name, strings.ReplaceAll(header.Value, targetSlug, namespace.Name))
	}
	// execute
	response, err := callbaclClient.Do(request)
	if err != nil {
		return err
	}
	defer func() {
		// Drain the body before closing so the connection can be returned to
		// the pool and reused (keep-alive) instead of being discarded.
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}()
	// check status code
	if (len(callback.SuccessCodes) == 0 && (response.StatusCode < 200 || response.StatusCode > 299)) || (len(callback.SuccessCodes) > 0 && !slices.Contains(callback.SuccessCodes, response.StatusCode)) {
		return fmt.Errorf("error response code %d of callback of %s", response.StatusCode, uri)
	}
	return nil
}

// blockedCallbackNetworks lists the IP ranges callback destinations may not
// resolve to (SSRF protection). Cloud metadata endpoints live in the IPv4
// link-local range (169.254.169.254 on AWS/GCP/Azure); loopback and IPv6
// link-local are blocked for the same reason. Callbacks to cluster-internal
// services (Service CIDR, pod IPs) remain allowed by design — restricting
// those is a deployment concern (egress NetworkPolicy on the operator
// namespace).
var blockedCallbackNetworks = mustParseCIDRs([]string{
	"0.0.0.0/8",          // IPv4 "this host" (0.0.0.0 reaches loopback on Linux)
	"127.0.0.0/8",        // IPv4 loopback
	"::/128",             // IPv6 unspecified
	"::1/128",            // IPv6 loopback
	"169.254.0.0/16",     // IPv4 link-local (AWS/GCP/Azure metadata 169.254.169.254)
	"fe80::/10",          // IPv6 link-local
	"fd00:ec2::254/128",  // AWS IMDSv6
	"fd00:ec2::23/128",   // AWS EKS Pod Identity agent (IPv6)
	"fd20:ce::254/128",   // GCP metadata (IPv6)
	"168.63.129.16/32",   // Azure WireServer / platform metadata
	"100.100.100.200/32", // Alibaba Cloud metadata
	"192.0.0.192/32",     // Oracle Cloud metadata (legacy address)
})

// nat64WellKnownPrefix is the IPv6 NAT64 well-known prefix (RFC 6052). An
// address inside it embeds an IPv4 address in its last 4 bytes, so a blocked
// IPv4 destination (loopback, link-local metadata, ...) can be reached through
// its NAT64 form (e.g. 64:ff9b::a9fe:a9fe == 169.254.169.254). isBlockedCallbackIP
// re-checks the embedded IPv4 against the blocklist; external IPv4 reached via
// NAT64 stays allowed.
var nat64WellKnownPrefix = func() *net.IPNet {
	_, n, err := net.ParseCIDR("64:ff9b::/96")
	if err != nil {
		panic(err)
	}
	return n
}()

func mustParseCIDRs(cidrs []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(fmt.Sprintf("invalid blocked callback network %q: %v", c, err))
		}
		nets = append(nets, n)
	}
	return nets
}

// isBlockedCallbackIP reports whether an IP belongs to a blocked range. It also
// catches blocked IPv4 destinations reached through the NAT64 well-known prefix
// (the embedded IPv4 is re-checked against the blocklist). IPv4-mapped IPv6
// addresses (::ffff:a.b.c.d) are already handled by net.IPNet.Contains.
func isBlockedCallbackIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, n := range blockedCallbackNetworks {
		if n.Contains(ip) {
			return true
		}
	}
	if ip16 := ip.To16(); ip16 != nil && nat64WellKnownPrefix.Contains(ip16) {
		embedded := net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15])
		for _, n := range blockedCallbackNetworks {
			if n.Contains(embedded) {
				return true
			}
		}
	}
	return false
}

// callbackDialContext resolves the callback destination and refuses to dial
// addresses in blocked ranges. Note: the address is resolved twice (here, and
// by the dialer below); a DNS server controlled by an attacker could in
// theory rebind between the two lookups — restricting callback destinations
// remains primarily a deployment concern (egress NetworkPolicy).
func callbackDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, ipAddr := range ips {
		if isBlockedCallbackIP(ipAddr.IP) {
			return nil, fmt.Errorf("callback destination %q resolves to blocked address %s", address, ipAddr.IP)
		}
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return dialer.DialContext(ctx, network, address)
}

// sharedCallbackTransport is the default HTTP transport used for callbacks. It
// is built once and reused across every callback so idle connections are
// pooled and reclaimed after IdleConnTimeout, instead of leaking one transport
// (and its connections/goroutines) per callback. Its DialContext refuses
// destinations resolving to reserved ranges (SSRF protection).
var sharedCallbackTransport = &http.Transport{
	Proxy:               http.ProxyFromEnvironment,
	DialContext:         callbackDialContext,
	TLSHandshakeTimeout: 10 * time.Second,
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 2,
	IdleConnTimeout:     90 * time.Second,
}

// callbackTransport returns the HTTP transport used for callbacks: the shared
// SSRF-filtered transport, or the injected r.CallbackTransport (tests).
func (r *ManagedNamespaceReconciler) callbackTransport() *http.Transport {
	if r.CallbackTransport != nil {
		return r.CallbackTransport
	}
	return sharedCallbackTransport
}

// SetupWithManager sets up the controller with the Manager.
func (r *ManagedNamespaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&operatorv1alpha1.ManagedNamespace{}).
		WithEventFilter(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, predicate.LabelChangedPredicate{})).
		Named(controllerManagedNamespace).
		Owns(&corev1.Namespace{}).
		// Configurations apply cluster-wide: any change to a
		// ManagedNamespaceConfiguration must re-reconcile every
		// ManagedNamespace so existing namespaces converge.
		Watches(&operatorv1alpha1.ManagedNamespaceConfiguration{}, handler.EnqueueRequestsFromMapFunc(r.mapConfigurationsToNamespaces)).
		Complete(r)
}

// mapConfigurationsToNamespaces maps any ManagedNamespaceConfiguration event to
// a reconcile request for every ManagedNamespace instance.
func (r *ManagedNamespaceReconciler) mapConfigurationsToNamespaces(ctx context.Context, _ client.Object) []reconcile.Request {
	var managedNamespaces operatorv1alpha1.ManagedNamespaceList
	if err := r.List(ctx, &managedNamespaces); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(managedNamespaces.Items))
	for i := range managedNamespaces.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&managedNamespaces.Items[i])})
	}
	return requests
}
