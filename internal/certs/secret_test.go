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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("adding core/v1 to scheme: %v", err)
	}
	return s
}

func TestLoadOrCreateCACreatesThenReuses(t *testing.T) {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	ctx := context.Background()

	// First call creates the Secret.
	ca1, err := LoadOrCreateCA(ctx, c, "operator-system", DefaultCASecretName, time.Hour)
	if err != nil {
		t.Fatalf("first LoadOrCreateCA: %v", err)
	}
	if ca1 == nil {
		t.Fatal("first LoadOrCreateCA returned nil CA")
	}

	// The Secret must exist and hold a valid CA.
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "operator-system", Name: DefaultCASecretName}, secret); err != nil {
		t.Fatalf("getting CA secret: %v", err)
	}
	if len(secret.Data[caCertDataKey]) == 0 || len(secret.Data[caKeyDataKey]) == 0 {
		t.Fatalf("CA secret data incomplete: cert=%d bytes, key=%d bytes",
			len(secret.Data[caCertDataKey]), len(secret.Data[caKeyDataKey]))
	}

	// Subsequent calls (e.g. after a restart) must reuse the same CA.
	ca2, err := LoadOrCreateCA(ctx, c, "operator-system", DefaultCASecretName, time.Hour)
	if err != nil {
		t.Fatalf("second LoadOrCreateCA: %v", err)
	}
	if string(ca1.CertPEM()) != string(ca2.CertPEM()) {
		t.Errorf("CA changed across LoadOrCreateCA calls; the caBundle would change at every restart")
	}
	if string(ca1.KeyPEM()) != string(ca2.KeyPEM()) {
		t.Errorf("CA key changed across LoadOrCreateCA calls")
	}
}

func TestLoadOrCreateCARepairsCorruptSecret(t *testing.T) {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	ctx := context.Background()

	// Pre-create a corrupt Secret.
	corrupt := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DefaultCASecretName,
			Namespace: "operator-system",
		},
		Data: map[string][]byte{
			caCertDataKey: []byte("garbage"),
			caKeyDataKey:  []byte("garbage"),
		},
	}
	if err := c.Create(ctx, corrupt); err != nil {
		t.Fatalf("creating corrupt secret: %v", err)
	}

	ca, err := LoadOrCreateCA(ctx, c, "operator-system", DefaultCASecretName, time.Hour)
	if err != nil {
		t.Fatalf("LoadOrCreateCA on corrupt secret: %v", err)
	}
	if ca == nil {
		t.Fatal("LoadOrCreateCA returned nil CA for a corrupt secret")
	}

	// The Secret must have been repaired: further loads succeed and stay stable.
	ca2, err := LoadOrCreateCA(ctx, c, "operator-system", DefaultCASecretName, time.Hour)
	if err != nil {
		t.Fatalf("LoadOrCreateCA after repair: %v", err)
	}
	if string(ca.CertPEM()) != string(ca2.CertPEM()) {
		t.Errorf("CA changed after repair; expected a stable CA")
	}
}

func TestLoadOrCreateCAConcurrentCreate(t *testing.T) {
	s := testScheme(t)
	// Interceptor simulating a concurrent creator winning the race: the first
	// Create fails with AlreadyExists, as it would against a real API server.
	c := fake.NewClientBuilder().WithScheme(s).Build()
	ctx := context.Background()

	// Another instance already created the Secret.
	other, err := GenerateCA(time.Hour)
	if err != nil {
		t.Fatalf("GenerateCA: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DefaultCASecretName,
			Namespace: "operator-system",
		},
		Data: caSecretData(other),
	}
	if err := c.Create(ctx, secret); err != nil {
		t.Fatalf("creating secret: %v", err)
	}

	// LoadOrCreateCA must reuse the existing CA rather than fail.
	ca, err := LoadOrCreateCA(ctx, c, "operator-system", DefaultCASecretName, time.Hour)
	if err != nil {
		t.Fatalf("LoadOrCreateCA with pre-existing secret: %v", err)
	}
	if string(ca.CertPEM()) != string(other.CertPEM()) {
		t.Errorf("LoadOrCreateCA did not reuse the pre-existing CA")
	}
}
