package clientidentity

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOfFallsBackToURIThenDNSSAN(t *testing.T) {
	spiffeID, err := url.Parse("spiffe://example.com/xo")
	require.NoError(t, err)

	assert.Equal(t, "xo-cn", Of(&x509.Certificate{Subject: pkix.Name{CommonName: "xo-cn"}, URIs: []*url.URL{spiffeID}}))
	assert.Equal(t, "spiffe://example.com/xo", Of(&x509.Certificate{URIs: []*url.URL{spiffeID}, DNSNames: []string{"xo"}}))
	assert.Equal(t, "xo", Of(&x509.Certificate{DNSNames: []string{"xo"}}))
	assert.Empty(t, Of(&x509.Certificate{}))
}
