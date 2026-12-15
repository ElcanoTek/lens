// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package scrape

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path"
	"strings"
	"testing"

	"github.com/ElcanoTek/lens/internal/scrape/webdriver/wdtest"
)

func TestPublicAddrRejectsEveryNonPublicRange(t *testing.T) {
	for _, s := range []string{
		"127.0.0.1", "127.255.255.254", "::1", // loopback
		"10.1.2.3", "172.16.0.1", "172.31.255.255", "192.168.1.1", // RFC 1918
		"169.254.169.254", "fe80::1", "fe80::1%eth0", // link-local, cloud metadata
		"100.64.0.1", "100.127.255.255", // CGNAT
		"fc00::1", "fd12:3456::1", // IPv6 unique local
		"224.0.0.1", "239.255.255.250", "ff02::1", // multicast
		"0.0.0.0", "0.1.2.3", "::", // unspecified, "this network"
		"255.255.255.255", "240.0.0.1", // broadcast, reserved
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "::ffff:10.0.0.1", // IPv4-mapped
		"64:ff9b::a9fe:a9fe", "2002:a9fe:a9fe::1", "::a9fe:a9fe", // NAT64, 6to4, IPv4-compatible
		"198.18.0.1", "192.0.0.8", "fec0::1", "100::1",
	} {
		if PublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s counted as public", s)
		}
	}
	if PublicAddr(netip.Addr{}) {
		t.Error("the zero address counted as public")
	}
	for _, s := range []string{"93.184.215.14", "8.8.8.8", "172.32.0.1", "100.128.0.1", "2606:4700::6810:84e5", "::ffff:8.8.8.8"} {
		if !PublicAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s counted as non-public", s)
		}
	}
}

// The production direct client (no test seam) refuses to connect to a
// loopback server, whether the URL names the IP or a host resolving to it,
// and fails at once: a policy refusal is neither retried nor sent to www.
func TestDirectScrapeRefusesNonPublicAddresses(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = io.WriteString(w, "<title>internal</title><p>secret</p>")
	}))
	defer srv.Close()
	c := directClient(t, func(o *Options) { o.allowDial = nil })
	for _, target := range []string{srv.URL, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)} {
		r := c.Scrape(context.Background(), nil, target)
		if r.Success || !strings.Contains(r.Error, "refusing to connect to non-public address") || r.RetriesUsed != 0 {
			t.Fatalf("%s: result %+v", target, r)
		}
	}
	if hits != 0 {
		t.Fatalf("the internal server was reached %d times", hits)
	}
}

// Every redirect hop dials through the guard: an allowed origin cannot
// bounce the scraper to an address the guard refuses, even when cross-host
// redirects are followed.
func TestDirectScrapeChecksEveryRedirectHop(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "<title>metadata</title><p>credentials</p>")
	}))
	defer internal.Close()
	origin := httptest.NewServer(http.RedirectHandler(internal.URL+"/latest/meta-data/", http.StatusFound))
	defer origin.Close()
	allowed := netip.MustParseAddrPort(strings.TrimPrefix(origin.URL, "http://"))
	c := directClient(t, func(o *Options) {
		o.AllowCrossHostRedirects = true
		o.allowDial = func(ap netip.AddrPort) bool { return ap == allowed }
	})
	r := c.Scrape(context.Background(), nil, origin.URL)
	if r.Success || !strings.Contains(r.Error, "refusing to connect to non-public address 127.0.0.1") {
		t.Fatalf("result %+v", r)
	}
}

// The deep pass checks where the browser ended up before reading the page:
// a navigation that lands on a non-public address (a redirect, or a name
// that resolves inside the network) fails without its content.
func TestDeepScrapeRefusesPagesOnNonPublicAddresses(t *testing.T) {
	for _, tc := range []struct{ name, landing string }{
		{"metadata literal", "http://169.254.169.254/latest/meta-data/"},
		{"name resolving to loopback", "http://internal.attacker.example:2019/config/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := wdtest.New(t)
			fake.RedirectTo(tc.landing)
			c, _ := startedDeepClient(t, fake, func(o *Options) { o.AllowCrossHostRedirects = true })
			defer func() { _ = c.Close(context.Background()) }()
			ctx := context.Background()
			_ = c.CreateSessionPool(ctx, 1)
			s, _ := c.AcquireSession(ctx)
			r := c.Scrape(ctx, s, "https://attacker.example/")
			c.ReleaseSession(s)
			if r.Success || !strings.Contains(r.Error, "refusing to connect to non-public address") {
				t.Fatalf("result %+v", r)
			}
			for _, req := range fake.Requests() {
				if strings.HasSuffix(req.Path, "/source") {
					t.Fatal("the page source was read")
				}
			}
		})
	}
}

func TestChromeEgressArgsBlockNonPublicDestinations(t *testing.T) {
	args := chromeEgressArgs()
	joined := strings.Join(args, "\n")
	for _, want := range []string{"--proxy-pac-url=data:application/x-ns-proxy-autoconfig;base64,", "--host-resolver-rules="} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s in %v", want, args)
		}
	}
	// Chrome skips the PAC script for loopback and link-local literals (its
	// implicit bypass rules), so the resolver rules must refuse them.
	for _, rule := range []string{"MAP localhost ~NOTFOUND", "MAP 127.* ~NOTFOUND", "MAP 169.254.* ~NOTFOUND", "MAP [*]:* ~NOTFOUND"} {
		if !strings.Contains(joined, rule) {
			t.Errorf("resolver rules lack %q", rule)
		}
	}
	// Chrome also matches a pattern against host:port: one that matches any
	// "name:port" refuses every site.
	for _, rule := range resolverRules {
		pattern := strings.TrimSuffix(strings.TrimPrefix(rule, "MAP "), " ~NOTFOUND")
		if ok, _ := path.Match(pattern, "example.com:443"); ok {
			t.Errorf("resolver rule %q matches example.com:443", rule)
		}
	}
	// Chrome resolves names itself, so the PAC script, not the Go check,
	// is what refuses a name pointing inside the network.
	pac := pacScript()
	for _, cidr := range []string{
		"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16",
		"100.64.0.0/10", "0.0.0.0/8", "::/96", "fc00::/7", "fe80::/10", "ff00::/8",
	} {
		if !strings.Contains(pac, `"`+cidr+`"`) {
			t.Errorf("PAC script does not refuse %s", cidr)
		}
	}
	// Chrome matches IPv4 addresses against an IPv6 prefix as ::ffff:a.b.c.d,
	// so the mapped prefix would refuse every IPv4 site.
	if strings.Contains(pac, "::ffff") {
		t.Error("PAC script refuses ::ffff:0:0/96, which matches every IPv4 address in Chrome")
	}
	if !strings.Contains(pac, "dnsResolveEx(host)") || !strings.Contains(pac, `return "DIRECT"`) {
		t.Errorf("PAC script:\n%s", pac)
	}
}
