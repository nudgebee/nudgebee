package common

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
)

func TestPeerErrorTextIsSafeToShow(t *testing.T) {
	ctx := context.Background()
	const fixed = "the AI service could not complete the request"
	awsDenied := "User: arn:aws:sts::123456789012:assumed-role/" + strings.Repeat("r", 600) + " is not authorized to perform: ec2:DescribeInstances"
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"our service token is ours", 401, `{"message":"invalid X-ACTION-TOKEN"}`, fixed},
		{"empty 401 is ours", 401, ``, fixed},
		{"a user's refusal is kept", 403, `{"message":"you are not a tenant admin"}`, "you are not a tenant admin"},
		{"relayed provider error is kept", 500, `{"message":"AccessDenied: missing cloudwatch:GetMetricData"}`, "AccessDenied: missing cloudwatch:GetMetricData"},
		{"long provider error keeps its end", 500, `{"message":"` + awsDenied + `"}`, awsDenied},
		{"validation message is kept", 400, `{"message":"name must be lowercase"}`, "name must be lowercase"},
		{"error envelope", 409, `{"error":"agent already exists"}`, "agent already exists"},
		{"bare status text yields to the detail", 400, `{"message":"Bad Request","error":"window must be 1d or longer"}`, "window must be 1d or longer"},
		{"bare status text alone", 400, `{"message":"Bad Request"}`, fixed},
		{"graphql envelope", 404, `{"errors":[{"message":"run not found"}]}`, "run not found"},
		{"fastapi envelope", 422, `{"detail":"channel is required"}`, "channel is required"},
		{"non-string detail falls back", 422, `{"detail":[{"loc":["body"]}]}`, fixed},
		{"short plain text is kept", 400, "Invalid 'window' parameter: unknown unit\n", "Invalid 'window' parameter: unknown unit"},
		{"html page falls back", 502, `<html><body>Bad Gateway</body></html>`, fixed},
		{"plain transport error falls back", 502, `dial tcp 10.0.0.7:8000: connect: connection refused`, fixed},
		{"multi-line text falls back", 500, "panic: boom\ngoroutine 1", fixed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := PeerResponseError(ctx, "AI service", c.status, []byte(c.body))
			if err.Error() != c.want {
				t.Fatalf("Error() = %q, want %q", err.Error(), c.want)
			}
			// Wrapped and flattened the way callers do, the text stays clean.
			if s := fmt.Sprintf("start the agent: %v", err); strings.Contains(s, "X-ACTION-TOKEN") || strings.Contains(s, "{") || strings.Contains(s, "dial tcp") {
				t.Fatalf("wrapped text leaks the body: %q", s)
			}
		})
	}
}

func TestPeerMessageOfKeepsTheAnswerForCallersThatMatchOnIt(t *testing.T) {
	err := fmt.Errorf("ai_delete_agent: %w", PeerResponseError(context.Background(), "AI service", 500, []byte(`{"message":"agent not found: oom_fix"}`)))
	if !strings.Contains(PeerMessageOf(err), "agent not found") {
		t.Fatalf("PeerMessageOf = %q", PeerMessageOf(err))
	}
	// A hidden message is still there for a caller to act on.
	err = PeerResponseError(context.Background(), "AI service", 401, []byte(`{"message":"invalid X-ACTION-TOKEN"}`))
	if PeerMessageOf(err) != "invalid X-ACTION-TOKEN" {
		t.Fatalf("PeerMessageOf = %q", PeerMessageOf(err))
	}
	if PeerMessageOf(errors.New("other")) != "" {
		t.Fatal("not a peer error")
	}
}

func TestPeerTransportErrorHidesTheAddressAndStaysInternal(t *testing.T) {
	cause := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
	err := PeerTransportError(context.Background(), "AI service", fmt.Errorf(`Post "http://llm-server.ns.svc.cluster.local/v1": %w`, cause))
	if strings.Contains(err.Error(), "svc.cluster.local") {
		t.Fatalf("address leaked: %q", err.Error())
	}
	if !IsInternal(err) {
		t.Fatal("an unreachable peer is still an internal failure")
	}
}
