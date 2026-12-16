// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package scrape

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// The scrapers fetch whatever an input list names, and follow redirects the
// fetched sites choose, so a list entry (or a site it redirects to) must not
// be able to point them at this host, its network or the cloud metadata
// service: whatever they fetch is cached, sent to the model and summarised
// into a downloadable CSV. Only publicly routable unicast addresses are
// fetched. The direct pass checks the address of every connection it dials
// (dialControl), after DNS, so a redirect hop or a name that resolves inside
// the network is caught where it connects. The deep pass sends all of
// Chrome's traffic through egressProxy, which dials with the same check,
// and also checks where each navigation landed (checkLandingHost).

// blockedPrefixes are the ranges that are never fetched. Besides the obvious
// (loopback, RFC 1918, link-local and the 169.254.169.254 metadata service,
// CGNAT, unique local, multicast), it includes the special-purpose and
// reserved blocks, and the IPv6 forms that embed an IPv4 address (mapped,
// compatible, NAT64, 6to4) so those cannot smuggle a private IPv4 address
// past the check.
var blockedCIDRs = []string{
	"0.0.0.0/8",      // "this network"; 0.0.0.0 reaches the host itself
	"10.0.0.0/8",     // RFC 1918
	"100.64.0.0/10",  // CGNAT (RFC 6598)
	"127.0.0.0/8",    // loopback
	"169.254.0.0/16", // link-local, cloud metadata
	"172.16.0.0/12",  // RFC 1918
	"192.0.0.0/24",   // IETF protocol assignments
	"192.168.0.0/16", // RFC 1918
	"198.18.0.0/15",  // benchmarking
	"224.0.0.0/4",    // multicast
	"240.0.0.0/4",    // reserved, broadcast
	"::/96",          // unspecified, loopback, IPv4-compatible
	"::ffff:0:0/96",  // IPv4-mapped
	"64:ff9b::/96",   // NAT64
	"64:ff9b:1::/48", // local-use NAT64
	"100::/64",       // discard-only
	"2002::/16",      // 6to4
	"fc00::/7",       // unique local
	"fe80::/10",      // link-local
	"fec0::/10",      // site-local (deprecated)
	"ff00::/8",       // multicast
}

var blockedPrefixes = mustPrefixes(blockedCIDRs...)

func mustPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// PublicAddr reports whether a is a publicly routable unicast address, the
// only kind the scrapers connect to. IPv4-mapped addresses are judged as the
// IPv4 address they carry, and a zone is ignored.
func PublicAddr(a netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.WithZone("").Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// BlockedAddressError is a fetch the address policy refused: the
// destination is not a public address. It is a policy decision, so it is
// never retried.
type BlockedAddressError struct{ Addr netip.Addr }

func (e *BlockedAddressError) Error() string {
	return "refusing to connect to non-public address " + e.Addr.String()
}

func publicAddrPort(ap netip.AddrPort) bool { return PublicAddr(ap.Addr()) }

// dialControl is the net.Dialer Control hook of the direct pass's transport.
// The dialer calls it for every connection, after DNS resolution, with the
// IP it is about to connect to; refusing there covers the first request,
// every redirect hop, and names that resolve inside the network (including
// a DNS answer that changes between requests). allow decides; nil means
// PublicAddr.
func dialControl(allow func(netip.AddrPort) bool) func(string, string, syscall.RawConn) error {
	if allow == nil {
		allow = publicAddrPort
	}
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("refusing to connect to unparsable address %q", address)
		}
		if !allow(ap) {
			return &BlockedAddressError{Addr: ap.Addr().WithZone("")}
		}
		return nil
	}
}

// checkLandingHost is the deep pass's check of where a navigation ended:
// every address the page's host resolves to must be public. Pages that were
// not fetched over HTTP(S) (about:blank, data:, Chrome's error page) have no
// host to check.
func (c *Client) checkLandingHost(ctx context.Context, landing string) error {
	u, err := url.Parse(landing)
	if err != nil {
		return fmt.Errorf("unparsable page URL %q", landing)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("page URL %q has no host", landing)
	}
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip}
	} else {
		lookup := c.opts.LookupNetIP
		if lookup == nil {
			lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			}
		}
		if addrs, err = lookup(ctx, host); err != nil {
			return fmt.Errorf("could not resolve %s to check its address: %w", host, err)
		}
	}
	for _, a := range addrs {
		if !PublicAddr(a) {
			return &BlockedAddressError{Addr: a.WithZone("")}
		}
	}
	return nil
}

