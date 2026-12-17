package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type mapEnv map[string]string

func (m mapEnv) Get(key string) string { return m[key] }

func TestLoadDefaultsAndTokenFile(t *testing.T) {
	files := map[string]string{
		"/secrets/main": "main-token\n",
	}
	cfg, err := LoadFrom(mapEnv{
		"TURBOCACHE_MAIN_TOKEN_FILE": "/secrets/main",
		"TURBOCACHE_SHARED_TOKEN":    "shared-token",
	}, func(name string) ([]byte, error) {
		s, ok := files[name]
		if !ok {
			return nil, errors.New("missing")
		}
		return []byte(s), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MainToken != "main-token" || cfg.SharedToken != "shared-token" {
		t.Fatalf("tokens = %q %q", cfg.MainToken, cfg.SharedToken)
	}
	if cfg.Addr != defaultAddr || cfg.Dir != defaultDir {
		t.Fatalf("addr=%q dir=%q", cfg.Addr, cfg.Dir)
	}
	if !cfg.RequireTag {
		t.Fatal("require tag default is off")
	}
	if cfg.MaxArtifactBytes != defaultMaxArtifactBytes || cfg.MaxBytes != defaultMaxBytes {
		t.Fatalf("limits artifact=%d total=%d", cfg.MaxArtifactBytes, cfg.MaxBytes)
	}
	if cfg.EvictInterval != defaultEvictInterval {
		t.Fatalf("interval %s", cfg.EvictInterval)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := LoadFrom(mapEnv{
		"TURBOCACHE_ADDR":               "0.0.0.0:9",
		"TURBOCACHE_DIR":                "/var/lib/turborepo-cache",
		"TURBOCACHE_MAIN_TOKEN":         "main-token",
		"TURBOCACHE_SHARED_TOKEN":       "shared-token",
		"TURBOCACHE_MAX_ARTIFACT_BYTES": "100",
		"TURBOCACHE_MAX_BYTES":          "-1",
		"TURBOCACHE_REQUIRE_TAG":        "false",
		"TURBOCACHE_EVICT_INTERVAL":     "0s",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "0.0.0.0:9" || cfg.Dir != "/var/lib/turborepo-cache" {
		t.Fatalf("addr=%q dir=%q", cfg.Addr, cfg.Dir)
	}
	if cfg.RequireTag {
		t.Fatal("require tag stayed on")
	}
	if cfg.MaxArtifactBytes != 100 || cfg.MaxBytes != -1 || cfg.EvictInterval != 0 {
		t.Fatalf("artifact=%d total=%d interval=%s", cfg.MaxArtifactBytes, cfg.MaxBytes, cfg.EvictInterval)
	}
}

func TestLoadRejectsBadConfig(t *testing.T) {
	read := func(string) ([]byte, error) { return []byte("from-file\n"), nil }
	cases := []mapEnv{
		{},
		{"TURBOCACHE_MAIN_TOKEN": "only-main"},
		{"TURBOCACHE_MAIN_TOKEN": "same", "TURBOCACHE_SHARED_TOKEN": "same"},
		{"TURBOCACHE_MAIN_TOKEN": "main token", "TURBOCACHE_SHARED_TOKEN": "shared"},
		{"TURBOCACHE_MAIN_TOKEN": "main", "TURBOCACHE_MAIN_TOKEN_FILE": "/x", "TURBOCACHE_SHARED_TOKEN": "shared"},
		{"TURBOCACHE_MAIN_TOKEN_FILE": "/x", "TURBOCACHE_SHARED_TOKEN": "has space"},
		{"TURBOCACHE_MAIN_TOKEN": "main", "TURBOCACHE_SHARED_TOKEN": "shared", "TURBOCACHE_REQUIRE_TAG": "maybe"},
		{"TURBOCACHE_MAIN_TOKEN": "main", "TURBOCACHE_SHARED_TOKEN": "shared", "TURBOCACHE_MAX_BYTES": "-2"},
		{"TURBOCACHE_MAIN_TOKEN": "main", "TURBOCACHE_SHARED_TOKEN": "shared", "TURBOCACHE_MAX_ARTIFACT_BYTES": "0"},
		{"TURBOCACHE_MAIN_TOKEN": "main", "TURBOCACHE_SHARED_TOKEN": "shared", "TURBOCACHE_EVICT_INTERVAL": "nope"},
	}
	for _, env := range cases {
		if _, err := LoadFrom(env, read); err == nil {
			t.Fatalf("accepted config %#v", env)
		}
	}
	_, err := LoadFrom(mapEnv{
		"TURBOCACHE_MAIN_TOKEN_FILE": "/missing",
		"TURBOCACHE_SHARED_TOKEN":    "shared",
	}, func(string) ([]byte, error) { return nil, errors.New("no such file") })
	if err == nil {
		t.Fatal("missing token file was accepted")
	}
	_, err = LoadFrom(mapEnv{
		"TURBOCACHE_MAIN_TOKEN_FILE": "/x",
		"TURBOCACHE_SHARED_TOKEN":    "shared",
	}, func(string) ([]byte, error) { return []byte("  token\n"), nil })
	if err == nil || !strings.Contains(err.Error(), "whitespace") {
		t.Fatalf("whitespace token error = %v", err)
	}
}

func TestParseBool(t *testing.T) {
	for _, v := range []string{"1", "true", "YES", "on"} {
		got, err := parseBool(v, false)
		if err != nil || !got {
			t.Fatalf("%s -> %v %v", v, got, err)
		}
	}
	for _, v := range []string{"0", "false", "no", "OFF"} {
		got, err := parseBool(v, true)
		if err != nil || got {
			t.Fatalf("%s -> %v %v", v, got, err)
		}
	}
	if _, err := parseBool("maybe", true); err == nil {
		t.Fatal("maybe was accepted")
	}
	got, err := parseBool("", false)
	if err != nil || got {
		t.Fatalf("default false -> %v %v", got, err)
	}
	if defaultEvictInterval != time.Minute {
		t.Fatalf("default interval %s", defaultEvictInterval)
	}
}
