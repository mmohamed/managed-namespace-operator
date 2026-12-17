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

package certs

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// DefaultCASecretName is the name of the Secret holding the self-signed
	// webhook CA, in the operator's namespace.
	DefaultCASecretName = "managed-namespace-webhook-ca"

	// caCertDataKey is the Secret data key holding the PEM-encoded CA certificate.
	caCertDataKey = "ca.crt"
	// caKeyDataKey is the Secret data key holding the PEM-encoded CA private key.
	caKeyDataKey = "ca.key"
)

// LoadOrCreateCA returns the self-signed CA stored in the given Secret, creating
// or repairing it when necessary. The CA is stable across manager restarts: the
// caBundle injected from it never changes, so admission cannot observe a
// caBundle/certificate mismatch during a restart (which would otherwise reject
// every admission while failurePolicy is Fail).
//
// A corrupt or incomplete Secret is regenerated and overwritten. Concurrent
// creators are tolerated: the loser of the create race re-reads the winner's CA.
func LoadOrCreateCA(ctx context.Context, c client.Client, namespace, name string, validity time.Duration) (*CA, error) {
	secret := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret)
	if err == nil {
		ca, err := LoadCA(secret.Data[caCertDataKey], secret.Data[caKeyDataKey])
		if err == nil {
			return ca, nil
		}
		// Corrupt or incomplete Secret: regenerate and overwrite.
		ca, err = GenerateCA(validity)
		if err != nil {
			return nil, err
		}
		secret.Data = caSecretData(ca)
		if err := c.Update(ctx, secret); err != nil {
			return nil, err
		}
		return ca, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}

	ca, err := GenerateCA(validity)
	if err != nil {
		return nil, err
	}
	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "managed-namespace",
				"app.kubernetes.io/managed-by": "managed-namespace-operator",
			},
		},
		Data: caSecretData(ca),
	}
	if err := c.Create(ctx, secret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		// Another manager instance created the Secret concurrently: reuse it.
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
			return nil, err
		}
		return LoadCA(secret.Data[caCertDataKey], secret.Data[caKeyDataKey])
	}
	return ca, nil
}

// caSecretData builds the Secret data map holding a CA.
func caSecretData(ca *CA) map[string][]byte {
	return map[string][]byte{
		caCertDataKey: ca.CertPEM(),
		caKeyDataKey:  ca.KeyPEM(),
	}
}