// egressProxy is the deep pass's only way out: Chrome sends every request
// through it (chromeEgressArgs), and the container can reach nothing on the
// host but its port (runCommand). It resolves each destination itself and
// dials it with the direct pass's dialControl, so the address that is
// checked is the address that is connected to. No way of naming a host (a
// trailing dot, an IPv6 or link-local literal, a DNS answer that changes
// between two lookups) gets the browser past the check, which a filter
// inside Chrome (a PAC script deciding on its own lookup) could not promise.
// It forwards absolute http:// requests and CONNECT tunnels (https, wss),
// and listens on the host's loopback only.
type egressProxy struct {
	ln      net.Listener
	srv     *http.Server
	dialer  *net.Dialer
	forward *httputil.ReverseProxy
	idle    func()

	mu      sync.Mutex
	tunnels map[net.Conn]struct{}
	closed  bool
}

// startEgressProxy listens on 127.0.0.1:port (0 picks a free port). allow
// decides which addresses may be dialed; nil means PublicAddr.
func startEgressProxy(port int, allow func(netip.AddrPort) bool) (*egressProxy, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("could not start the Chrome egress proxy: %w", err)
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: dialControl(allow)}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	p := &egressProxy{ln: ln, dialer: dialer, idle: transport.CloseIdleConnections, tunnels: map[net.Conn]struct{}{}}
	p.forward = &httputil.ReverseProxy{
		// The request already names its destination (absolute URL and Host).
		Rewrite:   func(*httputil.ProxyRequest) {},
		Transport: transport,
		// Any request the proxy cannot complete, refused by policy or a
		// public host that is down, gets no response at all: see resetClient.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logRefusal(r.Host, err)
			resetClient(w)
		},
	}
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

// logRefusal puts a policy refusal in the run log: Chrome reports only that
// the connection failed, so the log is where the reason shows.
func logRefusal(host string, err error) {
	var blocked *BlockedAddressError
	if errors.As(err, &blocked) {
		log.Warn(fmt.Sprintf("Chrome egress proxy refused %s: %s", host, blocked.Error()))
	}
}

// resetClient ends a plain-http request with a TCP reset instead of a
// response. Chrome reports a reset as a failed navigation
// (net::ERR_CONNECTION_RESET), so the deep pass records a failure, which is
// what a direct connection to an unreachable host gives. Any response, a 502
// included, and even a bare close (ERR_EMPTY_RESPONSE) are rendered as an
// error page that WebDriver reports as a loaded page, which the deep pass
// would take for the site's content.
func resetClient(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		panic(http.ErrAbortHandler)
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0) // close with RST, not FIN
	}
	_ = conn.Close()
}

// Port is the loopback port the proxy listens on.
func (p *egressProxy) Port() int {
	if a, ok := p.ln.Addr().(*net.TCPAddr); ok {
		return a.Port
	}
	return 0
}

// Close stops the proxy and cuts every open tunnel.
func (p *egressProxy) Close() error {
	err := p.srv.Close()
	p.mu.Lock()
	p.closed = true
	for conn := range p.tunnels {
		_ = conn.Close()
	}
	p.mu.Unlock()
	p.idle()
	return err
}

func (p *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.tunnel(w, r)
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "only absolute http:// requests and CONNECT are proxied", http.StatusBadRequest)
		return
	}
	p.forward.ServeHTTP(w, r)
}

func (p *egressProxy) tunnel(w http.ResponseWriter, r *http.Request) {
	upstream, err := p.dialer.DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		logRefusal(r.Host, err)
		var blocked *BlockedAddressError
		if errors.As(err, &blocked) {
			http.Error(w, blocked.Error(), http.StatusForbidden)
			return
		}
		http.Error(w, "could not connect to "+r.Host, http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "tunnelling unsupported", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	if !p.track(client, upstream) {
		return
	}
	defer p.untrack(client, upstream)
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, buffered.Reader); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, upstream); done <- struct{}{} }()
	<-done // either side finished: end the tunnel
}

// track registers a tunnel's two connections so Close can cut them; it
// refuses (and closes them) once the proxy is closed.
func (p *egressProxy) track(conns ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		for _, c := range conns {
			_ = c.Close()
		}
		return false
	}
	for _, c := range conns {
		p.tunnels[c] = struct{}{}
	}
	return true
}

func (p *egressProxy) untrack(conns ...net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
		delete(p.tunnels, c)
	}
}

// chromeEgressArgs send every request the browser makes through the egress
// proxy on proxyPort (forwarded into the container at the same port).
// <-loopback> removes Chrome's implicit proxy bypass for localhost, loopback
// and link-local destinations, so those go to the proxy too and are refused
// there. WebRTC may use UDP only through the proxy, which means not at all.
func chromeEgressArgs(proxyPort int) []string {
	return []string{
		fmt.Sprintf("--proxy-server=http://127.0.0.1:%d", proxyPort),
		"--proxy-bypass-list=<-loopback>",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
	}
}
