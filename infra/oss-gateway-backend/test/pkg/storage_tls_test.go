package pkg_test

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"oss-gateway/pkg/adapter"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStorageTLSPolicyFromEnv_DefaultsToSkippingECEPHVerification(t *testing.T) {
	for raw, want := range map[string]bool{"": true, "true": true, "false": false, "maybe": true} {
		t.Setenv(adapter.EnvECEPHTLSInsecureSkipVerify, raw)
		t.Setenv(adapter.EnvOutboundTLSCAFile, " /etc/ca.pem ")
		policy := adapter.StorageTLSPolicyFromEnv()
		assert.Equal(t, want, policy.ECEPHInsecureSkipVerify, "raw=%q", raw)
		assert.Equal(t, "/etc/ca.pem", policy.CAFile)
	}
}

func TestStorageTLSPolicy_TLSConfigFor(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(block), 0o600))

	reach := func(policy adapter.StorageTLSPolicy, vendor adapter.VendorType) error {
		cfg, err := policy.TLSConfigFor(vendor, true)
		require.NoError(t, err)
		transport := &http.Transport{}
		if cfg != nil {
			transport.TLSClientConfig = cfg
		}
		resp, err := (&http.Client{Transport: transport}).Get(server.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}

	// Plain HTTP and verified vendors without a bundle keep minio's default transport.
	cfg, err := adapter.StorageTLSPolicy{ECEPHInsecureSkipVerify: true}.TLSConfigFor(adapter.VendorECEPH, false)
	require.NoError(t, err)
	assert.Nil(t, cfg)
	cfg, err = adapter.StorageTLSPolicy{ECEPHInsecureSkipVerify: true}.TLSConfigFor(adapter.VendorOSS, true)
	require.NoError(t, err)
	assert.Nil(t, cfg)

	// The skip switch applies to ECEPH only.
	assert.NoError(t, reach(adapter.StorageTLSPolicy{ECEPHInsecureSkipVerify: true}, adapter.VendorECEPH))
	assert.Error(t, reach(adapter.StorageTLSPolicy{ECEPHInsecureSkipVerify: true, CAFile: ""}, adapter.VendorOSS))
	assert.Error(t, reach(adapter.StorageTLSPolicy{}, adapter.VendorECEPH))

	// A CA bundle lets verified endpoints accept a private-CA certificate.
	assert.NoError(t, reach(adapter.StorageTLSPolicy{CAFile: caFile}, adapter.VendorECEPH))
	assert.NoError(t, reach(adapter.StorageTLSPolicy{CAFile: caFile}, adapter.VendorOSS))

	_, err = adapter.StorageTLSPolicy{CAFile: filepath.Join(t.TempDir(), "missing.pem")}.TLSConfigFor(adapter.VendorOSS, true)
	assert.Error(t, err)
}
