package handlers

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"testing"
	"time"
)

func capsTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func parseFacts(t *testing.T, raw string) agentFacts {
	t.Helper()
	var f agentFacts
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return f
}

const capsSession = "2026-11-17T10:00:00.000000000Z"

// The facts a forager puts in its greeting and health ticks become its
// capability record; a legacy agent that reports none still gets one.
func TestAgentFacts_Capabilities(t *testing.T) {
	caps := parseFacts(t, `{"agent_version":"1.9.0","signing_enforced":true,"enc_public_key":"cHVi","enc_key_id":"abcd",
		"capabilities":{"http-proxy":true,"credentials_enc":true}}`).capabilities()
	if caps.SigningEnforced == nil || !*caps.SigningEnforced || caps.EncPublicKey != "cHVi" || caps.EncKeyID != "abcd" || !caps.Features["credentials_enc"] {
		t.Fatalf("full greeting: %+v", caps)
	}

	caps = parseFacts(t, `{"agent_version":"1.2.0"}`).capabilities()
	if caps.SigningEnforced != nil || caps.EncPublicKey != "" || caps.Features != nil {
		t.Fatalf("legacy greeting must leave every fact unset: %+v", caps)
	}

	caps = parseFacts(t, `{"signing_enforced":false}`).capabilities()
	if caps.SigningEnforced == nil || *caps.SigningEnforced {
		t.Fatal("an explicit false must be written, or a key removed from the forager would keep reading as enforced")
	}

	caps = parseFacts(t, `{"secret_ref_allowlist_set":false}`).capabilities()
	if caps.SecretRefAllowlistSet == nil || *caps.SecretRefAllowlistSet {
		t.Fatal("an explicit false must be written, or a list removed from forager.yaml would keep reading as set")
	}
	if caps = parseFacts(t, `{"secret_ref_allowlist_set":true}`).capabilities(); caps.SecretRefAllowlistSet == nil || !*caps.SecretRefAllowlistSet {
		t.Fatalf("set: %+v", caps)
	}
}

// Only proxy agents with an id get a per-agent record; every write marks the
// agent connected with a fresh last_seen and this session's token.
func TestPersistAgentCapabilities_LivenessForProxyAgentsOnly(t *testing.T) {
	store := &fakeStore{}
	enforced := true
	facts := agentFacts{SigningEnforced: &enforced, EncPublicKey: "cHVi", EncKeyID: "abcd"}

	persistAgentCapabilities(context.Background(), store, "acc", "proxy", "", capsSession, facts, capsTestLogger())
	persistAgentCapabilities(context.Background(), store, "acc", "k8s", "agent-k8s", capsSession, facts, capsTestLogger())
	if len(store.caps) != 0 {
		t.Fatalf("no record expected for an id-less or k8s agent: %+v", store.caps)
	}

	before := time.Now().Add(-time.Second)
	persistAgentCapabilities(context.Background(), store, "acc", "proxy", "agent-1", capsSession, facts, capsTestLogger())
	got := store.caps["agent-1"]
	if got.Connected == nil || !*got.Connected || got.SigningEnforced == nil || !*got.SigningEnforced || got.EncKeyID != "abcd" || got.Session != capsSession {
		t.Fatalf("recorded %+v", got)
	}
	seen, err := time.Parse(time.RFC3339, got.LastSeen)
	if err != nil || seen.Before(before.Truncate(time.Second)) {
		t.Fatalf("last_seen %q (err %v)", got.LastSeen, err)
	}

	persistAgentCapabilities(context.Background(), store, "acc", "proxy", "agent-legacy", capsSession, agentFacts{}, capsTestLogger())
	if legacy := store.caps["agent-legacy"]; legacy.Connected == nil || !*legacy.Connected || legacy.EncPublicKey != "" {
		t.Fatalf("legacy agent liveness %+v", legacy)
	}
}

// The session heartbeat keeps a forager with no datasources — which sends no
// health reports — looking connected, and touches nothing it reported.
func TestTouchAgentLiveness_RefreshesOnlyLiveness(t *testing.T) {
	store := &fakeStore{}
	touchAgentLiveness(context.Background(), store, "acc", "proxy", "agent-1", capsSession, capsTestLogger())
	got, ok := store.caps["agent-1"]
	if !ok || got.Connected == nil || !*got.Connected || got.LastSeen == "" || got.Session != capsSession {
		t.Fatalf("liveness not refreshed: %+v (ok=%v)", got, ok)
	}
	if got.SigningEnforced != nil || got.EncPublicKey != "" || got.Features != nil {
		t.Fatalf("a liveness write must leave the reported facts alone: %+v", got)
	}

	touchAgentLiveness(context.Background(), store, "acc", "k8s", "agent-k8s", capsSession, capsTestLogger())
	if _, ok := store.caps["agent-k8s"]; ok {
		t.Fatal("k8s agents have no per-agent record")
	}
}

func TestMarkAgentDisconnected_PassesTheEndingSession(t *testing.T) {
	store := &fakeStore{}
	markAgentDisconnected(context.Background(), store, "acc", "proxy", "agent-1", capsSession, capsTestLogger())
	if store.disconnects["agent-1"] != capsSession {
		t.Fatalf("disconnect must name the ending session, got %q", store.disconnects["agent-1"])
	}
	markAgentDisconnected(context.Background(), store, "acc", "k8s", "agent-k8s", capsSession, capsTestLogger())
	if _, ok := store.disconnects["agent-k8s"]; ok {
		t.Fatal("k8s agents have no per-agent record")
	}
}

// A health tick carries the facts beside the datasource map; both are handled.
func TestHandleDatasourceHealthUpdate_RecordsFacts(t *testing.T) {
	store := &fakeStore{}
	raw := []byte(`{"action":"datasource_health_update","datasources":{"ds-1":{"healthy":true}},
		"agent_version":"1.9.0","signing_enforced":true,"enc_public_key":"cHVi","enc_key_id":"abcd"}`)

	handleDatasourceHealthUpdate(context.Background(), store, "acc", "proxy", "agent-1", capsSession, raw, capsTestLogger())

	got, ok := store.caps["agent-1"]
	if !ok || got.SigningEnforced == nil || !*got.SigningEnforced || got.EncPublicKey != "cHVi" || got.Connected == nil || !*got.Connected {
		t.Fatalf("caps not recorded from health tick: %+v (ok=%v)", got, ok)
	}
}
