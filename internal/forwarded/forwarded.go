// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package forwarded decides when the X-Forwarded-* headers can be believed.
// Lens listens on loopback behind Caddy (or nginx) on the same host, so the
// local reverse proxy is the only peer allowed to say which host, scheme and
// client the browser used, as uvicorn's --forwarded-allow-ips=127.0.0.1 did
// for the Python release. From anyone else the headers are attacker input.
package forwarded

import (
	"net"
	"net/http"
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
