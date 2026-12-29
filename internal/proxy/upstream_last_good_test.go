package proxy

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// standsFor is a connection that says which public address it goes to, though it goes to this machine.
type standsFor struct {
	net.Conn
	address net.Addr
}

func (c standsFor) RemoteAddr() net.Addr { return c.address }

// On 2026-10-20 a laptop's names could not be looked up for two hours while its network worked, and 4,178 turns failed. A turn goes to
// the address that its provider last had then, at once (PATCHES §59). The name in the certificate is checked as ever, so an address
// that changed hands gets no login. And an address on which no provider can be is not remembered: that day some answers said 172.16.0.1.
func TestATurnIsServedWhileNamesCannotBeLookedUp(t *testing.T) {
	const right, wrong = "example.com", "api.anthropic.com" // httptest's certificate is for the first
	for _, c := range []struct {
		host, ip string
		later    time.Duration
		served   bool
	}{
		{right, "160.79.104.10", 0, true},
		{right, "2607:6bc0::10", 6 * 24 * time.Hour, true},
		{right, "160.79.104.10", 8 * 24 * time.Hour, false},
		{wrong, "160.79.104.10", 0, false},
		{right, "172.16.0.1", 0, false},
		{right, "10.9.61.232", 0, false},
		{right, "192.168.1.1", 0, false},
		{right, "100.64.10.1", 0, false}, // Tailscale's
		{right, "198.18.0.7", 0, false},  // of a proxy that makes addresses up
		{right, "127.0.0.1", 0, false},
		{right, "169.254.169.254", 0, false},
		{right, "::ffff:172.16.0.1", 0, false},
	} {
		var served atomic.Int32
		upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			served.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, `{"id":"msg"}`)
		}))
		address := net.JoinHostPort(c.ip, "443")
		var noNames atomic.Bool
		var later atomic.Int64
		memory := &lastGoodAddrs{hosts: map[string]lastGoodAddr{}, now: func() time.Time { return time.Now().Add(time.Duration(later.Load())) }}
		transport := NewOutboundTransport()
		transport.DisableKeepAlives = true
		transport.TLSClientConfig.RootCAs = x509.NewCertPool()
		transport.TLSClientConfig.RootCAs.AddCert(upstream.Certificate())
		transport.DialContext = memory.wrap(func(ctx context.Context, _, to string) (net.Conn, error) {
			if to == net.JoinHostPort(c.host, "443") && !noNames.Load() {
				to = address
			}
			if ip, err := netip.ParseAddrPort(to); err != nil {
				return nil, dnsFailure(c.host)
			} else if ip.Addr().Unmap() != netip.MustParseAddr(c.ip).Unmap() {
				return nil, refusedFailure()
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
			if err != nil {
				return nil, err
			}
			return standsFor{conn, net.TCPAddrFromAddrPort(netip.MustParseAddrPort(address))}, nil
		})
		handler := Server{
			ClaudeUpstream: &url.URL{Scheme: "https", Host: c.host},
			Accounts:       []accounts.Account{{ID: "one", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-one"}},
			Sessions:       newSessionStore(t), MaxBodyBytes: 1 << 20, Transport: transport,
		}.Handler()
		turn := func() int {
			r, w := requestFromHere(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-4-8","messages":[]}`)), httptest.NewRecorder()
			r.Header = http.Header{"Content-Type": {"application/json"}, "X-Subrouter-Agent": {"claude"}, "X-Subrouter-Session": {"chat"}}
			handler.ServeHTTP(w, r)
			return w.Code
		}
		if got := turn(); (got == http.StatusOK) != (c.host == right) {
			t.Errorf("%s at %s, found by its name: answered %d", c.host, c.ip, got)
		}
		noNames.Store(true)
		later.Store(int64(c.later))
		if got := turn(); (got == http.StatusOK) != c.served {
			t.Errorf("%s was at %s %v ago, and names cannot be looked up: answered %d", c.host, c.ip, c.later, got)
		}
		if c.host != right && served.Load() > 0 {
			t.Errorf("a server with a certificate for %s got a turn for %s", right, c.host)
		}
		upstream.Close()
	}
}

// Both ways to a provider, of a turn and of a Codex socket, remember for each other.
func TestUpstreamDialersShareTheProcessMemory(t *testing.T) {
	const host = "sticky-dns-wiring.invalid"
	if _, err := net.DefaultResolver.LookupHost(t.Context(), host); err == nil {
		t.Skipf("the name server here makes up an address for %s", host)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	upstreamLastGood.note(host, netip.MustParseAddr("127.0.0.1"), time.Now())
	for way, dial := range map[string]dialFunc{"a turn": NewOutboundTransport().DialContext, "a socket": outboundWebSocketDialer().NetDialContext} {
		ctx, end := context.WithTimeout(t.Context(), 10*time.Second)
		conn, err := dial(ctx, "tcp", fmt.Sprintf("%s:%d", host, listener.Addr().(*net.TCPAddr).Port))
		if end(); err != nil {
			t.Errorf("%s: %v", way, err)
			continue
		}
		conn.Close()
	}
}
