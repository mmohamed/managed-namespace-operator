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
	"strings"
	"testing"
)

// TestCallbackStateAnnotationKeyLength verifies the fingerprint annotation key
// stays a valid Kubernetes annotation key (name segment <= 63 chars) for any
// configuration name, that short names keep their readable form, and that the
// key is stable and distinct per index.
func TestCallbackStateAnnotationKey(t *testing.T) {
	segment := func(key string) string {
		if i := strings.LastIndex(key, "/"); i >= 0 {
			return key[i+1:]
		}
		return key
	}

	// Short name: readable, not hashed.
	short := callbackStateAnnotationKey("main-config", 0)
	if seg := segment(short); seg != "callback-state-main-config-0" {
		t.Fatalf("short name should stay readable, got %q", seg)
	}

	// Long name: hashed, still valid (<= 63) and distinct per index.
	long := strings.Repeat("a", 120)
	k0 := callbackStateAnnotationKey(long, 0)
	k1 := callbackStateAnnotationKey(long, 1)
	for _, k := range []string{k0, k1} {
		if seg := segment(k); len(seg) > 63 {
			t.Fatalf("name segment must be <= 63 chars, got %d (%q)", len(seg), seg)
		}
	}
	if k0 == k1 {
		t.Fatal("keys for different indexes must differ")
	}
	// Stable across calls.
	if k0 != callbackStateAnnotationKey(long, 0) {
		t.Fatal("key must be stable for the same inputs")
	}
	// Distinct per configuration name.
	if k0 == callbackStateAnnotationKey(strings.Repeat("b", 120), 0) {
		t.Fatal("keys for different configuration names must differ")
	}
}
