// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package forwarded

import (
	"net/http/httptest"
	"testing"
)

func TestFromLocalProxy(t *testing.T) {
	for remote, want := range map[string]bool{
		"127.0.0.1:5000":   true,
		"127.0.0.2:5000":   true,
		"[::1]:5000":       true,
		"10.0.0.2:5000":    false,
		"203.0.113.9:5000": false,
		"[2001:db8::1]:80": false,
		"127.0.0.1":        false, // not host:port
		"localhost:5000":   false, // a name, not an address
		"":                 false,
	} {
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = remote
		if got := FromLocalProxy(req); got != want {
			t.Errorf("%q: %v, want %v", remote, got, want)
		}
	}
}
