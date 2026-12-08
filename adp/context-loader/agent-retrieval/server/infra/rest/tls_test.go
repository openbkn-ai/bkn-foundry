// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package rest

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestOutboundTLSOptionsFromEnvDefaultsToSkipVerify(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want bool
	}{
		{name: "unset", raw: "", want: true},
		{name: "true", raw: "true", want: true},
		{name: "false", raw: "false", want: false},
		{name: "unparsable", raw: "maybe", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvOutboundTLSInsecureSkipVerify, tc.raw)
			t.Setenv(EnvOutboundTLSCAFile, " /etc/ca.pem ")
			opts := OutboundTLSOptionsFromEnv()
			if opts.InsecureSkipVerify != tc.want {
				t.Fatalf("InsecureSkipVerify = %v, want %v", opts.InsecureSkipVerify, tc.want)
			}
			if opts.CAFile != "/etc/ca.pem" {
				t.Fatalf("CAFile = %q", opts.CAFile)
			}
		})
	}
}

func TestBuildOutboundTLSConfigVerifiesWithCABundle(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	get := func(t *testing.T, opts OutboundTLSOptions) error {
		t.Helper()
		cfg, err := BuildOutboundTLSConfig(opts)
		if err != nil {
			t.Fatalf("BuildOutboundTLSConfig: %v", err)
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
		resp, err := client.Get(server.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}

	if err := get(t, OutboundTLSOptions{InsecureSkipVerify: true}); err != nil {
		t.Fatalf("skip verify should accept the self-signed server: %v", err)
	}
	if err := get(t, OutboundTLSOptions{}); err == nil {
		t.Fatal("verification without the CA should reject the self-signed server")
	}

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}
	if err := os.WriteFile(caFile, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := get(t, OutboundTLSOptions{CAFile: caFile}); err != nil {
		t.Fatalf("verification with the CA bundle should accept the server: %v", err)
	}
}

func TestBuildOutboundTLSConfigRejectsUnusableCABundle(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join(dir, "missing.pem"), empty} {
		if _, err := BuildOutboundTLSConfig(OutboundTLSOptions{CAFile: file}); err == nil {
			t.Fatalf("expected an error for %s", file)
		}
	}
	// The bundle is not read while verification is off.
	if _, err := BuildOutboundTLSConfig(OutboundTLSOptions{InsecureSkipVerify: true, CAFile: empty}); err != nil {
		t.Fatalf("skip verify should ignore the CA bundle: %v", err)
	}
}
