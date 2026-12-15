// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"regexp"
	"testing"
)

// Caddy must not overwrite the Referrer-Policy Lens sends: /auth/callback
// answers with no-referrer so the one-use authorization code in its URL
// never reaches another site. A "?" header is only a default (Caddy then
// defers it until the response is written, so the upstream's value wins).
func TestCaddyReferrerPolicyIsOnlyADefault(t *testing.T) {
	caddy := read(t, "deploy/lens.caddy")
	if !regexp.MustCompile(`(?m)^\s*\?Referrer-Policy "strict-origin-when-cross-origin"$`).MatchString(caddy) {
		t.Fatal("lens.caddy does not set Referrer-Policy as a default")
	}
	if regexp.MustCompile(`(?m)^\s*Referrer-Policy\b`).MatchString(caddy) {
		t.Fatal("lens.caddy overwrites Lens's Referrer-Policy")
	}
}

// Lens builds the links it hands out (signed downloads, dashboard_url) from
// X-Forwarded-Host when the local proxy sends it, so nginx must set it from
// the request's own host rather than pass on a value the client chose.
// (Caddy's reverse_proxy already replaces it unless trusted_proxies is set.)
func TestNginxSetsTheForwardedHost(t *testing.T) {
	nginx := read(t, "deploy/nginx-lens.conf")
	if !regexp.MustCompile(`(?m)^\s*proxy_set_header X-Forwarded-Host \$host;$`).MatchString(nginx) {
		t.Fatal("nginx-lens.conf passes the client's X-Forwarded-Host through")
	}
	if regexp.MustCompile(`(?m)^\s*trusted_proxies\b`).MatchString(read(t, "deploy/lens.caddy")) {
		t.Fatal("lens.caddy trusts incoming X-Forwarded-* headers")
	}
}
