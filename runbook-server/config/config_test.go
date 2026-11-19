package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func captureLogs(fn func()) string {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	fn()
	return buf.String()
}

func TestLogSecurityWarningsOnDefaultRelaySecret(t *testing.T) {
	prev := Config.RelayServerSecretKey
	defer func() { Config.RelayServerSecretKey = prev }()
	Config.RelayServerSecretKey = insecureRelaySecret

	out := captureLogs(LogSecurityWarnings)

	if !strings.Contains(out, "relay_server_secret_key is set to the publicly known default") {
		t.Errorf("expected warning about default relay_server_secret_key, got logs: %s", out)
	}
}

func TestLogSecurityWarningsNoWarningOnStrongRelaySecret(t *testing.T) {
	prev := Config.RelayServerSecretKey
	defer func() { Config.RelayServerSecretKey = prev }()
	Config.RelayServerSecretKey = "strong-random-value"

	out := captureLogs(LogSecurityWarnings)

	if strings.Contains(out, "level=WARN") {
		t.Errorf("did not expect any warning, got logs: %s", out)
	}
}

func withLoadedConfig(t *testing.T) {
	t.Helper()
	saved := Config
	t.Cleanup(func() { Config = saved })
}

func TestLoad_EncryptionKeyringFromEnv(t *testing.T) {
	withLoadedConfig(t)
	keyA := strings.Repeat("11", 32)
	keyB := strings.Repeat("22", 32)
	t.Setenv("NUDGEBEE_ENCRYPTION_KEY", keyB)
	t.Setenv("NUDGEBEE_ENCRYPTION_KEY_PREVIOUS", keyA)
	t.Setenv("NUDGEBEE_ENCRYPTION_KEYS", `{"k2026b":"`+keyB+`"}`)
	t.Setenv("NUDGEBEE_ENCRYPTION_PRIMARY_KEY_ID", "k2026b")

	if err := load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if Config.NudgebeeEncryptionKey != keyB || Config.NudgebeeEncryptionKeyPrevious != keyA {
		t.Errorf("key/previous not read from env")
	}
	if got := Config.NudgebeeEncryptionKeys["k2026b"]; got != keyB || len(Config.NudgebeeEncryptionKeys) != 1 {
		t.Errorf("keyring not read from env: %d entries", len(Config.NudgebeeEncryptionKeys))
	}
	if Config.NudgebeeEncryptionPrimaryKeyID != "k2026b" {
		t.Errorf("primary key id = %q, want k2026b", Config.NudgebeeEncryptionPrimaryKeyID)
	}
}

func TestLoad_EncryptionKeyringUnsetIsEmpty(t *testing.T) {
	withLoadedConfig(t)
	t.Setenv("NUDGEBEE_ENCRYPTION_KEYS", "")
	if err := load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(Config.NudgebeeEncryptionKeys) != 0 {
		t.Errorf("expected no keyring, got %d entries", len(Config.NudgebeeEncryptionKeys))
	}
}

func TestLoad_RejectsBadEncryptionConfig(t *testing.T) {
	keyB := strings.Repeat("22", 32)
	cases := map[string]map[string]string{
		"keyring not JSON":      {"NUDGEBEE_ENCRYPTION_KEY": keyB, "NUDGEBEE_ENCRYPTION_KEYS": "k2026b=" + keyB},
		"previous not hex":      {"NUDGEBEE_ENCRYPTION_KEY": keyB, "NUDGEBEE_ENCRYPTION_KEY_PREVIOUS": strings.Repeat("zz", 32)},
		"previous wrong length": {"NUDGEBEE_ENCRYPTION_KEY": keyB, "NUDGEBEE_ENCRYPTION_KEY_PREVIOUS": strings.Repeat("11", 16)},
		"previous without key":  {"NUDGEBEE_ENCRYPTION_KEY": "", "NUDGEBEE_ENCRYPTION_KEY_PREVIOUS": strings.Repeat("11", 32)},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			withLoadedConfig(t)
			for k, v := range env {
				t.Setenv(k, v)
			}
			err := load()
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), keyB) {
				t.Errorf("error leaks a key: %v", err)
			}
		})
	}
}
