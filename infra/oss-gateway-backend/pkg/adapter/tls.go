package adapter

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	// EnvECEPHTLSInsecureSkipVerify controls certificate verification for ECEPH endpoints over
	// HTTPS. Unset keeps the historical behaviour: verification off, because private ECEPH
	// deployments commonly use self-signed certificates. Other vendors always verify.
	EnvECEPHTLSInsecureSkipVerify = "ECEPH_TLS_INSECURE_SKIP_VERIFY"
	// EnvOutboundTLSCAFile names a PEM CA bundle appended to the system trust store for every
	// HTTPS storage endpoint that is verified.
	EnvOutboundTLSCAFile = "OUTBOUND_TLS_CA_FILE"
)

// StorageTLSPolicy is the trust policy for HTTPS storage endpoints.
type StorageTLSPolicy struct {
	// ECEPHInsecureSkipVerify skips certificate verification for ECEPH endpoints only.
	ECEPHInsecureSkipVerify bool
	// CAFile is an optional PEM CA bundle appended to the system trust store.
	CAFile string
}

// StorageTLSPolicyFromEnv reads the policy from the environment. An unset or unparsable skip
// flag means true, the historical default.
func StorageTLSPolicyFromEnv() StorageTLSPolicy {
	policy := StorageTLSPolicy{ECEPHInsecureSkipVerify: true, CAFile: strings.TrimSpace(os.Getenv(EnvOutboundTLSCAFile))}
	if raw := strings.TrimSpace(os.Getenv(EnvECEPHTLSInsecureSkipVerify)); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			policy.ECEPHInsecureSkipVerify = v
		}
	}
	return policy
}

// TLSConfigFor returns the TLS configuration for a storage endpoint, or nil when minio's
// default transport, which verifies against the system trust store, already applies.
func (p StorageTLSPolicy) TLSConfigFor(vendor VendorType, useSSL bool) (*tls.Config, error) {
	if !useSSL {
		return nil, nil
	}
	if vendor == VendorECEPH && p.ECEPHInsecureSkipVerify {
		return &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: p.ECEPHInsecureSkipVerify, //nolint:gosec // Configurable; see EnvECEPHTLSInsecureSkipVerify.
		}, nil
	}
	return caTLSConfig(p.CAFile)
}

// caTLSConfig verifies against the system trust store plus caFile, or returns nil when there
// is no bundle and minio's default applies.
func caTLSConfig(caFile string) (*tls.Config, error) {
	if caFile == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(filepath.Clean(caFile))
	if err != nil {
		return nil, fmt.Errorf("read TLS CA file %q: %w", caFile, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("TLS CA file %q contains no PEM certificates", caFile)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}, nil
}

var (
	storageTLSOnce   sync.Once
	storageTLSPolicy StorageTLSPolicy
	verifyTLSConfig  *tls.Config
	verifyTLSErr     error
)

// storageTLSConfig resolves the process-wide policy for one endpoint. The CA bundle is read
// once; an unusable bundle fails every verified HTTPS connection with the same error.
func storageTLSConfig(vendor VendorType, useSSL bool) (*tls.Config, error) {
	storageTLSOnce.Do(func() {
		storageTLSPolicy = StorageTLSPolicyFromEnv()
		verifyTLSConfig, verifyTLSErr = caTLSConfig(storageTLSPolicy.CAFile)
	})
	if !useSSL {
		return nil, nil
	}
	if vendor == VendorECEPH && storageTLSPolicy.ECEPHInsecureSkipVerify {
		return storageTLSPolicy.TLSConfigFor(vendor, useSSL)
	}
	if verifyTLSErr != nil {
		return nil, verifyTLSErr
	}
	if verifyTLSConfig == nil {
		return nil, nil
	}
	return verifyTLSConfig.Clone(), nil
}
