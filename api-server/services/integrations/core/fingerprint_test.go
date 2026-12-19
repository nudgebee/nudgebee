package core

import (
	"strings"
	"testing"
)

func TestCanonicalFingerprint(t *testing.T) {
	// Deterministic: the same alert identity always yields the same fingerprint,
	// so repeat firings (which differ only in per-delivery ids the helper never
	// sees) collapse into one occurrence chain.
	a := CanonicalFingerprint("pagerduty", "HighErrorRate", "nb-bench", "app")
	if a != CanonicalFingerprint("pagerduty", "HighErrorRate", "nb-bench", "app") {
		t.Fatal("expected deterministic fingerprint for identical identity")
	}

	// Different alert-type must not collapse (guards against over-merge).
	if a == CanonicalFingerprint("pagerduty", "HighLatency", "nb-bench", "app") {
		t.Error("different alert-type must produce a different fingerprint")
	}

	// Different subject must not collapse.
	if a == CanonicalFingerprint("pagerduty", "HighErrorRate", "nb-bench", "cart") {
		t.Error("different subject must produce a different fingerprint")
	}

	// Different namespace must not collapse.
	if a == CanonicalFingerprint("pagerduty", "HighErrorRate", "prod", "app") {
		t.Error("different namespace must produce a different fingerprint")
	}

	// Different source must not collapse (Step 1 keeps sources distinct; cross-
	// source dedup is a separate, later step).
	if a == CanonicalFingerprint("splunk", "HighErrorRate", "nb-bench", "app") {
		t.Error("different source must produce a different fingerprint")
	}

	// The NUL separator prevents part-boundary collisions: ("ab","c") vs ("a","bc").
	if CanonicalFingerprint("ab", "c") == CanonicalFingerprint("a", "bc") {
		t.Error("separator must prevent part-boundary collisions")
	}

	// Marked with the canonical prefix so canonicalized rows are recognizable.
	if !strings.HasPrefix(a, canonicalFingerprintPrefix) {
		t.Errorf("expected %q prefix, got %q", canonicalFingerprintPrefix, a)
	}
}

func TestStableAlertmanagerFingerprint(t *testing.T) {
	const native = "native-dedup-key"
	unroutable := func(channel string) map[string]string {
		return map[string]string{
			"alertname": "RabbitmqUnroutableMessages",
			"namespace": "rabbit",
			"pod":       "rabbitmq-0",
			"exchange":  "relay",
			"channel":   channel,
			"instance":  "192.0.2.10:9419",
		}
	}

	// A RabbitMQ channel is reopened with a new Erlang pid between firings: the
	// same alert must keep one fingerprint.
	a := StableAlertmanagerFingerprint("pagerduty", "k1", unroutable("<0.2048.0>"))
	b := StableAlertmanagerFingerprint("pagerduty", "k2", unroutable("<0.103304.0>"))
	if a != b {
		t.Errorf("channel pid change must not change the fingerprint: %s vs %s", a, b)
	}
	if !strings.HasPrefix(a, canonicalFingerprintPrefix) {
		t.Errorf("normalized alert must get a canonical fingerprint, got %s", a)
	}

	// A different exchange is a different alert.
	other := unroutable("<0.2048.0>")
	other["exchange"] = "events"
	if a == StableAlertmanagerFingerprint("pagerduty", "k3", other) {
		t.Error("different exchange must produce a different fingerprint")
	}

	// No pid in the labels: the native key is kept as is, so the alert's occurrence
	// chain is untouched.
	keep := []map[string]string{
		nil,
		{"alertname": "NodeDiskIOSaturation", "instance": "192.0.2.11:9100", "pod": "node-exporter-q7x2m"},
		{"alertname": "RabbitmqDown", "pod": "rabbitmq-0"},
		// A pod keeps its full name: pods of one Deployment have separate alert chats.
		{"alertname": "KubePodCrashLooping", "namespace": "shop", "pod": "checkout-7c9d8f6b5d-x2kqz"},
		// Only a whole value is a pid.
		{"alertname": "LogLine", "message": "closing connection <0.2048.0>"},
		// Generic ids can name long-lived things such as an account.
		{"alertname": "AgentDisconnected", "account_id": "123e4567-e89b-12d3-a456-426614174000"},
	}
	for _, labels := range keep {
		if got := StableAlertmanagerFingerprint("pagerduty", native, labels); got != native {
			t.Errorf("labels %v: expected native key, got %s", labels, got)
		}
	}

	// Different sources stay distinct.
	if a == StableAlertmanagerFingerprint("zenduty", "k1", unroutable("<0.2048.0>")) {
		t.Error("different source must produce a different fingerprint")
	}
}
