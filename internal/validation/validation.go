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

	"gopkg.in/yaml.v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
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

	if callback.Retries != nil && *callback.Retries < 0 {
		allErrs = append(allErrs, field.Invalid(path.Child("retries"), *callback.Retries, "retries must be greater or equal to 0"))
	}

	for i, header := range callback.Headers {
		headerPath := path.Child("headers").Index(i)
		if strings.TrimSpace(header.Name) == "" {
			allErrs = append(allErrs, field.Required(headerPath.Child("name"), "header name is required"))
		}
	}

	return allErrs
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
