package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
)

func TestEnvEnabledHonorsIndependentSwitches(t *testing.T) {
	t.Setenv("TRACE_ENABLED", "false")
	t.Setenv("LOG_ENABLED", "true")
	if envEnabled("TRACE_ENABLED", true) {
		t.Fatal("trace switch was ignored")
	}
	if !envEnabled("LOG_ENABLED", false) {
		t.Fatal("log switch was ignored")
	}
}

func TestEnvEnabledFallsBackForMissingOrInvalidValue(t *testing.T) {
	t.Setenv("TRACE_ENABLED", "invalid")
	if !envEnabled("TRACE_ENABLED", true) {
		t.Fatal("invalid value must use bounded default")
	}
	if envEnabled("MISSING_OBSERVABILITY_SWITCH", false) {
		t.Fatal("missing value must use bounded default")
	}
}

func TestEnvSamplingRate(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		unset    bool
		want     float64
		wantWarn bool
	}{
		{name: "unset uses default", unset: true, want: defaultTraceSamplingRate},
		{name: "valid rate", value: "0.1", want: 0.1},
		{name: "upper bound", value: "1", want: 1},
		{name: "surrounding spaces", value: " 0.25 ", want: 0.25},
		{name: "zero falls back", value: "0", want: defaultTraceSamplingRate, wantWarn: true},
		{name: "negative falls back", value: "-0.1", want: defaultTraceSamplingRate, wantWarn: true},
		{name: "above one falls back", value: "1.5", want: defaultTraceSamplingRate, wantWarn: true},
		{name: "non numeric falls back", value: "abc", want: defaultTraceSamplingRate, wantWarn: true},
		{name: "NaN falls back", value: "NaN", want: defaultTraceSamplingRate, wantWarn: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.unset {
				t.Setenv(traceSamplingRateEnv, "")
				if err := os.Unsetenv(traceSamplingRateEnv); err != nil {
					t.Fatalf("unset %s: %v", traceSamplingRateEnv, err)
				}
			} else {
				t.Setenv(traceSamplingRateEnv, tt.value)
			}

			var logs bytes.Buffer
			log := logrus.New()
			log.SetOutput(&logs)
			log.SetLevel(logrus.WarnLevel)
			log.SetFormatter(&logrus.TextFormatter{DisableTimestamp: true})

			got := envSamplingRate(log.WithField("service", "test"), traceSamplingRateEnv, defaultTraceSamplingRate)
			if got != tt.want {
				t.Fatalf("envSamplingRate() = %v, want %v", got, tt.want)
			}

			warned := strings.Contains(logs.String(), "level=warning")
			if warned != tt.wantWarn {
				t.Fatalf("warning logged = %v, want %v; logs: %q", warned, tt.wantWarn, logs.String())
			}
		})
	}
}
