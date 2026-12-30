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

// Package certs provides self-signed certificate generation for the operator's
// admission webhook, so the manager can serve TLS without cert-manager. When no
// external certificates are configured, the manager generates a self-signed CA,
// persists it in a Secret (see LoadOrCreateCA) so that the same CA - and
// therefore the same caBundle - survives manager restarts, serves the webhook
// with a leaf certificate signed by that CA and injects the CA into its own
// ValidatingWebhookConfiguration (see
// internal/controller.WebhookCABundleReconciler).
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

// DefaultValidity is the lifetime of generated certificates. The CA is persisted
// (LoadOrCreateCA) and reused across manager restarts, so a long validity
// simply avoids expiry on long-running clusters. It is a deliberate trade-off:
// the persisted CA is never rotated automatically. The README describes the
// manual rotation; cert-manager is the option for automatic rotation.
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

// CA is a self-signed certificate authority (ECDSA P-256) that signs the
// webhook serving certificates. Persist it with LoadOrCreateCA to keep the same
// CA - and therefore the same caBundle - across manager restarts: admission
// then never observes a caBundle/certificate mismatch during a restart.
type CA struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

// GenerateCA creates a new self-signed CA (ECDSA P-256).
func GenerateCA(validity time.Duration) (*CA, error) {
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
	return &CA{key: caKey, cert: caCert}, nil
}

// LoadCA parses a CA from its PEM-encoded certificate and private key and
// verifies that the key matches the certificate.
func LoadCA(certPEM, keyPEM []byte) (*CA, error) {
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("invalid CA certificate PEM")
	}
	caCert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing CA certificate: %w", err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, fmt.Errorf("invalid CA private key PEM")
	}
	rawKey, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing CA private key: %w", err)
	}
	caKey, ok := rawKey.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("CA private key is not ECDSA")
	}
	caKeyPub, ok := caKey.Public().(*ecdsa.PublicKey)
	caCertPub, okCert := caCert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !okCert || !caKeyPub.Equal(caCertPub) {
		return nil, fmt.Errorf("CA private key does not match the CA certificate")
	}
	return &CA{key: caKey, cert: caCert}, nil
}

// CertPEM returns the PEM-encoded CA certificate, suitable for injection into
// a ValidatingWebhookConfiguration caBundle field.
func (ca *CA) CertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})
}

// KeyPEM returns the PEM-encoded (PKCS#8) CA private key.
func (ca *CA) KeyPEM() []byte {
	der, err := x509.MarshalPKCS8PrivateKey(ca.key)
	if err != nil {
		// MarshalPKCS8PrivateKey only fails for unsupported key types; the CA
		// key is always ECDSA P-256.
		return nil
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// SignLeaf issues a serving certificate valid for the given DNS names and IP
// addresses, signed by the CA.
func (ca *CA) SignLeaf(dnsNames []string, ips []net.IP, validity time.Duration) (tls.Certificate, error) {
	if validity <= 0 {
		validity = DefaultValidity
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generating leaf private key: %w", err)
	}
	now := time.Now()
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
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca.cert, &leafKey.PublicKey, ca.key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("creating serving certificate: %w", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{leafDER, ca.cert.Raw},
		PrivateKey:  leafKey,
	}, nil
}

// GenerateSelfSigned creates a new self-signed CA (ECDSA P-256) and a serving
// certificate valid for the given DNS names and IP addresses. The CA is not
// persisted: use LoadOrCreateCA to keep a CA stable across manager restarts.
func GenerateSelfSigned(dnsNames []string, ips []net.IP, validity time.Duration) (*Bundle, error) {
	ca, err := GenerateCA(validity)
	if err != nil {
		return nil, err
	}
	leaf, err := ca.SignLeaf(dnsNames, ips, validity)
	if err != nil {
		return nil, err
	}
	return &Bundle{
		CAPEM:    ca.CertPEM(),
		Leaf:     leaf,
		DNSNames: append([]string(nil), dnsNames...),
	}, nil
}

// Holder atomically holds the current self-signed Bundle, allowing the served
// certificate to be swapped without restarting the manager (the webhook TLS
// configuration resolves the certificate through GetCertificate on every
// handshake). When constructed with a CA (NewHolder), that CA is used to sign
// every serving certificate: the CA is stable for the lifetime of the Holder,
// so the caBundle injected from it never changes. A nil CA makes the Holder
// generate an ephemeral one on first use (previous behaviour).
type Holder struct {
	mu     sync.Mutex
	ca     *CA
	bundle *Bundle
}

// NewHolder returns a Holder signing serving certificates with the given CA.
// When ca is nil, the Holder generates an ephemeral CA on first use.
func NewHolder(ca *CA) *Holder {
	return &Holder{ca: ca}
}

// Ensure returns the current bundle, signing a new serving leaf (covering the
// union of previously covered and requested DNS names) when the requested names
// are not all covered by the current certificate. The CA itself is generated
// once (when nil) and never regenerated, so the CAPEM - and therefore the
// injected caBundle - stays stable.
func (h *Holder) Ensure(dnsNames []string, ips []net.IP, validity time.Duration) (*Bundle, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.ca == nil {
		ca, err := GenerateCA(validity)
		if err != nil {
			return nil, err
		}
		h.ca = ca
	}
	if h.bundle != nil && covers(h.bundle.DNSNames, dnsNames) {
		return h.bundle, nil
	}
	// Union of previously covered names and the requested ones.
	names := unionNames(h.bundle, dnsNames)
	leaf, err := h.ca.SignLeaf(names, ips, validity)
	if err != nil {
		return nil, err
	}
	h.bundle = &Bundle{
		CAPEM:    h.ca.CertPEM(),
		Leaf:     leaf,
		DNSNames: names,
	}
	return h.bundle, nil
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
