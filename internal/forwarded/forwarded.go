// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package forwarded decides when the X-Forwarded-* headers can be believed.
// Lens listens on loopback behind Caddy (or nginx) on the same host, so the
// local reverse proxy is the only peer allowed to say which host, scheme and
// client the browser used, as uvicorn's --forwarded-allow-ips=127.0.0.1 did
// for the Python release. From anyone else the headers are attacker input.
//
// Even from the proxy, only the last value counts: a proxy that appends
// (nginx's $proxy_add_x_forwarded_for, or any header it passes through)
// puts its own value after whatever the client sent.
package forwarded

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// FromLocalProxy reports whether the request's immediate peer is a loopback
// address, i.e. the reverse proxy on this host.
func FromLocalProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Host is the X-Forwarded-Host the local proxy sent, as host or host:port;
// "" when the request did not come from the local proxy, the header is
// absent, or its value is not a plain host (a path, userinfo or query would
// end up in every link built from it).
func Host(r *http.Request) string {
	host := last(r, "X-Forwarded-Host")
	if !validHost(host) {
		return ""
	}
	return host
}

// Proto is the X-Forwarded-Proto the local proxy sent, lower-cased: "http",
// "https", or "" for anything else.
func Proto(r *http.Request) string {
	switch proto := strings.ToLower(last(r, "X-Forwarded-Proto")); proto {
	case "http", "https":
		return proto
	}
	return ""
}

// ClientIP is the client address the local proxy put last in
// X-Forwarded-For ("" when there is none to believe).
func ClientIP(r *http.Request) string {
	return last(r, "X-Forwarded-For")
}

// last returns the final comma-separated value of a header across all of
// its lines, or "" when the request is not from the local proxy.
func last(r *http.Request, name string) string {
	if !FromLocalProxy(r) {
		return ""
	}
	values := r.Header.Values(name)
	if len(values) == 0 {
		return ""
	}
	parts := strings.Split(values[len(values)-1], ",")
	return strings.TrimSpace(parts[len(parts)-1])
}

// validHost accepts a DNS name or IP address with an optional port, and
// nothing else.
func validHost(host string) bool {
	if host == "" || len(host) > 261 {
		return false
	}
	name, port := host, ""
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return false
		}
		if ip := net.ParseIP(host[1:end]); ip == nil || ip.To4() != nil {
			return false
		}
		name, port = "", host[end+1:]
		if port != "" && !strings.HasPrefix(port, ":") {
			return false
		}
		port = strings.TrimPrefix(port, ":")
	} else if i := strings.LastIndexByte(host, ':'); i >= 0 {
		name, port = host[:i], host[i+1:]
		if name == "" {
			return false
		}
	}
	if port != "" || strings.HasSuffix(host, ":") {
		// Digits only: Atoi alone would take "+443".
		if strings.Trim(port, "0123456789") != "" {
			return false
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return true
}
