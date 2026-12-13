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

package validation

import (
	"testing"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
)

func validSpec() operatorv1alpha1.ManagedNamespaceConfigurationSpec {
	return operatorv1alpha1.ManagedNamespaceConfigurationSpec{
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
				URI:     "https://example.com/hook?target=__TARGET__",
				Method:  "POST",
				Retries: int32Ptr(3),
			},
		},
	}
}

func int32Ptr(v int32) *int32 { return &v }

func TestPSSLevelRank(t *testing.T) {
	if PSSLevelRank("privileged") >= PSSLevelRank("baseline") {
		t.Errorf("privileged should be less strict than baseline")
	}
	if PSSLevelRank("baseline") >= PSSLevelRank("restricted") {
		t.Errorf("baseline should be less strict than restricted")
	}
	if PSSLevelRank("unknown") != -1 {
		t.Errorf("unknown level should return -1, got %d", PSSLevelRank("unknown"))
	}
}

func TestValidateConfigurationValid(t *testing.T) {
	errs := ValidateConfiguration(validSpec())
	if len(errs) != 0 {
		t.Errorf("expected no errors, got: %v", errs)
	}
}

func TestValidateConfigurationInvalidYAML(t *testing.T) {
	spec := validSpec()
	spec.Resources[0].Content = "a=b\nc=d\n: :"
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for invalid YAML content")
	}
}

func TestValidateConfigurationEmptyContent(t *testing.T) {
	spec := validSpec()
	spec.Resources[0].Content = "   "
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for empty content")
	}
}

func TestValidateConfigurationMissingKind(t *testing.T) {
	spec := validSpec()
	spec.Resources[0].Resource.Kind = ""
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for missing kind")
	}
}

func TestValidateConfigurationInvalidPSS(t *testing.T) {
	spec := validSpec()
	spec.PSS.Enforce = "rootless"
	spec.PSS.Audit = "baseline"
	spec.PSS.Warn = "nope"
	errs := ValidateConfiguration(spec)
	if len(errs) != 2 {
		t.Errorf("expected 2 PSS errors (enforce, warn), got %d: %v", len(errs), errs)
	}
}

func TestValidateConfigurationInvalidCallbackURI(t *testing.T) {
	spec := validSpec()
	spec.Callbacks[0].URI = "ftp://example.com"
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for non-http scheme")
	}

	spec.Callbacks[0].URI = "://invalid"
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for invalid URL")
	}

	spec.Callbacks[0].URI = ""
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for empty URI")
	}
}

func TestValidateConfigurationInvalidCACert(t *testing.T) {
	spec := validSpec()
	spec.Callbacks[0].CACert = "not-a-certificate"
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for invalid cacert")
	}
}

func TestValidateConfigurationNegativeRetries(t *testing.T) {
	spec := validSpec()
	spec.Callbacks[0].Retries = int32Ptr(-1)
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for negative retries")
	}
}

func TestValidateConfigurationEmptyHeaderName(t *testing.T) {
	spec := validSpec()
	spec.Callbacks[0].Headers = []operatorv1alpha1.HTTPHeader{{Name: "", Value: "x"}}
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for empty header name")
	}
}

func TestToAggregate(t *testing.T) {
	if err := ToAggregate(nil); err != nil {
		t.Errorf("expected nil error for empty list")
	}
	spec := validSpec()
	spec.PSS.Enforce = "invalid"
	if ToAggregate(ValidateConfiguration(spec)) == nil {
		t.Errorf("expected aggregated error")
	}
}

func TestValidateConfigurationCallbackTimeoutCapped(t *testing.T) {
	spec := validSpec()
	// A bounded timeout is accepted.
	spec.Callbacks[0].Timeout = "30s"
	if len(ValidateConfiguration(spec)) != 0 {
		t.Errorf("expected no error for a bounded timeout")
	}
	// An unbounded timeout (the DoS vector) is rejected.
	spec.Callbacks[0].Timeout = "9999h"
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for an unbounded callback timeout")
	}
	// A zero/negative timeout is rejected.
	spec.Callbacks[0].Timeout = "0s"
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error for a zero timeout")
	}
}

func TestValidateConfigurationCallbackRetriesCapped(t *testing.T) {
	spec := validSpec()
	spec.Callbacks[0].Retries = int32Ptr(MaxCallbackRetries)
	if len(ValidateConfiguration(spec)) != 0 {
		t.Errorf("expected no error at the retries cap")
	}
	spec.Callbacks[0].Retries = int32Ptr(MaxCallbackRetries + 1)
	if len(ValidateConfiguration(spec)) == 0 {
		t.Errorf("expected error above the retries cap")
	}
}

func TestDangerousResourceWarnings(t *testing.T) {
	// A benign ConfigMap produces no warning.
	if w := DangerousResourceWarnings(validSpec()); len(w) != 0 {
		t.Errorf("expected no warning for a ConfigMap, got %v", w)
	}
	// Privilege-sensitive kinds produce exactly one warning each (deduplicated).
	spec := validSpec()
	spec.Resources = append(spec.Resources,
		operatorv1alpha1.Resources{
			Resource: operatorv1alpha1.Resource{Kind: "ClusterRoleBinding", ApiVersion: "rbac.authorization.k8s.io/v1", Name: "a"},
			Content:  "roleRef: {}\nsubjects: []\n",
		},
		operatorv1alpha1.Resources{
			Resource: operatorv1alpha1.Resource{Kind: "ClusterRoleBinding", ApiVersion: "rbac.authorization.k8s.io/v1", Name: "b"},
			Content:  "roleRef: {}\nsubjects: []\n",
		},
		operatorv1alpha1.Resources{
			Resource: operatorv1alpha1.Resource{Kind: "Secret", ApiVersion: "v1", Name: "s"},
			Content:  "data: {}\n",
		},
	)
	warnings := DangerousResourceWarnings(spec)
	if len(warnings) != 2 {
		t.Errorf("expected 2 deduplicated warnings (RBAC + Secret), got %d: %v", len(warnings), warnings)
	}
}
