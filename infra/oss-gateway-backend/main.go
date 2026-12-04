package main

import (
	"context"
	"math"
	"os"
	"oss-gateway/internal/config"
	"oss-gateway/internal/database"
	"oss-gateway/internal/logger"
	"oss-gateway/internal/server"
	"oss-gateway/pkg/crypto"
	"strconv"
	"strings"

	_ "github.com/joho/godotenv/autoload"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel"
	"github.com/sirupsen/logrus"
)

const (
	traceSamplingRateEnv     = "TRACE_SAMPLING_RATE"
	defaultTraceSamplingRate = 1.0
)

func main() {
	cfg := config.NewConfig()
	log := logger.NewLogger(cfg)
	providers, err := otel.InitOTel(context.Background(), &otel.OtelConfig{
		ServiceName: "oss-gateway-backend", ServiceVersion: "0.2.0",
		Environment: os.Getenv("ENVIRONMENT"), OTLPEndpoint: os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
		Trace: otel.TraceConf{
			Enabled:      envEnabled("TRACE_ENABLED", true),
			SamplingRate: envSamplingRate(log, traceSamplingRateEnv, defaultTraceSamplingRate),
		},
		Log: otel.LogConf{Enabled: envEnabled("LOG_ENABLED", true), Level: "info"},
	})
	if err != nil {
		log.WithError(err).Warn("OTLP observability unavailable; business continues")
	} else {
		defer providers.Shutdown(context.Background())
	}
	aesCrypto, err := crypto.NewAESCrypto(cfg.CryptoConfig.AESKey)
	if err != nil {
		log.WithError(err).Fatal("Failed to initialize AES crypto")
	}

	db := database.NewGorm(cfg, log.WithField("module", "database"))

	srv := server.NewServer(cfg, log, db, aesCrypto)
	srv.Start()
}

func envEnabled(name string, fallback bool) bool {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return enabled
}

// envSamplingRate reads a trace sampling rate from the environment and keeps
// the comm-go/otel SetDefaults contract: only values in (0, 1] are accepted,
// everything else falls back to the default. A warning is logged on fallback so
// a misconfiguration does not silently turn on full sampling again.
func envSamplingRate(log *logrus.Entry, name string, fallback float64) float64 {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	rate, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(rate) || rate <= 0 || rate > 1 {
		log.WithField("value", value).
			Warnf("%s must be a number in (0, 1]; falling back to %v", name, fallback)
		return fallback
	}
	return rate
}
