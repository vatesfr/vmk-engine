package strategies

import (
	"context"
	"crypto/x509"
	"errors"
	"time"
)

// Errors exposed by ForIssuingClientCertificates.
var (
	ErrInvalidCertificateRequest          = errors.New("invalid certificate signing request")
	ErrCertificateRequestIdentityMismatch = errors.New("the certificate signing request must keep the identity of the current client certificate")
	ErrClientCertificateIssuanceFailed    = errors.New("the client certificate could not be issued")
	ErrClientCertificateIssuanceTimeout   = errors.New("the client certificate was not issued in time")
)

//go:generate go run -mod=mod go.uber.org/mock/mockgen -source=for_issuing_client_certificates.go -destination=mocks/for_issuing_client_certificates.go -package=mocks

// ForIssuingClientCertificates renews the certificate of an authenticated client.
type ForIssuingClientCertificates interface {
	// RenewClientCertificate signs csrPEM, a PEM certificate signing request,
	// for the client authenticated with current. The request must keep the
	// identity of current and carry a new key.
	RenewClientCertificate(ctx context.Context, current *x509.Certificate, csrPEM []byte) (IssuedCertificate, error)
}

// ForSigningCertificateRequests signs certificate signing requests for client
// authentication, for example with cert-manager.
type ForSigningCertificateRequests interface {
	// SignClientCertificate returns the PEM certificate chain signed for
	// csrPEM, valid for duration. identity labels the request for audits.
	SignClientCertificate(ctx context.Context, csrPEM []byte, identity string, duration time.Duration) ([]byte, error)
}

// IssuedCertificate is a signed certificate and its expiry.
type IssuedCertificate struct {
	// CertificatePEM is the certificate followed by its intermediates, if any.
	CertificatePEM []byte
	NotAfter       time.Time
}
