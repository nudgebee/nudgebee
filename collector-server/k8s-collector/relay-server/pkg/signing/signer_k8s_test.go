package signing

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Shared cross-repo signing vector — MUST stay byte-identical to the agent's
// runner/pkg/relaysig/verify_test.go vector so the two implementations can't
// silently drift.
const (
	vectorSeedB64 = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="
	vectorPubB64  = "ebVWLo/mVPlAeLES6KmLp5AfhTrmlb7X4OORC60ElmQ="
	vectorSigB64  = "EuCrun1jNPY3biXu7Faf7M3K1mAqMF18jXxm36ltMoHFjZfCaWafUzgorxWysf4mb/I6vgip2C+b++FMytCCDw=="
	vectorBody    = `{"account_id":"acct-1","action_name":"delete_workload","action_params":{"kind":"deployment","name":"web","namespace":"shop"},"timestamp":1700000000}`
)

func newVectorSigner(t *testing.T) *Signer {
	t.Helper()
	s, err := NewSigner(vectorSeedB64, "test-key", testLogger())
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	if s == nil {
		t.Fatal("nil signer")
	}
	return s
}

// TestSignK8sBody_VectorStability pins the cross-impl contract: signing the
// fixed body under the fixed seed yields exactly the fixed signature the agent
// expects.
func TestSignK8sBody_VectorStability(t *testing.T) {
	s := newVectorSigner(t)
	payload := []byte(`{"body":` + vectorBody + `,"request_id":"r1"}`)

	signed, err := s.SignK8sBody(payload)
	if err != nil {
		t.Fatalf("SignK8sBody: %v", err)
	}
	gotSig := gjson.GetBytes(signed, "relay_signature").String()
	if gotSig != vectorSigB64 {
		t.Fatalf("relay_signature drift:\n got %s\nwant %s", gotSig, vectorSigB64)
	}
}

// TestSignK8sBody_BodyBytesPreserved is the load-bearing assertion: sjson must
// insert the relay_* fields WITHOUT reformatting `body`, so the agent's
// gjson(body).Raw still verifies under the signature.
func TestSignK8sBody_BodyBytesPreserved(t *testing.T) {
	s := newVectorSigner(t)
	payload := []byte(`{"body":` + vectorBody + `,"request_id":"r1","no_sinks":true}`)

	signed, err := s.SignK8sBody(payload)
	if err != nil {
		t.Fatalf("SignK8sBody: %v", err)
	}
	pub, _ := base64.StdEncoding.DecodeString(vectorPubB64)
	sig, _ := base64.StdEncoding.DecodeString(gjson.GetBytes(signed, "relay_signature").String())
	bodyRaw := gjson.GetBytes(signed, "body").Raw
	if !ed25519.Verify(ed25519.PublicKey(pub), []byte(bodyRaw), sig) {
		t.Fatal("body bytes changed after sjson insertion — signature no longer verifies")
	}
}

// TestSignK8sBody_AdditiveOnly confirms the agent's HMAC/RSA fields are never
// written, so old agents ignore the new fields and reads don't regress.
func TestSignK8sBody_AdditiveOnly(t *testing.T) {
	s := newVectorSigner(t)
	payload := []byte(`{"body":` + vectorBody + `}`)

	signed, err := s.SignK8sBody(payload)
	if err != nil {
		t.Fatalf("SignK8sBody: %v", err)
	}
	for _, forbidden := range []string{"signature", "partial_auth_a", "partial_auth_b", "signed_payload"} {
		if gjson.GetBytes(signed, forbidden).Exists() {
			t.Errorf("SignK8sBody wrote forbidden field %q", forbidden)
		}
	}
	for _, want := range []string{"relay_signature", "relay_signed_at", "relay_nonce", "relay_key_id"} {
		if !gjson.GetBytes(signed, want).Exists() {
			t.Errorf("SignK8sBody missing field %q", want)
		}
	}
}

func TestSignK8sBody_NoBody(t *testing.T) {
	s := newVectorSigner(t)
	if _, err := s.SignK8sBody([]byte(`{"request_id":"r1"}`)); err == nil {
		t.Fatal("expected error when payload has no body")
	}
}

