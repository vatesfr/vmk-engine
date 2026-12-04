package middlewares

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func verifiedRequest(certificate *x509.Certificate) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if certificate != nil {
		req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{certificate}}}
	}
	return req
}

func tlsRequestWithoutCertificate() *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.TLS = &tls.ConnectionState{}
	return req
}

// clientCertificate returns a 30-day certificate expiring at notAfter.
func clientCertificate(commonName string, notAfter time.Time) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    notAfter.Add(-30 * 24 * time.Hour),
		NotAfter:     notAfter,
	}
}

func TestAuthRequired(t *testing.T) {
	var identity string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, _ = ClientIdentity(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	valid := time.Now().Add(365 * 24 * time.Hour)

	for name, tc := range map[string]struct {
		allowed  []string
		request  *http.Request
		want     int
		identity string
	}{
		"plain HTTP":                {request: httptest.NewRequest(http.MethodGet, "/", nil), want: http.StatusUnauthorized},
		"TLS without certificate":   {request: tlsRequestWithoutCertificate(), want: http.StatusUnauthorized},
		"verified certificate":      {request: verifiedRequest(clientCertificate("xo", valid)), want: http.StatusOK, identity: "xo"},
		"allowed name":              {allowed: []string{"xo"}, request: verifiedRequest(clientCertificate("xo", valid)), want: http.StatusOK, identity: "xo"},
		"name not in allowed names": {allowed: []string{"xo"}, request: verifiedRequest(clientCertificate("other", valid)), want: http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			identity = ""
			rec := httptest.NewRecorder()
			AuthRequired(NewClientAuth(tc.allowed))(next).ServeHTTP(rec, tc.request)
			assert.Equal(t, tc.want, rec.Code)
			assert.Equal(t, tc.identity, identity)
		})
	}
}

func TestAuthRequiredWithoutClientAuth(t *testing.T) {
	handler := AuthRequired(nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestNameAllowedMatchesCommonNameDNSAndURISANs(t *testing.T) {
	spiffeID, err := url.Parse("spiffe://example.com/xo")
	require.NoError(t, err)
	certificate := &x509.Certificate{
		Subject:  pkix.Name{CommonName: "xo-cn"},
		DNSNames: []string{"xo.example.com"},
		URIs:     []*url.URL{spiffeID},
	}

	assert.True(t, nameAllowed(certificate, []string{"xo-cn"}))
	assert.True(t, nameAllowed(certificate, []string{"xo.example.com"}))
	assert.True(t, nameAllowed(certificate, []string{"spiffe://example.com/xo"}))
	assert.False(t, nameAllowed(certificate, []string{"spiffe://example.com/other", "other"}))
}

func TestExpiringCertificateIsLoggedOncePerInterval(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	now := time.Now()
	auth := NewClientAuth(nil)
	auth.now = func() time.Time { return now }
	handler := AuthRequired(auth)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	// 6 days left of 30: less than a quarter.
	expiring := clientCertificate("xo", now.Add(6*24*time.Hour))

	handler.ServeHTTP(httptest.NewRecorder(), verifiedRequest(expiring))
	handler.ServeHTTP(httptest.NewRecorder(), verifiedRequest(expiring))
	assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("expires soon")))

	now = now.Add(2 * expiryWarningInterval)
	handler.ServeHTTP(httptest.NewRecorder(), verifiedRequest(expiring))
	assert.Equal(t, 2, bytes.Count(logs.Bytes(), []byte("expires soon")))

	// 10 days left of 30: renewal is due, but not missed yet.
	handler.ServeHTTP(httptest.NewRecorder(), verifiedRequest(clientCertificate("xo", now.Add(10*24*time.Hour))))
	assert.Equal(t, 2, bytes.Count(logs.Bytes(), []byte("expires soon")))
}
