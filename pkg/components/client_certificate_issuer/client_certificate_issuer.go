// Package client_certificate_issuer renews the certificates of authenticated
// API clients. It checks that a renewal keeps the identity of the current
// certificate and delegates the signature, so that it never holds a CA key.
package client_certificate_issuer

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"slices"
	"time"

	"github.com/vatesfr/vmk-engine/pkg/helpers/clientidentity"
	"github.com/vatesfr/vmk-engine/pkg/strategies"
)

const (
	minRSABits            = 2048
	pemCertificateRequest = "CERTIFICATE REQUEST"
)

// subjectAltNameOID is the only extension a renewal request may carry: the
// signer sets the key usages and constraints itself.
var subjectAltNameOID = asn1.ObjectIdentifier{2, 5, 29, 17}

type ClientCertificateIssuer struct {
	signer   strategies.ForSigningCertificateRequests
	duration time.Duration
}

var _ strategies.ForIssuingClientCertificates = ClientCertificateIssuer{}

// NewClientCertificateIssuer returns an issuer of certificates valid for duration.
func NewClientCertificateIssuer(signer strategies.ForSigningCertificateRequests, duration time.Duration) ClientCertificateIssuer {
	return ClientCertificateIssuer{signer: signer, duration: duration}
}

func (i ClientCertificateIssuer) RenewClientCertificate(
	ctx context.Context, current *x509.Certificate, csrPEM []byte,
) (strategies.IssuedCertificate, error) {
	request, err := parseCertificateRequest(csrPEM)
	if err != nil {
		return strategies.IssuedCertificate{}, err
	}
	if err := checkSameIdentity(current, request); err != nil {
		return strategies.IssuedCertificate{}, err
	}

	chainPEM, err := i.signer.SignClientCertificate(ctx, csrPEM, clientidentity.Of(current), i.duration)
	if err != nil {
		return strategies.IssuedCertificate{}, err
	}
	block, _ := pem.Decode(chainPEM)
	if block == nil {
		return strategies.IssuedCertificate{}, fmt.Errorf("%w: no PEM certificate in the signed chain", strategies.ErrClientCertificateIssuanceFailed)
	}
	issued, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return strategies.IssuedCertificate{}, fmt.Errorf("%w: parse the signed certificate: %w", strategies.ErrClientCertificateIssuanceFailed, err)
	}
	return strategies.IssuedCertificate{CertificatePEM: chainPEM, NotAfter: issued.NotAfter}, nil
}

func invalidRequest(format string, args ...any) error {
	return fmt.Errorf("%w: %s", strategies.ErrInvalidCertificateRequest, fmt.Sprintf(format, args...))
}

func parseCertificateRequest(csrPEM []byte) (*x509.CertificateRequest, error) {
	block, rest := pem.Decode(csrPEM)
	if block == nil || (block.Type != pemCertificateRequest && block.Type != "NEW CERTIFICATE REQUEST") {
		return nil, invalidRequest("expected a PEM CERTIFICATE REQUEST block")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, invalidRequest("expected a single PEM block")
	}
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, invalidRequest("%v", err)
	}
	if err := request.CheckSignature(); err != nil {
		return nil, invalidRequest("signature: %v", err)
	}
	for _, extension := range request.Extensions {
		if !extension.Id.Equal(subjectAltNameOID) {
			return nil, invalidRequest("extension %s is not allowed: only subject alternative names may be requested", extension.Id)
		}
	}
	if err := checkKey(request.PublicKey); err != nil {
		return nil, err
	}
	return request, nil
}

func checkKey(publicKey any) error {
	switch key := publicKey.(type) {
	case *rsa.PublicKey:
		if key.N.BitLen() < minRSABits {
			return invalidRequest("RSA keys must have at least %d bits", minRSABits)
		}
	case *ecdsa.PublicKey:
		if key.Curve != elliptic.P256() && key.Curve != elliptic.P384() && key.Curve != elliptic.P521() {
			return invalidRequest("ECDSA keys must use P-256, P-384 or P-521")
		}
	case ed25519.PublicKey:
	default:
		return invalidRequest("unsupported key type %T", publicKey)
	}
	return nil
}

// checkSameIdentity refuses a request that would give the client another
// identity, or that keeps the key of the current certificate.
func checkSameIdentity(current *x509.Certificate, request *x509.CertificateRequest) error {
	mismatch := func(what string) error {
		return fmt.Errorf("%w: %s differs", strategies.ErrCertificateRequestIdentityMismatch, what)
	}
	if request.Subject.String() != current.Subject.String() {
		return mismatch("subject")
	}
	if !sameSet(request.DNSNames, current.DNSNames) {
		return mismatch("DNS names")
	}
	if !sameSet(request.EmailAddresses, current.EmailAddresses) {
		return mismatch("email addresses")
	}
	if !sameSet(stringsOf(request.IPAddresses), stringsOf(current.IPAddresses)) {
		return mismatch("IP addresses")
	}
	if !sameSet(stringsOf(request.URIs), stringsOf(current.URIs)) {
		return mismatch("URIs")
	}
	requestKey, err := x509.MarshalPKIXPublicKey(request.PublicKey)
	if err != nil {
		return invalidRequest("public key: %v", err)
	}
	currentKey, err := x509.MarshalPKIXPublicKey(current.PublicKey)
	if err == nil && bytes.Equal(requestKey, currentKey) {
		return invalidRequest("the request must use a new key, not the key of the current certificate")
	}
	return nil
}

func stringsOf[T fmt.Stringer](values []T) []string {
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = value.String()
	}
	return result
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}
