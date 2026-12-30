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
	"strings"
	"testing"
)

// TestIsBlockedCallbackIP verifies the SSRF blocklist used for callback
// destinations: loopback, link-local (cloud metadata 169.254.169.254) and the
// AWS IMDSv6 address must be blocked; ordinary and cluster-internal ranges
// must stay reachable (callbacks to in-cluster services are a legitimate use).
func TestIsBlockedCallbackIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.1.2.3", // IPv4 loopback
		"0.0.0.0",   // IPv4 "this host" (reaches loopback)
		"::", "::1", // IPv6 unspecified / loopback
		"169.254.169.254", "169.254.1.1", // cloud metadata / link-local
		"fe80::1",                // IPv6 link-local
		"fd00:ec2::254",          // AWS IMDSv6
		"fd00:ec2::23",           // AWS EKS Pod Identity (IPv6)
		"169.254.170.23",         // AWS EKS Pod Identity (IPv4)
		"fd20:ce::254",           // GCP metadata (IPv6)
		"192.0.0.192",            // Oracle metadata (legacy)
		"168.63.129.16",          // Azure WireServer
		"100.100.100.200",        // Alibaba metadata
		"::ffff:169.254.169.254", // IPv4-mapped metadata
		"64:ff9b::a9fe:a9fe",     // NAT64-mapped 169.254.169.254
		"64:ff9b::7f00:1",        // NAT64-mapped 127.0.0.1
	}
	for _, address := range blocked {
		if !isBlockedCallbackIP(net.ParseIP(address)) {
			t.Errorf("expected %s to be blocked", address)
		}
	}
	allowed := []string{
		"8.8.8.8", "10.0.0.1", "192.168.1.1", "172.16.0.1",
		"10.96.0.10", // cluster Service CIDR must stay reachable
		"2001:4860:4860::8888",
		"64:ff9b::808:808", // NAT64-mapped 8.8.8.8 (external) stays allowed
	}
	for _, address := range allowed {
		if isBlockedCallbackIP(net.ParseIP(address)) {
			t.Errorf("expected %s to be allowed", address)
		}
	}
}

// TestCallbackDialContextBlocksReservedRanges verifies the dialer refuses
// reserved ranges before connecting, including via hostnames resolving to them.
func TestCallbackDialContextBlocksReservedRanges(t *testing.T) {
	ctx := context.Background()
	for _, address := range []string{"127.0.0.1:9999", "localhost:9999", "[::1]:9999"} {
		_, err := callbackDialContext(ctx, "tcp", address)
		if err == nil || !strings.Contains(err.Error(), "blocked") {
			t.Errorf("expected callbackDialContext(%q) to be blocked, got: %v", address, err)
		}
	}
	// Allowed ranges pass the filter (the dial itself may fail — only the
	// filter verdict is asserted here).
	if _, err := callbackDialContext(ctx, "tcp", "10.255.255.1:9999"); err != nil && strings.Contains(err.Error(), "blocked") {
		t.Errorf("filter must not block 10.255.255.1, got: %v", err)
	}
}
