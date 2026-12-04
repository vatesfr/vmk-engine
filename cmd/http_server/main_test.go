package main

import "testing"

func TestLoadAPIKey(t *testing.T) {
	for name, tc := range map[string]struct {
		env      string
		noAPIKey bool
		wantKey  bool
		wantErr  bool
	}{
		"key set":                {env: "hello", wantKey: true},
		"key missing":            {wantErr: true},
		"no-api-key":             {noAPIKey: true},
		"no-api-key and key set": {env: "hello", noAPIKey: true, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(apiKeyEnvVar, tc.env)
			apiKey, err := loadAPIKey(tc.noAPIKey)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if (apiKey != nil) != tc.wantKey {
				t.Fatalf("apiKey = %v, wantKey %v", apiKey, tc.wantKey)
			}
		})
	}
}

func TestValidateTLSFlags(t *testing.T) {
	const certFile, keyFile = "tls.crt", "tls.key"
	for name, tc := range map[string]struct {
		cert, key string
		noTLS     bool
		wantErr   bool
	}{
		"cert and key":         {cert: certFile, key: keyFile},
		"nothing":              {wantErr: true},
		"cert only":            {cert: certFile, wantErr: true},
		"key only":             {key: keyFile, wantErr: true},
		"no-tls":               {noTLS: true},
		"no-tls and cert file": {cert: certFile, key: keyFile, noTLS: true, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts := options{
				kubeClient: kubeClientKubeconfig, kubeconfig: "config", namespace: "default",
				address: "0.0.0.0", port: 8080, swaggerUI: "stoplight",
				tlsCert: tc.cert, tlsKey: tc.key, noTLS: tc.noTLS,
			}
			if err := opts.validate(); (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
