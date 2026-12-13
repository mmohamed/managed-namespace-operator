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

// Package validation contains the shared validation rules applied to
// ManagedNamespaceConfiguration resources. It is used by both the validating
// webhook (admission time) and the controller (reconciliation time), so the
// rules can never diverge.
package validation

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
)

const (
	// MaxCallbackTimeout caps the per-request callback timeout. Callbacks are
	// executed synchronously from the reconciliation loop: an unbounded
	// timeout (e.g. "9999h") pointing at a non-responding endpoint would
	// stall the controller worker indefinitely (denial of service).
	MaxCallbackTimeout = 60 * time.Second
	// MaxCallbackRetries caps the number of retries so that the worst-case
	// work per callback ((MaxCallbackRetries+1) * MaxCallbackTimeout) stays
	// bounded.
	MaxCallbackRetries = 10
)

// ValidPSSLevels lists the Pod Security Standards levels accepted by the
// operator for enforce/audit/warn settings.
var ValidPSSLevels = []string{"privileged", "baseline", "restricted"}

// PSSLevelRank returns a rank for a PSS level, where a higher rank means a
// stricter level. It is used to resolve conflicts when several configurations
// define different PSS levels: the strictest level wins.
// Unknown levels return -1.
func PSSLevelRank(level string) int {
	switch level {
	case "privileged":
		return 1
	case "baseline":
		return 2
	case "restricted":
		return 3
	default:
		return -1
	}
}

// ValidateConfiguration validates a ManagedNamespaceConfiguration spec and
// returns a field.ErrorList with every detected problem (empty when valid).
func ValidateConfiguration(spec operatorv1alpha1.ManagedNamespaceConfigurationSpec) field.ErrorList {
	var allErrs field.ErrorList

	for i, resource := range spec.Resources {
		idxPath := field.NewPath("spec", "resources").Index(i)

		if strings.TrimSpace(resource.Content) == "" {
			allErrs = append(allErrs, field.Required(idxPath.Child("content"), "resource content must not be empty"))
			continue
		}
		if err := validateYAMLContent(resource.Content); err != nil {
			allErrs = append(allErrs, field.Invalid(idxPath.Child("content"), truncate(err.Error(), 200), "resource content must be valid YAML"))
		}
		if strings.TrimSpace(resource.Resource.Kind) == "" {
			allErrs = append(allErrs, field.Required(idxPath.Child("resource", "kind"), "resource kind is required"))
		}
		if strings.TrimSpace(resource.Resource.Name) == "" {
			allErrs = append(allErrs, field.Required(idxPath.Child("resource", "name"), "resource name is required"))
		}
	}

	allErrs = append(allErrs, validatePSS(spec.PSS)...)

	for i, callback := range spec.Callbacks {
		allErrs = append(allErrs, validateCallback(callback, field.NewPath("spec", "callbacks").Index(i))...)
	}

	return allErrs
}

// validateYAMLContent checks that content parses as a YAML mapping.
func validateYAMLContent(content string) error {
	out := map[string]any{}
	if err := yaml.Unmarshal([]byte(content), &out); err != nil {
		return err
	}
	// A YAML document that unmarshals to nil (empty document) is rejected:
	// resource content must describe at least a metadata block or similar.
	if out == nil {
		return fmt.Errorf("empty YAML document")
	}
	return nil
}

func validatePSS(pss operatorv1alpha1.PSSConfiguration) field.ErrorList {
	var allErrs field.ErrorList
	pssPath := field.NewPath("spec", "pssconfiguration")

	checks := []struct {
		name  string
		value string
	}{
		{"enforce", pss.Enforce},
		{"audit", pss.Audit},
		{"warn", pss.Warn},
	}
	for _, check := range checks {
		if check.value != "" && !slices.Contains(ValidPSSLevels, check.value) {
			allErrs = append(allErrs, field.NotSupported(pssPath.Child(check.name), check.value, ValidPSSLevels))
		}
	}
	return allErrs
}

