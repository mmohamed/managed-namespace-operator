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
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"slices"
	"testing"
	"time"
)

func TestGenerateSelfSigned(t *testing.T) {
	dnsNames := []string{"webhook-service.operator-system.svc", "webhook-service.operator-system.svc.cluster.local"}
	ips := []net.IP{net.ParseIP("127.0.0.1")}

	bundle, err := GenerateSelfSigned(dnsNames, ips, time.Hour)
	if err != nil {
		t.Fatalf("GenerateSelfSigned: %v", err)
	}

	// CA PEM must be decodable and usable as a root.
	block, _ := pem.Decode(bundle.CAPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("CAPEM is not a valid PEM certificate")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parsing CA certificate: %v", err)
	}
	if !caCert.IsCA {
		t.Errorf("generated CA certificate is not a CA")
	}

	// The serving leaf must verify against the CA for the requested names.
	leaf, err := x509.ParseCertificate(bundle.Leaf.Certificate[0])
	if err != nil {
		t.Fatalf("parsing leaf certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	if _, err := leaf.Verify(x509.VerifyOptions{
		DNSName: "webhook-service.operator-system.svc",
		Roots:   pool,
	}); err != nil {
		t.Errorf("leaf does not verify against CA: %v", err)
	}
	// IP SANs must be present on the leaf (x509.VerifyOptions has no IP field;
	// check them directly).
	if len(leaf.IPAddresses) != len(ips) {
		t.Errorf("leaf IP SANs = %v, want %v", leaf.IPAddresses, ips)
	}

	// SANs must be present on the leaf.
	for _, name := range dnsNames {
		if !containsString(leaf.DNSNames, name) {
			t.Errorf("leaf missing DNS SAN %q (has %v)", name, leaf.DNSNames)
		}
	}
}

func TestHolderEnsure(t *testing.T) {
	holder := NewHolder(nil)

	// First Ensure generates a bundle.
	b1, err := holder.Ensure([]string{"a.svc"}, nil, time.Hour)
	if err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if b1 == nil {
		t.Fatal("first Ensure returned nil bundle")
	}

	// Same names: the bundle must be reused (no regeneration).
	b2, err := holder.Ensure([]string{"a.svc"}, nil, time.Hour)
	if err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if b1 != b2 {
		t.Errorf("Ensure regenerated the bundle for the same DNS names")
	}

	// New names: the bundle must be regenerated and cover both old and new.
	b3, err := holder.Ensure([]string{"b.svc"}, nil, time.Hour)
	if err != nil {
		t.Fatalf("third Ensure: %v", err)
	}
	if b3 == b1 {
		t.Errorf("Ensure did not regenerate for new DNS names")
	}
	for _, name := range []string{"a.svc", "b.svc"} {
		if !containsString(b3.DNSNames, name) {
			t.Errorf("regenerated bundle missing %q (has %v)", name, b3.DNSNames)
		}
	}

	// The TLS option must serve the current leaf.
	var cfg tls.Config
	holder.TLSOption()(&cfg)
	if cfg.GetCertificate == nil {
		t.Fatal("TLSOption did not set GetCertificate")
	}
	served, err := cfg.GetCertificate(nil)
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	if served == nil || len(served.Certificate) == 0 {
		t.Fatal("GetCertificate returned an empty certificate")
	}
}

func containsString(haystack []string, needle string) bool {
	return slices.Contains(haystack, needle)
}

