package middlewares

import (
	"context"
	"crypto/x509"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/vatesfr/vmk-engine/pkg/helpers/clientidentity"
)

const (
	// expiryWarningFraction is the part of its lifetime left under which a
	// client certificate is reported in the logs: clients should renew with a
	// third left, so a certificate this close to expiry missed its renewal.
	expiryWarningFraction = 4
	// expiryWarningInterval limits the expiry warning to one per certificate and interval.
	expiryWarningInterval = time.Hour
)

// ClientAuth requires a client certificate verified by the TLS handshake
// against the client CA.
type ClientAuth struct {
	// AllowedNames restricts the accepted clients to the certificates whose
	// Common Name, or one DNS or URI (such as a SPIFFE ID) Subject Alternative
	// Name, is in the list. Empty accepts every certificate signed by the client CA.
	AllowedNames []string

	mu     sync.Mutex
	warned map[string]time.Time
	now    func() time.Time
}

// NewClientAuth returns the client certificate policy of AuthRequired.
func NewClientAuth(allowedNames []string) *ClientAuth {
	return &ClientAuth{AllowedNames: allowedNames, warned: map[string]time.Time{}, now: time.Now}
}

type clientCertificateKey struct{}

// ClientCertificate returns the verified client certificate of the request.
func ClientCertificate(ctx context.Context) (*x509.Certificate, bool) {
	certificate, ok := ctx.Value(clientCertificateKey{}).(*x509.Certificate)
	return certificate, ok
}

// ClientIdentity returns the identity of the verified client certificate of
// the request (its Common Name, else its first URI or DNS SAN).
func ClientIdentity(ctx context.Context) (string, bool) {
	certificate, ok := ClientCertificate(ctx)
	if !ok {
		return "", false
	}
	return clientidentity.Of(certificate), true
}

// AuthRequired requires a client certificate verified by the TLS handshake.
// A nil policy disables authentication; it is only meant for tests and for
// plain HTTP, which the server binary serves only with --no-tls.
func AuthRequired(auth *ClientAuth) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if auth == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The listener asks for a certificate without requiring it, so that
			// probes reach /ping: a missing certificate is rejected here.
			if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
				http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
				return
			}
			certificate := r.TLS.VerifiedChains[0][0]
			clientIdentity := clientidentity.Of(certificate)
			if len(auth.AllowedNames) > 0 && !nameAllowed(certificate, auth.AllowedNames) {
				slog.WarnContext(r.Context(), "Client certificate not allowed", "client", clientIdentity)
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			auth.warnExpiry(certificate, clientIdentity)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientCertificateKey{}, certificate)))
		})
	}
}

func (a *ClientAuth) warnExpiry(certificate *x509.Certificate, clientIdentity string) {
	now := a.now()
	lifetime := certificate.NotAfter.Sub(certificate.NotBefore)
	if certificate.NotAfter.Sub(now) > lifetime/expiryWarningFraction {
		return
	}
	serial := certificate.SerialNumber.String()
	a.mu.Lock()
	last, warned := a.warned[serial]
	if warned && now.Sub(last) < expiryWarningInterval {
		a.mu.Unlock()
		return
	}
	a.warned[serial] = now
	a.mu.Unlock()
	slog.Warn("Client certificate expires soon: renew it", "client", clientIdentity,
		"serial", serial, "not_after", certificate.NotAfter.Format(time.RFC3339))
}

func nameAllowed(certificate *x509.Certificate, allowed []string) bool {
	if certificate.Subject.CommonName != "" && slices.Contains(allowed, certificate.Subject.CommonName) {
		return true
	}
	for _, name := range certificate.DNSNames {
		if slices.Contains(allowed, name) {
			return true
		}
	}
	for _, uri := range certificate.URIs {
		if slices.Contains(allowed, uri.String()) {
			return true
		}
	}
	return false
}
