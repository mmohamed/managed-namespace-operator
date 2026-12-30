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
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	operatorv1alpha1 "github.com/mmohamed/managed-namespace/api/v1alpha1"
)

// TestCallbackReusesConnections verifies that repeated callbacks reuse pooled
// connections (the response body is drained and the transport is shared),
// instead of opening - and leaking - a new connection per call. It would fail
// with the previous behaviour (a fresh transport per call, body not drained).
func TestCallbackReusesConnections(t *testing.T) {
	var mu sync.Mutex
	conns := map[string]struct{}{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		if s == http.StateActive {
			mu.Lock()
			conns[c.RemoteAddr().String()] = struct{}{}
			mu.Unlock()
		}
	}
	srv.Start()
	defer srv.Close()

	// A shared, keep-alive transport (as the production default is). Injected so
	// the SSRF dialer does not block the local test server.
	r := &ManagedNamespaceReconciler{CallbackTransport: &http.Transport{
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 2,
	}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "x"}}
	cb := &operatorv1alpha1.Callbacks{URI: srv.URL}
	for range 10 {
		if err := r.doCallbackRequest(context.Background(), cb, ns); err != nil {
			t.Fatalf("callback failed: %v", err)
		}
	}
	mu.Lock()
	n := len(conns)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("expected 10 callbacks to reuse a single pooled connection, got %d distinct connections", n)
	}
}

// TestCallbackCACertDoesNotMutateSharedTransport verifies a per-callback CACert
// is applied on a clone, never on the shared transport (no data race, no CA
// leaking to other callbacks).
func TestCallbackCACertDoesNotMutateSharedTransport(t *testing.T) {
	if sharedCallbackTransport.TLSClientConfig != nil {
		t.Fatal("precondition: shared transport must start without TLSClientConfig")
	}
	r := &ManagedNamespaceReconciler{}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "x"}}
	// Points at a blocked (loopback) address on purpose: the request fails, but
	// the clone-with-CA path still runs before dialing.
	cb := &operatorv1alpha1.Callbacks{URI: "https://127.0.0.1:1/", Timeout: "2s", CACert: testCACert}
	_ = r.doCallbackRequest(context.Background(), cb, ns)
	if sharedCallbackTransport.TLSClientConfig != nil {
		t.Fatal("shared transport TLSClientConfig was mutated by a per-callback CACert")
	}
}

// a syntactically valid self-signed PEM (content irrelevant: only the no-mutation
// invariant is asserted).
const testCACert = `-----BEGIN CERTIFICATE-----
MIIBFTCBvaADAgECAgEBMAoGCCqGSM49BAMCMAAwHhcNMjYwMTAxMDAwMDAwWhcN
MjcwMTAxMDAwMDAwWjAAMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEa1b2y3Jm
pQ0F0r2i3iu2k0m0Q0V0a1b2y3JmpQ0F0r2i3iu2k0m0Q0V0a1b2y3JmpQ0F0r2i
3iu2k0m0Q6MCMAAwCgYIKoZIzj0EAwIDSAAwRQIhAP//////////////////////
////////////////AiAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA==
-----END CERTIFICATE-----`
