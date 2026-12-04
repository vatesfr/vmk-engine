package webserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	eventmanager "github.com/vatesfr/vmk-engine/pkg/components/event_manager"
	versionmanager "github.com/vatesfr/vmk-engine/pkg/components/version_manager"
	"github.com/vatesfr/vmk-engine/pkg/components/webserver/middlewares"
)

const (
	versionsPath   = "/kubernetes/versions-available"
	pemCertificate = "CERTIFICATE"
)

type testCA struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
}

func newTestCA(t *testing.T, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{certificate: certificate, key: key}
}

func (ca testCA) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: ca.certificate.Raw})
}

func (ca testCA) client(t *testing.T, commonName string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.certificate, &key.PublicKey, ca.key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writeClientCA(t *testing.T, file string, modTime time.Time, cas ...testCA) {
	t.Helper()
	var bundle []byte
	for _, ca := range cas {
		bundle = append(bundle, ca.pem()...)
	}
	require.NoError(t, os.WriteFile(file, bundle, 0o600))
	require.NoError(t, os.Chtimes(file, modTime, modTime))
}

// startMTLSServer serves the whole application as Run does with mTLS, and
// returns its base URL and the pool trusting its certificate.
func startMTLSServer(t *testing.T, clientCAFile string, allowedNames []string) (string, *x509.CertPool) {
	t.Helper()
	return startMTLSServerWith(t, HttpServer{ClientCAFile: clientCAFile, ClientAuth: middlewares.NewClientAuth(allowedNames)})
}

func startMTLSServerWith(t *testing.T, httpServer HttpServer) (string, *x509.CertPool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	roots := x509.NewCertPool()
	roots.AddCert(writeServerCert(t, certFile, keyFile, 1))

	httpServer.SwaggerUI = SwaggerUIDisabled
	httpServer.TLSCertFile, httpServer.TLSKeyFile = certFile, keyFile
	tlsConfig, err := httpServer.tlsConfig(ctx)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{
		Handler:           httpServer.Handler(nil, nil, versionmanager.NewVersionManager(), eventmanager.NewEventManager()),
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: time.Second,
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	return "https://" + listener.Addr().String(), roots
}

// clientTLSConfig always sends the certificate, as curl does: a Go client
// otherwise skips a certificate whose CA the server does not list.
func clientTLSConfig(roots *x509.CertPool, certificates ...tls.Certificate) *tls.Config {
	return &tls.Config{
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			if len(certificates) == 0 {
				return &tls.Certificate{}, nil
			}
			return &certificates[0], nil
		},
	}
}

func get(t *testing.T, url string, roots *x509.CertPool, certificates ...tls.Certificate) (int, error) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig:   clientTLSConfig(roots, certificates...),
		DisableKeepAlives: true,
		ForceAttemptHTTP2: true,
	}}
	resp, err := client.Get(url)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func TestMTLSProtectsKubernetesRoutes(t *testing.T) {
	clientCA := newTestCA(t, "client-ca")
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	writeClientCA(t, caFile, time.Now(), clientCA)
	url, roots := startMTLSServer(t, caFile, []string{"xo"})

	status, err := get(t, url+"/ping", roots)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status, "probes reach /ping without a client certificate")

	status, err = get(t, url+versionsPath, roots)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, status)

	status, err = get(t, url+"/kubernetes/events", roots)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, status)

	status, err = get(t, url+versionsPath, roots, clientCA.client(t, "xo"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)

	status, err = get(t, url+versionsPath, roots, clientCA.client(t, "intruder"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, status)

	_, err = get(t, url+versionsPath, roots, newTestCA(t, "other-ca").client(t, "xo"))
	assert.Error(t, err, "a certificate signed by another CA must fail the handshake")
}

func TestMTLSReloadsRotatedClientCA(t *testing.T) {
	oldCA, newCA := newTestCA(t, "old-client-ca"), newTestCA(t, "new-client-ca")
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	writeClientCA(t, caFile, time.Now().Add(-2*time.Minute), oldCA)
	url, roots := startMTLSServer(t, caFile, nil)

	_, err := get(t, url+versionsPath, roots, newCA.client(t, "xo"))
	assert.Error(t, err, "the new CA is not trusted yet")

	// During a rotation, the bundle holds both CAs.
	writeClientCA(t, caFile, time.Now().Add(-time.Minute), oldCA, newCA)
	for _, ca := range []testCA{oldCA, newCA} {
		status, err := get(t, url+versionsPath, roots, ca.client(t, "xo"))
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, status)
	}

	writeClientCA(t, caFile, time.Now(), newCA)
	_, err = get(t, url+versionsPath, roots, oldCA.client(t, "xo"))
	assert.Error(t, err, "the removed CA must no longer be trusted")

	// An invalid bundle keeps the last valid one.
	require.NoError(t, os.WriteFile(caFile, []byte("not a certificate"), 0o600))
	status, err := get(t, url+versionsPath, roots, newCA.client(t, "xo"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
}

func TestMTLSKeepsHTTP2(t *testing.T) {
	clientCA := newTestCA(t, "client-ca")
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	writeClientCA(t, caFile, time.Now(), clientCA)
	url, roots := startMTLSServer(t, caFile, nil)

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig:   clientTLSConfig(roots, clientCA.client(t, "xo")),
		ForceAttemptHTTP2: true,
	}}
	resp, err := client.Get(url + versionsPath)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, 2, resp.ProtoMajor)
}

