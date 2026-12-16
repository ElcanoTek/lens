// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package scrape

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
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

// proxyClient sends every request through the egress proxy, as Chrome does.
func proxyClient(t *testing.T, p *egressProxy) *http.Client {
	t.Helper()
	proxyURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", p.Port()))
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // httptest's self-signed certificate
	}}
}

// The production proxy (no test seam) refuses every way of naming this
// host: the IP, localhost, localhost with a trailing dot, the IPv6 loopback
// literal. Plain http is cut without a response, so Chrome fails the
// navigation instead of rendering a page; https is refused at CONNECT.
func TestEgressProxyRefusesNonPublicDestinations(t *testing.T) {
	var hits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "<title>internal</title><p>secret</p>")
	})
	plain := httptest.NewServer(handler)
	defer plain.Close()
	secure := httptest.NewTLSServer(handler)
	defer secure.Close()
	ipv6 := httptest.NewUnstartedServer(handler)
	if ln, err := net.Listen("tcp", "[::1]:0"); err == nil {
		ipv6.Listener = ln
		ipv6.Start()
		defer ipv6.Close()
	} else {
		ipv6 = nil
	}
	p, err := startEgressProxy(0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	client := proxyClient(t, p)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(plain.URL, "http://"))
	_, securePort, _ := net.SplitHostPort(strings.TrimPrefix(secure.URL, "https://"))
	targets := []string{
		plain.URL,
		"http://localhost:" + port + "/",
		"http://localhost.:" + port + "/",
		"http://sub.localhost.:" + port + "/",
		secure.URL,
		"https://localhost.:" + securePort + "/",
	}
	if ipv6 != nil {
		targets = append(targets, ipv6.URL)
	}
	for _, target := range targets {
		resp, err := client.Get(target)
		if err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s: got %s through the proxy", target, resp.Status)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the internal servers were reached %d times", n)
	}
}

// What the policy allows goes through, plain and tunnelled: the proxy
// forwards http requests and CONNECT tunnels faithfully.
func TestEgressProxyForwardsAllowedDestinations(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Host+" "+r.URL.Path)
	})
	plain := httptest.NewServer(handler)
	defer plain.Close()
	secure := httptest.NewTLSServer(handler)
	defer secure.Close()
	allowed := map[netip.AddrPort]bool{
		netip.MustParseAddrPort(strings.TrimPrefix(plain.URL, "http://")):   true,
		netip.MustParseAddrPort(strings.TrimPrefix(secure.URL, "https://")): true,
	}
	p, err := startEgressProxy(0, func(ap netip.AddrPort) bool { return allowed[ap] })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	client := proxyClient(t, p)
	for _, base := range []string{plain.URL, secure.URL} {
		resp, err := client.Get(base + "/page")
		if err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		host := strings.TrimPrefix(strings.TrimPrefix(base, "http://"), "https://")
		if resp.StatusCode != http.StatusOK || string(body) != host+" /page" {
			t.Errorf("%s: %s %q", base, resp.Status, body)
		}
	}
}

// A plain-http request the proxy cannot complete (refused by policy, or a
// public host that is down) is answered with a TCP reset, never a response:
// Chrome reports a reset as a failed navigation (net::ERR_CONNECTION_RESET),
// whereas any response, a 502 included, or a bare close renders as a page
// the deep pass would take for the site.
func TestEgressProxyResetsFailedPlainHTTPRequests(t *testing.T) {
	down, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	downAddr := netip.MustParseAddrPort(down.Addr().String())
	_ = down.Close() // nothing listens there now: the connection is refused
	p, err := startEgressProxy(0, func(ap netip.AddrPort) bool { return ap == downAddr })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	client := proxyClient(t, p)
	for _, target := range []string{
		"http://" + downAddr.String() + "/", // allowed, but down
		"http://169.254.169.254/latest/",    // refused by policy
	} {
		resp, err := client.Get(target)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("%s: got %s, want a reset connection", target, resp.Status)
		}
		if !errors.Is(err, syscall.ECONNRESET) {
			t.Errorf("%s: %v, want a reset connection", target, err)
		}
	}
}

// Chrome sends everything to the proxy, including the destinations it would
// otherwise reach directly (localhost, loopback, link-local).
func TestChromeEgressArgsSendEverythingThroughTheProxy(t *testing.T) {
	args := chromeEgressArgs(40123)
	for _, want := range []string{
		"--proxy-server=http://127.0.0.1:40123",
		"--proxy-bypass-list=<-loopback>",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %s in %v", want, args)
		}
	}
}
