package proxy

import (
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"testing"
)

// The certificate pin is the ENTIRE trust decision for a public peer. Boxes are
// self-signed by design, so there is no CA to fall back on: if the pin does not
// hold, any TLS server on the internet can present itself as the peer and
// receive forwarded traffic — bearer token included.
//
// InsecureSkipVerify is set alongside it, which is correct (the cert is
// self-signed and carries no SANs) and is also exactly how this check becomes
// decorative. Every test here is calibrated against the decorative form.

// tlsPeer stands up a TLS server with its own box identity and returns its
// address and fingerprint.
func tlsPeer(t *testing.T, handler http.Handler) (addr, fingerprint string) {
	t.Helper()
	identity, err := LoadOrCreateBoxIdentity(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler:   handler,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{identity.Certificate}},
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	return listener.Addr().String(), identity.Fingerprint
}

const otherPin = "1111111111111111111111111111111111111111111111111111111111111111"

// HTTP path: the wrong pin must not.
func TestPeerPinRejectsWrongCertificate(t *testing.T) {
	addr, pin := tlsPeer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	if pin == otherPin {
		t.Fatal("fixture collision")
	}
	pool := NewRemotePool("https://"+addr, "", "").WithFingerprint(otherPin)

	resp, err := pool.client.Get("https://" + addr + "/_subrouter/health")
	if err == nil {
		resp.Body.Close()
		t.Fatal("a peer presenting a DIFFERENT certificate was accepted; the pin verifies " +
			"nothing and any TLS server can impersonate this peer")
	}
	if !strings.Contains(err.Error(), "does not match the pin") {
		t.Errorf("connection failed for the wrong reason (%v); the pin may not be what "+
			"refused it", err)
	}
}

// No pin must NOT mean "trust anything". Without a fingerprint the dialers keep
// ordinary CA validation, so a self-signed peer — which is what every box is —
// is refused rather than accepted unverified.
func TestMissingPinRefusesSelfSignedRatherThanTrusting(t *testing.T) {
	addr, _ := tlsPeer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	pool := NewRemotePool("https://"+addr, "", "") // deliberately no WithFingerprint

	resp, err := pool.client.Get("https://" + addr + "/_subrouter/health")
	if err == nil {
		resp.Body.Close()
		t.Fatal("a peer with NO configured pin accepted a self-signed certificate; " +
			"forgetting the pin silently disables verification instead of failing")
	}
}
