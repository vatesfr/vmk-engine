package main

import (
	"testing"
	"time"
)

const (
	testIssuer    = "client-ca"
	testNamespace = "vmk"
)

// baseOptions returns valid options apart from TLS and client authentication.
func baseOptions() options {
	return options{
		kubeClient: kubeClientKubeconfig, kubeconfig: "config", namespace: "default",
		address: "0.0.0.0", port: 8080, swaggerUI: "stoplight",
	}
}

func TestValidateTLSFlags(t *testing.T) {
	const certFile, keyFile, caFile = "tls.crt", "tls.key", "ca.crt"
	for name, tc := range map[string]struct {
		cert, key, clientCA string
		allowedNames        []string
		noTLS, noClientAuth bool
		wantErr             bool
	}{
		"mTLS":                          {cert: certFile, key: keyFile, clientCA: caFile},
		"mTLS with allowed names":       {cert: certFile, key: keyFile, clientCA: caFile, allowedNames: []string{"xo"}},
		"nothing":                       {wantErr: true},
		"cert only":                     {cert: certFile, clientCA: caFile, wantErr: true},
		"key only":                      {key: keyFile, clientCA: caFile, wantErr: true},
		"TLS without client CA":         {cert: certFile, key: keyFile, wantErr: true},
		"no-client-auth":                {cert: certFile, key: keyFile, noClientAuth: true},
		"no-client-auth with client CA": {cert: certFile, key: keyFile, clientCA: caFile, noClientAuth: true, wantErr: true},
		"no-client-auth with names":     {cert: certFile, key: keyFile, allowedNames: []string{"xo"}, noClientAuth: true, wantErr: true},
		"no-tls":                        {noTLS: true},
		"no-tls and cert file":          {cert: certFile, key: keyFile, noTLS: true, wantErr: true},
		"no-tls and client CA":          {clientCA: caFile, noTLS: true, wantErr: true},
		"no-tls and allowed names":      {allowedNames: []string{"xo"}, noTLS: true, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts := baseOptions()
			opts.tlsCert, opts.tlsKey, opts.noTLS = tc.cert, tc.key, tc.noTLS
			opts.clientCA, opts.allowedClientNames, opts.noClientAuth = tc.clientCA, tc.allowedNames, tc.noClientAuth
			if err := opts.validate(); (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateClientCertRenewalFlags(t *testing.T) {
	for name, tc := range map[string]struct {
		issuer, kind, namespace string
		duration                time.Duration
		noClientAuth            bool
		wantErr                 bool
	}{
		"disabled":            {},
		"Issuer":              {issuer: testIssuer, kind: issuerKind, namespace: testNamespace, duration: 720 * time.Hour},
		"ClusterIssuer":       {issuer: testIssuer, kind: "ClusterIssuer", namespace: testNamespace, duration: 720 * time.Hour},
		"unknown kind":        {issuer: testIssuer, kind: "Secret", namespace: testNamespace, duration: time.Hour, wantErr: true},
		"no namespace":        {issuer: testIssuer, kind: issuerKind, duration: time.Hour, wantErr: true},
		"too short":           {issuer: testIssuer, kind: issuerKind, namespace: testNamespace, duration: time.Minute, wantErr: true},
		"without client auth": {issuer: testIssuer, kind: issuerKind, namespace: testNamespace, duration: time.Hour, noClientAuth: true, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts := baseOptions()
			opts.tlsCert, opts.tlsKey, opts.noClientAuth = "tls.crt", "tls.key", tc.noClientAuth
			opts.clientCertIssuer, opts.clientCertIssuerKind = tc.issuer, tc.kind
			opts.clientCertNamespace, opts.clientCertDuration = tc.namespace, tc.duration
			if !tc.noClientAuth {
				opts.clientCA = "ca.crt"
			}
			if err := opts.validate(); (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
