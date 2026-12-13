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

// Package certs provides in-memory self-signed certificate generation for the
// operator's admission webhook, so the manager can serve TLS without
// cert-manager. When no external certificates are configured, the manager
// generates a self-signed CA, serves the webhook with the matching leaf
// certificate and injects the CA into its own ValidatingWebhookConfiguration
// (see internal/controller.WebhookCABundleReconciler).
package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"
)

// DefaultValidity is the lifetime of generated certificates. Certificates are
// regenerated at every manager start in self-signed mode, so a long validity
// simply avoids expiry on long-running pods.
const DefaultValidity = 10 * 365 * 24 * time.Hour

// Bundle is a self-signed CA with the serving certificate it issued.
type Bundle struct {
	// CAPEM is the PEM-encoded CA certificate, suitable for injection into
	// a ValidatingWebhookConfiguration caBundle field.
	CAPEM []byte
	// Leaf is the serving certificate/key pair signed by the CA.
	Leaf tls.Certificate
	// DNSNames lists the DNS SANs covered by the leaf certificate.
	DNSNames []string
}

// GenerateSelfSigned creates a new self-signed CA (ECDSA P-256) and a serving
// certificate valid for the given DNS names and IP addresses.
func GenerateSelfSigned(dnsNames []string, ips []net.IP, validity time.Duration) (*Bundle, error) {
	if validity <= 0 {
		validity = DefaultValidity
	}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating CA private key: %w", err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          randSerial(),
		Subject:               pkix.Name{CommonName: "managed-namespace-self-signed-ca", Organization: []string{"managed-namespace"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(validity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("creating CA certificate: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, fmt.Errorf("parsing CA certificate: %w", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating leaf private key: %w", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber:          randSerial(),
		Subject:               pkix.Name{CommonName: "managed-namespace-webhook"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(validity),
		DNSNames:              dnsNames,
		IPAddresses:           ips,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("creating serving certificate: %w", err)
	}

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if caPEM == nil {
		return nil, fmt.Errorf("encoding CA certificate to PEM")
	}

	return &Bundle{
		CAPEM: caPEM,
		Leaf: tls.Certificate{
			Certificate: [][]byte{leafDER, caDER},
			PrivateKey:  leafKey,
		},
		DNSNames: append([]string(nil), dnsNames...),
	}, nil
}

// Holder atomically holds the current self-signed Bundle, allowing the served
// certificate to be swapped without restarting the manager (the webhook TLS
// configuration resolves the certificate through GetCertificate on every
// handshake).
type Holder struct {
	mu     sync.Mutex
	bundle *Bundle
}

// NewHolder returns an empty Holder.
func NewHolder() *Holder {
	return &Holder{}
}

// Ensure returns the current bundle, regenerating it (new CA and leaf) when the
// requested DNS names are not all covered by the current certificate. Names
// covered by the previous bundle are preserved so fallbacks (e.g. localhost)
// survive regeneration.
func (h *Holder) Ensure(dnsNames []string, ips []net.IP, validity time.Duration) (*Bundle, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.bundle != nil && covers(h.bundle.DNSNames, dnsNames) {
		return h.bundle, nil
	}
	// Union of previously covered names and the requested ones.
	names := unionNames(h.bundle, dnsNames)
	bundle, err := GenerateSelfSigned(names, ips, validity)
	if err != nil {
		return nil, err
	}
	h.bundle = bundle
	return bundle, nil
}

// Current returns the current bundle, or nil if none was generated yet.
func (h *Holder) Current() *Bundle {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.bundle
}

// TLSOption returns a webhook TLS option serving the holder's current
// certificate. Setting cfg.GetCertificate makes controller-runtime skip its
// file-based certificate watcher, so no certificate files are needed.
func (h *Holder) TLSOption() func(*tls.Config) {
	return func(cfg *tls.Config) {
		cfg.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			bundle := h.Current()
			if bundle == nil {
				return nil, fmt.Errorf("no webhook certificate available yet")
			}
			leaf := bundle.Leaf
			return &leaf, nil
		}
	}
}

func covers(have, need []string) bool {
	known := map[string]bool{}
	for _, name := range have {
		known[strings.ToLower(name)] = true
	}
	for _, name := range need {
		if name == "" {
			continue
		}
		if !known[strings.ToLower(name)] {
			return false
		}
	}
	return true
}

func unionNames(previous *Bundle, requested []string) []string {
	seen := map[string]bool{}
	names := []string{}
	if previous != nil {
		for _, name := range previous.DNSNames {
			if name != "" && !seen[strings.ToLower(name)] {
				seen[strings.ToLower(name)] = true
				names = append(names, name)
			}
		}
	}
	for _, name := range requested {
		if name != "" && !seen[strings.ToLower(name)] {
			seen[strings.ToLower(name)] = true
			names = append(names, name)
		}
	}
	return names
}

func randSerial() *big.Int {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		// crypto/rand failure is fatal for certificate generation; fall back
		// to a time-based serial rather than crashing the manager.
		return big.NewInt(time.Now().UnixNano())
	}
	return serial
}
