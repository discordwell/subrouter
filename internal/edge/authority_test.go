//go:build edge

package edge

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"time"
)

// authority vouches for the fake's certificate. Only a process that is told to trust it does.
type authority struct {
	cert tls.Certificate
	pem  []byte
}

func newAuthority(file string) authority {
	key := must1(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	from := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "edge"}, NotBefore: from, NotAfter: from.AddDate(80, 0, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, DNSNames: providers}
	der := must1(x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key))
	a := authority{tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
	must(os.WriteFile(file, a.pem, 0o600))
	return a
}

func (a authority) trust() {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(a.pem)
	x509.SetFallbackRoots(pool)
}
