package client_certificate_issuer

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vatesfr/vmk-engine/pkg/strategies"
)

const (
	renewalDuration = 720 * time.Hour
	xoDNSName       = "xo.example.com"
)

// fakeSigner signs the request with a test CA, as cert-manager would.
type fakeSigner struct {
	t        *testing.T
	ca       *x509.Certificate
	caKey    crypto.Signer
	err      error
	calls    int
	identity string
	duration time.Duration
}

func newFakeSigner(t *testing.T) *fakeSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "client-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &fakeSigner{t: t, ca: ca, caKey: key}
}

func (s *fakeSigner) SignClientCertificate(_ context.Context, csrPEM []byte, identity string, duration time.Duration) ([]byte, error) {
	s.calls++
	s.identity, s.duration = identity, duration
	if s.err != nil {
		return nil, s.err
	}
	block, _ := pem.Decode(csrPEM)
	request, err := x509.ParseCertificateRequest(block.Bytes)
	require.NoError(s.t, err)
	return s.sign(request.Subject, request.PublicKey, request.DNSNames, request.URIs, time.Now().Add(duration)), nil
}

func (s *fakeSigner) sign(subject pkix.Name, publicKey any, dnsNames []string, uris []*url.URL, notAfter time.Time) []byte {
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: subject,
		DNSNames: dnsNames, URIs: uris,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: notAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, s.ca, publicKey, s.caKey)
	require.NoError(s.t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// current returns the certificate the client authenticated with.
func (s *fakeSigner) current(subject pkix.Name, key crypto.Signer, dnsNames []string, uris []*url.URL) *x509.Certificate {
	block, _ := pem.Decode(s.sign(subject, key.Public(), dnsNames, uris, time.Now().Add(240*time.Hour)))
	certificate, err := x509.ParseCertificate(block.Bytes)
	require.NoError(s.t, err)
	return certificate
}

func newKey(t *testing.T) crypto.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

func csr(t *testing.T, key crypto.Signer, template *x509.CertificateRequest) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificateRequest, Bytes: der})
}

func TestRenewClientCertificateSignsRequestWithSameIdentity(t *testing.T) {
	signer := newFakeSigner(t)
	spiffeID, err := url.Parse("spiffe://example.com/xo")
	require.NoError(t, err)
	subject := pkix.Name{CommonName: "xo"}
	current := signer.current(subject, newKey(t), []string{xoDNSName}, []*url.URL{spiffeID})
	newCSR := csr(t, newKey(t), &x509.CertificateRequest{
		Subject: subject, DNSNames: []string{xoDNSName}, URIs: []*url.URL{spiffeID},
	})

	issued, err := NewClientCertificateIssuer(signer, renewalDuration).RenewClientCertificate(context.Background(), current, newCSR)

	require.NoError(t, err)
	assert.Equal(t, "xo", signer.identity)
	assert.Equal(t, renewalDuration, signer.duration)
	assert.WithinDuration(t, time.Now().Add(renewalDuration), issued.NotAfter, time.Minute)
	assert.Contains(t, string(issued.CertificatePEM), "BEGIN CERTIFICATE")
}

func TestRenewClientCertificateRejectsInvalidRequests(t *testing.T) {
	signer := newFakeSigner(t)
	currentKey := newKey(t)
	subject := pkix.Name{CommonName: "xo"}
	current := signer.current(subject, currentKey, []string{xoDNSName}, nil)
	sameNames := &x509.CertificateRequest{Subject: subject, DNSNames: []string{xoDNSName}}
	weakRSA, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec // the weak key is what the test rejects
	require.NoError(t, err)
	isCA, err := asn1.Marshal(struct{ IsCA bool }{true})
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		csrPEM []byte
		want   error
	}{
		"not PEM":      {csrPEM: []byte("not a request"), want: strategies.ErrInvalidCertificateRequest},
		"certificate":  {csrPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: current.Raw}), want: strategies.ErrInvalidCertificateRequest},
		"two blocks":   {csrPEM: append(csr(t, newKey(t), sameNames), csr(t, newKey(t), sameNames)...), want: strategies.ErrInvalidCertificateRequest},
		"corrupt DER":  {csrPEM: pem.EncodeToMemory(&pem.Block{Type: pemCertificateRequest, Bytes: []byte{1, 2, 3}}), want: strategies.ErrInvalidCertificateRequest},
		"same key":     {csrPEM: csr(t, currentKey, sameNames), want: strategies.ErrInvalidCertificateRequest},
		"weak RSA key": {csrPEM: csr(t, weakRSA, sameNames), want: strategies.ErrInvalidCertificateRequest},
		"CA extension": {csrPEM: csr(t, newKey(t), &x509.CertificateRequest{
			Subject: subject, DNSNames: []string{xoDNSName},
			ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 19}, Critical: true, Value: isCA}},
		}), want: strategies.ErrInvalidCertificateRequest},
		"other common name": {csrPEM: csr(t, newKey(t), &x509.CertificateRequest{
			Subject: pkix.Name{CommonName: "admin"}, DNSNames: []string{xoDNSName},
		}), want: strategies.ErrCertificateRequestIdentityMismatch},
		"extra organization": {csrPEM: csr(t, newKey(t), &x509.CertificateRequest{
			Subject: pkix.Name{CommonName: "xo", Organization: []string{"system:masters"}}, DNSNames: []string{xoDNSName},
		}), want: strategies.ErrCertificateRequestIdentityMismatch},
		"extra DNS name": {csrPEM: csr(t, newKey(t), &x509.CertificateRequest{
			Subject: subject, DNSNames: []string{xoDNSName, "other.example.com"},
		}), want: strategies.ErrCertificateRequestIdentityMismatch},
		"missing DNS name": {
			csrPEM: csr(t, newKey(t), &x509.CertificateRequest{Subject: subject}),
			want:   strategies.ErrCertificateRequestIdentityMismatch,
		},
		"extra IP": {csrPEM: csr(t, newKey(t), &x509.CertificateRequest{
			Subject: subject, DNSNames: []string{xoDNSName}, IPAddresses: []net.IP{net.IPv4(10, 0, 0, 1)},
		}), want: strategies.ErrCertificateRequestIdentityMismatch},
		"extra email": {csrPEM: csr(t, newKey(t), &x509.CertificateRequest{
			Subject: subject, DNSNames: []string{xoDNSName}, EmailAddresses: []string{"admin@example.com"},
		}), want: strategies.ErrCertificateRequestIdentityMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			signer.calls = 0
			_, err := NewClientCertificateIssuer(signer, renewalDuration).RenewClientCertificate(context.Background(), current, tc.csrPEM)
			assert.ErrorIs(t, err, tc.want)
			assert.Zero(t, signer.calls, "an invalid request must not reach the signer")
		})
	}
}

func TestRenewClientCertificateReturnsSignerErrors(t *testing.T) {
	signer := newFakeSigner(t)
	signer.err = strategies.ErrClientCertificateIssuanceTimeout
	subject := pkix.Name{CommonName: "xo"}
	current := signer.current(subject, newKey(t), nil, nil)

	_, err := NewClientCertificateIssuer(signer, renewalDuration).
		RenewClientCertificate(context.Background(), current, csr(t, newKey(t), &x509.CertificateRequest{Subject: subject}))

	assert.True(t, errors.Is(err, strategies.ErrClientCertificateIssuanceTimeout))
}
