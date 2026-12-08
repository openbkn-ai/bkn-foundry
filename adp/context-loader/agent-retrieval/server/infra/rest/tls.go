// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package rest

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/infra/logger"
)

const (
	// EnvOutboundTLSInsecureSkipVerify turns certificate verification of outbound HTTPS calls
	// on ("false") or off ("true"). Unset keeps the historical behaviour: verification off,
	// because default installs reach endpoints with self-signed certificates.
	EnvOutboundTLSInsecureSkipVerify = "OUTBOUND_TLS_INSECURE_SKIP_VERIFY"
	// EnvOutboundTLSCAFile names a PEM CA bundle appended to the system trust store. It is used
	// only while verification is on.
	EnvOutboundTLSCAFile = "OUTBOUND_TLS_CA_FILE"
)

// OutboundTLSOptions is the outbound HTTPS trust policy.
type OutboundTLSOptions struct {
	// InsecureSkipVerify skips server certificate verification.
	InsecureSkipVerify bool
	// CAFile is an optional PEM CA bundle appended to the system trust store.
	CAFile string
}

// OutboundTLSOptionsFromEnv reads the policy from OUTBOUND_TLS_INSECURE_SKIP_VERIFY and
// OUTBOUND_TLS_CA_FILE. An unset or unparsable skip flag means true, the historical default.
func OutboundTLSOptionsFromEnv() OutboundTLSOptions {
	opts := OutboundTLSOptions{InsecureSkipVerify: true, CAFile: strings.TrimSpace(os.Getenv(EnvOutboundTLSCAFile))}
	if raw := strings.TrimSpace(os.Getenv(EnvOutboundTLSInsecureSkipVerify)); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			opts.InsecureSkipVerify = v
		} else {
			logger.DefaultLogger().Warnf("%s=%q is not a boolean; keeping certificate verification off", EnvOutboundTLSInsecureSkipVerify, raw)
		}
	}
	return opts
}

// BuildOutboundTLSConfig turns the policy into a tls.Config. It fails when verification is on
// and the CA bundle cannot be read or holds no certificate.
func BuildOutboundTLSConfig(opts OutboundTLSOptions) (*tls.Config, error) {
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: opts.InsecureSkipVerify, //nolint:gosec // Configurable; see EnvOutboundTLSInsecureSkipVerify.
	}
	if opts.InsecureSkipVerify || opts.CAFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(filepath.Clean(opts.CAFile))
	if err != nil {
		return nil, fmt.Errorf("read TLS CA file %q: %w", opts.CAFile, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("TLS CA file %q contains no PEM certificates", opts.CAFile)
	}
	cfg.RootCAs = pool
	return cfg, nil
}

var (
	outboundTLSOnce   sync.Once
	outboundTLSConfig *tls.Config
)

// OutboundTLSConfig returns a copy of the process-wide outbound policy, read from the
// environment on first use. An unusable CA bundle is logged and verification then uses the
// system trust store alone.
func OutboundTLSConfig() *tls.Config {
	outboundTLSOnce.Do(func() {
		opts := OutboundTLSOptionsFromEnv()
		if opts.InsecureSkipVerify && opts.CAFile != "" {
			logger.DefaultLogger().Warnf("%s is ignored while %s is true", EnvOutboundTLSCAFile, EnvOutboundTLSInsecureSkipVerify)
		}
		cfg, err := BuildOutboundTLSConfig(opts)
		if err != nil {
			logger.DefaultLogger().Errorf("outbound TLS CA bundle unusable, verifying against the system trust store only: %v", err)
			opts.CAFile = ""
			cfg, _ = BuildOutboundTLSConfig(opts)
		}
		outboundTLSConfig = cfg
	})
	return outboundTLSConfig.Clone()
}
