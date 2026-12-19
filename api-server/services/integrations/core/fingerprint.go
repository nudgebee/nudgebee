package core

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"regexp"
	"sort"
)

// canonicalFingerprintPrefix marks a fingerprint that nudgebee derived from an
// alert's stable identity (rather than one the source provided). Handy when
// eyeballing the events table to see which rows were canonicalized.
const canonicalFingerprintPrefix = "nbfp:"

// CanonicalFingerprint builds a deterministic fingerprint from an alert's stable
// identity parts (e.g. source, alert-type, namespace, subject). It exists for
// sources whose native fingerprint changes on every delivery — PagerDuty's
// raw-payload fallback, Splunk's search-job id, SolarWinds' per-instance trigger
// id — where each firing of the same recurring alert would otherwise land in its
// own occurrence chain and fabricate a fake correlated incident.
//
// Parts are joined with a NUL separator so ("ab","c") and ("a","bc") never
// collide. Callers MUST pass at least one distinguishing part (alert-type or
// subject); keying on empty parts alone would collapse unrelated alerts.
func CanonicalFingerprint(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			_, _ = io.WriteString(h, "\x00")
		}
		_, _ = io.WriteString(h, p)
	}
	return canonicalFingerprintPrefix + hex.EncodeToString(h.Sum(nil))
}

// erlangPidValue matches an Erlang process id, such as RabbitMQ's per-channel
// `channel` label. A reopened channel gets a new pid, which changes the label set
// and with it every label-derived dedup key (Alertmanager's group key and per-alert
// fingerprint), so each firing looked like a new alert and got a fresh AI
// investigation.
//
// This is the only value normalized. A ReplicaSet pod name is left alone: the
// fingerprint also keys the alert's conversation, so merging pods would offer fix
// steps aimed at one pod on another pod's alert. UUIDs and hashes are left alone
// too: they also name long-lived things such as an account, and merging those
// would hand one account's investigation to another.
var erlangPidValue = regexp.MustCompile(`^<\d+\.\d+\.\d+>$`)

// StableAlertmanagerFingerprint returns native (the source's label-derived dedup
// key) unless one of the alert's labels is an Erlang pid. In that case it returns a
// canonical fingerprint over the labels with the pid replaced by a placeholder, so
// repeat firings of the same alert share one fingerprint and the existing
// investigation reuse applies to them.
//
// Labels must be the alert's own labels, without annotations, the alert value or
// the source URL, which change on every delivery. Alerts with no pid keep the
// native key, so their occurrence chains are untouched.
func StableAlertmanagerFingerprint(source, native string, labels map[string]string) string {
	hasPid := false
	for _, v := range labels {
		if erlangPidValue.MatchString(v) {
			hasPid = true
			break
		}
	}
	if !hasPid {
		return native
	}

	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, 1+2*len(keys))
	parts = append(parts, source)
	for _, k := range keys {
		v := labels[k]
		if erlangPidValue.MatchString(v) {
			v = "<pid>"
		}
		parts = append(parts, k, v)
	}
	return CanonicalFingerprint(parts...)
}
