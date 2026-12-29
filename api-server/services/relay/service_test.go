package relay

import "testing"

func TestParseConfigSyncAck(t *testing.T) {
	failed, sealRejected := parseConfigSyncAck([]byte(`{"action":"datasource_config_sync_ack","status":"partial","datasources":[
		{"id":"a","status":"ok"},
		{"id":"b","status":"error","error_code":"configure_failed","error":"dial tcp: refused"},
		{"id":"c","status":"error","error_code":"key_mismatch","error":"sealed to another key"}]}`))
	if len(failed) != 2 || failed[0].ID != "b" || failed[1].ErrorCode != "key_mismatch" {
		t.Fatalf("failed = %+v", failed)
	}
	if !sealRejected {
		t.Fatal("a key_mismatch must ask for a reseal")
	}

	failed, sealRejected = parseConfigSyncAck([]byte(`{"action":"datasource_config_sync_ack","status":"ok"}`))
	if len(failed) != 0 || sealRejected {
		t.Fatal("an ack from a forager without per-datasource results reports nothing")
	}
	if failed, _ := parseConfigSyncAck([]byte("not json")); failed != nil {
		t.Fatal("garbage reports nothing")
	}
}

// A session that ended before acking makes the relay answer 200 with an error
// envelope; a save must not read that as "no failures".
func TestRelayErrorReply(t *testing.T) {
	if reason, ok := relayErrorReply([]byte(`{"status_code":502,"action":"error","data":"agent connection lost"}`)); !ok || reason != "agent connection lost" {
		t.Fatalf("error envelope not recognised: %q %v", reason, ok)
	}
	if _, ok := relayErrorReply([]byte(`{"action":"datasource_config_sync_ack","status":"ok","datasources":[]}`)); ok {
		t.Fatal("an ack is not an error")
	}
	if _, ok := relayErrorReply([]byte(`not json`)); ok {
		t.Fatal("unparseable body is not classified as the error envelope")
	}
}
