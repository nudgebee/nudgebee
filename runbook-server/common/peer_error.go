package common

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

// PeerError is a failed call from this service to another Nudgebee service.
// Its Error() text is safe to show a user: an error's text ends up on pages,
// in stored run reasons and in chat messages, wrapped and flattened many
// times on the way, so it is cleaned here, where the call was made, and not
// guessed at later. The peer's raw answer goes to the log only.
//
// The error text is the message the peer answered with, unwrapped from its
// JSON envelope, or a short plain-text answer as it is: peers relay what a
// cloud provider, ticket system or AI provider said (a missing permission, a
// rejected field, an invalid key), and refuse users with a reason (not a
// tenant admin, account not accessible), and the user needs it to act. Three
// answers read as a fixed sentence instead: a 401/403 that names our service
// token or headers (our own misconfiguration), a peer that was not reached
// (the cause names its cluster address), and a body with no message to read.
type PeerError struct {
	// Service names the peer for the user, e.g. "AI service".
	Service string
	// Status is the peer's HTTP status; 0 when it was not reached.
	Status int
	// PeerMessage is the message the peer answered with, parsed from its
	// body, whatever the status, and not shortened. Callers that act on a
	// specific answer match on it, not on Error().
	PeerMessage string
	cause       error
}

// maxPeerMessageLen bounds a peer message kept in the error text. Cloud
// providers name the missing permission near the end of a long message.
const maxPeerMessageLen = 1000

// serviceAuthMarkers name the credentials our services send each other. A
// 401/403 whose message names one is our misconfiguration, not the user's.
var serviceAuthMarkers = []string{"x-action-token", "action token", "action_token", "x-tenant-id", "x-user-id", "service token"}

// ShowsPeerMessage reports whether Error() is the peer's own message rather
// than the fixed sentence.
func (e *PeerError) ShowsPeerMessage() bool {
	if e.Status == 0 || e.PeerMessage == "" {
		return false
	}
	if e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden {
		lower := strings.ToLower(e.PeerMessage)
		for _, m := range serviceAuthMarkers {
			if strings.Contains(lower, m) {
				return false
			}
		}
	}
	return true
}

func (e *PeerError) Error() string {
	if !e.ShowsPeerMessage() {
		return fmt.Sprintf("the %s could not complete the request", e.Service)
	}
	if len(e.PeerMessage) > maxPeerMessageLen {
		return strings.ToValidUTF8(e.PeerMessage[:maxPeerMessageLen], "") + "…"
	}
	return e.PeerMessage
}

// Unwrap returns the transport error of a peer that was not reached, so
// IsInternal still sees a net.Error.
func (e *PeerError) Unwrap() error { return e.cause }

// PeerResponseError is the error for a peer that answered with a non-2xx
// status. It logs the status and body.
func PeerResponseError(ctx context.Context, service string, status int, body []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	slog.ErrorContext(ctx, "peer service call failed", "service", service, "status", status, "body", truncatePeerBody(body))
	return &PeerError{Service: service, Status: status, PeerMessage: peerMessage(body)}
}

// PeerTransportError is the error for a peer that could not be reached. It
// logs the cause, which names the peer's address.
func PeerTransportError(ctx context.Context, service string, err error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	slog.ErrorContext(ctx, "peer service unreachable", "service", service, "error", err)
	return &PeerError{Service: service, cause: err}
}

// PeerMessageOf returns the message the peer answered with when err is a
// PeerError, "" otherwise.
func PeerMessageOf(err error) string {
	var pe *PeerError
	if errors.As(err, &pe) {
		return pe.PeerMessage
	}
	return ""
}

// peerMessage reads the message out of the error envelopes our services
// answer with ({message}, {error}, {detail}, {errors:[{message}]}), skipping a
// bare status text such as "Bad Request" when another field has the detail.
// A body that is not JSON is the message when it is one short line of plain
// text: an HTML error page or a Go transport error is not.
func peerMessage(body []byte) string {
	var env struct {
		Message any `json:"message"`
		Error   any `json:"error"`
		Detail  any `json:"detail"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &env) != nil {
		return plainTextMessage(body)
	}
	var candidates []string
	for _, v := range []any{env.Message, env.Error, env.Detail} {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			candidates = append(candidates, strings.TrimSpace(s))
		}
	}
	if len(env.Errors) > 0 && strings.TrimSpace(env.Errors[0].Message) != "" {
		candidates = append(candidates, strings.TrimSpace(env.Errors[0].Message))
	}
	for _, c := range candidates {
		if !isStatusText(c) {
			return c
		}
	}
	return ""
}

// isStatusText reports whether s is only an HTTP status text ("Bad Request").
func isStatusText(s string) bool {
	for code := 100; code < 600; code++ {
		if t := http.StatusText(code); t != "" && strings.EqualFold(s, t) {
			return true
		}
	}
	return false
}

func plainTextMessage(body []byte) string {
	s := strings.TrimSpace(string(body))
	if s == "" || len(s) > maxPeerMessageLen || strings.ContainsAny(s, "<\n{[") || isStatusText(s) {
		return ""
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "dial tcp") || strings.Contains(lower, ".svc.cluster.local") {
		return ""
	}
	return s
}

func truncatePeerBody(body []byte) string {
	const max = 4096
	if len(body) > max {
		return string(body[:max]) + "…"
	}
	return string(body)
}
