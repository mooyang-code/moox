package clsreporter

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTimeout = 3 * time.Second
	minTimeout     = 100 * time.Millisecond
	maxTimeout     = 3 * time.Second
)

// Config contains all connection data needed to submit a CLS batch. It is
// deliberately explicit so callers do not depend on tRPC or YAML globals.
type Config struct {
	Endpoint  string
	TopicID   string
	SecretID  string
	SecretKey string
	Source    string
	Timeout   time.Duration
}

// ConfigFromEnv reads only the SCF environment contract (MOOX_CLS_*). A disabled
// reporter has no required connection settings and becomes a Noop reporter.
func ConfigFromEnv(getenv func(string) string) (Config, bool, error) {
	return ConfigFromEnvWithPrefix("MOOX_CLS_", getenv)
}

// ConfigFromEnvWithPrefix reads CLS connection settings using the given
// environment variable prefix (for example "MOOX_CLS_" or "MOOX_LOG_CLS_"),
// and reports validation errors with that same prefix.
func ConfigFromEnvWithPrefix(prefix string, getenv func(string) string) (Config, bool, error) {
	if getenv == nil {
		return Config{}, false, fmt.Errorf("environment lookup is required")
	}
	if prefix == "" {
		prefix = "MOOX_CLS_"
	}
	if !strings.EqualFold(strings.TrimSpace(getenv(prefix+"ENABLED")), "true") {
		return Config{}, false, nil
	}
	cfg := Config{
		Endpoint:  strings.TrimSpace(getenv(prefix + "ENDPOINT")),
		TopicID:   strings.TrimSpace(getenv(prefix + "TOPIC_ID")),
		SecretID:  strings.TrimSpace(getenv(prefix + "SECRET_ID")),
		SecretKey: strings.TrimSpace(getenv(prefix + "SECRET_KEY")),
		Source:    strings.TrimSpace(getenv(prefix + "SOURCE")),
		Timeout:   defaultTimeout,
	}
	for _, field := range []struct {
		suffix string
		value  string
	}{
		{"ENDPOINT", cfg.Endpoint},
		{"TOPIC_ID", cfg.TopicID},
		{"SECRET_ID", cfg.SecretID},
		{"SECRET_KEY", cfg.SecretKey},
	} {
		if field.value == "" {
			return Config{}, false, fmt.Errorf("%s%s is required when CLS reporting is enabled", prefix, field.suffix)
		}
	}
	if raw := strings.TrimSpace(getenv(prefix + "TIMEOUT_MS")); raw != "" {
		milliseconds, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, false, fmt.Errorf("%sTIMEOUT_MS must be an integer: %w", prefix, err)
		}
		cfg.Timeout = time.Duration(milliseconds) * time.Millisecond
	}
	if cfg.Timeout < minTimeout || cfg.Timeout > maxTimeout {
		return Config{}, false, fmt.Errorf("%sTIMEOUT_MS must be between %d and %d", prefix, minTimeout/time.Millisecond, maxTimeout/time.Millisecond)
	}
	return cfg, true, nil
}
