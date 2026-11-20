package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func captureLogs(fn func()) string {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	fn()
	return buf.String()
}

func TestLoadWarnsOnEmptySecretKey(t *testing.T) {
	t.Setenv("RELAY_SERVER_SECRET_KEY", "")

	out := captureLogs(func() {
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned error: %v", err)
		}
		if cfg.Security.SecretKey != "" {
			t.Fatalf("expected empty secret key, got %q", cfg.Security.SecretKey)
		}
	})

	if !strings.Contains(out, "RELAY_SERVER_SECRET_KEY is unset or the public default") {
		t.Errorf("expected error about empty RELAY_SERVER_SECRET_KEY, got logs: %s", out)
	}
}

func TestLoadNoWarningWhenSecretKeySet(t *testing.T) {
	t.Setenv("RELAY_SERVER_SECRET_KEY", "strong-random-value")

	out := captureLogs(func() {
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned error: %v", err)
		}
		if cfg.Security.SecretKey != "strong-random-value" {
			t.Fatalf("expected secret key from env, got %q", cfg.Security.SecretKey)
		}
	})

	if strings.Contains(out, "RELAY_SERVER_SECRET_KEY is unset") {
		t.Errorf("did not expect warning when secret key is set, got logs: %s", out)
	}
}

// Relay pods share MCP sessions through Redis unless an install explicitly
// opts out (docs/mcp-sessions.md).
func TestLoadMCPSessionStoreDefaultsToRedis(t *testing.T) {
	t.Setenv("MCP_SESSION_STORE", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if cfg.MCP.SessionStore != "redis" {
		t.Errorf("MCP.SessionStore = %q, want default %q", cfg.MCP.SessionStore, "redis")
	}

	t.Setenv("MCP_SESSION_STORE", "memory")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if cfg.MCP.SessionStore != "memory" {
		t.Errorf("MCP.SessionStore = %q, want override %q", cfg.MCP.SessionStore, "memory")
	}
}

func TestLoadWSMaxMessageBytes(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want int64
	}{
		{"", DefaultWSMaxMessageBytes},
		{"1048576", 1 << 20},
		{"0", DefaultWSMaxMessageBytes},
		{"-1", DefaultWSMaxMessageBytes},
	} {
		t.Setenv("RELAY_WS_MAX_MESSAGE_BYTES", tc.env)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned error: %v", err)
		}
		if cfg.WS.MaxMessageBytes != tc.want {
			t.Errorf("RELAY_WS_MAX_MESSAGE_BYTES=%q: MaxMessageBytes = %d, want %d", tc.env, cfg.WS.MaxMessageBytes, tc.want)
		}
	}
}

func TestLoadRejectsInvalidPreviousEncryptionKey(t *testing.T) {
	keyA := strings.Repeat("11", 32)
	t.Setenv("NUDGEBEE_ENCRYPTION_KEY", strings.Repeat("22", 32))

	t.Setenv("NUDGEBEE_ENCRYPTION_KEY_PREVIOUS", keyA)
	var cfg *Config
	logs := captureLogs(func() {
		var err error
		cfg, err = Load()
		if err != nil {
			t.Fatalf("valid PREVIOUS: %v", err)
		}
	})
	if cfg.Security.EncryptionKeyPrevious != keyA {
		t.Fatalf("EncryptionKeyPrevious not read from NUDGEBEE_ENCRYPTION_KEY_PREVIOUS")
	}
	if !strings.Contains(logs, "encryption_key_fp=9f72ea0c") || !strings.Contains(logs, "encryption_key_previous_fp=02d449a3") {
		t.Fatalf("fingerprints not logged: %s", logs)
	}
	if strings.Contains(logs, keyA) {
		t.Fatalf("a key value reached the logs")
	}

	for _, bad := range []string{"zz", keyA[:62], keyA + "11", "g" + keyA[1:]} {
		t.Setenv("NUDGEBEE_ENCRYPTION_KEY_PREVIOUS", bad)
		if _, err := Load(); err == nil {
			t.Fatalf("PREVIOUS=%q accepted, want an error", bad)
		}
	}
}

func TestLoadWSPingAndReadTimeout(t *testing.T) {
	for _, tc := range []struct {
		ping, read         string
		wantPing, wantRead time.Duration
	}{
		{"", "", DefaultWSPingInterval, DefaultWSReadTimeout},
		{"10s", "45s", 10 * time.Second, 45 * time.Second},
		{"0", "-1s", DefaultWSPingInterval, DefaultWSReadTimeout},
		// A timeout under two pings is raised.
		{"5s", "8s", 5 * time.Second, DefaultWSReadTimeout},
		{"30s", "", 30 * time.Second, 90 * time.Second},
	} {
		t.Setenv("RELAY_WS_PING_INTERVAL", tc.ping)
		t.Setenv("RELAY_WS_READ_TIMEOUT", tc.read)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned error: %v", err)
		}
		if cfg.WS.PingInterval != tc.wantPing || cfg.WS.ReadTimeout != tc.wantRead {
			t.Errorf("ping=%q read=%q: got %s/%s, want %s/%s", tc.ping, tc.read,
				cfg.WS.PingInterval, cfg.WS.ReadTimeout, tc.wantPing, tc.wantRead)
		}
	}
}