func TestLoadCARoundTrip(t *testing.T) {
	ca, err := GenerateCA(time.Hour)
	if err != nil {
		t.Fatalf("GenerateCA: %v", err)
	}

	// The PEM round trip must yield a CA that signs serving certificates the
	// API server can verify against the CA certificate.
	reloaded, err := LoadCA(ca.CertPEM(), ca.KeyPEM())
	if err != nil {
		t.Fatalf("LoadCA: %v", err)
	}
	if string(reloaded.CertPEM()) != string(ca.CertPEM()) {
		t.Errorf("reloaded CA certificate differs from the original")
	}
	leaf, err := reloaded.SignLeaf([]string{"webhook-service.operator-system.svc"}, nil, time.Hour)
	if err != nil {
		t.Fatalf("SignLeaf: %v", err)
	}
	leafCert, err := x509.ParseCertificate(leaf.Certificate[0])
	if err != nil {
		t.Fatalf("parsing leaf: %v", err)
	}
	pool := x509.NewCertPool()
	caBlock, _ := pem.Decode(ca.CertPEM())
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatalf("parsing CA: %v", err)
	}
	pool.AddCert(caCert)
	if _, err := leafCert.Verify(x509.VerifyOptions{
		DNSName: "webhook-service.operator-system.svc",
		Roots:   pool,
	}); err != nil {
		t.Errorf("leaf signed by the reloaded CA does not verify: %v", err)
	}
}

func TestLoadCARejectsInvalidInput(t *testing.T) {
	ca1, err := GenerateCA(time.Hour)
	if err != nil {
		t.Fatalf("GenerateCA: %v", err)
	}
	ca2, err := GenerateCA(time.Hour)
	if err != nil {
		t.Fatalf("GenerateCA: %v", err)
	}

	cases := []struct {
		name    string
		certPEM []byte
		keyPEM  []byte
	}{
		{"garbage", []byte("not pem"), []byte("not pem")},
		{"missing key", ca1.CertPEM(), nil},
		{"missing cert", nil, ca1.KeyPEM()},
		{"mismatched key", ca1.CertPEM(), ca2.KeyPEM()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadCA(tc.certPEM, tc.keyPEM); err == nil {
				t.Errorf("LoadCA accepted invalid input")
			}
		})
	}
}

func TestHolderStableCAAcrossRestarts(t *testing.T) {
	// Simulate manager restarts: the CA is persisted once and reloaded by each
	// new manager instance. Every instance must expose the same CAPEM (stable
	// caBundle), even though each signs a fresh serving leaf.
	ca, err := GenerateCA(time.Hour)
	if err != nil {
		t.Fatalf("GenerateCA: %v", err)
	}

	h1 := NewHolder(ca)
	h2 := NewHolder(mustLoadCA(t, ca.CertPEM(), ca.KeyPEM()))
	h3 := NewHolder(mustLoadCA(t, ca.CertPEM(), ca.KeyPEM()))

	b1, err := h1.Ensure([]string{"a.svc"}, nil, time.Hour)
	if err != nil {
		t.Fatalf("h1 Ensure: %v", err)
	}
	b2, err := h2.Ensure([]string{"a.svc"}, nil, time.Hour)
	if err != nil {
		t.Fatalf("h2 Ensure: %v", err)
	}
	b3, err := h3.Ensure([]string{"a.svc"}, nil, time.Hour)
	if err != nil {
		t.Fatalf("h3 Ensure: %v", err)
	}

	if string(b1.CAPEM) != string(b2.CAPEM) || string(b2.CAPEM) != string(b3.CAPEM) {
		t.Errorf("CAPEM differs across Holder instances backed by the same CA")
	}
	// Each instance signs its own leaf, but every leaf verifies against the CA.
	pool := x509.NewCertPool()
	caBlock, _ := pem.Decode(b1.CAPEM)
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatalf("parsing CA: %v", err)
	}
	pool.AddCert(caCert)
	for i, b := range []*Bundle{b1, b2, b3} {
		leaf, err := x509.ParseCertificate(b.Leaf.Certificate[0])
		if err != nil {
			t.Fatalf("parsing leaf %d: %v", i, err)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{
			DNSName: "a.svc",
			Roots:   pool,
		}); err != nil {
			t.Errorf("leaf %d does not verify against the stable CA: %v", i, err)
		}
	}
}

func mustLoadCA(t *testing.T, certPEM, keyPEM []byte) *CA {
	t.Helper()
	ca, err := LoadCA(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("LoadCA: %v", err)
	}
	return ca
}