func validateCallback(callback operatorv1alpha1.Callbacks, path *field.Path) field.ErrorList {
	var allErrs field.ErrorList

	if strings.TrimSpace(callback.URI) == "" {
		allErrs = append(allErrs, field.Required(path.Child("uri"), "callback URI is required"))
	} else {
		parsed, err := url.Parse(callback.URI)
		if err != nil {
			allErrs = append(allErrs, field.Invalid(path.Child("uri"), callback.URI, "callback URI must be a valid URL"))
		} else if parsed.Scheme != "http" && parsed.Scheme != "https" {
			allErrs = append(allErrs, field.Invalid(path.Child("uri"), callback.URI, "callback URI scheme must be http or https"))
		}
	}

	if strings.TrimSpace(callback.CACert) != "" {
		block, _ := pem.Decode([]byte(callback.CACert))
		if block == nil {
			allErrs = append(allErrs, field.Invalid(path.Child("cacert"), "provided content", "cacert must be a valid PEM certificate"))
		} else {
			if _, err := x509.ParseCertificate(block.Bytes); err != nil {
				allErrs = append(allErrs, field.Invalid(path.Child("cacert"), "provided content", "cacert must be a valid PEM certificate"))
			}
		}
	}

	if callback.Retries != nil && (*callback.Retries < 0 || *callback.Retries > MaxCallbackRetries) {
		allErrs = append(allErrs, field.Invalid(path.Child("retries"), *callback.Retries,
			fmt.Sprintf("retries must be between 0 and %d", MaxCallbackRetries)))
	}
	if callback.Timeout != "" {
		if d, err := time.ParseDuration(callback.Timeout); err != nil {
			allErrs = append(allErrs, field.Invalid(path.Child("timeout"), callback.Timeout,
				"timeout must be a valid duration (e.g. \"30s\")"))
		} else if d <= 0 || d > MaxCallbackTimeout {
			allErrs = append(allErrs, field.Invalid(path.Child("timeout"), callback.Timeout,
				fmt.Sprintf("timeout must be positive and <= %s", MaxCallbackTimeout)))
		}
	}

	for i, header := range callback.Headers {
		headerPath := path.Child("headers").Index(i)
		if strings.TrimSpace(header.Name) == "" {
			allErrs = append(allErrs, field.Required(headerPath.Child("name"), "header name is required"))
		}
	}

	return allErrs
}

// DangerousResourceWarnings returns non-blocking admission warnings for
// resource kinds that carry cluster-privilege risk when applied through a
// ManagedNamespaceConfiguration.
//
// The operator applies configuration content with its own service account
// identity: anyone allowed to create MNCs effectively delegates the
// operator's RBAC to them (Kubernetes escalation prevention still limits
// grants to permissions the operator already holds, but the operator's full
// permission set — e.g. ValidatingWebhookConfiguration updates — becomes
// reachable). Warnings make this visible to operators and auditors without
// breaking the legitimate "provision tenant RBAC via MNC" use case.
func DangerousResourceWarnings(spec operatorv1alpha1.ManagedNamespaceConfigurationSpec) []string {
	var warnings []string
	seen := map[string]bool{}
	for _, resource := range spec.Resources {
		kind := strings.TrimSpace(resource.Resource.Kind)
		if kind == "" {
			continue
		}
		warning, dangerous := dangerousKindWarning(apiGroupOf(resource.Resource.ApiVersion), kind)
		if !dangerous {
			continue
		}
		key := strings.ToLower(kind)
		if seen[key] {
			continue
		}
		seen[key] = true
		warnings = append(warnings, warning)
	}
	return warnings
}

// apiGroupOf extracts the API group from an apiVersion string
// ("v1" -> "", "rbac.authorization.k8s.io/v1" -> "rbac.authorization.k8s.io").
func apiGroupOf(apiVersion string) string {
	apiVersion = strings.TrimSpace(apiVersion)
	if i := strings.LastIndex(apiVersion, "/"); i >= 0 {
		return apiVersion[:i]
	}
	return ""
}

// dangerousKindWarning reports whether a kind carries cluster-privilege risk
// and returns the warning message to display at admission time.
func dangerousKindWarning(group, kind string) (string, bool) {
	switch {
	case strings.EqualFold(group, "rbac.authorization.k8s.io"):
		return fmt.Sprintf("resource kind %q is an RBAC object: it is applied with the operator's own identity, so MNC-create permission delegates the operator's RBAC to its creator (grants remain bounded by Kubernetes escalation prevention)", kind), true
	case strings.EqualFold(group, "admissionregistration.k8s.io") &&
		(strings.EqualFold(kind, "ValidatingWebhookConfiguration") || strings.EqualFold(kind, "MutatingWebhookConfiguration")):
		return fmt.Sprintf("resource kind %q configures cluster-wide admission control: applying it lets the configuration creator redirect or disable validating webhooks", kind), true
	case strings.EqualFold(group, "authentication.k8s.io") && strings.EqualFold(kind, "TokenRequest"):
		return fmt.Sprintf("resource kind %q requests service account tokens: applying it lets the configuration creator obtain credentials beyond their own", kind), true
	case strings.EqualFold(group, "") &&
		(strings.EqualFold(kind, "Secret") || strings.EqualFold(kind, "ServiceAccount")):
		return fmt.Sprintf("resource kind %q is a sensitive core object: content is applied with the operator's identity and may expose credentials cluster-wide depending on the operator's RBAC", kind), true
	}
	return "", false
}

// ToAggregate converts a field.ErrorList into a single error suitable for an
// admission response, or nil when the list is empty.
func ToAggregate(errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(
		operatorv1alpha1.GroupVersion.WithKind("ManagedNamespaceConfiguration").GroupKind(),
		"", errs,
	)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