func TestTLSConfigFailsOnInvalidClientCA(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, caFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt")
	writeServerCert(t, certFile, keyFile, 1)
	require.NoError(t, os.WriteFile(caFile, []byte("not a certificate"), 0o600))

	_, err := HttpServer{TLSCertFile: certFile, TLSKeyFile: keyFile, ClientCAFile: caFile}.tlsConfig(t.Context())
	assert.Error(t, err)
}

func TestRunRejectsInconsistentClientAuth(t *testing.T) {
	for name, server := range map[string]HttpServer{
		"client CA without policy": {TLSCertFile: "tls.crt", TLSKeyFile: "tls.key", ClientCAFile: "ca.crt"},
		"policy without client CA": {TLSCertFile: "tls.crt", TLSKeyFile: "tls.key", ClientAuth: middlewares.NewClientAuth(nil)},
		"client CA without TLS":    {ClientCAFile: "ca.crt", ClientAuth: middlewares.NewClientAuth(nil)},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, server.Run(t.Context(), nil, nil, nil, nil))
		})
	}
}

func TestOpenAPIDocumentsClientCertificateAuth(t *testing.T) {
	document := (HttpServer{SwaggerUI: SwaggerUIDisabled}).
		newServer(nil, nil, versionmanager.NewVersionManager(), eventmanager.NewEventManager()).OpenAPI.Description()

	assert.Contains(t, document.Info.Description, "mutual TLS")
	assert.Empty(t, document.Components.SecuritySchemes)
	for path, method := range map[string]string{
		versionsPath:         http.MethodGet,
		"/kubernetes/events": http.MethodGet,
	} {
		operation := document.Paths.Find(path).GetOperation(method)
		require.NotNil(t, operation, path)
		assert.NotNil(t, operation.Responses.Status(http.StatusUnauthorized), path)
		assert.NotNil(t, operation.Responses.Status(http.StatusForbidden), path)
	}
	ping := document.Paths.Find("/ping").GetOperation(http.MethodGet)
	require.NotNil(t, ping)
	assert.Nil(t, ping.Responses.Status(http.StatusUnauthorized))
}

func TestHandlerWithoutClientAuthServesKubernetesRoutes(t *testing.T) {
	handler := HttpServer{SwaggerUI: SwaggerUIDisabled}.
		Handler(nil, nil, versionmanager.NewVersionManager(), eventmanager.NewEventManager())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, versionsPath, nil))
	assert.Equal(t, http.StatusOK, rec.Code)
}
