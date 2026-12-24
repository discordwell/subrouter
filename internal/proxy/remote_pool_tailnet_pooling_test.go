package proxy

import (
	"net/http"
	"testing"

	"github.com/discordwell/subrouter/internal/config"
)

func TestPeerOnTheTailnetKeepsItsConnectionPool(t *testing.T) {
	p := poolOf(config.Box{Name: "box", Address: "https://203.0.113.10:31416", Near: "100.64.0.7", Pin: "00"})
	tr := p.client.Transport.(*http.Transport)
	if tr.DialTLSContext == nil {
		t.Fatal("tailnet routing was not installed")
	}
	if tr.MaxIdleConns != remotePoolMaxIdleConns || tr.MaxIdleConnsPerHost != remotePoolMaxIdleConns || tr.IdleConnTimeout != remotePoolIdleConnTimeout {
		t.Fatalf("pool lost: MaxIdleConns=%d MaxIdleConnsPerHost=%d IdleConnTimeout=%s", tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.IdleConnTimeout)
	}
}
