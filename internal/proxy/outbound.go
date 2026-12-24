package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

func (s Server) transport() http.RoundTripper {
	base := s.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	// 2026-11-23: no subrouter-internal header reaches a provider (PATCHES 101).
	// At the bottom, so every layer above still reads X-Pool-Hop.
	if !s.upstreamIsSubrouter() {
		base = providerTransport{base: base}
	}
	// With a peer, every local upstream round trip is also evidence about this
	// machine's own network, which a peer breaker reads before it ends the
	// holds on that peer (PATCHES §54). It changes no request.
	if peers := s.peers(); len(peers) > 0 {
		return localEgressObserver{base: base, peers: peers}
	}
	return base
}

func NewOutboundTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Keep hostname-based upstream traffic on the established IPv4 path and use
	// pooled HTTP/1.1 connections. Literal IPv6 provider endpoints use tcp6 so
	// every address accepted by provider validation remains reachable without
	// changing ChatGPT's historically stable DNS/address-family behavior.
	// HTTP/2 multiplexing lets one upstream TLS failure tear down unrelated streams.
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	// A dial whose lookup fails goes to the host's last good address
	// (PATCHES §59); TLS still checks the certificate against the hostname.
	transport.DialContext = upstreamLastGood.wrap(func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, outboundDialNetwork(addr), addr)
	})
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	} else {
		transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	// Pool aggressively per host. HTTP/1.1 cannot multiplex, so each in-flight
	// request needs its own connection, and DefaultTransport only keeps
	// MaxIdleConnsPerHost (2) for reuse. Every concurrent request past the
	// second one therefore built a fresh TCP+TLS connection and discarded it,
	// leaving a socket in TIME_WAIT for 2*MSL. Because nearly all traffic goes
	// to a handful of hosts, that churn exhausted the machine's ephemeral port
	// range and upstream dials began failing with EADDRNOTAVAIL
	// ("can't assign requested address"), which surfaced to clients as 502.
	transport.MaxIdleConnsPerHost = outboundMaxIdleConnsPerHost
	transport.MaxIdleConns = outboundMaxIdleConns
	transport.IdleConnTimeout = outboundIdleConnTimeout
	transport.ResponseHeaderTimeout = outboundResponseHeaderTimeout
	return transport
}

func outboundDialNetwork(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err == nil {
		if zone := strings.LastIndexByte(host, '%'); zone >= 0 {
			host = host[:zone]
		}
		if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
			return "tcp6"
		}
	}
	return "tcp4"
}

const (
	// Sized for many concurrent streaming requests against a small number of
	// upstream hosts, which is the shape of this proxy's traffic.
	outboundMaxIdleConnsPerHost = 256
	outboundMaxIdleConns        = 1024
	// upstreamIdleCloseAfter is how long our upstreams keep an idle connection
	// before closing it. Measured 2026-07-27 from the mac mini by opening a TLS
	// connection and waiting for EOF:
	//
	//	chatgpt.com:443       peer closed after 15s
	//	api.anthropic.com:443 peer closed after 15s
	//
	// Pooling a connection past this point guarantees handing out one the peer
	// already closed, which fails the next write with "use of closed network
	// connection" and surfaces to clients as 502 upstream request failed.
	upstreamIdleCloseAfter = 15 * time.Second
	// Comfortably below upstreamIdleCloseAfter so a pooled connection is always
	// dropped by us before the peer drops it. Still long enough to absorb the
	// bursts of concurrent requests that pooling exists to serve.
	outboundIdleConnTimeout = 10 * time.Second
	// The transport deliberately has no overall deadline (responses stream),
	// and dial and TLS are individually bounded — but the wait for response
	// headers was not: an upstream that accepted the request and then went
	// silent held the client request, its goroutine, and its upload
	// slot forever. Ten minutes is far above any observed legitimate
	// time-to-first-byte, including non-streaming Bedrock invokes of
	// long-thinking models, while turning a blackholed connection from a
	// permanent wedge into a retryable 502.
	outboundResponseHeaderTimeout = 10 * time.Minute
)

func websocketResponseHeader(response *http.Response, key string) string {
	if response == nil {
		return ""
	}
	return response.Header.Get(key)
}

// outboundWebSocketDialer matches the TLS and dial behavior of
// NewOutboundTransport, which is the configuration our upstreams actually
// accept.
//
// websocket.DefaultDialer offers no ALPN and dials dual-stack. The plain HTTP
// path deliberately does neither: it pins http/1.1 and dials IPv4, because the
// upstream edge treats protocols differently. Probing the same URL showed a
// bot challenge over HTTP/2 versus a real origin response over HTTP/1.1.
//
// Left on the default dialer, a websocket upgrade to
// chatgpt.com/backend-api/codex/responses closed with EOF before any response
// headers arrived (no status, no Server, no Cf-Ray), which reached clients as
// "Connection reset without closing handshake".
func outboundWebSocketDialer() *websocket.Dialer {
	outboundWebSocketDialerOnce.Do(func() {
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		outboundWebSocketDialerValue = &websocket.Dialer{
			Proxy:            http.ProxyFromEnvironment,
			HandshakeTimeout: websocketHandshakeTimeout,
			// The same last good address as the HTTP transports (PATCHES §59).
			NetDialContext: upstreamLastGood.wrap(func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, outboundDialNetwork(addr), addr)
			}),
			// Pin http/1.1. A websocket upgrade cannot proceed over h2, and
			// advertising nothing lets the edge choose, which is what differs
			// from the working HTTP path.
			TLSClientConfig: &tls.Config{NextProtos: []string{"http/1.1"}},
		}
	})
	return outboundWebSocketDialerValue
}

// websocketHandshakeTimeout bounds the upgrade itself. The default dialer has
// no timeout, so a silent upstream could hang the handshake indefinitely.
const websocketHandshakeTimeout = 30 * time.Second

var (
	outboundWebSocketDialerOnce  sync.Once
	outboundWebSocketDialerValue *websocket.Dialer
)
