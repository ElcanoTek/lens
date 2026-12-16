// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package forwarded

import (
	"net/http"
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

func TestHostAndProto(t *testing.T) {
	req := func(remote string, headers ...string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Add(headers[i], headers[i+1])
		}
		return r
	}
	const local, remote = "127.0.0.1:5000", "203.0.113.9:5000"
	for _, c := range []struct {
		name      string
		r         *http.Request
		host, pro string
	}{
		{"plain", req(local, "X-Forwarded-Host", "lens.example.com", "X-Forwarded-Proto", "https"), "lens.example.com", "https"},
		{"port and case", req(local, "X-Forwarded-Host", "Lens.Example.com:8443", "X-Forwarded-Proto", "HTTP"), "Lens.Example.com:8443", "http"},
		{"ipv6", req(local, "X-Forwarded-Host", "[::1]:8808"), "[::1]:8808", ""},
		// An appending proxy puts its own value last; what the client sent
		// comes first and must not win.
		{"client value first", req(local, "X-Forwarded-Host", "evil.example, lens.example.com", "X-Forwarded-Proto", "http, https"), "lens.example.com", "https"},
		{"two header lines", req(local, "X-Forwarded-Host", "evil.example", "X-Forwarded-Host", "lens.example.com"), "lens.example.com", ""},
		{"not from the local proxy", req(remote, "X-Forwarded-Host", "lens.example.com", "X-Forwarded-Proto", "https"), "", ""},
		{"path", req(local, "X-Forwarded-Host", "evil.example/x"), "", ""},
		{"userinfo", req(local, "X-Forwarded-Host", "lens.example.com@evil.example"), "", ""},
		{"query", req(local, "X-Forwarded-Host", "evil.example?x"), "", ""},
		{"space", req(local, "X-Forwarded-Host", "evil example"), "", ""},
		{"bad port", req(local, "X-Forwarded-Host", "lens.example.com:x"), "", ""},
		{"signed port", req(local, "X-Forwarded-Host", "lens.example.com:+443"), "", ""},
		{"port only", req(local, "X-Forwarded-Host", ":8080"), "", ""},
		{"bracketed port only", req(local, "X-Forwarded-Host", "[]:8080"), "", ""},
		{"unknown scheme", req(local, "X-Forwarded-Proto", "javascript"), "", ""},
		{"absent", req(local), "", ""},
	} {
		if got := Host(c.r); got != c.host {
			t.Errorf("%s: Host = %q, want %q", c.name, got, c.host)
		}
		if got := Proto(c.r); got != c.pro {
			t.Errorf("%s: Proto = %q, want %q", c.name, got, c.pro)
		}
	}
}
