// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package scrape

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
)

// The scrapers fetch whatever an input list names, and follow redirects the
// fetched sites choose, so a list entry (or a site it redirects to) must not
// be able to point them at this host, its network or the cloud metadata
// service: whatever they fetch is cached, sent to the model and summarised
// into a downloadable CSV. Only publicly routable unicast addresses are
// fetched. The direct pass checks the address of every connection it dials
// (dialControl), after DNS, so a redirect hop or a name that resolves inside
// the network is caught where it connects; the deep pass constrains Chrome
// (chromeEgressArgs) and checks where each navigation landed
// (checkLandingHost).

// blockedPrefixes are the ranges that are never fetched. Besides the obvious
// (loopback, RFC 1918, link-local and the 169.254.169.254 metadata service,
// CGNAT, unique local, multicast), it includes the special-purpose and
// reserved blocks, and the IPv6 forms that embed an IPv4 address (mapped,
// compatible, NAT64, 6to4) so those cannot smuggle a private IPv4 address
// past the check. The Chrome PAC script refuses the same list, written as
// here (netip would print ::ffff:0:0/96 in a dotted form the script's
// isInNetEx may not parse).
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

// deadProxy is where the PAC script sends a refused request: nothing listens
// on the discard port inside the Chrome container, so the request fails with
// ERR_PROXY_CONNECTION_FAILED and never leaves the browser.
const deadProxy = "PROXY 127.0.0.1:9"

// mappedCIDR is left out of the PAC script: Chrome's isInNetEx compares an
// address and a prefix of different families by mapping the IPv4 side to
// ::ffff:a.b.c.d, so this prefix would match every IPv4 address, and a
// mapped address is already matched against the IPv4 prefixes that way.
const mappedCIDR = "::ffff:0:0/96"

// pacScript is the proxy auto-config Chrome runs for every request it would
// make (navigations, redirects, subresources, fetches). It resolves the host
// itself and refuses it when any address is outside the public range, so a
// name pointing inside the network is caught as well as a literal. A name
// that does not resolve is refused too: the connection would fail anyway,
// and it closes the gap where a second lookup would give another answer.
func pacScript() string {
	quoted := make([]string, 0, len(blockedCIDRs))
	for _, cidr := range blockedCIDRs {
		if cidr == mappedCIDR {
			continue
		}
		quoted = append(quoted, `"`+cidr+`"`)
	}
	return `function FindProxyForURL(url, host) {
  var blocked = [` + strings.Join(quoted, ", ") + `];
  var resolved = dnsResolveEx(host);
  if (!resolved) return "` + deadProxy + `";
  var addrs = resolved.split(";");
  for (var i = 0; i < addrs.length; i++) {
    for (var j = 0; j < blocked.length; j++) {
      if (isInNetEx(addrs[i], blocked[j])) return "` + deadProxy + `";
    }
  }
  return "DIRECT";
}
`
}

// resolverRules close the gap the PAC script cannot: Chrome never consults a
// proxy (so never runs the script) for localhost and for loopback and
// link-local literals, and <-loopback> only removes that bypass for a fixed
// proxy, not for a PAC script. These names and literals fail to resolve
// instead. Chrome matches each pattern against the bare host and against
// host:port, where only an IPv6 literal is written in brackets, so [*]:*
// refuses every IPv6 literal and nothing else (IPv6 sites are still reached
// by name, through the PAC script); a pattern like *:* would match every
// host:port and break all browsing. 127.* and 169.254.* also catch the rare
// host name that starts with those labels; the direct pass still fetches
// such a site.
var resolverRules = []string{
	"MAP localhost ~NOTFOUND",
	"MAP *.localhost ~NOTFOUND",
	"MAP 0.0.0.0 ~NOTFOUND",
	"MAP 127.* ~NOTFOUND",
	"MAP 169.254.* ~NOTFOUND",
	"MAP [*]:* ~NOTFOUND",
}

// chromeEgressArgs keep the browser away from non-public destinations.
func chromeEgressArgs() []string {
	return []string{
		"--proxy-pac-url=data:application/x-ns-proxy-autoconfig;base64," +
			base64.StdEncoding.EncodeToString([]byte(pacScript())),
		"--host-resolver-rules=" + strings.Join(resolverRules, ", "),
	}
}
