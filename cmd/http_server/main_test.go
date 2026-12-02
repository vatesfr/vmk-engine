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
