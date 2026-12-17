// Package config loads server settings from the environment and token files.
package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAddr             = "127.0.0.1:8585"
	defaultDir              = "data"
	defaultMaxArtifactBytes = 512 << 20
	defaultMaxBytes         = 10 << 30
	defaultEvictInterval    = time.Minute
)

// Config is the process configuration.
type Config struct {
	Addr             string
	Dir              string
	MainToken        string
	SharedToken      string
	MaxArtifactBytes int64
	// MaxBytes is the total on-disk cap. Negative means unlimited.
	MaxBytes      int64
	RequireTag    bool
	EvictInterval time.Duration
}

// Load reads configuration from the process environment.
func Load() (Config, error) {
	return LoadFrom(envGetter{}, readFile)
}

type envGetter struct{}

func (envGetter) Get(key string) string { return getenv(key) }

// Getter is the environment lookup used by LoadFrom.
type Getter interface {
	Get(key string) string
}

// LoadFrom reads configuration using getenv and readFile.
// Token values come from TURBOCACHE_MAIN_TOKEN / TURBOCACHE_SHARED_TOKEN, or
// from the files named by TURBOCACHE_MAIN_TOKEN_FILE / TURBOCACHE_SHARED_TOKEN_FILE.
// Setting both the value and the file for one token is an error.
func LoadFrom(getenv Getter, readFile func(string) ([]byte, error)) (Config, error) {
	cfg := Config{
		Addr:             defaultAddr,
		Dir:              defaultDir,
		MaxArtifactBytes: defaultMaxArtifactBytes,
		MaxBytes:         defaultMaxBytes,
		RequireTag:       true,
		EvictInterval:    defaultEvictInterval,
	}
	if v := getenv.Get("TURBOCACHE_ADDR"); v != "" {
		cfg.Addr = v
	}
	if v := getenv.Get("TURBOCACHE_DIR"); v != "" {
		cfg.Dir = v
	}

	var err error
	cfg.MainToken, err = token(getenv, readFile, "TURBOCACHE_MAIN_TOKEN", "TURBOCACHE_MAIN_TOKEN_FILE")
	if err != nil {
		return Config{}, err
	}
	cfg.SharedToken, err = token(getenv, readFile, "TURBOCACHE_SHARED_TOKEN", "TURBOCACHE_SHARED_TOKEN_FILE")
	if err != nil {
		return Config{}, err
	}
	if cfg.MainToken == cfg.SharedToken {
		return Config{}, fmt.Errorf("config: main and shared tokens must differ")
	}

	if v := getenv.Get("TURBOCACHE_MAX_ARTIFACT_BYTES"); v != "" {
		cfg.MaxArtifactBytes, err = parsePositive(v, "TURBOCACHE_MAX_ARTIFACT_BYTES")
		if err != nil {
			return Config{}, err
		}
	}
	if v := getenv.Get("TURBOCACHE_MAX_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("config: TURBOCACHE_MAX_BYTES: %w", err)
		}
		if n < -1 {
			return Config{}, fmt.Errorf("config: TURBOCACHE_MAX_BYTES must be -1 (unlimited) or >= 0")
		}
		cfg.MaxBytes = n
	}
	cfg.RequireTag, err = parseBool(getenv.Get("TURBOCACHE_REQUIRE_TAG"), true)
	if err != nil {
		return Config{}, fmt.Errorf("config: TURBOCACHE_REQUIRE_TAG: %w", err)
	}
	if v := getenv.Get("TURBOCACHE_EVICT_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: TURBOCACHE_EVICT_INTERVAL: %w", err)
		}
		if d < 0 {
			return Config{}, fmt.Errorf("config: TURBOCACHE_EVICT_INTERVAL must be >= 0")
		}
		cfg.EvictInterval = d
	}
	return cfg, nil
}

func token(getenv Getter, readFile func(string) ([]byte, error), valueKey, fileKey string) (string, error) {
	value := getenv.Get(valueKey)
	file := getenv.Get(fileKey)
	if value != "" && file != "" {
		return "", fmt.Errorf("config: set only one of %s and %s", valueKey, fileKey)
	}
	if file != "" {
		b, err := readFile(file)
		if err != nil {
			return "", fmt.Errorf("config: read %s: %w", fileKey, err)
		}
		parsed, err := parseTokenBytes(b)
		if err != nil {
			return "", fmt.Errorf("config: %s: %w", fileKey, err)
		}
		return parsed, nil
	}
	if value == "" {
		return "", fmt.Errorf("config: %s or %s is required", valueKey, fileKey)
	}
	if err := validateToken(value); err != nil {
		return "", fmt.Errorf("config: %s: %w", valueKey, err)
	}
	return value, nil
}

func parseTokenBytes(b []byte) (string, error) {
	s := strings.TrimRight(string(b), "\r\n")
	if err := validateToken(s); err != nil {
		return "", err
	}
	return s, nil
}

func validateToken(s string) error {
	if s == "" {
		return fmt.Errorf("token is empty")
	}
	if strings.TrimSpace(s) != s || strings.ContainsAny(s, " \t\r\n") {
		return fmt.Errorf("token contains whitespace")
	}
	return nil
}

func parsePositive(v, name string) (int64, error) {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("config: %s: %w", name, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("config: %s must be > 0", name)
	}
	return n, nil
}

func parseBool(v string, def bool) (bool, error) {
	if v == "" {
		return def, nil
	}
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", v)
	}
}
