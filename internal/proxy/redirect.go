package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
)

func (g *gateway) trustedDestination(u *url.URL) bool {
	if sameOrigin(u, g.cfg.UpstreamURL) {
		return true
	}
	for _, host := range g.cfg.AllowedHosts {
		if host != "*" && strings.EqualFold(host, u.Hostname()) {
			return true
		}
	}
	return false
}

func (g *gateway) allowed(u *url.URL) bool {
	if u.User != nil || u.Hostname() == "" {
		return false
	}
	if sameOrigin(u, g.cfg.UpstreamURL) {
		return true
	}
	if u.Scheme != "https" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	if g.trustedDestination(u) {
		return true
	}
	if len(g.cfg.AllowedHosts) != 0 && !slices.Contains(g.cfg.AllowedHosts, "*") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if addr, err := netip.ParseAddr(host); err == nil {
		return publicAddress(addr)
	}
	return strings.Contains(host, ".") && !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local")
}

func blockedRedirect(u *url.URL) error {
	return fmt.Errorf("%w: host=%q scheme=%q", errDisallowedRedirect, u.Hostname(), u.Scheme)
}

func (g *gateway) checkRedirect(req *http.Request, via []*http.Request) error {
	req.Header.Del("Referer")
	if len(via) >= 10 || !g.allowed(req.URL) {
		return blockedRedirect(req.URL)
	}
	if sameOrigin(req.URL, g.cfg.UpstreamURL) {
		// A public download host cannot redirect the client back into Prowlarr.
		for _, previous := range via {
			if !g.trustedDestination(previous.URL) {
				return blockedRedirect(req.URL)
			}
		}
		return nil
	}
	req.Header.Del("X-Api-Key")
	req.Header.Del("Authorization")
	req.Header.Del("Cookie")
	q := req.URL.Query()
	if slices.Contains(q["apikey"], g.cfg.APIKey) {
		q.Del("apikey")
		req.URL.RawQuery = q.Encode()
	}
	return nil
}

// IANA special-purpose ranges within otherwise global unicast address space.
var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func publicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Zone() != "" {
		return false
	}
	if addr.Is6() && !globalIPv6.Contains(addr) {
		return false
	}
	for _, prefix := range specialNetworks {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

type downloadTransport struct {
	gateway *gateway
	direct  *http.Transport
	routed  *http.Transport
}

func newDownloadTransport(g *gateway) *downloadTransport {
	routed := http.DefaultTransport.(*http.Transport)
	direct := routed.Clone()
	direct.Proxy = nil
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	// Inspect the resolved socket address immediately before connect, including
	// each fallback address. The hostname is resolved only once per dial.
	dialer.ControlContext = func(_ context.Context, _, address string, _ syscall.RawConn) error {
		peer, err := netip.ParseAddrPort(address)
		if err != nil || !publicAddress(peer.Addr()) {
			return errDisallowedRedirect
		}
		return nil
	}
	direct.DialContext = dialer.DialContext
	return &downloadTransport{gateway: g, direct: direct, routed: routed}
}

func (t *downloadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.gateway.trustedDestination(req.URL) {
		return t.routed.RoundTrip(req)
	}
	proxyURL, err := t.routed.Proxy(req)
	if err != nil {
		return nil, err
	}
	if proxyURL != nil {
		// The operator's forward proxy resolves the hostname and enforces its
		// own destination policy. Do not resolve it locally or bypass the proxy.
		return t.routed.RoundTrip(req)
	}
	resp, err := t.direct.RoundTrip(req)
	if errors.Is(err, errDisallowedRedirect) {
		return nil, blockedRedirect(req.URL)
	}
	return resp, err
}
