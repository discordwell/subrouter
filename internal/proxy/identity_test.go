package proxy

import (
	"os"
	"path/filepath"
	"testing"
)

// The box's public-listener identity is self-signed and PINNED by peers, so the
// one property that matters more than any other is that it does not change.
//
// A cert regenerated on each boot invalidates every peer's pin at once, and the
// symptom is peers failing to connect -- which reads as a peer outage, not a
// certificate problem. That misattribution is the expensive part.

func TestBoxIdentityIsStableAcrossRestarts(t *testing.T) {
	dir := t.TempDir()

	first, err := LoadOrCreateBoxIdentity(dir)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	second, err := LoadOrCreateBoxIdentity(dir)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}

	if first.Fingerprint == "" {
		t.Fatal("empty fingerprint: peers would have nothing to pin")
	}
	if first.Fingerprint != second.Fingerprint {
		t.Fatalf("fingerprint changed across restarts (%s -> %s): every peer's pin is now "+
			"stale and the failure will look like a peer outage",
			first.Fingerprint[:16], second.Fingerprint[:16])
	}
}

// Private key material must never be group- or world-readable.
func TestBoxIdentityKeyIsNotReadableByOthers(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadOrCreateBoxIdentity(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, identityKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("key mode = %04o, want no group/other bits", perm)
	}
}

// A corrupt identity must NOT be silently regenerated: that would rotate the
// fingerprint out from under every peer, turning a local file problem into a
// fleet-wide auth failure.
func TestCorruptIdentityRefusesRatherThanRotating(t *testing.T) {
	dir := t.TempDir()
	original, err := LoadOrCreateBoxIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, identityCertFile), []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}

	rotated, err := LoadOrCreateBoxIdentity(dir)
	if err == nil {
		t.Fatalf("corrupt identity was silently replaced (%s -> %s); every peer pin just "+
			"broke and nothing said so", original.Fingerprint[:16], rotated.Fingerprint[:16])
	}
}
