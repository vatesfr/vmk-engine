// Package clientidentity names the client a certificate authenticates.
package clientidentity

import "crypto/x509"

// Of returns the identity of a client certificate: its Common Name, else its
// first URI SAN (such as a SPIFFE ID), else its first DNS SAN.
func Of(certificate *x509.Certificate) string {
	switch {
	case certificate.Subject.CommonName != "":
		return certificate.Subject.CommonName
	case len(certificate.URIs) > 0:
		return certificate.URIs[0].String()
	case len(certificate.DNSNames) > 0:
		return certificate.DNSNames[0]
	}
	return ""
}
