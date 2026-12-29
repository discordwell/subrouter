package proxy

import (
	"os"
	"path/filepath"
	"testing"
)

// The other machines know a box by the fingerprint of the certificate that it made for itself. A new one looks to them as if the box
// were gone, so it stays over a restart, and a damaged one is an error and not replaced. Nobody else on the box reads its key.
func TestABoxStaysWhoItIs(t *testing.T) {
	const cert, private = "public-tls-cert.pem", "public-tls-key.pem" // where each build before has left them, for the next one
	dir := t.TempDir()
	first, err := LoadOrCreateBoxIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := LoadOrCreateBoxIdentity(dir); err != nil || first.Fingerprint == "" || again.Fingerprint != first.Fingerprint {
		t.Errorf("after a restart it is %q and was %q, %v", again.Fingerprint, first.Fingerprint, err)
	}
	if key, err := os.Stat(filepath.Join(dir, private)); err != nil {
		t.Errorf("a box that has the files of the build before gets a new certificate: %v", err)
	} else if key.Mode().Perm()&0o077 != 0 {
		t.Errorf("its key is open to others: %v", key.Mode())
	}
	if err := os.WriteFile(filepath.Join(dir, cert), []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if other, err := LoadOrCreateBoxIdentity(dir); err == nil {
		t.Errorf("with a damaged certificate it became %q", other.Fingerprint)
	}
}
