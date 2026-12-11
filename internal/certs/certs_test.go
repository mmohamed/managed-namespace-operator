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
	holder := NewHolder()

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
