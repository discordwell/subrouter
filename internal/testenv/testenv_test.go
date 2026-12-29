package testenv

import (
	"errors"
	"net"
	"testing"
)

// A test's daemon dials by dialers of its own, and all of them ask the process's resolver. example.com has an address
// everywhere, and a look at a name asks it nothing.
func TestNoNameLeadsOutside(t *testing.T) {
	StayHere()
	var none *net.DNSError
	if at, err := net.DefaultResolver.LookupHost(t.Context(), "example.com"); !errors.As(err, &none) || !none.IsNotFound {
		t.Errorf("example.com is at %v, %v", at, err)
	}
	if at, err := net.DefaultResolver.LookupHost(t.Context(), "localhost"); err != nil || len(at) == 0 {
		t.Errorf("this machine is at %v, %v", at, err)
	}
}
