// Package roots supplies the entire TLS trust store used for registry access.
package roots

import (
	"crypto/x509"
	_ "embed"
)

// Mozilla roots published at https://curl.se/ca/cacert.pem, dated 2026-11-05,
// distributed under the Mozilla Public License 2.0
// (https://curl.se/docs/caextract.html).
// SHA-256 verified against https://curl.se/ca/cacert.pem.sha256:
// 427c064216761a1e72a8b30f0d954d08cb6e4435a82091fb865afd20c8497285
//
//go:embed cacert.pem
var bundle []byte

// Pool returns a new pool containing only the embedded roots.
func Pool() *x509.CertPool {
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(bundle) {
		panic("invalid embedded roots")
	}
	return p
}
