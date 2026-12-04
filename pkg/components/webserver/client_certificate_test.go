package webserver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vatesfr/vmk-engine/pkg/components/client_certificate_issuer"
	"github.com/vatesfr/vmk-engine/pkg/components/webserver/handlers"
	"github.com/vatesfr/vmk-engine/pkg/components/webserver/middlewares"
)

const clientCertificatePath = "/kubernetes/client-certificate"

// caSigner signs renewal requests with a test CA, in place of cert-manager.
type caSigner struct{ ca testCA }

func (s caSigner) SignClientCertificate(_ context.Context, csrPEM []byte, _ string, duration time.Duration) ([]byte, error) {
	block, _ := pem.Decode(csrPEM)
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: request.Subject,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(duration),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, s.ca.certificate, request.PublicKey, s.ca.key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der}), nil
}

func postJSON(t *testing.T, url string, roots *x509.CertPool, body any, certificates ...tls.Certificate) *http.Response {
	t.Helper()
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLSConfig(roots, certificates...), DisableKeepAlives: true}}
	resp, err := client.Post(url, "application/json", bytes.NewReader(payload))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestClientRenewsItsCertificateAndUsesTheNewOne(t *testing.T) {
	clientCA := newTestCA(t, "client-ca")
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	writeClientCA(t, caFile, time.Now(), clientCA)
	url, roots := startMTLSServerWith(t, HttpServer{
		ClientCAFile:       caFile,
		ClientAuth:         middlewares.NewClientAuth([]string{"xo"}),
		ClientCertificates: client_certificate_issuer.NewClientCertificateIssuer(caSigner{ca: clientCA}, 720*time.Hour),
	})

	newKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "xo"}}, newKey)
	require.NoError(t, err)
	csrPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}))

	resp := postJSON(t, url+clientCertificatePath, roots, handlers.ClientCertificateRenewalParams{CSR: csrPEM})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "renewing requires the current certificate")

	resp = postJSON(t, url+clientCertificatePath, roots, handlers.ClientCertificateRenewalParams{CSR: csrPEM}, clientCA.client(t, "xo"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var renewed handlers.ClientCertificate
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&renewed))
	assert.WithinDuration(t, time.Now().Add(720*time.Hour), renewed.NotAfter, time.Minute)

	block, _ := pem.Decode([]byte(renewed.Certificate))
	require.NotNil(t, block)
	status, err := get(t, url+versionsPath, roots, tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: newKey})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status, "the renewed certificate authenticates")
}

func TestClientCannotRenewIntoAnotherIdentity(t *testing.T) {
	clientCA := newTestCA(t, "client-ca")
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	writeClientCA(t, caFile, time.Now(), clientCA)
	url, roots := startMTLSServerWith(t, HttpServer{
		ClientCAFile:       caFile,
		ClientAuth:         middlewares.NewClientAuth(nil),
		ClientCertificates: client_certificate_issuer.NewClientCertificateIssuer(caSigner{ca: clientCA}, 720*time.Hour),
	})
	newKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "admin"}}, newKey)
	require.NoError(t, err)

	resp := postJSON(t, url+clientCertificatePath, roots,
		handlers.ClientCertificateRenewalParams{CSR: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}))},
		clientCA.client(t, "xo"))

	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
}

func TestClientCertificateRouteExistsOnlyWithRenewal(t *testing.T) {
	document := (HttpServer{SwaggerUI: SwaggerUIDisabled}).
		newServer(nil, nil, nil, nil).OpenAPI.Description()
	assert.Nil(t, document.Paths.Find(clientCertificatePath))

	withRenewal := HttpServer{
		SwaggerUI: SwaggerUIDisabled, ClientAuth: middlewares.NewClientAuth(nil),
		ClientCertificates: client_certificate_issuer.NewClientCertificateIssuer(caSigner{}, time.Hour),
	}
	operation := withRenewal.newServer(nil, nil, nil, nil).OpenAPI.Description().Paths.Find(clientCertificatePath)
	require.NotNil(t, operation)
	assert.NotNil(t, operation.Post)
}

func TestRunRejectsRenewalWithoutClientAuth(t *testing.T) {
	server := HttpServer{ClientCertificates: client_certificate_issuer.NewClientCertificateIssuer(caSigner{}, time.Hour)}
	assert.Error(t, server.Run(t.Context(), nil, nil, nil, nil))
}
