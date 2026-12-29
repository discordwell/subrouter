package proxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// Turns that run side by side keep their connections for the next ones. Go keeps two for each address, and each turn past those
// opened a new one: a machine ran out of ports, and turns failed with "can't assign requested address". A model on this machine may
// have an address of IPv6, though names are looked up for IPv4 alone.
func TestOutboundTransportReusesConnectionsUnderConcurrency(t *testing.T) {
	const beside = 8
	for _, at := range []string{"127.0.0.1:0", "[::1]:0"} {
		listener, err := net.Listen("tcp", at)
		if err != nil {
			continue // a container may have no IPv6
		}
		var opened atomic.Int32
		var arrived sync.WaitGroup // all are answered once all are there, so each needs a connection of its own
		provider := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { arrived.Done(); arrived.Wait() }))
		provider.Listener.Close()
		provider.Listener = listener
		provider.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				opened.Add(1)
			}
		}
		provider.Start()
		defer provider.Close()
		client := &http.Client{Transport: NewOutboundTransport()}
		for range 2 {
			var turns sync.WaitGroup
			arrived.Add(beside)
			for range beside {
				turns.Go(func() {
					response, err := client.Get(provider.URL)
					if err != nil {
						t.Error(at, err)
						arrived.Done()
						return
					}
					response.Body.Close()
				})
			}
			turns.Wait()
		}
		if got := opened.Load(); got != beside {
			t.Errorf("%s: two times %d turns side by side opened %d connections", at, beside, got)
		}
	}
}