// Shared cross-repo v2 vector — MUST stay byte-identical to the agent's
// runner/pkg/relaysig v2 vector.
const (
	vectorV2SignedAt = "2026-01-01T00:00:00Z"
	vectorV2Nonce    = "vector-nonce-1"
	vectorV2SigB64   = "AQCN5dPIBN7o+/jEbCwZpeZU1Yv+5eyFjIUdCtyx+A1yquIOjCzr0uG1NRssH1ds9/29hItprHN0a/Ykdm9aAQ=="
)

func TestV2Message_VectorStability(t *testing.T) {
	seed, _ := base64.StdEncoding.DecodeString(vectorSeedB64)
	sig := ed25519.Sign(ed25519.NewKeyFromSeed(seed), V2Message(KindBody, vectorV2SignedAt, vectorV2Nonce, []byte(vectorBody)))
	if got := base64.StdEncoding.EncodeToString(sig); got != vectorV2SigB64 {
		t.Fatalf("v2 signature drift:\n got %s\nwant %s", got, vectorV2SigB64)
	}
}

func verifyV2(t *testing.T, signed []byte, kind string, payload []byte) bool {
	t.Helper()
	pub, _ := base64.StdEncoding.DecodeString(vectorPubB64)
	sig, err := base64.StdEncoding.DecodeString(gjson.GetBytes(signed, "relay_signature_v2").String())
	if err != nil {
		t.Fatalf("decode relay_signature_v2: %v", err)
	}
	msg := V2Message(kind, gjson.GetBytes(signed, "relay_signed_at").String(), gjson.GetBytes(signed, "relay_nonce").String(), payload)
	return ed25519.Verify(pub, msg, sig)
}

// The v2 signature on an action request covers the body bytes plus the
// envelope's signed_at and nonce: a fresh nonce on a captured request fails.
func TestSignK8sBody_V2CoversTimestampAndNonce(t *testing.T) {
	s := newVectorSigner(t)
	signed, err := s.SignK8sBody([]byte(`{"body":` + vectorBody + `,"request_id":"r1"}`))
	if err != nil {
		t.Fatalf("SignK8sBody: %v", err)
	}
	if !verifyV2(t, signed, KindBody, []byte(vectorBody)) {
		t.Fatal("relay_signature_v2 does not verify over the body with its envelope")
	}
	replayed, _ := sjsonSet(signed, "relay_nonce", "another-nonce")
	if verifyV2(t, replayed, KindBody, []byte(vectorBody)) {
		t.Fatal("relay_signature_v2 must not verify with a different nonce")
	}
}

// A pod-shell / HTTP message keeps its outer fields, carries its exact bytes in
// relay_signed_payload, and the v2 signature covers them under its own kind.
func TestSignK8sMessage(t *testing.T) {
	s := newVectorSigner(t)
	payload := []byte(`{"account_id":"a","action":"exec","session_id":"s1","command":"ls -la\n"}`)
	signed, err := s.SignK8sMessage(KindTerminal, payload)
	if err != nil {
		t.Fatalf("SignK8sMessage: %v", err)
	}
	if got := gjson.GetBytes(signed, "relay_signed_payload").String(); got != string(payload) {
		t.Fatalf("relay_signed_payload = %q; want the exact payload", got)
	}
	for _, k := range []string{"account_id", "action", "session_id", "command"} {
		if gjson.GetBytes(signed, k).String() != gjson.GetBytes(payload, k).String() {
			t.Errorf("outer field %s changed", k)
		}
	}
	if gjson.GetBytes(signed, "relay_key_id").String() != "test-key" {
		t.Error("relay_key_id missing")
	}
	if !verifyV2(t, signed, KindTerminal, payload) {
		t.Fatal("v2 signature does not verify over the signed payload")
	}
	if verifyV2(t, signed, KindHTTP, payload) {
		t.Fatal("a terminal signature must not verify as an http message")
	}
}

func TestSignK8sMessage_InvalidJSON(t *testing.T) {
	s := newVectorSigner(t)
	if _, err := s.SignK8sMessage(KindHTTP, []byte(`{"method":`)); err == nil {
		t.Fatal("expected an error for invalid JSON")
	}
}

func sjsonSet(b []byte, k, v string) ([]byte, error) { return sjson.SetBytes(b, k, v) }
