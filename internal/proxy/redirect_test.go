package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestDownloadDestinations(t *testing.T) {
	g, _ := setup(t, http.NotFoundHandler().ServeHTTP)
	for _, tc := range []struct {
		target string
		hosts  []string
		want   bool
	}{
		{"https://cdn.example", nil, true},
		{"https://cdn.example:443", nil, true},
		{"http://cdn.example", nil, false},
		{"https://cdn.example:8443", nil, false},
		{"https://user@cdn.example", nil, false},
		{"https://127.0.0.1", nil, false},
		{"https://[::ffff:127.0.0.1]", nil, false},
		{"https://indexer", nil, false},
		{"https://cdn.example", []string{"indexer"}, false},
		{"https://cdn.example", []string{"*", "indexer"}, true},
		{"https://indexer", []string{"*", "indexer"}, true},
	} {
		u, err := url.Parse(tc.target)
		if err != nil {
			t.Fatal(err)
		}
		g.cfg.AllowedHosts = tc.hosts
		if got := g.allowed(u); got != tc.want {
			t.Errorf("%s with hosts %v: allowed = %v", tc.target, tc.hosts, got)
		}
	}
}

func TestPublicAddresses(t *testing.T) {
	for _, raw := range []string{
		"0.1.2.3", "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.1.2",
		"172.16.0.1", "192.168.0.1", "192.0.2.1", "198.18.0.1", "224.0.0.1", "240.0.0.1",
		"::", "::1", "::ffff:10.0.0.1", "fc00::1", "fe80::1", "ff02::1", "64:ff9b::1",
		"2001:db8::1", "2002::1", "3fff::1",
	} {
		if publicAddress(netip.MustParseAddr(raw)) {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{"11.0.0.1", "2003::1"} {
		if !publicAddress(netip.MustParseAddr(raw)) {
			t.Errorf("rejected %s", raw)
		}
	}
}

func TestDirectDownloadChecksSocketAddress(t *testing.T) {
	g, server := setup(t, http.NotFoundHandler().ServeHTTP)
	transport := g.client.Transport.(*downloadTransport)
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	conn, err := transport.direct.DialContext(t.Context(), "tcp", net.JoinHostPort("localhost", port))
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, errDisallowedRedirect) {
		t.Fatalf("dial to loopback returned %v", err)
	}
}

func TestDownloadThroughForwardProxy(t *testing.T) {
	var hits, tunnels atomic.Int32
	indexer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Query().Has("apikey") || r.Header.Get("Referer") != "" {
			t.Error("redirect forwarded Prowlarr credentials or Referer")
		}
		if r.URL.Path == "/first" {
			http.Redirect(w, r, "https://example.com/nzb", http.StatusFound)
			return
		}
		fmt.Fprint(w, nzb)
	}))
	defer indexer.Close()
	forward := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != "example.com:443" {
			t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
			http.Error(w, "bad request", 400)
			return
		}
		tunnels.Add(1)
		back, err := net.Dial("tcp", indexer.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer back.Close()
		front, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer front.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 OK\r\n\r\n")
		rw.Flush()
		go io.Copy(back, front)
		io.Copy(front, back)
	}))
	defer forward.Close()
	g, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/first?apikey=secret", http.StatusFound)
	})
	transport := g.client.Transport.(*downloadTransport)
	transport.routed = indexer.Client().Transport.(*http.Transport).Clone()
	defer transport.routed.CloseIdleConnections()
	proxyURL, _ := url.Parse(forward.URL)
	transport.routed.Proxy = func(req *http.Request) (*url.URL, error) {
		if sameOrigin(req.URL, g.cfg.UpstreamURL) {
			return nil, nil
		}
		return proxyURL, nil
	}
	transport.direct.DialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Error("download bypassed its forward proxy")
		return nil, errors.New("unexpected direct connection")
	}
	for range 2 {
		w := serve(g, "http://proxy.test/base/1/download?apikey=secret")
		if w.Code != http.StatusOK || w.Body.String() != nzb {
			t.Fatalf("download status %d", w.Code)
		}
	}
	if w := serve(g, "http://proxy.test/base/1/api?apikey=secret"); w.Code != http.StatusBadGateway {
		t.Errorf("search followed a public redirect: status %d", w.Code)
	}
	if hits.Load() != 2 || tunnels.Load() == 0 {
		t.Errorf("indexer hits %d, proxy tunnels %d", hits.Load(), tunnels.Load())
	}
}

func TestDirectDownloadAndLaterRedirect(t *testing.T) {
	var upstreamURL string
	indexer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/private":
			http.Redirect(w, r, "https://127.0.0.1/nzb", http.StatusFound)
		case "/upstream":
			http.Redirect(w, r, upstreamURL+"/private", http.StatusFound)
		default:
			fmt.Fprint(w, nzb)
		}
	}))
	defer indexer.Close()
	g, server := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/private" {
			t.Error("unlisted host redirected back to Prowlarr")
		}
		http.Redirect(w, r, "https://example.com/"+r.URL.Query().Get("link"), http.StatusFound)
	})
	upstreamURL = server.URL
	transport := g.client.Transport.(*downloadTransport)
	transport.routed = http.DefaultTransport.(*http.Transport).Clone()
	transport.routed.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	transport.direct.TLSClientConfig = indexer.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.direct.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "example.com:443" {
			t.Errorf("unexpected direct dial to %s", addr)
			return nil, errDisallowedRedirect
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, indexer.Listener.Addr().String())
	}
	defer transport.direct.CloseIdleConnections()
	for _, tc := range []struct {
		link   string
		status int
	}{{"nzb", 200}, {"private", 502}, {"upstream", 502}} {
		w := serve(g, "http://proxy.test/base/1/download?apikey=secret&link="+tc.link)
		if w.Code != tc.status {
			t.Errorf("%s: status %d, want %d", tc.link, w.Code, tc.status)
		}
	}
}
