package handlers

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRequestTimeout(t *testing.T) {
	limit := 180 * time.Second
	cases := []struct {
		name string
		body string
		want time.Duration
	}{
		{"absent", `{"body":{}}`, limit},
		{"zero", `{"timeout_seconds":0,"body":{}}`, limit},
		{"shorter", `{"timeout_seconds":30,"body":{}}`, 30 * time.Second},
		{"fractional", `{"timeout_seconds":2.5,"body":{}}`, 2500 * time.Millisecond},
		{"longer is capped", `{"timeout_seconds":600,"body":{}}`, limit},
		{"huge does not overflow", `{"timeout_seconds":1e12,"body":{}}`, limit},
		{"nested field ignored", `{"body":{"timeout_seconds":5}}`, limit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, requestTimeout([]byte(tc.body), limit))
		})
	}
}

func TestWithRelayTimeout_KeepsSignedBodyBytes(t *testing.T) {
	// The k8s signature covers the exact `body` substring, so adding the field
	// must not reformat it.
	msg := []byte(`{"body":{"action_name":"x",  "action_params":{"a":1}},"request_id":"r1","relay_signature":"sig"}`)
	out := withRelayTimeout(msg, 42*time.Second)

	require.Equal(t, int64(42000), gjson.GetBytes(out, "relay_timeout_ms").Int())
	require.Equal(t, gjson.GetBytes(msg, "body").Raw, gjson.GetBytes(out, "body").Raw)
	require.Equal(t, "r1", gjson.GetBytes(out, "request_id").String())
	require.Equal(t, "sig", gjson.GetBytes(out, "relay_signature").String())
}

func TestWithRelayTimeout_SubMillisecondStillSet(t *testing.T) {
	// 0 would read as "no deadline" on the agent; a nearly spent budget must not.
	out := withRelayTimeout([]byte(`{"body":{}}`), 300*time.Microsecond)
	require.Equal(t, int64(1), gjson.GetBytes(out, "relay_timeout_ms").Int())
}
