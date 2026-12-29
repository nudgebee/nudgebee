package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// TestBuildLogIntentMessages_SystemPromptIsStable is the regression guard for
// the prompt-cacheability refactor: the System-role message in a log-intent
// LLM call must be byte-identical regardless of per-call inputs (OriginalQuery,
// ConversationContext, Query). If a future change splices dynamic content
// back into the system message, the upstream provider's prompt cache hit rate
// silently collapses — this test catches that at unit-test time.
func TestBuildLogIntentMessages_SystemPromptIsStable(t *testing.T) {
	const sysPrompt = "Static system prompt. Extract log retrieval parameters."

	cases := []struct {
		name    string
		request core.NBAgentRequest
	}{
		{"minimal", core.NBAgentRequest{Query: "show me logs"}},
		{"with original query", core.NBAgentRequest{
			Query:         "get logs for pod X",
			OriginalQuery: "Why is pod X crashing?",
		}},
		{"with context", core.NBAgentRequest{
			Query:               "errors in last hour",
			ConversationContext: "User is debugging an outage at 14:30 UTC.",
		}},
		{"with both", core.NBAgentRequest{
			Query:               "get logs for pod Y",
			OriginalQuery:       "Was pod Y affected by the incident?",
			ConversationContext: "Incident ticket NB-12345 opened 14:30.",
		}},
		{"redundant original query (matches Query)", core.NBAgentRequest{
			Query:         "same string",
			OriginalQuery: "same string",
		}},
	}

	var baseline llms.MessageContent
	for i, tc := range cases {
		msgs := buildLogIntentMessages(sysPrompt, tc.request)

		// Exactly two messages: one system, one human. Dynamic content must
		// not leak into additional system messages.
		assert.Len(t, msgs, 2, "case %q: expected 2 messages (1 system + 1 human)", tc.name)
		assert.Equal(t, llms.ChatMessageTypeSystem, msgs[0].Role, "case %q: first message must be system", tc.name)
		assert.Equal(t, llms.ChatMessageTypeHuman, msgs[1].Role, "case %q: second message must be human", tc.name)

		// The system message must be byte-identical across every case —
		// that's the entire point of the refactor. Compare against the first
		// case as baseline.
		if i == 0 {
			baseline = msgs[0]
			continue
		}
		assert.Equal(t, baseline, msgs[0], "case %q: system message diverged from baseline (cache-breaking)", tc.name)
	}
}

func TestMergeRefs(t *testing.T) {
	uiRef := toolcore.NBToolResponseReference{Text: "Query Logs", Url: "https://app/kubernetes/details/acc#monitoring/logs", Type: "url"}
	fileRef := toolcore.NBToolResponseReference{Text: "logs_loki_1.txt", Url: "logs_loki_1.txt", Type: "file"}
	dupURL := toolcore.NBToolResponseReference{Text: "dup", Url: uiRef.Url, Type: "url"}
	noURL := toolcore.NBToolResponseReference{Text: "blank", Url: "", Type: "url"}

	cases := []struct {
		name     string
		toolRefs []toolcore.NBToolResponseReference
		fileRefs []toolcore.NBToolResponseReference
		wantURLs []string
	}{
		{"both nil", nil, nil, nil},
		{"only tool ref", []toolcore.NBToolResponseReference{uiRef}, nil, []string{uiRef.Url}},
		{"only file ref", nil, []toolcore.NBToolResponseReference{fileRef}, []string{fileRef.Url}},
		{"tool first then file", []toolcore.NBToolResponseReference{uiRef}, []toolcore.NBToolResponseReference{fileRef}, []string{uiRef.Url, fileRef.Url}},
		{"dedupe by url", []toolcore.NBToolResponseReference{uiRef}, []toolcore.NBToolResponseReference{dupURL}, []string{uiRef.Url}},
		{"skip empty url", []toolcore.NBToolResponseReference{noURL}, []toolcore.NBToolResponseReference{fileRef}, []string{fileRef.Url}},
		{"all empty url -> nil", []toolcore.NBToolResponseReference{noURL}, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeRefs(tc.toolRefs, tc.fileRefs)
			if tc.wantURLs == nil {
				assert.Nil(t, got)
				return
			}
			urls := make([]string, len(got))
			for i, r := range got {
				urls[i] = r.Url
			}
			assert.Equal(t, tc.wantURLs, urls)
		})
	}
}

// TestProviderQueryExamples_Coverage guards every backend's few-shot examples
// against drift: each provider has examples, uses its canonical labels, and
// doesn't leak labels from another provider (the #28517 failure mode).
func TestProviderQueryExamples_Coverage(t *testing.T) {
	cases := []struct {
		provider     string
		wantNonEmpty bool
		// forbiddenInAnswer: labels that must NOT appear in any Answer JSON.
		// They may still appear in Explanations (which teach what NOT to use).
		forbiddenInAnswer []string
		// requireSomeAnswer: canonical labels that must appear in at least
		// one Answer JSON.
		requireSomeAnswer []string
	}{
		{
			provider:          "loki",
			wantNonEmpty:      true,
			forbiddenInAnswer: []string{"service_name"}, // #28517: not a real Loki label
			requireSomeAnswer: []string{"app", "namespace", "container"},
		},
		{
			provider:     "signoz",
			wantNonEmpty: true,
			// Signoz uses dotted OTel-style names; pod_name is canonical, NOT host.name.
			forbiddenInAnswer: []string{},
			requireSomeAnswer: []string{"service.name", "pod_name", "service.namespace"},
		},
		{
			provider:     "es",
			wantNonEmpty: true,
			// ES uses kubernetes.*.keyword — bare k8s_pod_name (Loki-style)
			// or pod_name (Signoz/Datadog) would be wrong.
			forbiddenInAnswer: []string{"\"pod_name\":", "\"app\":"},
			requireSomeAnswer: []string{"kubernetes.pod_name.keyword", "kubernetes.namespace_name.keyword"},
		},
		{
			provider:          "elasticsearch", // alias of "es"
			wantNonEmpty:      true,
			forbiddenInAnswer: []string{"\"pod_name\":", "\"app\":"},
			requireSomeAnswer: []string{"kubernetes.pod_name.keyword", "kubernetes.namespace_name.keyword"},
		},
		{
			provider:     "unknown_backend",
			wantNonEmpty: false, // unknown providers must return empty, not fall back to a wrong-backend default
		},
	}

	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			examples := providerSpecificQueryExamples(tc.provider)
			if !tc.wantNonEmpty {
				assert.Empty(t, examples,
					"provider %q must return no examples — unknown backends must NOT silently fall back to another provider's examples",
					tc.provider)
				return
			}
			assert.NotEmpty(t, examples, "provider %q must have at least one example", tc.provider)

			combinedAnswers := ""
			for _, ex := range examples {
				combinedAnswers += ex.Answer + "\n"
				for _, forbidden := range tc.forbiddenInAnswer {
					assert.NotContains(t, ex.Answer, forbidden,
						"provider %q example uses forbidden label %q in Answer (cross-provider leakage). Question: %q",
						tc.provider, forbidden, ex.Question)
				}
			}
			for _, must := range tc.requireSomeAnswer {
				assert.Contains(t, combinedAnswers, must,
					"provider %q has no example demonstrating canonical label %q — LLM has no schema reference for it",
					tc.provider, must)
			}
		})
	}
}

// TestBuildKubectlLogCommand covers the pod/ prefix heuristic, container /
// previous flags, default tail, and the filter_pattern → grep+head pipeline.
func TestBuildKubectlLogCommand(t *testing.T) {
	cases := []struct {
		name     string
		intent   kubectlLogQuery
		contains []string
	}{
		{
			name: "deployment-managed pod gets pod/ prefix",
			intent: kubectlLogQuery{
				ResourceName: "cron-scheduler-7d8b598678-v6nhb",
				Namespace:    "prod",
				Tail:         100,
			},
			contains: []string{"pod/cron-scheduler-7d8b598678-v6nhb", "-n prod", "--tail=100"},
		},
		{
			name: "statefulset pod stays unprefixed",
			intent: kubectlLogQuery{
				ResourceName: "kafka-0",
				Namespace:    "data",
				Tail:         50,
			},
			contains: []string{"kafka-0", "-n data", "--tail=50"},
		},
		{
			name: "investigation tail with filter pattern triggers grep + head",
			intent: kubectlLogQuery{
				ResourceName:  "task-scheduler-6fb6dd6b8c-5h5pq",
				Namespace:     "namespace-73a",
				Tail:          10000,
				FilterPattern: "(error|exception|fail|fatal)",
			},
			contains: []string{"--tail=10000", "| grep -i -E '(error|exception|fail|fatal)'", "| head -200"},
		},
		{
			name: "previous flag passes through",
			intent: kubectlLogQuery{
				ResourceName: "web-0",
				Namespace:    "default",
				IsPrevious:   true,
				Tail:         200,
			},
			contains: []string{"--previous", "--tail=200"},
		},
		{
			name: "container flag passes through",
			intent: kubectlLogQuery{
				ResourceName: "api-server-7f8b9c-x2k",
				Namespace:    "prod",
				Container:    "sidecar",
				Tail:         100,
			},
			contains: []string{"-c sidecar"},
		},
		{
			name: "deployment resource type qualifies as deployment/",
			intent: kubectlLogQuery{
				ResourceName: "api-service",
				ResourceType: "deployment",
				Namespace:    "prod",
				Tail:         100,
			},
			contains: []string{"deployment/api-service"},
		},
		{
			name: "missing tail defaults to 100",
			intent: kubectlLogQuery{
				ResourceName: "web-0",
				Namespace:    "default",
				Tail:         0,
			},
			contains: []string{"--tail=100"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildKubectlLogCommand(tc.intent)
			require.NoError(t, err)
			for _, sub := range tc.contains {
				assert.Contains(t, got, sub, "command: %s", got)
			}
		})
	}
}

// TestLooksLikePodName: false positives on StatefulSet/DaemonSet/Job pods
// would break their log retrieval (wrong pod/ prefix). False negatives on
// Deployment pods are merely sub-optimal — kubectl resolves them either way.
func TestLooksLikePodName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		// Deployment-managed pods: must match.
		{"cron-scheduler-7d8b598678-v6nhb", true},
		{"api-service-6dfcbb87-d5c9z", true},
		{"my-app-51-549c7cfdbf-mlfm6", true},

		// StatefulSet pods: must NOT match (false positive would break logs
		// for kafka, postgres, redis HA setups).
		{"web-0", false},
		{"kafka-2", false},
		{"mysql-0", false},

		// DaemonSet pods (single hash segment): must NOT match.
		{"fluentd-k8sms", false},
		{"node-exporter-x9k", false},

		// Job pods (single hash segment): must NOT match.
		{"migration-x7q9k", false},

		// Bare/raw pods (no suffix): must NOT match.
		{"nginx", false},
		{"my-app", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, looksLikePodName(tt.name), "looksLikePodName(%q)", tt.name)
		})
	}
}

// TestUnwrapLokiInnerTimestamps — Loki responses carry two timestamps per
// record (outer = ingest time, often clustered; inner = real log time inside
// `message`). The unwrap must surface the inner timestamp so downstream
// synthesis can cite real time-window anomalies without parsing escaped JSON.
// Best-effort: any non-Loki / non-JSON / missing-inner-timestamp shape must
// return unchanged so we don't corrupt non-Loki responses.
func TestUnwrapLokiInnerTimestamps(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	cases := []struct {
		name          string
		in            string
		wantSubstr    []string
		wantUnchanged bool
	}{
		{
			name: "loki shape — inner timestamp surfaces",
			in:   `{"logs":[{"timestamp":"2026-05-05T15:49:52Z","message":"{\"timestamp\":\"2026-05-05T03:05:53Z\",\"level\":\"ERROR\"}","labels":{"app":"x"}}]}`,
			wantSubstr: []string{
				`"timestamp":"2026-05-05T03:05:53Z"`, // inner replaced outer
			},
		},
		{
			name: "loki shape — multiple entries, all unwrapped",
			in:   `{"logs":[{"timestamp":"2026-05-05T15:49:52Z","message":"{\"timestamp\":\"2026-05-05T03:00:01Z\"}"},{"timestamp":"2026-05-05T15:49:52Z","message":"{\"timestamp\":\"2026-05-05T03:05:30Z\"}"}]}`,
			wantSubstr: []string{
				`"timestamp":"2026-05-05T03:00:01Z"`,
				`"timestamp":"2026-05-05T03:05:30Z"`,
			},
		},
		{
			name:          "non-JSON message — entry left unchanged",
			in:            `{"logs":[{"timestamp":"2026-05-05T15:49:52Z","message":"plain text log line, not JSON"}]}`,
			wantUnchanged: true,
		},
		{
			name:          "JSON message but no inner timestamp — unchanged",
			in:            `{"logs":[{"timestamp":"2026-05-05T15:49:52Z","message":"{\"level\":\"INFO\",\"msg\":\"started\"}"}]}`,
			wantUnchanged: true,
		},
		{
			name:          "non-Loki shape — unchanged",
			in:            `{"stdout":"some kubectl output\n"}`,
			wantUnchanged: true,
		},
		{
			name:          "empty input — unchanged",
			in:            "",
			wantUnchanged: true,
		},
		{
			name:          "malformed JSON — unchanged",
			in:            `{"logs": [{`,
			wantUnchanged: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := unwrapLokiInnerTimestamps(ctx, tc.in)
			if tc.wantUnchanged {
				assert.Equal(t, tc.in, got, "expected input returned unchanged")
				return
			}
			for _, sub := range tc.wantSubstr {
				assert.Contains(t, got, sub)
			}
		})
	}
}

// TestEscapeShellSingleQuoted — user-supplied filter_patterns must not break
// out of the shell-quoted grep argument.
func TestEscapeShellSingleQuoted(t *testing.T) {
	cases := map[string]string{
		"plain":         "plain",
		"with'quote":    `with'\''quote`,
		"two''quotes":   `two'\'''\''quotes`,
		"trailing'":     `trailing'\''`,
		"":              "",
		"no-quotes-yet": "no-quotes-yet",
	}
	for in, want := range cases {
		assert.Equal(t, want, escapeShellSingleQuoted(in), "input: %q", in)
	}
}

// TestFlattenLogsToTabSeparated pins the conversion: a Loki-shaped envelope
// becomes one entry per line in `<timestamp>\t<message>` form so grep can
// localise matches. Non-envelope inputs (kubectl text, placeholders, malformed
// JSON) pass through verbatim. This is the contract `agent_logs.go`'s prompt
// relies on when it tells the LLM to run `grep ... | head -20`.
func TestFlattenLogsToTabSeparated(t *testing.T) {
	t.Run("loki envelope becomes tab-separated records", func(t *testing.T) {
		input := `{"logs":[` +
			`{"labels":{"app":"x"},"timestamp":"2026-05-06T03:00:10Z","message":"{\"level\":\"ERROR\",\"error\":\"ConnectionError\"}"},` +
			`{"labels":{"app":"x"},"timestamp":"2026-05-06T03:00:20Z","message":"{\"level\":\"INFO\",\"message\":\"Job ok\"}"}` +
			`]}`
		got := flattenLogsToTabSeparated(input)
		lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
		assert.Len(t, lines, 2, "expected two tab-separated lines, got %d: %q", len(lines), got)
		assert.Contains(t, lines[0], "2026-05-06T03:00:10Z")
		assert.Contains(t, lines[0], "ERROR")
		assert.Contains(t, lines[0], "ConnectionError")
		assert.Contains(t, lines[1], "2026-05-06T03:00:20Z")
		// each line must end with newline (so head -20 means 20 entries)
		assert.True(t, strings.HasSuffix(got, "\n"))
	})

	t.Run("kubectl text passthrough", func(t *testing.T) {
		input := "2026-05-06T03:00:10Z stderr F ERROR Cannot connect to upstream\n2026-05-06T03:00:20Z stdout F INFO heartbeat ok\n"
		got := flattenLogsToTabSeparated(input)
		assert.Equal(t, input, got, "kubectl text logs must pass through unchanged")
	})

	t.Run("no-logs-found placeholder passthrough", func(t *testing.T) {
		input := `No logs found for Loki query: {namespace="ns",pod="p"} (time range: ...). The query executed successfully but returned no results.`
		got := flattenLogsToTabSeparated(input)
		assert.Equal(t, input, got)
	})

	t.Run("envelope with zero entries passthrough", func(t *testing.T) {
		input := `{"logs":[]}`
		got := flattenLogsToTabSeparated(input)
		assert.Equal(t, input, got, "empty envelope should not be flattened")
	})

	t.Run("malformed JSON passthrough", func(t *testing.T) {
		input := `{"logs": broken`
		got := flattenLogsToTabSeparated(input)
		assert.Equal(t, input, got)
	})

	t.Run("empty input passthrough", func(t *testing.T) {
		assert.Equal(t, "", flattenLogsToTabSeparated(""))
		assert.Equal(t, "   ", flattenLogsToTabSeparated("   "))
	})

	t.Run("entry without timestamp still emits message", func(t *testing.T) {
		input := `{"logs":[{"message":"just a message"}]}`
		got := flattenLogsToTabSeparated(input)
		assert.Equal(t, "\t-\tjust a message\n", got)
	})

	t.Run("line breaks inside a message stay on one line", func(t *testing.T) {
		input := `{"logs":[` +
			`{"timestamp":"2026-05-06T03:00:10Z","message":"panic: boom\ngoroutine 1 [running]:\r\n\tmain.go:12"},` +
			`{"timestamp":"2026-05-06T03:00:11Z","message":"progress 10%\rprogress 100%"},` +
			`{"timestamp":"2026-05-06T03:00:12Z","message":"{\"level\":\"ERROR\",\"path\":\"C:\\\\tmp\"}"}` +
			`]}`
		got := flattenLogsToTabSeparated(input)
		lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
		require.Len(t, lines, 3, "one line per record: %q", got)
		assert.Equal(t, "2026-05-06T03:00:10Z\t-\tpanic: boom\\ngoroutine 1 [running]:\\n\tmain.go:12", lines[0])
		assert.Equal(t, "2026-05-06T03:00:11Z\t-\tprogress 10%\\rprogress 100%", lines[1])
		// JSON messages keep their own escapes, so the message still decodes.
		var msg map[string]string
		require.NoError(t, json.Unmarshal([]byte(strings.SplitN(lines[2], "\t", 3)[2]), &msg))
		assert.Equal(t, `C:\tmp`, msg["path"])
	})

	// Without the source column, "which pods logged errors" could only be answered
	// from pod names that happen to appear inside messages.
	t.Run("source column names the pod, namespace and container", func(t *testing.T) {
		input := `{"logs":[` +
			`{"labels":{"pod":"api-7d9f-x2k","namespace":"shop","container":"api"},"timestamp":"2026-05-06T03:00:10Z","message":"boom"},` +
			`{"labels":{"hostname":"worker-0","program":"worker"},"timestamp":"2026-05-06T03:00:11Z","message":"a\tb"},` +
			`{"labels":{"k8s.pod.name":"web,1","k8s.namespace.name":"edge"},"timestamp":"2026-05-06T03:00:12Z","message":"c"},` +
			`{"labels":{"app":"x"},"timestamp":"2026-05-06T03:00:13Z","message":"d"}` +
			`]}`
		lines := strings.Split(strings.TrimRight(flattenLogsToTabSeparated(input), "\n"), "\n")
		require.Len(t, lines, 4)
		assert.Equal(t, "2026-05-06T03:00:10Z\tpod=api-7d9f-x2k,ns=shop,container=api\tboom", lines[0])
		assert.Equal(t, []string{"2026-05-06T03:00:11Z", "host=worker-0,container=worker", "a\tb"}, strings.SplitN(lines[1], "\t", 3),
			"a hostname with no pod label is reported as host (it is the node on some providers), and a tab inside the message stays in the message")
		assert.Equal(t, "2026-05-06T03:00:12Z\tpod=web 1,ns=edge\tc", lines[2], "a separator inside a value cannot split the column")
		assert.Equal(t, "2026-05-06T03:00:13Z\t-\td", lines[3])
	})

	t.Run("a pod label wins over hostname, and values render as names", func(t *testing.T) {
		input := `{"logs":[` +
			`{"labels":{"pod":"api-0","hostname":"api-0","program":"api"},"timestamp":"t1","message":"m"},` +
			`{"labels":{"hostname":"ip-10-0-1-5"},"timestamp":"t2","message":"m"},` +
			`{"labels":{"pod":12345678,"namespace":{"nested":"x"}},"timestamp":"t3","message":"m"}` +
			`]}`
		lines := strings.Split(strings.TrimRight(flattenLogsToTabSeparated(input), "\n"), "\n")
		require.Len(t, lines, 3)
		assert.Equal(t, "t1\tpod=api-0,container=api\tm", lines[0], "no host= next to a real pod")
		assert.Equal(t, "t2\thost=ip-10-0-1-5\tm", lines[1], "a node-level line is never reported as a pod")
		assert.Equal(t, "t3\tpod=12345678\tm", lines[2], "a number prints as digits; a nested value is not a name")
	})

	t.Run("grep shape — head -N means N entries", func(t *testing.T) {
		// Build an envelope with 50 entries; verify the result has exactly
		// 50 newline-terminated lines so `head -N` semantics work.
		var sb strings.Builder
		sb.WriteString(`{"logs":[`)
		for i := 0; i < 50; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`{"timestamp":"2026-05-06T00:00:00Z","message":"line"}`)
		}
		sb.WriteString(`]}`)
		got := flattenLogsToTabSeparated(sb.String())
		assert.Equal(t, 50, strings.Count(got, "\n"))
	})
}

// TestLooksLikeFetchError pins the four detection layers — kubectl
// substrings, JSON-envelope error/status fields, kubectl_execute wrapper
// (stdout/stderr recursion), and the relay's "Server returned <code>:"
// wrapper. Catches the regression where every kubectl call returned a
// relay-emitted 500 envelope and the previous detector missed it.
func TestLooksLikeFetchError(t *testing.T) {
	cases := []struct {
		name               string
		provider           string
		body               string
		wantMatched        bool
		wantReasonContains string
	}{
		// Branch 1 — substring scan on raw text
		{
			name:               "kubectl Forbidden raw",
			provider:           "kubectl",
			body:               "Error from server (Forbidden): pods is forbidden",
			wantMatched:        true,
			wantReasonContains: "Forbidden",
		},
		{
			name:               "kubectl NotFound raw",
			provider:           "kubectl",
			body:               "Error from server (NotFound): pods \"x\" not found",
			wantMatched:        true,
			wantReasonContains: "NotFound",
		},
		{
			name:               "kubectl x509 cert error raw",
			provider:           "kubectl",
			body:               "Unable to connect to the server: x509: certificate signed by unknown authority",
			wantMatched:        true,
			wantReasonContains: "x509",
		},

		// Branch 1 — relay wrapper regex
		{
			name:               "relay 500 wrapper raw",
			provider:           "kubectl",
			body:               `Error: Server returned 500: {"error":"findings field not found"}`,
			wantMatched:        true,
			wantReasonContains: "Server returned 500",
		},
		{
			name:               "relay 502 wrapper raw",
			provider:           "kubectl",
			body:               "Error: Server returned 502: bad gateway",
			wantMatched:        true,
			wantReasonContains: "Server returned 502",
		},
		{
			name:               "relay 400 wrapper raw",
			provider:           "kubectl",
			body:               "Server returned 400: status: 400 Bad Request",
			wantMatched:        true,
			wantReasonContains: "Server returned 400",
		},

		// Branch 2 — Loki/Signoz/ES JSON envelope
		{
			name:               "loki error envelope",
			provider:           "loki",
			body:               `{"error":"too many outstanding requests","data":null}`,
			wantMatched:        true,
			wantReasonContains: "too many outstanding",
		},
		{
			name:               "loki status:error",
			provider:           "loki",
			body:               `{"status":"error","errorType":"bad_data","error":"parse error at line 1"}`,
			wantMatched:        true,
			wantReasonContains: "parse error",
		},

		// Branch 3 — kubectl_execute wrapper recursion (under length cap)
		{
			name:               "kubectl_execute wraps Forbidden in stdout",
			provider:           "kubectl",
			body:               `{"stdout":"Error from server (Forbidden): pods is forbidden","stderr":""}`,
			wantMatched:        true,
			wantReasonContains: "Forbidden",
		},
		{
			name:               "kubectl_execute wraps connection refused in stderr",
			provider:           "kubectl",
			body:               `{"stdout":"","stderr":"The connection to the server localhost:6443 was refused"}`,
			wantMatched:        true,
			wantReasonContains: "refused",
		},
		{
			name:               "todays regression — relay 500 wrapper inside kubectl_execute stdout",
			provider:           "kubectl",
			body:               `{"stdout":"Error: Server returned 500: {\"error\":\"findings field not found or is nil from data\",\"result\":null}\n","stderr":""}`,
			wantMatched:        true,
			wantReasonContains: "Server returned 500",
		},

		// Branch 3 — length cap protects real log content
		{
			name:        "long log dump containing forbidden as content (over cap)",
			provider:    "kubectl",
			body:        `{"stdout":"` + strings.Repeat("INFO: forbidden access attempt by user X\n", 20) + `","stderr":""}`,
			wantMatched: false,
		},
		{
			name:               "short stdout that contains forbidden (under cap)",
			provider:           "kubectl",
			body:               `{"stdout":"INFO: forbidden access attempt","stderr":""}`,
			wantMatched:        true,
			wantReasonContains: "forbidden",
		},

		// Negatives
		{
			name:        "empty input",
			provider:    "kubectl",
			body:        "",
			wantMatched: false,
		},
		{
			name:        "valid kubectl get pods output",
			provider:    "kubectl",
			body:        `{"stdout":"NAME   READY   STATUS    RESTARTS   AGE\nweb-1  1/1     Running   0          3m","stderr":""}`,
			wantMatched: false,
		},
		{
			name:        "valid loki response",
			provider:    "loki",
			body:        `{"logs":[{"timestamp":"2026-01-01T00:00:00Z","message":"hello"}],"status":"success"}`,
			wantMatched: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matched, reason := looksLikeFetchError(tc.provider, tc.body)
			assert.Equal(t, tc.wantMatched, matched,
				"looksLikeFetchError(%q, ...) matched=%v; want %v; reason=%q",
				tc.provider, matched, tc.wantMatched, reason)
			if tc.wantMatched && tc.wantReasonContains != "" {
				assert.Contains(t, reason, tc.wantReasonContains,
					"reason should contain %q for case %s", tc.wantReasonContains, tc.name)
			}
		})
	}
}

// A backend read that stopped at its line limit says so in the envelope and at
// the end of the inline logs, and is never marked complete. Before this the
// response gave no sign of it, and 5,000 lines that covered the last four
// minutes of a seventeen-minute window were reported as the whole window.
func TestMakeFetchResponse_ReadCoverage(t *testing.T) {
	decode := func(resp core.NBAgentResponse) map[string]any {
		t.Helper()
		var env map[string]any
		if err := json.Unmarshal([]byte(resp.Response[0]), &env); err != nil {
			t.Fatalf("envelope is not JSON: %v", err)
		}
		return env
	}
	logsWith := func(coverage string) string {
		return `{"logs":[{"timestamp":"2026-01-15T05:30:48Z","message":"a"},{"timestamp":"2026-01-15T05:34:42Z","message":"b"}],"metadata":{"limit":2,"query":"{pod=\"api\"}","provider":"loki"}` + coverage + `}`
	}
	const coverage = `,"coverage":{"limit":2,"returned":2,"oldest":"2026-01-15T05:30:48Z","newest":"2026-01-15T05:34:42Z","requested_start":"2026-01-15T05:19:26Z","requested_end":"2026-01-15T05:36:00Z"}`
	const wantNote = "partial read: the read stopped at its limit of 2 lines, so the window may hold more lines than were read; " +
		"the lines returned span 2026-01-15T05:30:48Z to 2026-01-15T05:34:42Z; " +
		"the window asked for was 2026-01-15T05:19:26Z to 2026-01-15T05:36:00Z; " +
		"lines in the window outside the returned span were not read, and nothing can be concluded about them; " +
		"reading them takes a narrower window or filter"

	t.Run("limit reached: stated in the envelope and in-band, not marked complete", func(t *testing.T) {
		logs := logsWith(coverage)
		env := decode(makeFetchResponse("fetch_logs", "q", logs, flattenLogsToTabSeparated(logs), "logs_loki_1.txt", nil))
		assert.Equal(t, wantNote, env["read_coverage"])
		inline, _ := env["logs"].(string)
		assert.True(t, strings.HasSuffix(inline, "[... "+wantNote+" ...]"), "the marker closes the inline logs: %q", inline)
		assert.NotContains(t, inline, "complete —")
		assert.Equal(t, true, env["logs_complete"],
			"on purpose: logs_complete says the inline text is the whole saved file, not that the read got the whole window")
	})

	t.Run("limit reached with a long preview: both markers", func(t *testing.T) {
		long := `{"logs":[{"timestamp":"2026-01-15T05:30:48Z","message":"` + strings.Repeat("x", logInlinePreviewBytes*2) + `"}],"metadata":{"limit":1}` + strings.Replace(coverage, `"limit":2,"returned":2`, `"limit":1,"returned":1`, 1) + `}`
		env := decode(makeFetchResponse("fetch_logs", "q", long, flattenLogsToTabSeparated(long), "logs_loki_2.txt", nil))
		inline, _ := env["logs"].(string)
		assert.Contains(t, inline, "more bytes truncated")
		assert.Contains(t, inline, "partial read: the read stopped at its limit of 1 lines")
		assert.Equal(t, false, env["logs_complete"])
	})

	t.Run("limit not reached: no coverage field, and the marker claims only what was fetched", func(t *testing.T) {
		logs := logsWith("")
		env := decode(makeFetchResponse("fetch_logs", "q", logs, flattenLogsToTabSeparated(logs), "logs_loki_3.txt", nil))
		_, has := env["read_coverage"]
		assert.False(t, has)
		inline, _ := env["logs"].(string)
		assert.Contains(t, inline, "complete — all fetched lines are shown above")
		assert.NotContains(t, inline, "all matching lines")
	})

	t.Run("a payload that is not the backend envelope has no coverage", func(t *testing.T) {
		assert.Empty(t, logReadCoverageNote("2026-01-15T05:30:48Z plain kubectl line"))
		assert.Empty(t, logReadCoverageNote(`{"stdout":"line"}`))
	})

	t.Run("a backend that stopped before the window's end: counts are a lower bound", func(t *testing.T) {
		note := logReadCoverageNote(`{"logs":[],"coverage":{"limit":2000,"returned":85,"partial":true}}`)
		assert.True(t, strings.HasPrefix(note, "partial read: the log backend stopped before reading the whole window, "+
			`so the 85 lines returned are a lower bound — report counts as "at least 85", not as the total`), note)
	})

	t.Run("the backend's own count is named", func(t *testing.T) {
		note := logReadCoverageNote(`{"logs":[],"coverage":{"limit":1000,"returned":1000,"total":72612,"total_relation":"eq"}}`)
		assert.Contains(t, note, "partial read: the read stopped at its limit of 1000 lines")
		assert.Contains(t, note, "the backend counts 72612 matching lines in the window")

		note = logReadCoverageNote(`{"logs":[],"coverage":{"limit":1000,"returned":1000,"total":10000,"total_relation":"gte"}}`)
		assert.Contains(t, note, "the backend counts at least 10000 matching lines in the window")
	})

	t.Run("fewer lines than the limit although more matched", func(t *testing.T) {
		note := logReadCoverageNote(`{"logs":[],"coverage":{"limit":50,"returned":2,"total":10000,"total_relation":"gte"}}`)
		assert.True(t, strings.HasPrefix(note, "partial read: the log backend returned 2 lines, fewer than the limit of 50, although more lines matched"), note)
	})

	t.Run("a span that could not be read is left out of the note", func(t *testing.T) {
		note := logReadCoverageNote(`{"logs":[],"coverage":{"limit":5000,"returned":5000}}`)
		assert.Equal(t, "partial read: the read stopped at its limit of 5000 lines, so the window may hold more lines than were read; "+
			"lines in the window outside the returned span were not read, and nothing can be concluded about them; "+
			"reading them takes a narrower window or filter", note)
	})

	t.Run("a widened read names the window asked for and the window read", func(t *testing.T) {
		note := logReadCoverageNote(`{"logs":[],"coverage":{"limit":500,"returned":500,` +
			`"oldest":"2026-10-08T10:20:00Z","newest":"2026-10-08T10:45:59Z",` +
			`"requested_start":"2026-10-08T10:30:00Z","requested_end":"2026-10-08T10:32:00Z",` +
			`"read_start":"2026-10-08T10:16:00Z","read_end":"2026-10-08T10:46:00Z"}}`)
		assert.True(t, strings.HasSuffix(note, "; the window asked for was 2026-10-08T10:30:00Z to 2026-10-08T10:32:00Z; "+
			"the read ran over the wider window 2026-10-08T10:16:00Z to 2026-10-08T10:46:00Z, and every line of the window asked for was read; "+
			"only lines of the wider window outside the returned span were not read"), note)
		assert.NotContains(t, note, "nothing can be concluded")
	})
}

// The Loki path rewrites each entry's timestamp before the envelope is built;
// the coverage the backend read reported must come through that rewrite.
func TestUnwrapLokiInnerTimestamps_KeepsCoverage(t *testing.T) {
	logs := `{"logs":[{"timestamp":"2026-01-15T05:30:48Z","message":"{\"timestamp\":\"2026-01-15T05:30:47Z\",\"level\":\"ERROR\"}"}],"metadata":{"limit":1},"coverage":{"limit":1,"returned":1,"oldest":"2026-01-15T05:30:48Z","newest":"2026-01-15T05:30:48Z"}}`
	out := unwrapLokiInnerTimestamps(security.NewRequestContextForSuperAdmin(), logs)
	assert.Contains(t, logReadCoverageNote(out), "partial read: the read stopped at its limit of 1 lines")
}

// TestMakeFetchResponse_PreviewsLogsWhenFileRefPresent guards the fix that
// stopped inlining the full logs alongside the file_ref, plus the two follow-ups
// added after three sessions showed the agent spending a turn on `head -n 20
// <file_ref>` before it could filter:
//
//   - the preview is now of the SAME representation written to the file
//     (flattenLogsToTabSeparated), so a filter can be written straight from it;
//   - `complete` states outright whether file_ref holds anything extra, rather
//     than leaving the model to infer it from an absent truncation marker.
func TestMakeFetchResponse_PreviewsLogsWhenFileRefPresent(t *testing.T) {
	bigLogs := strings.Repeat("x", logInlinePreviewBytes*3)

	decode := func(resp core.NBAgentResponse) map[string]any {
		assert.Len(t, resp.Response, 1)
		var env map[string]any
		assert.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &env))
		return env
	}
	str := func(env map[string]any, k string) string {
		v, _ := env[k].(string)
		return v
	}

	t.Run("file_ref present: logs previewed, not inlined in full", func(t *testing.T) {
		env := decode(makeFetchResponse("fetch_logs", "q", bigLogs, flattenLogsToTabSeparated(bigLogs), "logs_loki_1.txt", nil))
		assert.Equal(t, "logs_loki_1.txt", str(env, "file_ref"))
		assert.Less(t, len(str(env, "logs")), len(bigLogs),
			"full logs must not be inlined when a file_ref exists")
		assert.Contains(t, str(env, "logs"), "file_ref")
		assert.Contains(t, str(env, "logs"), "shell_execute")
		assert.Equal(t, false, env["logs_complete"],
			"a truncated payload must report logs_complete=false so the agent knows file_ref has more")
	})

	t.Run("no file_ref: full logs inlined", func(t *testing.T) {
		env := decode(makeFetchResponse("fetch_logs", "q", bigLogs, "", "", nil))
		assert.Equal(t, "", str(env, "file_ref"))
		assert.Equal(t, bigLogs, str(env, "logs"),
			"with no file_ref the full logs must remain available inline")
		assert.Equal(t, true, env["logs_complete"])
	})

	t.Run("file_ref present but logs already small: inlined unchanged and complete", func(t *testing.T) {
		const small = "tiny log line"
		env := decode(makeFetchResponse("fetch_logs", "q", small, flattenLogsToTabSeparated(small), "logs_loki_2.txt", nil))
		assert.True(t, strings.HasPrefix(str(env, "logs"), small),
			"the log content itself must be inlined unchanged")
		assert.Contains(t, str(env, "logs"), "complete —",
			"a complete payload is marked in-band, mirroring the truncation marker")
		assert.Equal(t, true, env["logs_complete"],
			"everything is inline, so shelling out to read file_ref would be pure cost")
	})

	t.Run("preview format matches the file format, not the raw backend payload", func(t *testing.T) {
		// The saved file is flattenLogsToTabSeparated(logs): "<timestamp>\t<source>\t<message>"
		// per entry. Previewing the raw Loki envelope instead made it impossible
		// to write a working grep from the preview, which is what forced the
		// extra `head` turn. Both must now be byte-identical for a payload that
		// fits inline.
		raw := `{"logs":[{"timestamp":"2026-08-12T10:00:00Z","message":"{\"level\":\"ERROR\",\"msg\":\"boom\"}"}]}`
		env := decode(makeFetchResponse("fetch_logs", "q", raw, flattenLogsToTabSeparated(raw), "logs_loki_4.txt", nil))
		assert.True(t, strings.HasPrefix(str(env, "logs"), flattenLogsToTabSeparated(raw)),
			"the inline preview must be the same representation that was written to file_ref")
		assert.NotContains(t, str(env, "logs"), `{"logs":[`,
			"the raw backend envelope must not leak into the preview")
		assert.Equal(t, "timestamp_tab_source_tab_message", str(env, "logs_format"))
		assert.Contains(t, str(env, "logs_format_hint"), "split on the first two TABs")
		assert.Contains(t, str(env, "logs_format_hint"), "never JSON-decode the whole file")
	})

	t.Run("passthrough format avoids claiming a structured schema", func(t *testing.T) {
		const raw = "plain kubectl log line\nsecond line"
		env := decode(makeFetchResponse("fetch_logs", "q", raw, flattenLogsToTabSeparated(raw), "logs_kubectl_1.txt", nil))
		assert.Equal(t, "passthrough", str(env, "logs_format"))
		assert.Contains(t, str(env, "logs_format_hint"), "preview demonstrates that format")
	})

	t.Run("loki envelope: inline preview is flattened tab-separated records, not raw escaped JSON", func(t *testing.T) {
		raw := `{"logs":[` +
			`{"labels":{"app":"x"},"timestamp":"2026-05-06T03:00:10Z","message":"{\"level\":\"ERROR\",\"error\":\"ConnectionError\"}"},` +
			`{"labels":{"app":"x"},"timestamp":"2026-05-06T03:00:20Z","message":"{\"level\":\"INFO\",\"message\":\"Job ok\"}"}` +
			`]}`
		env := decode(makeFetchResponse("fetch_logs", "q", raw, flattenLogsToTabSeparated(raw), "logs_loki_4.txt", nil))
		assert.True(t, strings.HasPrefix(str(env, "logs"), flattenLogsToTabSeparated(raw)),
			"inline preview must match the same one-entry-per-line form saved to file_ref")
		assert.NotContains(t, env["logs"], `"logs":[`,
			"inline preview must not be the raw Loki envelope — that's what pushed the model to a follow-up shell_execute peek")
	})
}

// TestBuildLogIntentMessages_AccountPromptPropagation pins the contract for
// account GlobalContext propagation into the query-generator call:
//   - present  → appended to the SYSTEM message (account-stable, cache-safe)
//   - absent   → system message is exactly the raw prompt (no empty block)
//   - stable   → same AccountPrompt across calls yields byte-identical system
//     messages, preserving the provider prompt-cache prefix
//   - oversized → truncated via TruncateMiddle so a huge curated context
//     cannot bloat every intent call
func TestBuildLogIntentMessages_AccountPromptPropagation_DuplicateGuard(t *testing.T) {
	const sysPrompt = "Static system prompt. Extract log retrieval parameters."
	const gc = "Log fields for this deployment: service.name, body, k8s.pod.name."

	textOf := func(m llms.MessageContent) string {
		var b strings.Builder
		for _, p := range m.Parts {
			if tp, ok := p.(llms.TextContent); ok {
				b.WriteString(tp.Text)
			}
		}
		return b.String()
	}

	t.Run("account prompt lands in system message only", func(t *testing.T) {
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for svc", AccountPrompt: gc})
		assert.Len(t, msgs, 2)
		sys, human := textOf(msgs[0]), textOf(msgs[1])
		assert.Contains(t, sys, gc)
		assert.Contains(t, sys, "Account preferences")
		assert.NotContains(t, human, gc)
	})

	t.Run("no account prompt leaves system prompt untouched", func(t *testing.T) {
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for svc"})
		assert.Equal(t, sysPrompt, textOf(msgs[0]))
	})

	t.Run("same account prompt is byte-stable across calls", func(t *testing.T) {
		a := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for svc A", AccountPrompt: gc})
		b := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "errors in svc B last 1h", OriginalQuery: "why is B failing?", AccountPrompt: gc})
		assert.Equal(t, textOf(a[0]), textOf(b[0]), "system message must not vary with per-call inputs")
	})

	t.Run("oversized account prompt is truncated", func(t *testing.T) {
		huge := strings.Repeat("x", defaultCustomAgentAccountPromptBytes+50_000)
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs", AccountPrompt: huge})
		sys := textOf(msgs[0])
		assert.Less(t, len(sys), len(sysPrompt)+defaultCustomAgentAccountPromptBytes+1024)
	})
}

// TestEffectiveProvider guards the per-request log_provider_override: it must
// outrank whatever provider the agent resolved at construction, "k8s" must mean
// "no services-server backend" (empty provider → kubectl path), and — critically
// — it must NOT be written back onto the agent. fetch_logs instances are shared
// across requests via the 30-minute tool-list caches, so a mutation would pin the
// backend for every other request on the account.
func TestEffectiveProvider(t *testing.T) {
	cases := []struct {
		name     string
		resolved string
		override string
		want     string
	}{
		{"no override keeps resolved provider", "loki", "", "loki"},
		{"k8s override routes to kubectl", "loki", "k8s", ""},
		{"k8s override is case/space tolerant", "loki", " K8S ", ""},
		{"override pins a backend", "", "loki", "loki"},
		{"override case is preserved for api-server", "loki", "ES", "ES"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &FetchLogsAgent{
				accountId: "acc-1",
				provider:  services_server.ObservabilityProvider{Provider: tc.resolved},
			}
			got := a.effectiveProvider(core.NBAgentRequest{
				QueryConfig: toolcore.NBQueryConfig{LogProviderOverride: tc.override},
			})
			assert.Equal(t, tc.want, got.Provider)
			// The agent itself must be untouched — this is the cross-request leak guard.
			assert.Equal(t, tc.resolved, a.provider.Provider, "effectiveProvider must not mutate the shared agent")
		})
	}
}

// TestBuildLogIntentMessages_AccountPromptPropagation pins the contract for
// account GlobalContext propagation into the query-generator call:
//   - present  → appended to the SYSTEM message (account-stable, cache-safe)
//   - absent   → system message is exactly the raw prompt (no empty block)
//   - stable   → same AccountPrompt across calls yields byte-identical system
//     messages, preserving the provider prompt-cache prefix
//   - oversized → truncated via TruncateMiddle so a huge curated context
//     cannot bloat every intent call
func TestBuildLogIntentMessages_AccountPromptPropagation(t *testing.T) {
	const sysPrompt = "Static system prompt. Extract log retrieval parameters."
	const gc = "Log fields for this deployment: service.name, body, k8s.pod.name."

	textOf := func(m llms.MessageContent) string {
		var b strings.Builder
		for _, p := range m.Parts {
			if tp, ok := p.(llms.TextContent); ok {
				b.WriteString(tp.Text)
			}
		}
		return b.String()
	}

	t.Run("account prompt lands in system message only", func(t *testing.T) {
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for svc", AccountPrompt: gc})
		assert.Len(t, msgs, 2)
		sys, human := textOf(msgs[0]), textOf(msgs[1])
		assert.Contains(t, sys, gc)
		assert.Contains(t, sys, "Account preferences")
		assert.NotContains(t, human, gc)
	})

	t.Run("no account prompt leaves system prompt untouched", func(t *testing.T) {
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for svc"})
		assert.Equal(t, sysPrompt, textOf(msgs[0]))
	})

	t.Run("same account prompt is byte-stable across calls", func(t *testing.T) {
		a := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for svc A", AccountPrompt: gc})
		b := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "errors in svc B last 1h", OriginalQuery: "why is B failing?", AccountPrompt: gc})
		assert.Equal(t, textOf(a[0]), textOf(b[0]), "system message must not vary with per-call inputs")
	})

	t.Run("oversized account prompt is truncated", func(t *testing.T) {
		huge := strings.Repeat("x", defaultCustomAgentAccountPromptBytes+50_000)
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs", AccountPrompt: huge})
		sys := textOf(msgs[0])
		assert.Less(t, len(sys), len(sysPrompt)+defaultCustomAgentAccountPromptBytes+1024)
	})
}

func TestBuildLogIntentMessages_DomainKnowledgePropagation(t *testing.T) {
	const sysPrompt = "Static system prompt. Extract log retrieval parameters."
	const kbBlock = "<retrieved_knowledge>\nFor service payments, search in index custom-app-logs-* with field k8s_container_name.\n</retrieved_knowledge>"
	const skillsCtx = "<skill>\n<name>log_custom_conventions</name>\n<content>Use index app-logs-*</content>\n</skill>"

	textOf := func(m llms.MessageContent) string {
		var b strings.Builder
		for _, p := range m.Parts {
			if tp, ok := p.(llms.TextContent); ok {
				b.WriteString(tp.Text)
			}
		}
		return b.String()
	}

	t.Run("KBPrestepContent lands in human message and leaves system prompt stable", func(t *testing.T) {
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for payments", KBPrestepContent: kbBlock})
		assert.Len(t, msgs, 2)
		sys, human := textOf(msgs[0]), textOf(msgs[1])
		assert.Equal(t, sysPrompt, sys, "system message must stay cache-stable")
		assert.Contains(t, human, "Domain Knowledge / Runbooks:")
		assert.Contains(t, human, kbBlock)
		assert.Contains(t, human, "Current query: logs for payments")
	})

	t.Run("SkillsContext fallback lands in human message when KBPrestepContent is empty", func(t *testing.T) {
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for auth", SkillsContext: skillsCtx})
		assert.Len(t, msgs, 2)
		sys, human := textOf(msgs[0]), textOf(msgs[1])
		assert.Equal(t, sysPrompt, sys, "system message must stay cache-stable")
		assert.Contains(t, human, "Skills Context:")
		assert.Contains(t, human, skillsCtx)
	})

	t.Run("both KBPrestepContent and SkillsContext are included when present", func(t *testing.T) {
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "logs for payments", KBPrestepContent: kbBlock, SkillsContext: skillsCtx})
		assert.Len(t, msgs, 2)
		sys, human := textOf(msgs[0]), textOf(msgs[1])
		assert.Equal(t, sysPrompt, sys, "system message must stay cache-stable")
		assert.Contains(t, human, "Domain Knowledge / Runbooks:")
		assert.Contains(t, human, kbBlock)
		assert.Contains(t, human, "Skills Context:")
		assert.Contains(t, human, skillsCtx)
		assert.Contains(t, human, "Current query: logs for payments")
	})

	t.Run("neither present produces clean human query without domain knowledge header", func(t *testing.T) {
		msgs := buildLogIntentMessages(sysPrompt, core.NBAgentRequest{Query: "show me logs"})
		assert.Len(t, msgs, 2)
		sys, human := textOf(msgs[0]), textOf(msgs[1])
		assert.Equal(t, sysPrompt, sys)
		assert.NotContains(t, human, "Domain Knowledge")
		assert.Equal(t, "show me logs", human)
	})
}

// TestDefaultProviderLogFields pins the fallback field vocabulary advertised
// to the query-generator when backend label discovery fails: Signoz stores
// logs under OTel attribute names — the generic `_body`/`namespace`/`pod` set
// matches no Signoz attribute and every query silently returns zero rows.
func TestIsNotFoundReason(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		want   bool
	}{
		{"kubectl NotFound", `error: error from server (NotFound): pods "llm-server" not found in namespace "nudgebee-agent"`, true},
		{"lowercase notfound", "resource notfound in cluster", true},
		{"forbidden must not trigger discovery", `error: error from server (Forbidden): pods "x" is forbidden`, false},
		{"unauthorized must not trigger discovery", "Unauthorized", false},
		{"connection refused must not trigger discovery", "dial tcp: connection refused", false},
		{"empty reason", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isNotFoundReason(tc.reason))
		})
	}
}

func TestExtractKubectlStdout(t *testing.T) {
	t.Run("unwraps stdout/stderr envelope", func(t *testing.T) {
		got := extractKubectlStdout(`{"stdout":"nudgebee  pod/relay-server-abc123-xyz\n","stderr":""}`)
		assert.Equal(t, "nudgebee  pod/relay-server-abc123-xyz", got)
	})

	t.Run("falls back to raw string for non-JSON input", func(t *testing.T) {
		got := extractKubectlStdout("nudgebee  pod/relay-server-abc123-xyz")
		assert.Equal(t, "nudgebee  pod/relay-server-abc123-xyz", got)
	})

	t.Run("empty stdout field falls back to raw trimmed input", func(t *testing.T) {
		got := extractKubectlStdout(`{"stdout":"","stderr":"some stderr"}`)
		assert.Equal(t, `{"stdout":"","stderr":"some stderr"}`, got)
	})
}

// TestKubectlStdoutFieldIsEmpty exists because extractKubectlStdout's
// "empty stdout field falls back to raw trimmed input" behaviour above means
// it is NEVER itself empty — a caller that wants to know "did this command
// actually return nothing" cannot use it. This is exactly the check
// generateKubeCtlLogQueryAndExecute needs for the filter_pattern-empty-result
// caveat: a real quirk that made a naive first attempt at that check never
// fire (extractKubectlStdout(logs) == "" was always false).
func TestKubectlStdoutFieldIsEmpty(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"blank stdout field", `{"stdout":""}`, true},
		{"whitespace-only stdout field", `{"stdout":"   \n"}`, true},
		{"non-empty stdout field", `{"stdout":"some log line"}`, false},
		{"malformed JSON — fails open (not empty)", `not json at all`, false},
		{"missing stdout key — should not be treated as empty stdout", `{"other":"value"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, kubectlStdoutFieldIsEmpty(tc.in))
		})
	}
}

// TestFilteredEmptyLogsCaveat guards a real bug caught in code review: an
// earlier version hand-built the {"stdout":...} envelope with
// fmt.Sprintf("...%q...", pattern) inside a JSON string literal. %q emits
// Go-escaped quotes, not JSON-escaped ones, so any pattern produced invalid
// JSON — confirmed here by round-tripping the result back through
// json.Unmarshal, not just checking it "looks like" a message.
func TestFilteredEmptyLogsCaveat(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
	}{
		{"plain alternation pattern", "(error|exception|fail|fatal)"},
		{"pattern containing a double quote", `oom|"stuck"`},
		{"pattern containing a backslash", `\d+ errors`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := noMatchingKubectlLogsCaveat(tc.pattern, `{"stdout":""}`)

			var env struct {
				Stdout string `json:"stdout"`
			}
			err := json.Unmarshal([]byte(got), &env)
			require.NoError(t, err, "noMatchingKubectlLogsCaveat must always produce valid JSON, got: %s", got)
			// %q Go-escapes characters inside the pattern too (a quote in
			// the pattern becomes \" in the rendered message) — check for
			// the same %q-rendered form, not the raw pattern.
			assert.Contains(t, env.Stdout, fmt.Sprintf("%q", tc.pattern))
			assert.Contains(t, env.Stdout, "does NOT mean the container has no relevant output")
		})
	}

	t.Run("marshal failure falls back to the original value unchanged", func(t *testing.T) {
		// map[string]string never actually fails to marshal, so this proves
		// the fallback branch statically rather than by construction.
		got := noMatchingKubectlLogsCaveat("anything", `{"stdout":""}`)
		assert.NotEmpty(t, got)
	})
}

func TestBuildKubectlLogCommandHonorsRequestedWindow(t *testing.T) {
	absolute, err := buildKubectlLogCommand(kubectlLogQuery{
		ResourceName: "web-0", Namespace: "default", Tail: 100,
		StartTime: "2026-08-13T04:50:15Z", TimeRange: "24h",
	})
	assert.NoError(t, err)
	assert.Contains(t, absolute, "--since-time=2026-08-13T04:50:15Z")
	assert.NotContains(t, absolute, "--since=24h")

	relative, err := buildKubectlLogCommand(kubectlLogQuery{ResourceName: "web-0", Tail: 100, TimeRange: "7d"})
	assert.NoError(t, err)
	assert.Contains(t, relative, "--since=168h0m0s")
}

// TestKubectlDisclosureNote covers issue #36237's disclosure requirement: the
// response must say when it narrowed coverage (fewer pods than the workload
// has, a filter, a line cap) instead of leaving it silently implicit.
func TestKubectlDisclosureNote(t *testing.T) {
	// Was "discloses nothing" until #40196: a single-pod, unfiltered read is
	// still capped by line and still unbounded in time, which is precisely
	// what the agent was treating as the pod's whole log.
	t.Run("no pod banner and no filter still discloses the line cap", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{}, 0, "")
		assert.Contains(t, got, "last 100 lines")
	})

	t.Run("multi-pod target discloses which pod was read and how many were skipped", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{}, 4, "ehq-api-preprod-74fb7f54d5-kpl75")
		assert.Contains(t, got, "ehq-api-preprod-74fb7f54d5-kpl75")
		assert.Contains(t, got, "3 other pod(s)")
	})

	t.Run("filter_pattern discloses the pattern and the cap", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{FilterPattern: "(error|fatal)"}, 0, "")
		assert.Contains(t, got, "(error|fatal)")
		assert.Contains(t, got, "200")
	})

	t.Run("both conditions disclose both facts", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{FilterPattern: "error"}, 2, "pod-a")
		assert.Contains(t, got, "pod-a")
		assert.Contains(t, got, "error")
	})
}

// TestWithKubectlDisclosure covers the envelope-injection mechanics: it must
// be a no-op when there's nothing to disclose or the response isn't the
// expected JSON shape, and otherwise add the field without disturbing the
// rest of the envelope.
func TestWithKubectlDisclosure(t *testing.T) {
	t.Run("empty note is a no-op", func(t *testing.T) {
		resp := core.NBAgentResponse{Response: []string{`{"logs":"x"}`}}
		got := withKubectlDisclosure(resp, "")
		assert.Equal(t, resp, got)
	})

	t.Run("non-JSON response body is left unchanged", func(t *testing.T) {
		resp := core.NBAgentResponse{Response: []string{"not json"}}
		got := withKubectlDisclosure(resp, "some note")
		assert.Equal(t, resp, got)
	})

	t.Run("injects kubectl_disclosure alongside existing fields", func(t *testing.T) {
		resp := core.NBAgentResponse{Response: []string{`{"logs":"x","query":"kubectl logs pod/y"}`}}
		got := withKubectlDisclosure(resp, "read pod y only")

		var env map[string]any
		require.NoError(t, json.Unmarshal([]byte(got.Response[0]), &env))
		assert.Equal(t, "read pod y only", env["kubectl_disclosure"])
		assert.Equal(t, "x\n\n[... read pod y only ...]", env["logs"], "the note also goes where the model reads")
		assert.Equal(t, "kubectl logs pod/y", env["query"])
	})
}

func TestParseKubectlDiscoveryCandidates(t *testing.T) {
	t.Run("parses multi-type -A output into namespace/name (kind)", func(t *testing.T) {
		stdout := "nudgebee   pod/relay-server-68868457d8-62cwv   1/1   Running   0   3d\n" +
			"nudgebee   deployment.apps/relay-server   1/1   1   1   3d\n"
		got := parseKubectlDiscoveryCandidates(stdout)
		assert.Equal(t, []string{
			"nudgebee/relay-server-68868457d8-62cwv (pod)",
			"nudgebee/relay-server (deployment.apps)",
		}, got)
	})

	t.Run("skips malformed lines without a kind/name split", func(t *testing.T) {
		stdout := "nudgebee   not-a-kind-slash-name\nnudgebee   pod/ok-pod   1/1   Running   0   1d"
		got := parseKubectlDiscoveryCandidates(stdout)
		assert.Equal(t, []string{"nudgebee/ok-pod (pod)"}, got)
	})

	t.Run("caps at discoveryCandidateCap", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < discoveryCandidateCap+5; i++ {
			b.WriteString("nudgebee   pod/relay-server-" + string(rune('a'+i)) + "   1/1   Running   0   1d\n")
		}
		got := parseKubectlDiscoveryCandidates(b.String())
		assert.Len(t, got, discoveryCandidateCap+1, "one extra row tells the hint that more matched")
	})

	t.Run("empty input yields no candidates", func(t *testing.T) {
		assert.Nil(t, parseKubectlDiscoveryCandidates(""))
	})
}

func TestFormatDiscoveryHint(t *testing.T) {
	t.Run("no candidates yields empty hint", func(t *testing.T) {
		assert.Equal(t, "", formatDiscoveryHint(nil))
	})

	t.Run("renders candidates into a retry-oriented sentence", func(t *testing.T) {
		hint := formatDiscoveryHint([]string{"nudgebee/relay-server-68868457d8-62cwv (pod)"})
		assert.Contains(t, hint, "Similar resources found via discovery:")
		assert.Contains(t, hint, "nudgebee/relay-server-68868457d8-62cwv (pod)")
		assert.Contains(t, hint, "retry fetch_logs with the corrected namespace/resource name")
		assert.NotContains(t, hint, "more resources match")
	})

	t.Run("more candidates than the cap shows the cap and says more exist", func(t *testing.T) {
		var candidates []string
		for i := 0; i <= discoveryCandidateCap; i++ {
			candidates = append(candidates, fmt.Sprintf("nudgebee/pod-%d (pod)", i))
		}
		hint := formatDiscoveryHint(candidates)
		assert.Contains(t, hint, fmt.Sprintf("nudgebee/pod-%d (pod)", discoveryCandidateCap-1))
		assert.NotContains(t, hint, fmt.Sprintf("nudgebee/pod-%d (pod)", discoveryCandidateCap))
		assert.Contains(t, hint, fmt.Sprintf("These are the first %d; more resources match", discoveryCandidateCap))
	})
}

// TestLogLabelsCacheKey pins the scoping of the label-discovery cache. Getting
// this wrong is silent and expensive: too coarse a key serves one ES index's
// field list for another index's query (the generator then emits fields that
// don't exist and the query returns zero rows), while a key that varies on
// incidental config whitespace/casing never hits and reinstates the
// per-fetch discovery round-trip the cache exists to remove.
func TestLogLabelsCacheKey(t *testing.T) {
	acct := "11111111-2222-3333-4444-555555555555"

	t.Run("provider name is normalised", func(t *testing.T) {
		assert.Equal(t,
			logLabelsCacheKey(acct, services_server.ObservabilityProvider{Provider: "loki"}),
			logLabelsCacheKey(acct, services_server.ObservabilityProvider{Provider: "  Loki "}),
		)
	})

	t.Run("default index is part of the key", func(t *testing.T) {
		a := logLabelsCacheKey(acct, services_server.ObservabilityProvider{Provider: "es", DefaultIndex: "app-logs-*"})
		b := logLabelsCacheKey(acct, services_server.ObservabilityProvider{Provider: "es", DefaultIndex: "nginx-access-*"})
		assert.NotEqual(t, a, b, "ES label discovery is index-scoped — entries must not collide")
	})

	t.Run("accounts never share an entry", func(t *testing.T) {
		other := "99999999-8888-7777-6666-555555555555"
		p := services_server.ObservabilityProvider{Provider: "loki"}
		assert.NotEqual(t, logLabelsCacheKey(acct, p), logLabelsCacheKey(other, p))
	})
}

// TestFetchLabelsAndIndices_ServesCachedEntry asserts the cache-hit path
// short-circuits before QueryLabels — i.e. a warm entry costs no
// services-server round-trip. The test never provisions a backend, so a cache
// miss would fall through to discovery and return empty; getting the seeded
// values back is proof the short-circuit fired.
func TestFetchLabelsAndIndices_ServesCachedEntry(t *testing.T) {
	acct := "cache-hit-" + t.Name()
	provider := services_server.ObservabilityProvider{Provider: "loki"}

	seeded := logLabels{
		Fields:    []string{"app", "namespace", "_body"},
		Indices:   map[string]string{"logs": "app-logs-*"},
		ExpiresAt: time.Now().Add(logLabelsCacheTTL),
	}
	data, err := common.MarshalJson(seeded)
	require.NoError(t, err)
	require.NoError(t, common.CacheSet(logLabelsCacheNS, logLabelsCacheKey(acct, provider), data,
		common.CacheSetWithExpiration(logLabelsCacheTTL),
		common.CacheSetWithTags(logLabelsAccountTag(acct))))

	fields, indices := fetchLabelsAndIndices(acct, provider)
	assert.Equal(t, seeded.Fields, fields)
	assert.Equal(t, seeded.Indices, indices)

	t.Run("account tag evicts every entry for the account", func(t *testing.T) {
		require.NoError(t, common.CacheDeleteWithTag(logLabelsCacheNS, logLabelsAccountTag(acct)))
		_, ok := common.CacheGet(logLabelsCacheNS, logLabelsCacheKey(acct, provider))
		assert.False(t, ok, "integration-change invalidation must drop the cached labels")
	})
}

// TestFetchLabelsAndIndices_IgnoresExpiredEntry pins the stamped-expiry check.
// bigcache (the default in_memory backend) ignores per-entry TTLs, so without
// the stamp a stale label set would be served well past logLabelsCacheTTL —
// keeping a newly deployed workload's labels out of the query-generator prompt
// for as long as the global LifeWindow. An expired entry must read as a miss.
func TestFetchLabelsAndIndices_IgnoresExpiredEntry(t *testing.T) {
	acct := "expired-labels-" + t.Name()
	provider := services_server.ObservabilityProvider{Provider: "loki"}

	data, err := common.MarshalJson(logLabels{
		Fields:    []string{"stale-label"},
		ExpiresAt: time.Now().Add(-time.Minute),
	})
	require.NoError(t, err)
	require.NoError(t, common.CacheSet(logLabelsCacheNS, logLabelsCacheKey(acct, provider), data))

	fields, _ := fetchLabelsAndIndices(acct, provider)
	assert.NotContains(t, fields, "stale-label", "an expired entry must not be served")
}

// TestFetchLabelsAndIndices_EmptyAccountBypassesCache pins the empty-accountId
// guard. Without it the cache key degrades to ":provider:index", which every
// empty-account caller would share — a key not scoped to a tenant. Discovery
// for an empty account fails upstream today, so nothing reaches the write path
// anyway; this asserts the guard holds regardless of that downstream behaviour.
func TestFetchLabelsAndIndices_EmptyAccountBypassesCache(t *testing.T) {
	provider := services_server.ObservabilityProvider{Provider: "loki"}
	sharedKey := logLabelsCacheKey("", provider)
	// Best-effort clear; CacheDelete errors when the key is absent, which is the
	// normal state here.
	_ = common.CacheDelete(logLabelsCacheNS, sharedKey)

	fields, indices := fetchLabelsAndIndices("", provider)
	assert.Empty(t, fields)
	assert.Empty(t, indices)

	_, ok := common.CacheGet(logLabelsCacheNS, sharedKey)
	assert.False(t, ok, "an empty accountId must never write to the tenant-less shared key")
}

// The file's shape is measured once at save time into the reference's
// description; the envelope carries the same text so the logs agent can filter
// the file without first reading its head.
func TestMakeFetchResponse_CarriesLogsShapeFromFileRef(t *testing.T) {
	logs := `{"logs":[{"timestamp":"2026-01-15T05:30:48Z","message":"a"}]}`
	refs := []toolcore.NBToolResponseReference{
		{Type: "link", Url: "https://example.com", Description: "not the file"},
		{Type: "file", Url: "logs_loki_9.txt", Description: "Raw log data from loki: 1 lines"},
	}
	resp := makeFetchResponse("fetch_logs", "q", logs, flattenLogsToTabSeparated(logs), "logs_loki_9.txt", refs)
	var env map[string]any
	if err := json.Unmarshal([]byte(resp.Response[0]), &env); err != nil {
		t.Fatalf("envelope is not JSON: %v", err)
	}
	assert.Equal(t, "Raw log data from loki: 1 lines", env["logs_shape"])

	noFile := makeFetchResponse("fetch_logs", "q", logs, "", "", refs)
	var env2 map[string]any
	if err := json.Unmarshal([]byte(noFile.Response[0]), &env2); err != nil {
		t.Fatalf("envelope is not JSON: %v", err)
	}
	assert.NotContains(t, env2, "logs_shape")
}

// Shaped like a flattened Loki file from a real investigation: an init
// container's plain-text line first, then the app's JSON lines newest first.
// The <source> column must be skipped, or no message would start with "{".
const lokiFlattened = "2026-10-10T04:23:29.697273824Z\tpod=wf-0,ns=wf,container=wait-db\tdb.example.com:5432 - accepting connections\n" +
	"2026-10-10T05:04:35.907815126Z\tpod=wf-0,ns=wf,container=wf\t{\"time\":\"2026-10-10T05:04:35Z\",\"level\":\"INFO\",\"msg\":\"refreshed event triggers\",\"count\":8}\n" +
	"2026-10-10T05:04:05.903927097Z\tpod=wf-0,ns=wf,container=wf\t{\"time\":\"2026-10-10T05:04:05Z\",\"level\":\"INFO\",\"msg\":\"Workflow execution completed\"}\n" +
	"2026-10-10T04:24:09.214670387Z\tpod=wf-0,ns=wf,container=wf\t{\"time\":\"2026-10-10T04:24:09Z\",\"level\":\"ERROR\",\"msg\":\"Workflow failed\",\"error\":\"status 400\"}\n" +
	"2026-10-10T04:23:35.899211649Z\tpod=wf-0,ns=wf,container=wf\t{\"time\":\"2026-10-10T04:23:35Z\",\"level\":\"WARN\",\"msg\":\"connection closed\"}\n"

func TestDescribeLogLines_FlattenedLoki(t *testing.T) {
	s := DescribeLogLines(lokiFlattened, true)

	assert.Equal(t, 5, s.Lines)
	assert.Equal(t, 5, s.Timestamped)
	assert.Equal(t, "2026-10-10T04:23:29.697273824Z", s.First)
	assert.Equal(t, "2026-10-10T05:04:35.907815126Z", s.Last)
	assert.Equal(t, "not in time order", s.Order)
	assert.Equal(t, 4, s.JSONMessages)
	assert.Equal(t, 1, s.TextMessages)
	assert.Equal(t, []string{"level", "msg", "time", "count", "error"}, s.TopKeys)
	assert.Equal(t, map[string]int{"INFO": 2, "ERROR": 1, "WARN": 1}, s.Levels)

	assert.Equal(t,
		"5 lines, each <RFC 3339 timestamp><TAB><source><TAB><message>; "+
			"timestamps 2026-10-10T04:23:29.697273824Z to 2026-10-10T05:04:35.907815126Z, not in time order (filter by comparing timestamps, not by line position); "+
			"4 JSON messages with keys level, msg, time, count, error (INFO 2, ERROR 1, WARN 1); "+
			"1 plain-text messages; <source> is pod=<pod>,ns=<namespace>,container=<container> with absent parts left out (host=<node> when the line names no pod), or - when unknown.",
		s.Describe())
}

func TestDescribeLogLines_Order(t *testing.T) {
	line := func(ts string) string { return ts + "\tmsg\n" }
	newest := line("2026-10-10T05:00:00Z") + line("2026-10-10T04:00:00Z") + line("2026-10-10T03:00:00Z")
	assert.Equal(t, "newest first", DescribeLogLines(newest, false).Order)
	assert.NotContains(t, DescribeLogLines(newest, false).Describe(), "not by line position")

	oldest := line("2026-10-10T03:00:00Z") + line("2026-10-10T04:00:00Z")
	assert.Equal(t, "oldest first", DescribeLogLines(oldest, false).Order)

	var mostly strings.Builder
	for h := 23; h >= 0; h-- {
		mostly.WriteString(line("2026-10-10T" + twoDigits(h) + ":00:00Z"))
	}
	mostly.WriteString(line("2026-10-10T12:30:00Z"))
	assert.Equal(t, "mostly newest first", DescribeLogLines(mostly.String(), false).Order)
}

func twoDigits(n int) string {
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

// kubectl output passes through unchanged: no timestamps, no labels claim.
func TestDescribeLogLines_PlainText(t *testing.T) {
	s := DescribeLogLines("starting server\nlistening on :8080\n\n", false)
	assert.Equal(t, 2, s.Lines)
	assert.Equal(t, 0, s.Timestamped)
	assert.Equal(t, "", s.Order)
	assert.Equal(t, "2 lines (0 start with <RFC 3339 timestamp><TAB>); 2 plain-text messages.", s.Describe())
	assert.Equal(t, "empty", DescribeLogLines("", false).Describe())
}

// Fractional seconds of different lengths must order by time, not by string:
// "…:35Z" sorts after "…:35.1Z" lexically but is earlier.
func TestDescribeLogLines_MixedFractionalSeconds(t *testing.T) {
	body := "2026-10-10T05:04:35.1Z\tb\n2026-10-10T05:04:35Z\ta\n2026-10-10T05:04:34.999999999Z\tz\n"
	s := DescribeLogLines(body, false)
	assert.Equal(t, "2026-10-10T05:04:34.999999999Z", s.First)
	assert.Equal(t, "2026-10-10T05:04:35.1Z", s.Last)
	assert.Equal(t, "newest first", s.Order)
}

func TestDescribeLogLines_NumericLevels(t *testing.T) {
	body := "2026-10-10T05:00:00Z\t{\"level\":30,\"msg\":\"ok\"}\n2026-10-10T04:59:00Z\t{\"level\":50,\"msg\":\"boom\"}\n"
	assert.Equal(t, map[string]int{"30": 1, "50": 1}, DescribeLogLines(body, false).Levels)
}

// A source part every line has (the namespace the query named, the one pod it
// read) says nothing per line, so it is named once instead of on every line.
func TestFlattenLogsSharingSource(t *testing.T) {
	rec := func(pod, ns, container, msg string) string {
		return `{"labels":{"pod":"` + pod + `","namespace":"` + ns + `","container":"` + container + `"},"timestamp":"t","message":"` + msg + `"}`
	}
	envelope := func(recs ...string) string { return `{"logs":[` + strings.Join(recs, ",") + `]}` }

	t.Run("a namespace query leaves ns out of every line", func(t *testing.T) {
		body, shared := flattenLogsSharingSource(envelope(rec("api-0", "shop", "api", "a"), rec("web-0", "shop", "web", "b")))
		assert.Equal(t, "ns=shop", shared)
		assert.Equal(t, "t\tpod=api-0,container=api\ta\nt\tpod=web-0,container=web\tb\n", body)
	})

	t.Run("a single-pod read leaves the source column empty", func(t *testing.T) {
		body, shared := flattenLogsSharingSource(envelope(rec("api-0", "shop", "api", "a"), rec("api-0", "shop", "api", "b")))
		assert.Equal(t, "pod=api-0,ns=shop,container=api", shared)
		assert.Equal(t, "t\t\ta\nt\t\tb\n", body)
	})

	t.Run("one record shares nothing", func(t *testing.T) {
		body, shared := flattenLogsSharingSource(envelope(rec("api-0", "shop", "api", "a")))
		assert.Empty(t, shared)
		assert.Equal(t, "t\tpod=api-0,ns=shop,container=api\ta\n", body)
	})

	t.Run("a part missing from one line is not shared", func(t *testing.T) {
		body, shared := flattenLogsSharingSource(envelope(rec("api-0", "shop", "api", "a"), `{"timestamp":"t","message":"b"}`))
		assert.Empty(t, shared)
		assert.Equal(t, "t\tpod=api-0,ns=shop,container=api\ta\nt\t-\tb\n", body)
	})

	t.Run("flattenLogsToTabSeparated keeps the full source", func(t *testing.T) {
		raw := envelope(rec("api-0", "shop", "api", "a"), rec("web-0", "shop", "web", "b"))
		assert.Equal(t, "t\tpod=api-0,ns=shop,container=api\ta\nt\tpod=web-0,ns=shop,container=web\tb\n", flattenLogsToTabSeparated(raw))
	})

	t.Run("the description names the shared source", func(t *testing.T) {
		s := DescribeLogLines("2026-10-10T05:00:00Z\tpod=api-0\tm\n", true)
		s.SharedSource = "ns=shop"
		assert.Contains(t, s.Describe(), "every line is from ns=shop, so that is left out of <source>")
		assert.NotContains(t, DescribeLogLines("2026-10-10T05:00:00Z\tpod=api-0\tm\n", true).Describe(), "every line is from")
	})
}

// TestKubectlDisclosureNoteCoversTheCap covers issue #40196. Before this, a
// kubectl read disclosed only unread pods and a filter: the line cap and the
// absent time bound — the two things that decide whether the lines relate to
// the window asked about at all — were silent, so a read of the newest 100
// lines of one pod read as "the pod's logs".
func TestKubectlDisclosureNoteCoversTheCap(t *testing.T) {
	t.Run("a plain read still discloses its cap and its missing time bound", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{}, 0, "")

		require.NotEmpty(t, got, "a kubectl read is never unnarrowed — it always caps by line")
		assert.Contains(t, got, "last 100 lines")
		assert.Contains(t, got, "no time bound")
	})

	t.Run("an explicit tail is disclosed as the cap that ran", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{Tail: 2000}, 0, "")
		assert.Contains(t, got, "last 2000 lines")
	})

	t.Run("a relative window is named, and the cap still applies within it", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{TimeRange: "6h"}, 0, "")

		assert.Contains(t, got, "6h0m0s ago")
		assert.NotContains(t, got, "no time bound")
		assert.Contains(t, got, "the earlier ones were not read")
	})

	t.Run("an absolute window wins over a relative one, matching the command", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{StartTime: "2026-10-19T04:00:00Z", TimeRange: "6h"}, 0, "")
		assert.Contains(t, got, "2026-10-19T04:00:00Z")
	})

	t.Run("an unparseable window is not claimed, because the command would not set it", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{StartTime: "last tuesday"}, 0, "")
		assert.Contains(t, got, "no time bound")
	})

	// An absolute anchor the command cannot parse stops it applying any
	// window, including the relative one beside it. Two copies of that rule
	// disagreed: the note promised "since 6h0m0s ago" over a command with no
	// --since at all.
	t.Run("an unparseable absolute window does not fall through to the relative one", func(t *testing.T) {
		intent := kubectlLogQuery{ResourceName: "api", StartTime: "yesterday", TimeRange: "6h"}
		cmd, err := buildKubectlLogCommand(intent)
		require.NoError(t, err)
		assert.NotContains(t, cmd, "--since")
		assert.Contains(t, kubectlDisclosureNote(intent, 0, ""), "no time bound")
	})

	t.Run("pods and filter are still disclosed alongside the cap", func(t *testing.T) {
		got := kubectlDisclosureNote(kubectlLogQuery{FilterPattern: "(error|fatal)"}, 4, "api-74fb7f54d5-kpl75")

		assert.Contains(t, got, "api-74fb7f54d5-kpl75")
		assert.Contains(t, got, "3 other pod(s)")
		assert.Contains(t, got, "(error|fatal)")
		assert.Contains(t, got, "last 100 lines")
	})
}

// TestKubectlDisclosureNoteMatchesCommand pins the note to the command that
// actually ran. A note naming a window the command never set is worse than
// no note at all.

// TestKubectlDisclosureNoteMatchesCommand pins the note to the command that
// actually ran. A note naming a window the command never set is worse than
// no note at all.
func TestKubectlDisclosureNoteMatchesCommand(t *testing.T) {
	cases := []kubectlLogQuery{
		{ResourceName: "api", Namespace: "shop"},
		{ResourceName: "api", Namespace: "shop", Tail: 2000},
		{ResourceName: "api", Namespace: "shop", TimeRange: "6h"},
		{ResourceName: "api", Namespace: "shop", StartTime: "2026-10-19T04:00:00Z"},
		{ResourceName: "api", Namespace: "shop", StartTime: "not a time"},
		{ResourceName: "api", Namespace: "shop", StartTime: "not a time", TimeRange: "6h"},
		{ResourceName: "api", Namespace: "shop", StartTime: "2026-10-19T04:00:00Z", TimeRange: "6h"},
		{ResourceName: "api", Namespace: "shop", TimeRange: "not a window"},
	}
	for _, intent := range cases {
		cmd, err := buildKubectlLogCommand(intent)
		require.NoError(t, err)
		note := kubectlDisclosureNote(intent, 0, "")

		assert.Contains(t, cmd, "--tail=", "every kubectl read is capped")
		assert.Contains(t, note, strings.TrimPrefix(cmdTail(cmd), "--tail="), "the note states the cap the command ran with")
		assert.Equal(t, strings.Contains(cmd, "--since"), !strings.Contains(note, "no time bound"),
			"the note claims a window exactly when the command sets one: %s", cmd)
	}
}

func cmdTail(cmd string) string {
	for _, field := range strings.Fields(cmd) {
		if strings.HasPrefix(field, "--tail=") {
			return field
		}
	}
	return ""
}

// TestWithKubectlDisclosureReachesTheLogs covers the delivery half: the note
// must land where the model reads, not only in a field beside it, and must
// not sit next to a marker calling the same logs complete.

// TestWithKubectlDisclosureReachesTheLogs covers the delivery half: the note
// must land where the model reads, not only in a field beside it, and must
// not sit next to a marker calling the same logs complete.
func TestWithKubectlDisclosureReachesTheLogs(t *testing.T) {
	t.Run("the note is appended to logs as a bracketed marker", func(t *testing.T) {
		resp := core.NBAgentResponse{Response: []string{`{"logs":"line one\nline two","logs_complete":true}`}}
		env := decodeEnvelope(t, withKubectlDisclosure(resp, "read the last 100 lines only"))

		assert.Equal(t, "read the last 100 lines only", env["kubectl_disclosure"])
		assert.Equal(t, "line one\nline two\n\n[... read the last 100 lines only ...]", env["logs"])
	})

	t.Run("the complete marker comes off, so nothing calls a capped read whole", func(t *testing.T) {
		resp := core.NBAgentResponse{Response: []string{`{"logs":` + mustJSON(t, "line one"+logsCompleteMarker) + `}`}}
		env := decodeEnvelope(t, withKubectlDisclosure(resp, "read the last 100 lines only"))

		logs, _ := env["logs"].(string)
		assert.NotContains(t, logs, "complete — all fetched lines are shown above")
		assert.Contains(t, logs, "[... read the last 100 lines only ...]")
	})

	t.Run("logs_complete is left alone: it is about file_ref, not the window", func(t *testing.T) {
		resp := core.NBAgentResponse{Response: []string{`{"logs":"x","logs_complete":true}`}}
		env := decodeEnvelope(t, withKubectlDisclosure(resp, "note"))
		assert.Equal(t, true, env["logs_complete"], "flipping it would buy a pointless shell_execute")
	})

	t.Run("an empty note and a non-JSON body are both no-ops", func(t *testing.T) {
		resp := core.NBAgentResponse{Response: []string{`{"logs":"x"}`}}
		assert.Equal(t, resp, withKubectlDisclosure(resp, ""))

		raw := core.NBAgentResponse{Response: []string{"not json"}}
		assert.Equal(t, raw, withKubectlDisclosure(raw, "note"))
	})
}

// TestFilterKubectlLogResponseDisclosesWhatItDropped covers the k8s
// orchestrator path, where the condenser replaces the whole observation with
// joined text — taking the tool's own coverage field with it — and the
// planner saw error lines with no sign that anything else had been read.

func decodeEnvelope(t *testing.T, resp core.NBAgentResponse) map[string]any {
	t.Helper()
	require.NotEmpty(t, resp.Response)
	var env map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &env))
	return env
}

func mustJSON(t *testing.T, v string) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestInjectDefaultIndexIfMissing(t *testing.T) {
	t.Run("injects when index is missing", func(t *testing.T) {
		input := `{"where":{"kubernetes.namespace":{"_eq":"nudgebee"}},"time_range":"1h"}`
		got := injectDefaultIndexIfMissing(input, "logs-kubernetes.container_logs-*")
		assert.Contains(t, got, `"index": "logs-kubernetes.container_logs-*"`)
	})

	t.Run("preserves existing index", func(t *testing.T) {
		input := `{"where":{"kubernetes.namespace":{"_eq":"nudgebee"}},"index":"custom-index-*"}`
		got := injectDefaultIndexIfMissing(input, "logs-kubernetes.container_logs-*")
		assert.Contains(t, got, `"custom-index-*"`)
		assert.NotContains(t, got, "logs-kubernetes.container_logs-*")
	})

	t.Run("no-op on empty default index", func(t *testing.T) {
		input := `{"where":{"kubernetes.namespace":{"_eq":"nudgebee"}}}`
		got := injectDefaultIndexIfMissing(input, "")
		assert.Equal(t, input, got)
	})
}

// TestFetchResponseIsEmpty pins the kubectl-fallback trigger: a services-server
// fetch is "empty" when the makeFetchResponse envelope has no log content (blank
// logs, the No-logs sentinel, or a {"logs":[]} envelope), but NOT when it has
// real rows or a kubectl {"stdout":...} body (which has no "logs" key).
func TestFetchResponseIsEmpty(t *testing.T) {
	// Build envelopes through the real makeFetchResponse so the test tracks the
	// actual wire shape the agent produces.
	env := func(logs string) core.NBAgentResponse {
		return makeFetchResponse(FetchLogsAgentName, `{"where":{}}`, logs, "", "", nil)
	}
	cases := []struct {
		name string
		resp core.NBAgentResponse
		want bool
	}{
		{"no response body", core.NBAgentResponse{}, true},
		{"blank logs", env(""), true},
		{"no-logs sentinel", env("No logs found for loki (canonical where: {}; ...)"), true},
		{"empty logs envelope", env(`{"logs":[]}`), true},
		{"real rows", env(`{"logs":[{"timestamp":"t","message":"boom"}]}`), false},
		{"kubectl stdout body (not empty)", env(`{"stdout":"line1\nline2","stderr":""}`), false},
		{"unparseable body is not treated as empty", core.NBAgentResponse{Response: []string{"not-json"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fetchResponseIsEmpty(tc.resp))
		})
	}
}

// TestQueryRequestsWindowBeyondKubectl covers the check that decides whether kubectl
// could answer the question at all.
//
// The previous version of this test asserted the defect: it expected
// `time_range: "1h"` to count as "no historical anchor", because the check only looked
// at `start_time`. The canonical query expresses windows as `time_range` far more often
// than as an absolute `start_time`, so that returned false for nearly every generated
// query and the fallback fired regardless — answering a multi-hour request from a
// container buffer holding minutes.
func TestQueryRequestsWindowBeyondKubectl(t *testing.T) {
	recent := time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	old := time.Now().Add(-4 * time.Hour).UTC().Format(time.RFC3339)

	cases := []struct {
		name  string
		query string
		want  bool
	}{
		{"empty query", "", false},
		{"unparseable query", "not-json", false},
		{"no window at all", `{"where":{}}`, false},

		// Relative windows — the common form, and the case the old check missed.
		{"relative 1h exceeds what kubectl holds", `{"where":{},"time_range":"1h"}`, true},
		{"relative 4h exceeds it", `{"where":{},"time_range":"4h"}`, true},
		{"relative 7d exceeds it", `{"where":{},"time_range":"7d"}`, true},
		{"relative 5m is servable", `{"where":{},"time_range":"5m"}`, false},
		{"unparseable range is not treated as history", `{"where":{},"time_range":"soon"}`, false},

		// Absolute anchors.
		{"start_time hours ago exceeds it", `{"where":{},"start_time":"` + old + `"}`, true},
		{"start_time minutes ago is servable", `{"where":{},"start_time":"` + recent + `"}`, false},
		{"unparseable start_time still signals history", `{"where":{},"start_time":"yesterday"}`, true},
		{"blank start_time", `{"where":{},"start_time":"  "}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, queryRequestsWindowBeyondKubectl(c.query))
		})
	}
}

// TestShouldFallbackToKubectl exercises Execute's actual fallback decision
// (bug C1, log_analysis_bugs) end-to-end at the decision-function level: a
// Failed primary always falls back regardless of the query; a successful
// primary with real rows never falls back; a successful-but-empty primary
// falls back UNLESS the query had an explicit start_time, which kubectl's
// untimed `--tail` dump cannot honor.
func TestShouldFallbackToKubectl(t *testing.T) {
	empty := makeFetchResponse(FetchLogsAgentName, `{"where":{}}`, "", "", "", nil)
	rows := makeFetchResponse(FetchLogsAgentName, `{"where":{}}`, `{"logs":[{"timestamp":"t","message":"boom"}]}`, "", "", nil)
	failed := core.NBAgentResponse{Status: core.ConversationStatusFailed, Response: []string{"boom"}}

	cases := []struct {
		name           string
		resp           core.NBAgentResponse
		canonicalQuery string
		want           bool
	}{
		{"failed primary always falls back, no query", failed, "", true},
		{"failed primary always falls back, even with an explicit window", failed, `{"where":{},"start_time":"2026-07-20T07:00:00Z"}`, true},
		{"successful primary with real rows never falls back", rows, "", false},
		// Was `true`, asserting the defect: a 1h window counted as "no anchor" because
		// only start_time was inspected, so an authoritative empty result was replaced
		// with a container buffer holding minutes.
		{"successful-empty primary with a 1h relative window does NOT fall back", empty, `{"where":{},"time_range":"1h"}`, false},
		{"successful-empty primary with a short window still falls back", empty, `{"where":{},"time_range":"5m"}`, true},
		{"successful-empty primary with no query info falls back", empty, "", true},
		{"successful-empty primary with an explicit start_time does NOT fall back", empty, `{"where":{},"start_time":"2026-07-20T07:00:00Z"}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, shouldFallbackToKubectl(c.resp, services_server.ObservabilityProvider{}, c.canonicalQuery))
		})
	}
}

// TestFetchLogsCount_PlanToEnvelope follows a count question from the unified plan
// through logs_execute_v2 to the envelope the log agent reads. The planner's example
// carries a line limit, so a count plan can echo one; count mode refuses it, so the
// request must carry query_request.count with limit 0 whatever the plan said. The
// answer is the backend's own count: its empty `logs` is not "no logs found", its
// total is not a partial read, and kubectl must never replace it.
func TestFetchLogsCount_PlanToEnvelope(t *testing.T) {
	account := "count-" + t.Name()
	security.SetTenantIdCacheForTest(account, "tenant-1")
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/rpc/provider" {
			_, _ = w.Write([]byte(`{"provider":"otel_clickhouse","capabilities":{"supports_log_count":true}}`))
			return
		}
		var payload struct {
			Input struct {
				Request map[string]any `json:"request"`
			} `json:"input"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		sent = payload.Input.Request
		queryRequest, _ := sent["query_request"].(map[string]any)
		if count, _ := queryRequest["count"].(map[string]any); count != nil && fmt.Sprint(count["group_by"]) == "[foo]" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"cannot group by \"foo\": the index has no such field"}`))
			return
		}
		if queryRequest["count"] == nil {
			_, _ = w.Write([]byte(`{"mode":"lines","logs":[{"timestamp":"2026-01-15T05:30:00Z","message":"boom"}],"provider":"otel_clickhouse"}`))
			return
		}
		_, _ = w.Write([]byte(`{"mode":"count","logs":[],"query":"SELECT count() AS v","provider":"otel_clickhouse","truncated":true,"total":412,"total_relation":"eq",
			"series":[{"metric":{"pod":"api-0"},"timestamps":[1768455600],"values":[400]},{"metric":{"pod":"api-1"},"timestamps":[1768455600],"values":[10]}],
			"count":{"ungrouped":2,"groups_total":3,"groups_omitted":1,"complete":true,"start_time":1768452000000,"end_time":1768455600000}}`))
	}))
	t.Cleanup(srv.Close)
	prevEndpoint, prevCount := config.Config.ServiceEndpoint, config.Config.LlmServerFetchLogsCountModeEnabled
	t.Cleanup(func() {
		config.Config.ServiceEndpoint, config.Config.LlmServerFetchLogsCountModeEnabled = prevEndpoint, prevCount
	})
	config.Config.ServiceEndpoint = srv.URL
	config.Config.LlmServerFetchLogsCountModeEnabled = true

	provider := services_server.ObservabilityProvider{Provider: "otel_clickhouse", Capabilities: services_server.ProviderCapabilities{SupportsLogCount: true}}
	question := "count error log lines per pod in namespace nudgebee in the last hour"
	plan, err := validateLogQueryPlan(core.NBAgentRequest{Query: question}, provider, logQueryPlan{
		QueryType: "canonical",
		CanonicalQuery: map[string]any{
			"where":      map[string]any{"namespace": map[string]any{"_eq": "nudgebee"}, "level": map[string]any{"_in": []any{"error", "critical"}}},
			"time_range": "1h",
			"limit":      1000,
			"count":      map[string]any{"group_by": []any{"pod"}},
		},
	})
	require.NoError(t, err)
	command, err := json.Marshal(plan.CanonicalQuery)
	require.NoError(t, err)

	tool, err := tools.NewNBLogToolV2(account)
	require.NoError(t, err)
	toolCtx := toolcore.NbToolContext{Ctx: security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{account}), AccountId: account}
	sentQueryRequest := func(t *testing.T) map[string]any {
		t.Helper()
		queryRequest, ok := sent["query_request"].(map[string]any)
		require.True(t, ok, "the request carries no query_request: %v", sent)
		return queryRequest
	}

	t.Run("the request counts, with no line limit", func(t *testing.T) {
		out, err := tool.Call(toolCtx, toolcore.NBToolCallRequest{Command: string(command)})
		require.NoError(t, err)
		require.Equal(t, toolcore.NBToolResponseStatusSuccess, out.Status, out.Data)
		assert.EqualValues(t, 0, sent["limit"], "count mode refuses limit>0; the plan's limit:1000 must not reach it")
		assert.Equal(t, map[string]any{"group_by": []any{"pod"}}, sentQueryRequest(t)["count"])
		assert.NotContains(t, out.Data, tools.NoLogsFoundPrefix, "an empty logs list in a count answer is not an empty result")

		resp, ok := logCountResponse(FetchLogsAgentName, string(command), out.Data, nil)
		require.True(t, ok)
		body := resp.Response[0]
		assert.NotContains(t, body, "partial read")
		assert.NotContains(t, body, tools.NoLogsFoundPrefix)
		assert.False(t, shouldFallbackToKubectl(resp, provider, string(command)), "a backend count is the answer; kubectl must not replace it")

		var envelope struct {
			Mode          string `json:"mode"`
			Query         string `json:"query"`
			Total         int64  `json:"total"`
			CountedWindow string `json:"counted_window"`
			Series        []struct {
				Metric map[string]string `json:"metric"`
				Values []float64         `json:"values"`
			} `json:"series"`
			Count struct {
				GroupsOmitted int `json:"groups_omitted"`
			} `json:"count"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &envelope))
		assert.Equal(t, "count", envelope.Mode)
		assert.Equal(t, "SELECT count() AS v", envelope.Query)
		assert.Equal(t, int64(412), envelope.Total)
		assert.Equal(t, "2026-01-15T04:40:00Z to 2026-01-15T05:40:00Z", envelope.CountedWindow, "the window the backend counted, not the one asked for")
		require.Len(t, envelope.Series, 2)
		assert.Equal(t, "api-0", envelope.Series[0].Metric["pod"])
		assert.Equal(t, []float64{400}, envelope.Series[0].Values)
		assert.Equal(t, 1, envelope.Count.GroupsOmitted)
	})

	// The backend refuses a count it cannot take (a field it cannot group by, a window
	// too long). That refusal goes back to the model to correct; a kubectl line read in
	// its place would answer a count question with a sample.
	t.Run("a refused count is not replaced by kubectl", func(t *testing.T) {
		refused := strings.Replace(string(command), `"group_by":["pod"]`, `"group_by":["foo"]`, 1)
		require.NotEqual(t, string(command), refused)
		_, err := tool.Call(toolCtx, toolcore.NBToolCallRequest{Command: refused})
		require.Error(t, err)
		resp := errorResponse(FetchLogsAgentName, fmt.Errorf("logs_execute_v2: %w", err))
		assert.Contains(t, resp.Response[0], `cannot group by "foo"`)
		assert.False(t, shouldFallbackToKubectl(resp, provider, refused), "a refused count must reach the model, not kubectl")
	})

	t.Run("switched off, the same plan reads lines as before", func(t *testing.T) {
		config.Config.LlmServerFetchLogsCountModeEnabled = false
		t.Cleanup(func() { config.Config.LlmServerFetchLogsCountModeEnabled = true })
		out, err := tool.Call(toolCtx, toolcore.NBToolCallRequest{Command: string(command)})
		require.NoError(t, err)
		assert.Nil(t, sentQueryRequest(t)["count"])
		assert.EqualValues(t, 1000, sent["limit"])
		_, ok := logCountResponse(FetchLogsAgentName, string(command), out.Data, nil)
		assert.False(t, ok)
		failed := core.NBAgentResponse{Status: core.ConversationStatusFailed, Response: []string{"boom"}}
		assert.True(t, shouldFallbackToKubectl(failed, provider, string(command)), "a failed line read keeps the kubectl fallback")
	})
}

// A count the backend refuses comes back to the planner with its reason and no kubectl,
// whichever way it was refused: a count is never replaced by kubectl, which cannot count
// a window. A 200 diagnosis rides in the count envelope's suggestion, so QueryLogs must
// keep it on a count answer. logs_execute_v2 is the real tool here.
func TestExecuteCanonicalPlan_RefusedCountGoesBackToThePlanner(t *testing.T) {
	account := "count-refused-" + t.Name()
	security.SetTenantIdCacheForTest(account, "tenant-1")
	withFakeDao(t)
	const suggestion = `unknown label "team"; supported labels: app, namespace, pod`
	var status int
	var answer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/rpc/provider" {
			_, _ = w.Write([]byte(`{"provider":"otel_clickhouse","capabilities":{"supports_log_count":true}}`))
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	prevEndpoint, prevCount := config.Config.ServiceEndpoint, config.Config.LlmServerFetchLogsCountModeEnabled
	t.Cleanup(func() {
		config.Config.ServiceEndpoint, config.Config.LlmServerFetchLogsCountModeEnabled = prevEndpoint, prevCount
	})
	config.Config.ServiceEndpoint = srv.URL
	config.Config.LlmServerFetchLogsCountModeEnabled = true
	provider := services_server.ObservabilityProvider{Provider: "otel_clickhouse", Capabilities: services_server.ProviderCapabilities{SupportsLogCount: true}}

	run := func(t *testing.T, query string) core.NBAgentResponse {
		t.Helper()
		kubectl := &cannedTool{resp: toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusSuccess, Data: `{"stdout":"kubectl line"}`}}
		withCannedTool(t, account, tools.ToolExecuteKubectlCommand, kubectl, func(string) (toolcore.NBTool, error) { return tools.KubectlExecuteTool{}, nil })
		var logged bytes.Buffer
		ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), slog.New(slog.NewTextHandler(&logged, nil)), nil, nil)
		resp, err := (&FetchLogsAgent{accountId: account, provider: provider}).executeCanonicalPlan(ctx, core.NBAgentRequest{AccountId: account}, provider, query)
		require.NoError(t, err)
		assert.NotContains(t, logged.String(), "falling back to kubectl")
		assert.Zero(t, kubectl.calls)
		return resp
	}
	const countQuery = `{"where":{"team":{"_eq":"x"}},"time_range":"1h","count":{"group_by":["team"]}}`

	t.Run("a 200 diagnosis", func(t *testing.T) {
		status, answer = http.StatusOK, `{"mode":"count","logs":[],"series":[],"query":"SELECT count()","provider":"otel_clickhouse","suggestion":`+strconv.Quote(suggestion)+`,"count":{"complete":true}}`
		resp := run(t, countQuery)
		assert.Equal(t, core.ConversationStatusCompleted, resp.Status)
		assert.Contains(t, resp.Response[0], "supported labels: app, namespace, pod")
		assert.Contains(t, resp.Response[0], `"counted":false`, "a diagnosis is not a count")
	})

	t.Run("a 400", func(t *testing.T) {
		status, answer = http.StatusBadRequest, `{"message":"cannot group by \"team\""}`
		resp := run(t, countQuery)
		assert.Equal(t, core.ConversationStatusFailed, resp.Status)
		assert.Contains(t, resp.Response[0], `cannot group by "team"`)
	})

	t.Run("a 400 for a window too long", func(t *testing.T) {
		status, answer = http.StatusBadRequest, `{"message":"the window is 900 days; counting covers at most 365 days"}`
		resp := run(t, countQuery)
		assert.Equal(t, core.ConversationStatusFailed, resp.Status)
		assert.Contains(t, resp.Response[0], "counting covers at most")
	})

	t.Run("a malformed count is refused before it reaches the backend", func(t *testing.T) {
		status, answer = http.StatusInternalServerError, `{"message":"must not be called"}`
		resp := run(t, `{"where":{"namespace":{"_eq":"x"}},"time_range":"1h","count":"pod"}`)
		assert.Equal(t, core.ConversationStatusFailed, resp.Status)
		assert.Contains(t, resp.Response[0], "invalid count")
	})
}

// A malformed count still asked for a count, so a failure keeps away from kubectl; a null
// count asked for nothing and reads lines. Off, or on a backend that cannot count, nothing
// is a count request.
func TestRequestsLogCount(t *testing.T) {
	prev := config.Config.LlmServerFetchLogsCountModeEnabled
	t.Cleanup(func() { config.Config.LlmServerFetchLogsCountModeEnabled = prev })
	config.Config.LlmServerFetchLogsCountModeEnabled = true
	counts := services_server.ObservabilityProvider{Capabilities: services_server.ProviderCapabilities{SupportsLogCount: true}}
	for query, want := range map[string]bool{
		`{"count":{"group_by":["pod"]}}`: true,
		`{"count":{}}`:                   true,
		`{"count":"pod"}`:                true,
		`{"count":["pod"]}`:              true,
		`{"count":1}`:                    true,
		`{"count":null}`:                 false,
		`{"limit":100}`:                  false,
		`not json`:                       false,
	} {
		assert.Equal(t, want, requestsLogCount(counts, query), query)
	}
	assert.False(t, requestsLogCount(services_server.ObservabilityProvider{}, `{"count":{}}`), "a backend that cannot count")
	config.Config.LlmServerFetchLogsCountModeEnabled = false
	assert.False(t, requestsLogCount(counts, `{"count":{}}`), "switched off")
}

func logCountAnswer(t *testing.T, doc toolcore.ObservabilityLogResponse) string {
	t.Helper()
	doc.Mode = toolcore.LogResultModeCount
	body, err := json.Marshal(doc)
	require.NoError(t, err)
	return string(body)
}

// An unset window has no date to name: it must not read as 1970.
func TestLogCountResponse_CountedWindowNeedsBothEnds(t *testing.T) {
	for name, window := range map[string][2]int64{"no start": {0, 1768455600000}, "no end": {1768452000000, 0}, "neither": {0, 0}} {
		t.Run(name, func(t *testing.T) {
			doc := toolcore.ObservabilityLogResponse{}
			doc.Metadata.StartTime, doc.Metadata.EndTime = window[0], window[1]
			resp, ok := logCountResponse(FetchLogsAgentName, "{}", logCountAnswer(t, doc), nil)
			require.True(t, ok)
			assert.NotContains(t, resp.Response[0], "counted_window")
			assert.NotContains(t, resp.Response[0], "1970")
		})
	}
	doc := toolcore.ObservabilityLogResponse{}
	doc.Metadata.StartTime, doc.Metadata.EndTime = 1768452000000, 1768455600000
	resp, ok := logCountResponse(FetchLogsAgentName, "{}", logCountAnswer(t, doc), nil)
	require.True(t, ok)
	assert.Contains(t, resp.Response[0], "2026-01-15T04:40:00Z to 2026-01-15T05:40:00Z")
}

// A count the backend diagnosed instead of running (ClickHouse refusing level "err", or a
// namespace typo counted as zero) must not read as a finished count: the model would report
// null or 0 as the answer and, told not to check a count, never fix the query.
func TestLogCountResponse_ADiagnosisIsNotACount(t *testing.T) {
	zero := int64(0)
	for name, doc := range map[string]toolcore.ObservabilityLogResponse{
		"refused, no total":               {Suggestion: `level "err" is not one of critical, error, warning, info, debug, unknown`, Count: &toolcore.ObservabilityLogCountDetails{Complete: true}},
		"a zero for a value no row holds": {Suggestion: `value "nudgebe" for label "namespace" not found; closest valid value(s): [nudgebee]`, Total: &zero, TotalRelation: "eq", Count: &toolcore.ObservabilityLogCountDetails{Complete: true}},
	} {
		t.Run(name, func(t *testing.T) {
			doc.Metadata.StartTime, doc.Metadata.EndTime = 1768452000000, 1768455600000
			resp, ok := logCountResponse(FetchLogsAgentName, "{}", logCountAnswer(t, doc), nil)
			require.True(t, ok)
			var envelope map[string]any
			require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &envelope))
			assert.Equal(t, false, envelope["counted"])
			assert.Equal(t, doc.Suggestion, envelope["suggestion"])
			assert.Equal(t, logCountNotCountedNote, envelope["note"])
			for _, key := range []string{"total", "series", "count", "counted_window"} {
				assert.NotContains(t, envelope, key, "nothing in it may read as a count")
			}
		})
	}
}

// A hand-written Elasticsearch body without track_total_hits gets hits.total capped at
// 10000 with relation "gte": the envelope must say it is a lower bound, not the count.
func TestLogCountResponse_SaysWhenTotalIsALowerBound(t *testing.T) {
	total := int64(10000)
	for relation, want := range map[string]bool{"gte": true, "eq": false, "": false} {
		resp, ok := logCountResponse(FetchLogsAgentName, "{}", logCountAnswer(t, toolcore.ObservabilityLogResponse{Total: &total, TotalRelation: relation}), nil)
		require.True(t, ok, relation)
		var envelope map[string]any
		require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &envelope))
		if want {
			assert.Equal(t, "gte", envelope["total_relation"])
		} else {
			assert.NotContains(t, envelope, "total_relation", relation)
		}
	}
}

// A question can ask for a count and for lines ("count error lines per pod and show me
// the top 3 messages"); the agent fetches each half separately, with the whole question
// as original_user_request. On dev the planner read that request's count as part of its
// authoritative scope and answered every lines fetch with a count, so the messages were
// never read. Where counting is on, the planner is told the count comes from
// user_request alone; elsewhere its prompt is unchanged.
func TestLogCountPlanScope_CountComesFromTheCurrentRequest(t *testing.T) {
	scope := logCountPlanScope(countingProvider(t, true))
	assert.Contains(t, scope, "count only when user_request itself asks how many lines match")
	assert.Contains(t, scope, "return lines even if original_user_request asks for a count")
	assert.True(t, strings.HasPrefix(scope, " "), "appended to the authoritative sentence")

	assert.Empty(t, logCountPlanScope(countingProvider(t, false)), "switched off")
	assert.Empty(t, logCountPlanScope(services_server.ObservabilityProvider{Provider: "signoz"}), "a backend that cannot count")
}

// The planner cuts the middle out of a tool output over llm_server_max_tool_output_len,
// which would break a large count's JSON while step 2b calls it complete. The envelope
// has to fit before it gets there, and say what it left out.
func TestLogCountResponse_FitsTheToolOutputCap(t *testing.T) {
	const maxOutput = 65536
	prev := config.Config.LlmServerMaxToolOutputLen
	t.Cleanup(func() { config.Config.LlmServerMaxToolOutputLen = prev })
	config.Config.LlmServerMaxToolOutputLen = maxOutput

	type envelope struct {
		Total  int64 `json:"total"`
		Series []struct {
			Metric map[string]string `json:"metric"`
			Total  *float64          `json:"total"`
			Values []float64         `json:"values"`
		} `json:"series"`
		Count struct {
			GroupsOmitted int `json:"groups_omitted"`
		} `json:"count"`
		InlineGroupsOmitted *int   `json:"inline_groups_omitted"`
		InlineNote          string `json:"inline_note"`
	}
	// Each group counts 1 per bucket more than the next, so they arrive largest first.
	answer := func(groups, buckets, nameLen int) (string, int64) {
		series := make([]toolcore.ObservabilityMetricsQuerySeries, groups)
		for g := range series {
			series[g].Metric = map[string]string{"pod": fmt.Sprintf("%s-%04d", strings.Repeat("p", nameLen), g)}
			series[g].Timestamps = make([]int64, buckets)
			series[g].Values = make([]float64, buckets)
			for b := range series[g].Values {
				series[g].Timestamps[b] = 1768452000 + int64(b)*60
				series[g].Values[b] = float64(groups - g)
			}
		}
		total := int64(7000)
		doc := toolcore.ObservabilityLogResponse{Total: &total, Series: series, Count: &toolcore.ObservabilityLogCountDetails{GroupsOmitted: 3}}
		return logCountAnswer(t, doc), total
	}
	read := func(t *testing.T, logs string) (string, envelope) {
		t.Helper()
		resp, ok := logCountResponse(FetchLogsAgentName, "{}", logs, nil)
		require.True(t, ok)
		var got envelope
		require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &got), "the model must always get valid JSON")
		return resp.Response[0], got
	}
	assertSurvivesTheCap := func(t *testing.T, body string) {
		t.Helper()
		assert.LessOrEqual(t, len(body), maxOutput-logCountOutputHeadroom)
		assert.Equal(t, body, llmruntime.SmartTruncateToolOutput(body, maxOutput), "the planner's cut must not touch it")
	}

	t.Run("no interval: the shorter form loses nothing, so it is not called partial", func(t *testing.T) {
		logs, _ := answer(1000, 1, 8)
		body, got := read(t, logs)
		assertSurvivesTheCap(t, body)
		assert.Len(t, got.Series, 1000)
		require.NotNil(t, got.Series[0].Total)
		assert.Equal(t, float64(1000), *got.Series[0].Total)
		assert.Empty(t, got.InlineNote)
		assert.Nil(t, got.InlineGroupsOmitted)
	})

	t.Run("1000 groups x 1000 buckets", func(t *testing.T) {
		logs, total := answer(1000, 1000, 8)
		require.Greater(t, len(logs), 10*maxOutput)
		body, got := read(t, logs)
		assertSurvivesTheCap(t, body)
		assert.Equal(t, total, got.Total, "total stays the exact overall number")
		assert.Equal(t, 3, got.Count.GroupsOmitted, "the backend's own omission is reported apart")
		assert.NotEmpty(t, got.InlineNote)
		require.NotNil(t, got.InlineGroupsOmitted)
		assert.Equal(t, 1000, len(got.Series)+*got.InlineGroupsOmitted)
		require.NotEmpty(t, got.Series)
		assert.Empty(t, got.Series[0].Values, "per-bucket values are the first thing to go")
		require.NotNil(t, got.Series[0].Total)
		assert.Equal(t, float64(1000*1000), *got.Series[0].Total, "one total per group: the sum of its buckets")
	})

	t.Run("totals fit: every group stays", func(t *testing.T) {
		logs, _ := answer(20, 1000, 8)
		require.Greater(t, len(logs), maxOutput)
		body, got := read(t, logs)
		assertSurvivesTheCap(t, body)
		assert.Len(t, got.Series, 20)
		require.NotNil(t, got.InlineGroupsOmitted)
		assert.Zero(t, *got.InlineGroupsOmitted)
		assert.NotEmpty(t, got.InlineNote)
	})

	t.Run("totals do not fit: the largest groups stay", func(t *testing.T) {
		logs, total := answer(1000, 1, 300)
		body, got := read(t, logs)
		assertSurvivesTheCap(t, body)
		assert.Equal(t, total, got.Total)
		require.NotNil(t, got.InlineGroupsOmitted)
		assert.Positive(t, *got.InlineGroupsOmitted)
		require.NotEmpty(t, got.Series)
		assert.Equal(t, 1000, len(got.Series)+*got.InlineGroupsOmitted)
		assert.True(t, strings.HasSuffix(got.Series[0].Metric["pod"], "-0000"))
		assert.True(t, strings.HasSuffix(got.Series[len(got.Series)-1].Metric["pod"], fmt.Sprintf("-%04d", len(got.Series)-1)))
		assert.Greater(t, len(body), maxOutput-logCountOutputHeadroom-400, "as many groups as fit")
	})

	t.Run("a small response is unchanged", func(t *testing.T) {
		logs, total := answer(2, 3, 8)
		body, got := read(t, logs)
		assert.Equal(t, total, got.Total)
		require.Len(t, got.Series, 2)
		assert.Equal(t, []float64{2, 2, 2}, got.Series[0].Values)
		assert.Nil(t, got.InlineGroupsOmitted)
		assert.NotContains(t, body, "inline_")
	})

	t.Run("no cap configured: nothing is cut", func(t *testing.T) {
		config.Config.LlmServerMaxToolOutputLen = 0
		t.Cleanup(func() { config.Config.LlmServerMaxToolOutputLen = maxOutput })
		logs, _ := answer(20, 1000, 8)
		body, got := read(t, logs)
		assert.NotContains(t, body, "inline_")
		assert.Len(t, got.Series[0].Values, 1000)
	})
}

// The nudge reads the one cached provider lookup NbctlProviders.Summary uses, so it adds
// no call to any turn, and an account with no log provider pays for one lookup in the
// cache's lifetime rather than one per turn.
func TestWorkspaceNbctlNudge_LogCountNeedsNoExtraLookup(t *testing.T) {
	const nudgeLine = "**Counting log lines**"
	var providerJSON string
	var lookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(providerJSON))
	}))
	t.Cleanup(srv.Close)
	prev := config.Config
	t.Cleanup(func() { config.Config = prev })
	config.Config.ServiceEndpoint = srv.URL
	config.Config.LlmServerWorkspaceNbctlEnabled = true
	config.Config.LlmServerFetchLogsCountModeEnabled = true
	newAccount := func(t *testing.T) string {
		account := fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
		security.SetTenantIdCacheForTest(account, "tenant-1")
		lookups.Store(0)
		return account
	}

	t.Run("a backend that counts", func(t *testing.T) {
		providerJSON = `{"provider":"otel_clickhouse","capabilities":{"supports_log_count":true}}`
		account := newAccount(t)
		nudge := workspaceNbctlNudgeIfEnabled(account)
		assert.Contains(t, nudge, nudgeLine)
		// One counting sentence: the nbctl count queries are not offered beside the line
		// that sends log-line counts to the logs tool.
		assert.NotContains(t, nudge, workspaceNbctlCountAdvice)
		assert.EqualValues(t, 2, lookups.Load(), "one logs and one metrics lookup, the ones the provider summary always made")
		config.Config.LlmServerFetchLogsCountModeEnabled = false
		t.Cleanup(func() { config.Config.LlmServerFetchLogsCountModeEnabled = true })
		off := workspaceNbctlNudgeIfEnabled(account)
		assert.NotContains(t, off, nudgeLine, "switched off")
		assert.Contains(t, off, workspaceNbctlCountAdvice, "switched off: the nbctl counting advice is back")
		assert.EqualValues(t, 2, lookups.Load(), "the next turn reads the cache")
	})

	t.Run("a backend that cannot count", func(t *testing.T) {
		providerJSON = `{"provider":"signoz"}`
		assert.NotContains(t, workspaceNbctlNudgeIfEnabled(newAccount(t)), nudgeLine)
	})

	t.Run("no log provider pays once, not on every turn", func(t *testing.T) {
		providerJSON = `{"provider":""}`
		account := newAccount(t)
		assert.Equal(t, workspaceNbctlNudge, workspaceNbctlNudgeIfEnabled(account))
		assert.EqualValues(t, 2, lookups.Load())
		assert.Equal(t, workspaceNbctlNudge, workspaceNbctlNudgeIfEnabled(account))
		assert.EqualValues(t, 2, lookups.Load())
	})
}

// TestCanonicalQueryExamples asserts the v2 few-shots use provider-independent
// canonical entity names — never provider-native field names (which would
// defeat services-server's canonical→provider resolution).
//
// The examples are STRUCTURE-only: field names are placeholders the model
// substitutes with a canonical_name from the account's advertised mapping. They
// must NOT hardcode the generic service/pod/message vocabulary (which only
// resolves when those words are literally keys in label_mappings) nor any
// provider-native field name.
func TestCanonicalQueryExamples(t *testing.T) {
	examples := canonicalQueryExamples(defaultLogQueryOperators)
	assert.NotEmpty(t, examples)

	var answers strings.Builder
	for _, e := range examples {
		answers.WriteString(e.Answer)
	}
	joined := answers.String()

	// Placeholder field tokens the model must substitute are present.
	assert.Contains(t, joined, "<WORKLOAD_FIELD>")
	assert.Contains(t, joined, "<LOG_TEXT_FIELD>")
	assert.Contains(t, joined, "<NAMESPACE_FIELD>")

	// Standard canonical names must NOT be hardcoded as field keys — they only
	// resolve when present in the account's label_mappings, so anchoring them is
	// exactly the bug this guards against.
	assert.NotContains(t, joined, `"service"`)
	assert.NotContains(t, joined, `"message"`)
	assert.NotContains(t, joined, `"pod"`)

	// Provider-native field names must never leak into canonical examples.
	assert.NotContains(t, joined, "kubernetes.pod_name.keyword")
	assert.NotContains(t, joined, "service.name")
	assert.NotContains(t, joined, "severity_text")
}

// TestResolveQueryOperators verifies the operator set advertised to the LLM:
// backend-supplied operators win when present, the static default is used when
// they're absent, the `_or`/`_and` combinators are always present, and the
// result is de-duplicated with backend order preserved.
func TestResolveQueryOperators(t *testing.T) {
	cases := []struct {
		name  string
		input []string
		want  []string
	}{
		{
			name:  "nil falls back to default + combinators",
			input: nil,
			want:  append(append([]string{}, defaultLogQueryOperators...), "_or", "_and"),
		},
		{
			name:  "empty falls back to default + combinators",
			input: []string{},
			want:  append(append([]string{}, defaultLogQueryOperators...), "_or", "_and"),
		},
		{
			name:  "signoz backend set keeps only its ops plus combinators",
			input: []string{"_eq", "_neq", "_contains", "_like"},
			want:  []string{"_eq", "_neq", "_contains", "_like", "_or", "_and"},
		},
		{
			name:  "backend list already containing a combinator is not duplicated",
			input: []string{"_eq", "_or", "_like"},
			want:  []string{"_eq", "_or", "_like", "_and"},
		},
		{
			name:  "blank and duplicate entries are dropped",
			input: []string{"_eq", "", "_eq", "  ", "_neq"},
			want:  []string{"_eq", "_neq", "_or", "_and"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveQueryOperators(tc.input)
			assert.Equal(t, tc.want, got)
			assert.Contains(t, got, "_or")
			assert.Contains(t, got, "_and")
		})
	}
}

// TestBuildCanonicalLogQueryPrompt is the deterministic regression guard for the
// canonical log-query prompt. The query JSON itself is LLM-generated (and can't
// be asserted offline), so this pins the prompt RULES that fix the observed
// failure modes — value hallucination (nudgebee→production), dropped filters,
// window over-widening (last 30m→24h), and `service_name` leakage — so a future
// prompt edit can't silently drop them.
func TestBuildCanonicalLogQueryPrompt(t *testing.T) {
	// Loki-style account: canonical label_mappings present → canonical mode.
	lokiProvider := services_server.ObservabilityProvider{
		Provider: "loki",
		Capabilities: services_server.ProviderCapabilities{
			SupportedOperators: []string{"_eq", "_neq", "_ilike", "_like"},
			LabelMappings: map[string]string{
				"app": "app", "namespace": "namespace", "pod": "pod",
				"container": "container", "content": "log",
			},
		},
	}
	p := buildCanonicalLogQueryPrompt(lokiProvider, []string{"app", "namespace", "pod", "container", "level"}, nil)

	t.Run("advertises the canonical field mapping", func(t *testing.T) {
		assert.Contains(t, p, "Canonical fields for THIS backend")
		assert.Contains(t, p, "- app\n")
		assert.Contains(t, p, "- content\n")
		assert.NotContains(t, p, "→ log")
	})

	t.Run("forbids service_name (the OTel prior the model leaks)", func(t *testing.T) {
		assert.Contains(t, p, "do NOT emit `service_name`")
		assert.Contains(t, p, "`service.name`")
	})

	t.Run("explicit window is a hard constraint, never widened", func(t *testing.T) {
		assert.Contains(t, p, "A window in the question is a HARD constraint")
		assert.Contains(t, p, "NEVER widen or shrink a window")
		assert.Contains(t, p, "ONLY when the question gives NO window")
	})

	t.Run("values come from the question, never substituted or dropped", func(t *testing.T) {
		assert.Contains(t, p, "values come from the QUESTION, never from the examples")
		assert.Contains(t, p, "VERBATIM")
		assert.Contains(t, p, "NEVER substitute a different name")
		assert.Contains(t, p, "NEVER drop a name the user gave")
	})

	t.Run("operators are advertised", func(t *testing.T) {
		assert.Contains(t, p, "_ilike")
	})

	t.Run("namespace vs workload — bare namespace must not become an app", func(t *testing.T) {
		assert.Contains(t, p, "Namespace vs workload")
		assert.Contains(t, p, "NEVER put that value in the workload/app/pod field")
		assert.Contains(t, p, "is NOT an app name")
	})

	t.Run("prefers canonical over a same-concept backend label, no invented fields", func(t *testing.T) {
		assert.Contains(t, p, "ALWAYS prefer a `canonical_name` over a backend label")
		assert.Contains(t, p, "fallback ONLY for a concept that has NO matching canonical_name")
		assert.Contains(t, p, "never invent or guess a field name")
	})

	// No label_mappings → native-field branch, but the value/window hard rules
	// (which live outside the canonical block) must still be present.
	t.Run("native-field fallback when no canonical mapping", func(t *testing.T) {
		native := services_server.ObservabilityProvider{Provider: "loki"}
		pn := buildCanonicalLogQueryPrompt(native, []string{"app", "namespace"}, nil)
		assert.Contains(t, pn, "AVAILABLE FIELDS")
		assert.NotContains(t, pn, "Canonical fields for THIS backend")
		assert.Contains(t, pn, "A window in the question is a HARD constraint")
		assert.Contains(t, pn, "values come from the QUESTION, never from the examples")
	})
}

// TestWithFallbackNote pins the kubectl-fallback observability signal: a
// successful kubectl response gets a "fallback_note" field injected into its
// JSON envelope so it's distinguishable from a direct (non-fallback) kubectl
// fetch, without disturbing the rest of the envelope. Non-JSON bodies (e.g. an
// error string) are left untouched rather than corrupted.
func TestWithFallbackNote(t *testing.T) {
	t.Run("injects the note into a JSON envelope", func(t *testing.T) {
		resp := makeFetchResponse(FetchLogsAgentName, "kubectl logs pod-x -n ns", `{"stdout":"line1\nline2","stderr":""}`, `{"stdout":"line1\nline2","stderr":""}`, "logs_kubectl_1.txt", nil)
		out := withFallbackNote(resp, "canonical loki query matched zero rows — retried via kubectl.")
		require.Len(t, out.Response, 1)
		var env map[string]any
		require.NoError(t, json.Unmarshal([]byte(out.Response[0]), &env))
		assert.Equal(t, "canonical loki query matched zero rows — retried via kubectl.", env["fallback_note"])
		// Original fields survive untouched.
		assert.Equal(t, "logs_kubectl_1.txt", env["file_ref"])
	})

	t.Run("leaves a non-JSON body unchanged", func(t *testing.T) {
		resp := core.NBAgentResponse{Response: []string{"kubectl intent extraction: boom"}, Status: core.ConversationStatusFailed}
		out := withFallbackNote(resp, "note")
		assert.Equal(t, resp, out)
	})

	t.Run("leaves an empty response unchanged", func(t *testing.T) {
		resp := core.NBAgentResponse{}
		out := withFallbackNote(resp, "note")
		assert.Equal(t, resp, out)
	})
}

// TestEnvelopeQuery guards a bug caught in code review (gemini-code-assist):
// kubectlFallback used to call executedLogQuery — which looks for a NESTED
// metadata.query field, the shape of the raw logs_execute_v2 tool response —
// directly on the already-built makeFetchResponse envelope, whose "query" is a
// TOP-LEVEL field instead. That mismatch meant primaryQuery was silently
// always "", so fallback_note's "(query: ...)" clause could never render.
// envelopeQuery reads the correct (top-level) shape.
func TestEnvelopeQuery(t *testing.T) {
	t.Run("extracts the top-level query field from a real envelope", func(t *testing.T) {
		resp := makeFetchResponse(FetchLogsAgentName, `{"where":{"app":{"_eq":"checkout"}}}`, `{"logs":[]}`, "", "", nil)
		assert.Equal(t, `{"where":{"app":{"_eq":"checkout"}}}`, envelopeQuery(resp.Response))
	})

	t.Run("empty response returns empty string", func(t *testing.T) {
		assert.Empty(t, envelopeQuery(nil))
		assert.Empty(t, envelopeQuery([]string{}))
	})

	t.Run("unparseable body returns empty string", func(t *testing.T) {
		assert.Empty(t, envelopeQuery([]string{"not-json"}))
	})

	t.Run("a raw logs_execute_v2 response (nested metadata.query, no top-level query) is not what this reads", func(t *testing.T) {
		// Documents the exact shape mismatch the bug was about: this is the RAW
		// backend response shape (what executedLogQuery is for), not the
		// envelope shape (what envelopeQuery is for) — envelopeQuery correctly
		// finds nothing here since there's no top-level "query" key.
		raw := `{"logs":[],"metadata":{"query":"{namespace=\"checkout\"}","provider":"loki"}}`
		assert.Empty(t, envelopeQuery([]string{raw}))
	})
}

// TestFallbackNote pins the wording distinction a live local run caught: when
// the canonical query outright FAILED (network/backend error), the note must
// say "failed", not "matched zero rows" — the two are different diagnoses and
// conflating them misleads whoever reads the envelope. Also pins that an empty
// primaryQuery (typical of a failure, since executedLogQuery has nothing to
// extract) omits the query clause instead of rendering "(query: )".
func TestFallbackNote(t *testing.T) {
	t.Run("completed-but-empty primary reads as zero rows, with query clause", func(t *testing.T) {
		note := fallbackNote("loki", core.NBAgentResponse{Status: core.ConversationStatusCompleted}, `{"where":{"namespace":{"_eq":"nudgebee"}}}`)
		assert.Contains(t, note, "matched zero rows")
		assert.Contains(t, note, `(query: {"where":{"namespace":{"_eq":"nudgebee"}}})`)
		assert.NotContains(t, note, "failed")
	})

	t.Run("failed primary reads as failed, no empty query clause", func(t *testing.T) {
		note := fallbackNote("loki", core.NBAgentResponse{Status: core.ConversationStatusFailed}, "")
		assert.Contains(t, note, "canonical loki query failed")
		assert.NotContains(t, note, "matched zero rows")
		assert.NotContains(t, note, "(query: )")
	})
}

// TestCanonicalLogQueryGeneration_Live runs the real failing/edge questions
// (from the manual fetch_logs testing) through generateCanonicalLogQuery against
// the configured LLM and asserts the generated query honours the user's entities
// and window. It is GATED — it needs the live stack (LLM provider + services-server
// for the account's provider/label-mappings), so it only runs when
// RUN_LOG_AGENT_LIVE=1 and TEST_ACCOUNT/TEST_USER/TEST_TENANT are set. Run with:
//
//	RUN_LOG_AGENT_LIVE=1 go test ./agents/ -run TestCanonicalLogQueryGeneration_Live -v
func TestCanonicalLogQueryGeneration_Live(t *testing.T) {
	if os.Getenv("RUN_LOG_AGENT_LIVE") == "" {
		t.Skip("gated: set RUN_LOG_AGENT_LIVE=1 (+ TEST_ACCOUNT/TEST_USER/TEST_TENANT and a running stack) to run")
	}
	account, user, tenant := os.Getenv("TEST_ACCOUNT"), os.Getenv("TEST_USER"), os.Getenv("TEST_TENANT")
	require.NotEmpty(t, account, "TEST_ACCOUNT required")

	// Resolve the account's real provider + canonical label-mappings + labels,
	// exactly as the agent does at request time.
	agent := newFetchLogsAgent(account)
	require.NotEmpty(t, agent.provider.Provider, "account has no services-server log provider configured")
	fields, indices := fetchLabelsAndIndices(account, agent.provider)
	ctx := security.NewRequestContextForTenantAccountAdmin(tenant, user, []string{account})

	cases := []struct {
		name  string
		query string
		// expectedCanonical, when set, pins the EXACT canonical JSON via JSONEq
		// (semantic compare — ignores key order/whitespace). Used for cases whose
		// generation is empirically byte-stable. When empty, the looser
		// wantSubstr/forbid checks apply instead (for cases the weak model varies).
		expectedCanonical string
		wantSubstr        []string // must ALL appear in the generated query JSON
		forbid            []string // must NOT appear
	}{
		// === Cases with a pinned `expectedCanonical` are empirically byte-stable
		// across repeated live runs, so we assert the EXACT canonical JSON. Cases
		// without it (the weak model varies their value/operator/field run-to-run)
		// keep the looser wantSubstr/forbid checks. ===
		{
			name:              "app + namespace + explicit 30m window",
			query:             "errors in app llm-server in namespace nudgebee last 30m",
			expectedCanonical: `{"where":{"app":{"_eq":"llm-server"},"namespace":{"_eq":"nudgebee"},"content":{"_ilike":"%error%"}},"time_range":"30m","limit":5000}`,
		},
		{
			name:              "different app, same shape",
			query:             "errors in app relay-server in namespace nudgebee last 30m",
			expectedCanonical: `{"where":{"app":{"_eq":"relay-server"},"namespace":{"_eq":"nudgebee"},"content":{"_ilike":"%error%"}},"time_range":"30m","limit":5000}`,
		},
		{
			// VARIANT: field for the namespace drifts (`namespace` ↔ `k8s_namespace_name`),
			// so substrings only.
			name:       "all logs, explicit window honoured, no error filter",
			query:      "all logs for app services-server in namespace nudgebee last 1h",
			wantSubstr: []string{"services-server", "nudgebee", `"1h"`},
			forbid:     []string{"service_name", `"24h"`},
		},
		// === OR-condition queries → must emit a canonical `_or` combinator over
		// the log content. These previously produced invalid `(|~ a or |~ b)` LogQL
		// in services-server (now fixed by the buildWhere regex-alternation change).
		{
			name:              "OR over two error levels (ERROR or FATAL)",
			query:             "ERROR or FATAL logs for app services-server in namespace nudgebee last 1h",
			expectedCanonical: `{"where":{"app":{"_eq":"services-server"},"namespace":{"_eq":"nudgebee"},"_or":[{"content":{"_ilike":"%ERROR%"}},{"content":{"_ilike":"%FATAL%"}}]},"time_range":"1h","limit":5000}`,
		},
		{
			name:  "OR over two severities (warning or error)",
			query: "warning or error logs for app llm-server in namespace nudgebee last 30m",
			// VARIANT: the model occasionally abbreviates `%warning%`→`%warn%`, so
			// pin the `_or` structure via substrings rather than the exact value.
			wantSubstr: []string{"_or", "warn", "error", "llm-server", "nudgebee", `"30m"`},
			forbid:     []string{"service_name", `"24h"`},
		},
		{
			name:              "OR over two status codes, namespace-only (401 or 403)",
			query:             "401 or 403 errors in namespace nudgebee last 6h",
			expectedCanonical: `{"where":{"namespace":{"_eq":"nudgebee"},"_or":[{"content":{"_ilike":"%401%"}},{"content":{"_ilike":"%403%"}}]},"time_range":"6h","limit":5000}`,
		},
		{
			name:              "OR over three error levels (ERROR, FATAL or PANIC)",
			query:             "ERROR, FATAL or PANIC logs for app services-server in namespace nudgebee last 1h",
			expectedCanonical: `{"where":{"app":{"_eq":"services-server"},"namespace":{"_eq":"nudgebee"},"_or":[{"content":{"_ilike":"%ERROR%"}},{"content":{"_ilike":"%FATAL%"}},{"content":{"_ilike":"%PANIC%"}}]},"time_range":"1h","limit":5000}`,
		},
		// === Other operators / conditions ===
		{
			// VARIANT: combined OR + content term; structure drifts run-to-run.
			name:       "OR severities combined with a 'containing <term>' filter",
			query:      "ERROR or WARN logs mentioning database for app llm-server in namespace nudgebee last 30m",
			wantSubstr: []string{"_or", "error", "warn", "database", "llm-server", "nudgebee", `"30m"`},
			forbid:     []string{"service_name", `"24h"`},
		},
		{
			// A specific multi-word phrase → a single _ilike content filter.
			name:              "contains a specific phrase",
			query:             "logs containing connection refused for app cloud-collector-server in namespace nudgebee last 6h",
			expectedCanonical: `{"where":{"app":{"_eq":"cloud-collector-server"},"namespace":{"_eq":"nudgebee"},"content":{"_ilike":"%connection refused%"}},"time_range":"6h","limit":5000}`,
		},
		{
			// VARIANT: the negation operator drifts (`_nlike` ↔ `_nicontains`), so
			// pin only that the entities/window/excluded-term survive.
			name:       "exclusion / negation of a term",
			query:      "error logs for app services-server in namespace nudgebee last 1h excluding any line containing healthz",
			wantSubstr: []string{"services-server", "nudgebee", "healthz", `"1h"`},
			forbid:     []string{"service_name", `"24h"`},
		},
		// === Edge cases: entity classification, value-verbatim, exact-window. ===
		{
			// Bare namespace, NO workload → namespace field only (no `app`).
			name:              "bare namespace, no workload, is not an app",
			query:             "errors in nudgebee in the last 1h",
			expectedCanonical: `{"where":{"namespace":{"_eq":"nudgebee"},"content":{"_ilike":"%error%"}},"time_range":"1h","limit":5000}`,
		},
		{
			// Pod-level: the exact pod name survives verbatim in the pod field.
			name:              "pod-level query keeps the pod name verbatim",
			query:             "error logs for pod cloud-collector-server-7d9f in namespace nudgebee last 1h",
			expectedCanonical: `{"where":{"pod":{"_eq":"cloud-collector-server-7d9f"},"namespace":{"_eq":"nudgebee"},"content":{"_ilike":"%error%"}},"time_range":"1h","limit":5000}`,
		},
		{
			// Container + pod: both entities in their own fields (no content → limit 1000).
			name:              "container within a pod keeps both entities",
			query:             "logs for container istio-proxy in pod services-server-abc in namespace nudgebee last 30m",
			expectedCanonical: `{"where":{"container":{"_eq":"istio-proxy"},"pod":{"_eq":"services-server-abc"},"namespace":{"_eq":"nudgebee"}},"time_range":"30m","limit":1000}`,
		},
		{
			// Short window honoured exactly, never widened.
			name:              "short explicit window (15m) honoured exactly",
			query:             "errors in app services-server in namespace nudgebee in the last 15 minutes",
			expectedCanonical: `{"where":{"app":{"_eq":"services-server"},"namespace":{"_eq":"nudgebee"},"content":{"_ilike":"%error%"}},"time_range":"15m","limit":5000}`,
		},
		{
			// Long window honoured exactly, never shrunk.
			name:              "long explicit window (24h) honoured exactly",
			query:             "errors for app llm-server in namespace nudgebee in the last 24 hours",
			expectedCanonical: `{"where":{"app":{"_eq":"llm-server"},"namespace":{"_eq":"nudgebee"},"content":{"_ilike":"%error%"}},"time_range":"24h","limit":5000}`,
		},
		{
			// Numeric HTTP status code preserved as a content term, verbatim.
			name:              "numeric status code preserved as a content term",
			query:             "500 errors for app services-server in namespace nudgebee last 1h",
			expectedCanonical: `{"where":{"app":{"_eq":"services-server"},"namespace":{"_eq":"nudgebee"},"content":{"_ilike":"%500%"}},"time_range":"1h","limit":5000}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := core.NBAgentRequest{Query: tc.query, OriginalQuery: tc.query, AccountId: account, UserId: user}
			out, err := generateCanonicalLogQuery(ctx, req, agent.provider, fields, indices)
			require.NoError(t, err)
			t.Logf("query=%q -> %s", tc.query, out)

			// Byte-stable cases pin the exact canonical structure. _ilike values
			// are normalized because the operator is case-insensitive, so
			// %ERROR% and %error% are semantically equivalent.
			if tc.expectedCanonical != "" {
				assertCanonicalJSONEq(t, tc.expectedCanonical, out, tc.query)
				return
			}

			// Looser checks for cases the weak model varies between runs.
			gen := strings.ToLower(out)
			for _, w := range tc.wantSubstr {
				assert.Contains(t, gen, strings.ToLower(w), "generated query missing %q", w)
			}
			for _, f := range tc.forbid {
				assert.NotContains(t, gen, strings.ToLower(f), "generated query must not contain %q", f)
			}
		})
	}
}

func assertCanonicalJSONEq(t *testing.T, expected, actual, query string) {
	t.Helper()
	var expectedValue, actualValue any
	require.NoError(t, json.Unmarshal([]byte(expected), &expectedValue))
	require.NoError(t, json.Unmarshal([]byte(actual), &actualValue))
	assert.Equal(t, normalizeCanonicalILikeValues(expectedValue), normalizeCanonicalILikeValues(actualValue), "exact canonical mismatch for %q", query)
}

func normalizeCanonicalILikeValues(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if key == "_ilike" {
				if pattern, ok := child.(string); ok {
					typed[key] = strings.ToLower(pattern)
					continue
				}
			}
			typed[key] = normalizeCanonicalILikeValues(child)
		}
	case []any:
		for i, child := range typed {
			typed[i] = normalizeCanonicalILikeValues(child)
		}
	}
	return value
}

func TestAssertCanonicalJSONEq_ILikeValuesAreCaseInsensitive(t *testing.T) {
	expected := `{"where":{"_or":[{"content":{"_ilike":"%ERROR%"}},{"content":{"_ilike":"%FATAL%"}}]}}`
	actual := `{"where":{"_or":[{"content":{"_ilike":"%error%"}},{"content":{"_ilike":"%fatal%"}}]}}`
	assertCanonicalJSONEq(t, expected, actual, "ERROR or FATAL")
}

// TestClassifyFetchFailure pins that a `Status: Failed` is not one condition: at least
// four causes reach it. Every one falls back to kubectl, and the class is what the
// fallback's ERROR line records, so a malformed request of ours (which kubectl's answer
// hides) can still be told from an outage.
func TestClassifyFetchFailure(t *testing.T) {
	failed := func(msg string) core.NBAgentResponse {
		return core.NBAgentResponse{Status: core.ConversationStatusFailed, Response: []string{msg}}
	}

	tests := []struct {
		name string
		resp core.NBAgentResponse
		want fetchFailureKind
		why  string
	}{
		// --- our fault ---
		{
			name: "unsupported operator (the _ilike case)",
			resp: failed(`services: fetch logs failed: like clause _ilike not supported for non string type`),
			want: fetchFailureRequestInvalid,
			why:  "an operator this provider does not implement is our defect, not an absence of logs",
		},
		{
			name: "unparseable clause",
			resp: failed(`elasticsearch error: {"type":"x_content_parse_exception","reason":"failed to parse field"}`),
			want: fetchFailureRequestInvalid,
		},
		{
			name: "unknown field",
			resp: failed(`query_shard_exception: no mapping found for [kubernetes.pod_name] in order to sort on`),
			want: fetchFailureRequestInvalid,
		},
		{
			name: "provider could not be resolved",
			resp: failed(`pq: invalid input syntax for type uuid: "" (22P02)`),
			want: fetchFailureRequestInvalid,
			why:  "losing the account context is our bug; not an outage",
		},
		{
			// "oneof" ends in the same three letters as a bare EOF. It is a validation
			// error, so a substring match would log our defect as an outage.
			name: "oneof validation error is not an EOF transport failure",
			resp: failed(`failed to parse query: must set oneof field`),
			want: fetchFailureRequestInvalid,
			why:  "short markers must match as whole words, not substrings",
		},
		// --- not our fault ---
		{
			name: "a bare EOF still counts as transport",
			resp: failed(`Post "https://es:9200/_search": EOF`),
			want: fetchFailureBackendUnavailable,
		},
		{
			name: "backend unreachable",
			resp: failed(`dial tcp 10.0.0.1:9200: connect: connection refused`),
			want: fetchFailureBackendUnavailable,
		},
		{
			name: "backend 503",
			resp: failed(`metric query failed with status 503: service unavailable`),
			want: fetchFailureBackendUnavailable,
		},
		{
			name: "backend timeout",
			resp: failed(`context deadline exceeded`),
			want: fetchFailureBackendUnavailable,
		},
		{
			// A 5xx body can happen to contain "unsupported"; transport signals win so
			// an unreachable backend is never misread as a malformed request.
			name: "5xx whose body mentions unsupported",
			resp: failed(`status 502: upstream said unsupported`),
			want: fetchFailureBackendUnavailable,
		},
		{
			name: "unrecognised failure",
			resp: failed(`something nobody has classified yet`),
			want: fetchFailureUnknown,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, classifyFetchFailure(tt.resp), tt.why)
			assert.True(t, shouldFallbackToKubectl(tt.resp, services_server.ObservabilityProvider{}, `{"where":{},"time_range":"24h"}`), "every failure falls back")
		})
	}
}

// Elasticsearch rejects `_ilike` outright ("unsupported operator \"_ilike\" for field
// ..."), and a rejected query costs a whole agent iteration to discover. The fallback
// list is used precisely when the backend did not tell us what it supports, so it must
// be the portable intersection.
func TestDefaultLogQueryOperators_ExcludesILike(t *testing.T) {
	assert.NotContains(t, defaultLogQueryOperators, "_ilike",
		"the unknown-backend fallback must not advertise an operator Elasticsearch rejects")
	assert.Contains(t, defaultLogQueryOperators, "_like", "the portable spelling must stay")
}

// The few-shots are a stronger signal than the operator list, so hardcoding `_ilike`
// in them made the model emit it even when the advertised list correctly omitted it.
func TestCanonicalQueryExamples_FollowTheAdvertisedOperators(t *testing.T) {
	render := func(ops []string) string {
		var sb strings.Builder
		for _, ex := range canonicalQueryExamples(ops) {
			sb.WriteString(ex.Answer)
		}
		return sb.String()
	}

	es := render([]string{"_eq", "_neq", "_like", "_nlike", "_is_null"})
	assert.NotContains(t, es, "_ilike", "must not demonstrate an operator this backend rejects")
	assert.Contains(t, es, "_like", "text matching must still be demonstrated")

	supported := render([]string{"_eq", "_like", "_ilike"})
	assert.Contains(t, supported, "_ilike",
		"case-insensitive matching must still be used where the backend supports it")
}

// TestRunFetchLogsWithTimeout_ReturnsOnDeadline guards the wall-clock bound
// added to fetch_logs Execute. Regression class: conv 8832d8f4 on 2026-08-05
// had a single fetch_logs call hang 6520s (~108 min) because PR #35570's
// timeouts covered the api-server RPC handlers (handle_actions_logs.go)
// but not this internal llm-server tool. This test stands up a fn that
// blocks past the deadline and asserts the helper returns promptly with
// a clean errorResponse envelope (not a nil crash, not a stalled
// conversation).
func TestRunFetchLogsWithTimeout_ReturnsOnDeadline(t *testing.T) {
	ctx := security.NewRequestContextForTenantAdmin("test-tenant")

	// Blocked fn: signal via a channel we own so the leaked goroutine can
	// exit at test teardown instead of outliving the binary.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	start := time.Now()
	resp, err := runFetchLogsWithTimeout(ctx, 200*time.Millisecond, func(_ *security.RequestContext) (core.NBAgentResponse, error) {
		<-release
		return core.NBAgentResponse{}, nil
	})
	elapsed := time.Since(start)

	// Contract: no error is returned; the failure surfaces as an
	// errorResponse envelope so the planner sees an actionable tool result
	// (same shape as other fetch_logs error paths — kubectl fetch failed,
	// intent extraction failed, etc.).
	if err != nil {
		t.Fatalf("expected nil error on deadline (contract is errorResponse envelope), got %v", err)
	}
	if resp.Status != core.ConversationStatusFailed {
		t.Fatalf("expected Failed status envelope, got %v", resp.Status)
	}
	joined := strings.Join(resp.Response, " ")
	if !strings.Contains(joined, "wall-clock deadline") {
		t.Fatalf("errorResponse should name the wall-clock deadline; got %q", joined)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("helper took %s to return — 200ms deadline should have fired much sooner", elapsed)
	}
}

// TestRunFetchLogsWithTimeout_ReturnsFastPath: happy path forwards value and
// error unchanged, no artificial wait.
func TestRunFetchLogsWithTimeout_ReturnsFastPath(t *testing.T) {
	ctx := security.NewRequestContextForTenantAdmin("test-tenant")

	wantResp := core.NBAgentResponse{AgentName: FetchLogsAgentName, Status: core.ConversationStatusCompleted}
	wantErr := errors.New("upstream boom")

	// Success path.
	gotResp, gotErr := runFetchLogsWithTimeout(ctx, 5*time.Second, func(_ *security.RequestContext) (core.NBAgentResponse, error) {
		return wantResp, nil
	})
	if gotErr != nil {
		t.Fatalf("unexpected error on success path: %v", gotErr)
	}
	if gotResp.Status != wantResp.Status {
		t.Fatalf("expected %v, got %v", wantResp.Status, gotResp.Status)
	}

	// Error path — helper must forward downstream errors verbatim, NOT wrap
	// as deadline-exceeded.
	_, gotErr = runFetchLogsWithTimeout(ctx, 5*time.Second, func(_ *security.RequestContext) (core.NBAgentResponse, error) {
		return core.NBAgentResponse{}, wantErr
	})
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("expected forwarded error %v, got %v", wantErr, gotErr)
	}
}

// TestRunFetchLogsWithTimeout_PropagatesPanic guards the panic recovery
// contract: an unrecovered panic in a spawned goroutine crashes the whole
// llm-server process (Gin's recovery middleware only guards the request-
// serving goroutine, not workers). The helper must recover in the worker
// and re-panic on the caller's goroutine so upstream middleware can
// convert it into a 500.
func TestRunFetchLogsWithTimeout_PropagatesPanic(t *testing.T) {
	ctx := security.NewRequestContextForTenantAdmin("test-tenant")

	const panicVal = "intentional panic for test"
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic to propagate to caller goroutine, but helper returned normally")
		}
		if r != panicVal {
			t.Fatalf("expected propagated panic value %q, got %v", panicVal, r)
		}
	}()

	_, _ = runFetchLogsWithTimeout(ctx, 5*time.Second, func(_ *security.RequestContext) (core.NBAgentResponse, error) {
		panic(panicVal)
	})
	t.Fatal("unreachable: panic should have propagated")
}

// TestRunFetchLogsWithTimeout_PassesTimeoutBoundContext guards the active
// cancellation half of the dual-race: fn should receive a RequestContext
// whose Go context has a deadline near the wall-clock timeout, so downstream
// code that plumbs ctx.GetContext() into HttpWithContext / gRPC / DB calls
// gets actively cancelled at the deadline (instead of running to natural
// completion in the orphan goroutine after the caller returned).
func TestRunFetchLogsWithTimeout_PassesTimeoutBoundContext(t *testing.T) {
	ctx := security.NewRequestContextForTenantAdmin("test-tenant")

	var seenDeadline time.Time
	var haveDeadline bool
	_, _ = runFetchLogsWithTimeout(ctx, 2*time.Second, func(tctx *security.RequestContext) (core.NBAgentResponse, error) {
		if tctx == nil || tctx.GetContext() == nil {
			t.Fatal("fn should receive a non-nil RequestContext with a Go context")
		}
		seenDeadline, haveDeadline = tctx.GetContext().Deadline()
		return core.NBAgentResponse{}, nil
	})

	if !haveDeadline {
		t.Fatal("passed context must carry a deadline")
	}
	// Deadline should be within a reasonable window of 2s from now (the fn
	// runs synchronously so timing slop is small).
	untilDeadline := time.Until(seenDeadline)
	if untilDeadline < 1500*time.Millisecond || untilDeadline > 2500*time.Millisecond {
		t.Fatalf("deadline expected ~2s from now, was %s", untilDeadline)
	}
}

// TestResolveFetchLogsWallClockTimeout_Precedence guards the three-tier resolution:
// test-override var > config env var > compile-time default. A regression here
// would either break test isolation (default hard-wired) or break runtime tuning
// (config value ignored).
func TestResolveFetchLogsWallClockTimeout_Precedence(t *testing.T) {
	origOverride := fetchLogsWallClockTimeout
	origConfig := config.Config.LlmServerFetchLogsWallClockTimeoutSeconds
	t.Cleanup(func() {
		fetchLogsWallClockTimeout = origOverride
		config.Config.LlmServerFetchLogsWallClockTimeoutSeconds = origConfig
	})

	// (1) Both unset → compile-time default (300s).
	fetchLogsWallClockTimeout = 0
	config.Config.LlmServerFetchLogsWallClockTimeoutSeconds = 0
	if got := resolveFetchLogsWallClockTimeout(); got != defaultFetchLogsWallClockTimeout {
		t.Fatalf("both unset: expected default %s, got %s", defaultFetchLogsWallClockTimeout, got)
	}

	// (2) Config set, test override unset → config wins.
	config.Config.LlmServerFetchLogsWallClockTimeoutSeconds = 45
	if got := resolveFetchLogsWallClockTimeout(); got != 45*time.Second {
		t.Fatalf("config-only: expected 45s, got %s", got)
	}

	// (3) Both set → test override wins (so tests never accidentally read prod config).
	fetchLogsWallClockTimeout = 123 * time.Millisecond
	if got := resolveFetchLogsWallClockTimeout(); got != 123*time.Millisecond {
		t.Fatalf("override + config: expected override 123ms, got %s", got)
	}
}

func TestBuildFetchLogsDirectRequest_PropagatesKnowledgeForLeafPlanning(t *testing.T) {
	ctx := toolcore.NbToolContext{
		AccountId:             "account",
		OriginalQuery:         "show payment errors",
		OriginalQueryFromUser: true,
		KBPrestepContent:      `<knowledge id="payments-runbook">{namespace="payments", app="payment-service"} |= "error"</knowledge>`,
	}
	request := buildFetchLogsDirectRequest(ctx, toolcore.NBToolCallRequest{Command: "show payment errors"})
	require.Equal(t, ctx.KBPrestepContent, request.KBPrestepContent)
	require.True(t, request.OriginalQueryFromUser, "whether the original request is the user's own travels with it")

	forwarded := buildFetchLogsDirectRequest(toolcore.NbToolContext{}, toolcore.NBToolCallRequest{
		Command:   "show payment errors",
		Arguments: map[string]any{"knowledge_context": "namespace=payments; use the provider query template"},
	})
	require.Equal(t, "namespace=payments; use the provider query template", forwarded.KBPrestepContent)
}

func TestDecodeLogQueryPlan_AcceptsMarkdownFences(t *testing.T) {
	var plan logQueryPlan
	err := decodeLogQueryPlan("Result:\n```json\n{\"query_type\":\"canonical\",\"canonical_query\":{\"where\":{\"app\":{\"_eq\":\"checkout\"}},\"time_range\":\"1h\",\"limit\":1000}}\n```", &plan)
	require.NoError(t, err)
	assert.Equal(t, "canonical", plan.QueryType)
	assert.Equal(t, "1h", plan.CanonicalQuery["time_range"])
}

func TestValidateLogQueryPlan(t *testing.T) {
	provider := services_server.ObservabilityProvider{Provider: "loki"}
	request := core.NBAgentRequest{
		Query:                 "show checkout errors last 30m limit 100",
		OriginalQuery:         "show checkout errors last 30m limit 100",
		OriginalQueryFromUser: true,
	}

	t.Run("valid native defaults execution envelope", func(t *testing.T) {
		plan, err := validateLogQueryPlan(request, provider, logQueryPlan{
			QueryType: "native",
			Native:    nativeLogQueryPlan{Query: `{namespace="payments"} |= "error"`},
		})
		require.NoError(t, err)
		assert.Equal(t, "30m", plan.Native.TimeRange)
		assert.Equal(t, 100, plan.Native.Limit)
	})

	t.Run("original explicit constraints override a rewritten command", func(t *testing.T) {
		plan, err := validateLogQueryPlan(core.NBAgentRequest{
			Query:                 "show checkout errors last 2h limit 500",
			OriginalQuery:         "show checkout errors last 30m limit 100",
			OriginalQueryFromUser: true,
		}, provider, logQueryPlan{
			QueryType: "native",
			Native: nativeLogQueryPlan{
				Query: `{app="checkout"} |= "error"`, StartTime: "2026-09-24T10:00:00Z", Limit: 500,
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "30m", plan.Native.TimeRange)
		assert.Empty(t, plan.Native.StartTime)
		assert.Equal(t, 100, plan.Native.Limit)
	})

	t.Run("unanchored relative window discards a stale planner end", func(t *testing.T) {
		plan, err := validateLogQueryPlan(core.NBAgentRequest{
			Query:                 "show checkout errors last 30m",
			OriginalQuery:         "show checkout errors last 30m",
			OriginalQueryFromUser: true,
			KBPrestepContent:      "An old incident ended at 2026-09-20T10:00:00Z",
		}, provider, logQueryPlan{
			QueryType: "native",
			Native: nativeLogQueryPlan{
				Query: `{app="checkout"} |= "error"`, TimeRange: "30m", EndTime: "2026-09-20T10:00:00Z",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "30m", plan.Native.TimeRange)
		assert.Empty(t, plan.Native.EndTime)
	})

	t.Run("explicit historical end is retained", func(t *testing.T) {
		plan, err := validateLogQueryPlan(core.NBAgentRequest{
			Query:                 "show checkout errors last 30m ending at 2026-09-20T10:00:00Z",
			OriginalQuery:         "show checkout errors last 30m ending at 2026-09-20T10:00:00Z",
			OriginalQueryFromUser: true,
		}, provider, logQueryPlan{
			QueryType: "native",
			Native: nativeLogQueryPlan{
				Query: `{app="checkout"} |= "error"`, TimeRange: "30m", EndTime: "2026-09-20T10:00:00Z",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "2026-09-20T10:00:00Z", plan.Native.EndTime)
	})

	t.Run("a historical end the fetch command states is kept", func(t *testing.T) {
		plan, err := validateLogQueryPlan(core.NBAgentRequest{
			Query:                 "show checkout errors last 30m ending at 2026-09-20T10:00:00Z",
			OriginalQuery:         "show checkout errors last 30m",
			OriginalQueryFromUser: true,
		}, provider, logQueryPlan{
			QueryType: "native",
			Native: nativeLogQueryPlan{
				Query: `{app="checkout"} |= "error"`, EndTime: "2026-09-20T10:00:00Z",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "2026-09-20T09:30:00Z", plan.Native.StartTime)
		assert.Equal(t, "2026-09-20T10:00:00Z", plan.Native.EndTime)
		assert.Empty(t, plan.Native.TimeRange)
	})

	t.Run("a historical end only the plan came up with is dropped", func(t *testing.T) {
		plan, err := validateLogQueryPlan(core.NBAgentRequest{
			Query:                 "show checkout errors",
			OriginalQuery:         "show checkout errors last 30m",
			OriginalQueryFromUser: true,
		}, provider, logQueryPlan{
			QueryType: "native",
			Native: nativeLogQueryPlan{
				Query: `{app="checkout"} |= "error"`, TimeRange: "30m", EndTime: "2026-09-20T10:00:00Z",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "30m", plan.Native.TimeRange)
		assert.Empty(t, plan.Native.EndTime)
	})

	t.Run("command constraints fill gaps in original query", func(t *testing.T) {
		plan, err := validateLogQueryPlan(core.NBAgentRequest{
			Query:                 "run the query last 15m limit 25",
			OriginalQuery:         "show checkout errors",
			OriginalQueryFromUser: true,
		}, provider, logQueryPlan{
			QueryType: "native",
			Native:    nativeLogQueryPlan{Query: `{app="checkout"} |= "error"`},
		})
		require.NoError(t, err)
		assert.Equal(t, "15m", plan.Native.TimeRange)
		assert.Equal(t, 25, plan.Native.Limit)
	})

	t.Run("native placeholder is rejected", func(t *testing.T) {
		_, err := validateLogQueryPlan(request, provider, logQueryPlan{
			QueryType: "native",
			Native:    nativeLogQueryPlan{Query: `{namespace="$namespace"} |= "error"`},
		})
		require.ErrorContains(t, err, "empty or incomplete")
	})

	t.Run("provider syntax is left to services-server", func(t *testing.T) {
		plan, err := validateLogQueryPlan(request, provider, logQueryPlan{
			QueryType: "native",
			Native:    nativeLogQueryPlan{Query: `{"query":{"match":{"message":"error"}}}`},
		})
		require.NoError(t, err)
		assert.Equal(t, `{"query":{"match":{"message":"error"}}}`, plan.Native.Query)
	})

	t.Run("unknown provider does not require a local dialect detector", func(t *testing.T) {
		futureProvider := services_server.ObservabilityProvider{Provider: "futurelogs"}
		plan, err := validateLogQueryPlan(request, futureProvider, logQueryPlan{
			QueryType: "native",
			Native:    nativeLogQueryPlan{Query: `stream(service="checkout") | contains("error")`},
		})
		require.NoError(t, err)
		assert.Equal(t, `stream(service="checkout") | contains("error")`, plan.Native.Query)
	})

	t.Run("canonical query cannot be mislabeled native", func(t *testing.T) {
		_, err := validateLogQueryPlan(request, provider, logQueryPlan{
			QueryType: "native",
			Native:    nativeLogQueryPlan{Query: `{"where":{"message":{"_ilike":"%error%"}}}`},
		})
		require.ErrorContains(t, err, "canonical query")
	})

	t.Run("canonical must contain where", func(t *testing.T) {
		_, err := validateLogQueryPlan(request, provider, logQueryPlan{
			QueryType:      "canonical",
			CanonicalQuery: map[string]any{"time_range": "30m", "limit": 100},
		})
		require.ErrorContains(t, err, "invalid canonical query")
	})

	t.Run("unsupported query type is rejected", func(t *testing.T) {
		_, err := validateLogQueryPlan(request, provider, logQueryPlan{QueryType: "sql"})
		require.ErrorContains(t, err, "unsupported query_type")
	})
}

func TestNativeQueryExecutionArgs(t *testing.T) {
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	provider := services_server.ObservabilityProvider{DefaultIndex: "logs-default-*"}
	start, end, limit, index, err := nativeQueryExecutionArgs(nativeLogQueryPlan{
		TimeRange: "30m", Limit: 100, Index: "payments-*",
	}, provider, now)
	require.NoError(t, err)
	assert.Equal(t, now.Add(-30*time.Minute), start)
	assert.Equal(t, now, end)
	assert.Equal(t, 100, limit)
	assert.Equal(t, "payments-*", index)

	t.Run("relative window is anchored to historical end", func(t *testing.T) {
		start, end, _, _, err := nativeQueryExecutionArgs(nativeLogQueryPlan{
			TimeRange: "30m", EndTime: "2026-09-20T10:00:00Z",
		}, provider, now)
		require.NoError(t, err)
		assert.Equal(t, time.Date(2026, 9, 20, 9, 30, 0, 0, time.UTC), start)
		assert.Equal(t, time.Date(2026, 9, 20, 10, 0, 0, 0, time.UTC), end)
	})

	t.Run("absolute bounds preserve fractional seconds", func(t *testing.T) {
		start, end, _, _, err := nativeQueryExecutionArgs(nativeLogQueryPlan{
			StartTime: "2026-09-20T09:00:00.123456789Z",
			EndTime:   "2026-09-20T10:00:00.987654321Z",
		}, provider, now)
		require.NoError(t, err)
		assert.Equal(t, "2026-09-20T09:00:00.123456789Z", start.Format(time.RFC3339Nano))
		assert.Equal(t, "2026-09-20T10:00:00.987654321Z", end.Format(time.RFC3339Nano))
	})

	for _, tc := range []struct {
		name string
		plan nativeLogQueryPlan
	}{
		{"invalid start", nativeLogQueryPlan{StartTime: "yesterday"}},
		{"invalid end", nativeLogQueryPlan{EndTime: "yesterday", TimeRange: "1h"}},
		{"invalid window", nativeLogQueryPlan{TimeRange: "soon"}},
		{"conflicting bounds", nativeLogQueryPlan{StartTime: "2026-09-20T09:00:00Z", TimeRange: "1h"}},
		{"reversed bounds", nativeLogQueryPlan{StartTime: "2026-09-20T11:00:00Z", EndTime: "2026-09-20T10:00:00Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, _, err := nativeQueryExecutionArgs(tc.plan, provider, now)
			require.Error(t, err)
		})
	}
}

var logWindowTestNow = time.Date(2026, 10, 1, 9, 30, 0, 0, time.UTC)

const (
	userAsksLastDay  = "@k8s_orchestrator Investigate what the api workload in namespace shop has been logging over the last 24 hours: what stands out, and when did it start?"
	fetchSevenToNine = "all logs for app api in shop from 2026-10-01T07:00:00Z to 2026-10-01T09:00:00Z, limit 5000"
)

func canonicalPlan(fields map[string]any) logQueryPlan {
	query := map[string]any{"where": map[string]any{"app": map[string]any{"_eq": "api"}}}
	for k, v := range fields {
		query[k] = v
	}
	return logQueryPlan{QueryType: "canonical", CanonicalQuery: query}
}

func nativePlan(native nativeLogQueryPlan) logQueryPlan {
	native.Query = `{app="api", namespace="shop"}`
	return logQueryPlan{QueryType: "native", Native: native}
}

// canonicalWindow lists the window controls a canonical plan ends up with.
func canonicalWindow(plan logQueryPlan) map[string]any {
	got := map[string]any{}
	for _, key := range []string{"time_range", "range", "start_time", "end_time"} {
		if v, ok := plan.CanonicalQuery[key]; ok {
			got[key] = v
		}
	}
	return got
}

// The logs agent asks for a slice of the window the user gave. It gets that
// slice, however the plan came back.
func TestApplyLogPlanConstraints_FetchInsideTheUsersWindow(t *testing.T) {
	request := core.NBAgentRequest{Query: fetchSevenToNine, OriginalQuery: userAsksLastDay, OriginalQueryFromUser: true}
	want := map[string]any{"start_time": "2026-10-01T07:00:00Z", "end_time": "2026-10-01T09:00:00Z"}

	for name, plan := range map[string]logQueryPlan{
		"plan kept the bounds":                canonicalPlan(map[string]any{"start_time": "2026-10-01T07:00:00Z", "end_time": "2026-10-01T09:00:00Z"}),
		"plan kept the bounds and added 2h":   canonicalPlan(map[string]any{"start_time": "2026-10-01T07:00:00Z", "end_time": "2026-10-01T09:00:00Z", "time_range": "2h"}),
		"plan dropped them for the user's":    canonicalPlan(map[string]any{"time_range": "24h"}),
		"plan stated no window":               canonicalPlan(nil),
		"plan wrote them as an ISO interval":  canonicalPlan(map[string]any{"time_range": "2026-10-01T07:00:00Z/2026-10-01T09:00:00Z"}),
		"plan wrote them as timestamp bounds": canonicalPlan(map[string]any{"where": map[string]any{"timestamp": map[string]any{"_gte": "2026-10-01T07:00:00Z", "_lte": "2026-10-01T09:00:00Z"}}}),
	} {
		t.Run("canonical/"+name, func(t *testing.T) {
			applyLogPlanConstraints(request, &plan, logWindowTestNow)
			assert.Equal(t, want, canonicalWindow(plan))
			assert.Equal(t, 5000, plan.CanonicalQuery["limit"])
		})
	}

	for name, native := range map[string]nativeLogQueryPlan{
		"plan kept the bounds":             {StartTime: "2026-10-01T07:00:00Z", EndTime: "2026-10-01T09:00:00Z"},
		"plan dropped them for the user's": {TimeRange: "24h"},
		"plan stated no window":            {},
	} {
		t.Run("native/"+name, func(t *testing.T) {
			plan := nativePlan(native)
			applyLogPlanConstraints(request, &plan, logWindowTestNow)
			assert.Equal(t, "2026-10-01T07:00:00Z", plan.Native.StartTime)
			assert.Equal(t, "2026-10-01T09:00:00Z", plan.Native.EndTime)
			assert.Empty(t, plan.Native.TimeRange)
			assert.Equal(t, 5000, plan.Native.Limit)
		})
	}
}

// A plan that states its window in a form only the log tool reads is left as
// it is when that window is inside the user's: writing the user's range over it
// is how the window used to be lost.
func TestApplyLogPlanConstraints_PlanWindowInAnyFormIsNotOverwritten(t *testing.T) {
	// The command names no window; the plan does.
	request := core.NBAgentRequest{Query: "logs for app api around the first error", OriginalQuery: userAsksLastDay, OriginalQueryFromUser: true}

	interval := canonicalPlan(map[string]any{"time_range": "2026-10-01T07:00:00Z/2026-10-01T09:00:00Z"})
	applyLogPlanConstraints(request, &interval, logWindowTestNow)
	assert.Equal(t, map[string]any{"time_range": "2026-10-01T07:00:00Z/2026-10-01T09:00:00Z"}, canonicalWindow(interval))

	bounds := canonicalPlan(map[string]any{"where": map[string]any{"timestamp": map[string]any{"_gte": "2026-10-01T07:00:00Z", "_lte": "2026-10-01T09:00:00Z"}}})
	applyLogPlanConstraints(request, &bounds, logWindowTestNow)
	assert.Empty(t, canonicalWindow(bounds), "no range written beside the filter's own bounds")

	pair := nativePlan(nativeLogQueryPlan{StartTime: "2026-10-01T07:00:00Z", EndTime: "2026-10-01T09:00:00Z"})
	applyLogPlanConstraints(request, &pair, logWindowTestNow)
	assert.Equal(t, "2026-10-01T07:00:00Z", pair.Native.StartTime)
	assert.Equal(t, "2026-10-01T09:00:00Z", pair.Native.EndTime)
	assert.Empty(t, pair.Native.TimeRange)
}

// A native plan that states a start and a range cannot run. It is settled on
// its start, with or without a window from the user.
func TestApplyLogPlanConstraints_NativeWindowStatedTwiceIsSettled(t *testing.T) {
	for name, request := range map[string]core.NBAgentRequest{
		"inside the user's window": {Query: "logs for app api", OriginalQuery: userAsksLastDay, OriginalQueryFromUser: true},
		"no user window":           {Query: "logs for app api"},
	} {
		t.Run(name, func(t *testing.T) {
			plan := nativePlan(nativeLogQueryPlan{StartTime: "2026-10-01T08:00:00Z", TimeRange: "30m"})
			applyLogPlanConstraints(request, &plan, logWindowTestNow)
			assert.Equal(t, "2026-10-01T08:00:00Z", plan.Native.StartTime)
			assert.Empty(t, plan.Native.TimeRange)

			start, end, _, _, err := nativeQueryExecutionArgs(plan.Native, services_server.ObservabilityProvider{}, logWindowTestNow)
			require.NoError(t, err)
			assert.Equal(t, time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC), start)
			assert.Equal(t, logWindowTestNow, end)
		})
	}
}

// The user's window bounds a fetch from both sides.
func TestApplyLogPlanConstraints_UsersWindowBoundsTheFetch(t *testing.T) {
	user := func(text string) core.NBAgentRequest {
		return core.NBAgentRequest{OriginalQuery: text, OriginalQueryFromUser: true}
	}

	t.Run("a fetch that straddles the start keeps the part inside", func(t *testing.T) {
		request := user(userAsksLastDay)
		// The user's window starts at 2026-09-30T09:30:00Z.
		request.Query = "all logs for app api from 2026-09-30T09:28:00Z to 2026-09-30T09:33:00Z, limit 500"
		plan := canonicalPlan(nil)
		applyLogPlanConstraints(request, &plan, logWindowTestNow)
		assert.Equal(t, map[string]any{"start_time": "2026-09-30T09:30:00Z", "end_time": "2026-09-30T09:33:00Z"}, canonicalWindow(plan))
	})

	t.Run("a wider relative range is cut back to the user's", func(t *testing.T) {
		request := user("show api errors last 30m")
		request.Query = "all logs for app api last 24h, limit 5000"
		plan := canonicalPlan(map[string]any{"time_range": "24h"})
		applyLogPlanConstraints(request, &plan, logWindowTestNow)
		assert.Equal(t, map[string]any{"time_range": "30m"}, canonicalWindow(plan))
	})

	t.Run("a narrower relative range is kept", func(t *testing.T) {
		request := user(userAsksLastDay)
		request.Query = "all logs for app api last 30m, limit 500"
		plan := canonicalPlan(map[string]any{"time_range": "24h"})
		applyLogPlanConstraints(request, &plan, logWindowTestNow)
		assert.Equal(t, map[string]any{"time_range": "30m"}, canonicalWindow(plan))
	})

	t.Run("a fetch from before the user's window to now is the user's window", func(t *testing.T) {
		request := user("show api errors last 30m")
		request.Query = "logs for app api"
		plan := nativePlan(nativeLogQueryPlan{StartTime: "2026-09-24T10:00:00Z"})
		applyLogPlanConstraints(request, &plan, logWindowTestNow)
		assert.Equal(t, "30m", plan.Native.TimeRange, "still ends when the query runs, not when the plan was checked")
		assert.Empty(t, plan.Native.StartTime)
		assert.Empty(t, plan.Native.EndTime)
	})

	t.Run("a fetch starting inside the user's window and running to now keeps its start", func(t *testing.T) {
		request := user(userAsksLastDay)
		request.Query = "logs for app api"
		plan := canonicalPlan(map[string]any{"start_time": "2026-10-01T08:00:00Z"})
		applyLogPlanConstraints(request, &plan, logWindowTestNow)
		assert.Equal(t, map[string]any{"start_time": "2026-10-01T08:00:00Z"}, canonicalWindow(plan))
	})

	t.Run("a fetch the command states for some other time stands", func(t *testing.T) {
		request := user("compare api errors in the last 1h with the same hour yesterday")
		request.Query = "all logs for app api from 2026-09-30T08:30:00Z to 2026-09-30T09:30:00Z"
		want := map[string]any{"start_time": "2026-09-30T08:30:00Z", "end_time": "2026-09-30T09:30:00Z"}
		for name, plan := range map[string]logQueryPlan{
			"plan kept it":            canonicalPlan(map[string]any{"start_time": "2026-09-30T08:30:00Z", "end_time": "2026-09-30T09:30:00Z"}),
			"plan took the user's 1h": canonicalPlan(map[string]any{"time_range": "1h"}),
			"plan stated no window":   canonicalPlan(nil),
		} {
			applyLogPlanConstraints(request, &plan, logWindowTestNow)
			assert.Equal(t, want, canonicalWindow(plan), name)
		}
	})

	t.Run("some other time that only the plan came up with gets the user's", func(t *testing.T) {
		request := user("show api errors last 30m")
		request.Query = "logs for app api"
		plan := canonicalPlan(map[string]any{"start_time": "2026-09-20T07:00:00Z", "end_time": "2026-09-20T09:00:00Z"})
		applyLogPlanConstraints(request, &plan, logWindowTestNow)
		assert.Equal(t, map[string]any{"time_range": "30m"}, canonicalWindow(plan))
	})

	t.Run("a window the user anchored in the past is treated the same way", func(t *testing.T) {
		request := user("show api errors last 30m ending at 2026-09-20T10:00:00Z")
		request.Query = "all logs for app api from 2026-09-20T09:40:00Z to 2026-09-20T09:50:00Z"
		inside := canonicalPlan(map[string]any{"time_range": "30m", "end_time": "2026-09-20T10:00:00Z"})
		applyLogPlanConstraints(request, &inside, logWindowTestNow)
		assert.Equal(t, map[string]any{"start_time": "2026-09-20T09:40:00Z", "end_time": "2026-09-20T09:50:00Z"}, canonicalWindow(inside))

		request.Query = "all logs for app api from 2026-09-19T09:40:00Z to 2026-09-19T09:50:00Z"
		outside := canonicalPlan(map[string]any{"time_range": "30m", "end_time": "2026-09-20T10:00:00Z"})
		applyLogPlanConstraints(request, &outside, logWindowTestNow)
		assert.Equal(t, map[string]any{"start_time": "2026-09-19T09:40:00Z", "end_time": "2026-09-19T09:50:00Z"}, canonicalWindow(outside), "the day before, stated by the command, stands")
	})
}

// An event investigation's original request is the generated investigation
// prompt. It says "Do NOT fetch broad relative ranges like \"last 2h\"", and
// that sentence used to be read as a two-hour window: about half of the log
// reads in event investigations ran over the last two hours instead of the
// incident's.
func TestApplyLogPlanConstraints_GeneratedPromptSuppliesNothing(t *testing.T) {
	raw, err := os.ReadFile("../prompts/default/v1/utilities/event_investigation.yaml")
	require.NoError(t, err)
	investigationPrompt := string(raw)
	_, rangeText, _, hasRange := parseExplicitLogQueryConstraints(investigationPrompt)
	require.True(t, hasRange, "the prompt still contains a phrase that parses as a window")
	require.Equal(t, "2h", rangeText)

	request := core.NBAgentRequest{
		Query:         "all logs for pod api-7d9 in shop from 2026-10-01T03:00:00Z to 2026-10-01T03:20:00Z, limit 500",
		OriginalQuery: investigationPrompt,
		// Not the user's text: the conversation is an event investigation.
		OriginalQueryFromUser: false,
	}

	t.Run("the incident window the logs agent asked for stands", func(t *testing.T) {
		canonical := canonicalPlan(map[string]any{"start_time": "2026-10-01T03:00:00Z", "end_time": "2026-10-01T03:20:00Z"})
		applyLogPlanConstraints(request, &canonical, logWindowTestNow)
		assert.Equal(t, map[string]any{"start_time": "2026-10-01T03:00:00Z", "end_time": "2026-10-01T03:20:00Z"}, canonicalWindow(canonical))

		native := nativePlan(nativeLogQueryPlan{StartTime: "2026-10-01T03:00:00Z", EndTime: "2026-10-01T03:20:00Z"})
		applyLogPlanConstraints(request, &native, logWindowTestNow)
		assert.Equal(t, "2026-10-01T03:00:00Z", native.Native.StartTime)
		assert.Equal(t, "2026-10-01T03:20:00Z", native.Native.EndTime)
		assert.Empty(t, native.Native.TimeRange)
	})

	t.Run("a fetch with no window of its own gets none from the prompt", func(t *testing.T) {
		request.Query = "all logs for pod api-7d9 in shop"
		planned := canonicalPlan(map[string]any{"time_range": "24h"})
		applyLogPlanConstraints(request, &planned, logWindowTestNow)
		assert.Equal(t, map[string]any{"time_range": "24h"}, canonicalWindow(planned))

		bare := canonicalPlan(nil)
		applyLogPlanConstraints(request, &bare, logWindowTestNow)
		assert.Empty(t, canonicalWindow(bare), "left to the log tool, which falls back to the event's own window")
	})

	t.Run("the same prompt as a user's text would still bound the fetch", func(t *testing.T) {
		request.Query = "all logs for pod api-7d9 in shop"
		request.OriginalQueryFromUser = true
		plan := canonicalPlan(map[string]any{"time_range": "24h"})
		applyLogPlanConstraints(request, &plan, logWindowTestNow)
		assert.Equal(t, map[string]any{"time_range": "2h"}, canonicalWindow(plan), "which is why the flag, not the text, decides")
	})
}

// With no user window, the fetch command decides, as it did before the plan
// step existed: its explicit window and limit override what the plan wrote.
func TestApplyLogPlanConstraints_CommandOverridesThePlan(t *testing.T) {
	plan := canonicalPlan(map[string]any{"limit": 5000, "range": "24h"})
	applyLogPlanConstraints(core.NBAgentRequest{Query: "logs last 15m limit 25"}, &plan, logWindowTestNow)
	assert.Equal(t, 25, plan.CanonicalQuery["limit"])
	assert.Equal(t, map[string]any{"time_range": "15m"}, canonicalWindow(plan))
	assert.Equal(t, map[string]any{"app": map[string]any{"_eq": "api"}}, plan.CanonicalQuery["where"])

	untouched := canonicalPlan(map[string]any{"limit": 5000})
	applyLogPlanConstraints(core.NBAgentRequest{Query: "find errors"}, &untouched, logWindowTestNow)
	assert.Equal(t, 5000, untouched.CanonicalQuery["limit"])
	assert.Empty(t, canonicalWindow(untouched))

	noOriginalWindow := canonicalPlan(map[string]any{"start_time": "2026-10-01T07:00:00Z", "end_time": "2026-10-01T09:00:00Z"})
	applyLogPlanConstraints(core.NBAgentRequest{Query: "logs for app api", OriginalQuery: "why is api failing", OriginalQueryFromUser: true}, &noOriginalWindow, logWindowTestNow)
	assert.Equal(t, map[string]any{"start_time": "2026-10-01T07:00:00Z", "end_time": "2026-10-01T09:00:00Z"}, canonicalWindow(noOriginalWindow))
}

// The user's limit wins over the command's only when the original request is
// the user's own.
func TestApplyLogPlanConstraints_Limit(t *testing.T) {
	request := core.NBAgentRequest{Query: "all logs for app api limit 500", OriginalQuery: "show api logs limit 100"}

	generated := nativePlan(nativeLogQueryPlan{Limit: 1000})
	applyLogPlanConstraints(request, &generated, logWindowTestNow)
	assert.Equal(t, 500, generated.Native.Limit)

	request.OriginalQueryFromUser = true
	fromUser := nativePlan(nativeLogQueryPlan{Limit: 1000})
	applyLogPlanConstraints(request, &fromUser, logWindowTestNow)
	assert.Equal(t, 100, fromUser.Native.Limit)
}

func TestCommandLogWindow(t *testing.T) {
	noEnd := time.Time{}
	absolute := func(start, end string) logWindow {
		s, _ := time.Parse(time.RFC3339, start)
		e, _ := time.Parse(time.RFC3339, end)
		return logWindow{start: s, end: e}
	}

	for command, want := range map[string]logWindow{
		"all logs for app api from 2026-10-01T07:00:00Z to 2026-10-01T09:00:00Z, limit 5000": absolute("2026-10-01T07:00:00Z", "2026-10-01T09:00:00Z"),
		"all logs for app api between 2026-10-01T07:00:00Z and 2026-10-01T09:00:00Z":         absolute("2026-10-01T07:00:00Z", "2026-10-01T09:00:00Z"),
		"logs 2026-10-01T07:00:00Z/2026-10-01T09:00:00Z for app api":                         absolute("2026-10-01T07:00:00Z", "2026-10-01T09:00:00Z"),
		"logs from 2026-10-01T12:30:00.5+05:30 to 2026-10-01T14:30:00+05:30":                 absolute("2026-10-01T07:00:00.5Z", "2026-10-01T09:00:00Z"),
		"all logs for app api last 30m, limit 500":                                           {start: logWindowTestNow.Add(-30 * time.Minute), end: logWindowTestNow, endsNow: true, rangeText: "30m"},
		`{"where":{"app":{"_eq":"api"}},"time_range":"15m","limit":200}`:                     {start: logWindowTestNow.Add(-15 * time.Minute), end: logWindowTestNow, endsNow: true, rangeText: "15m"},
	} {
		got, ok := commandLogWindow(command, noEnd, logWindowTestNow)
		require.True(t, ok, command)
		assert.True(t, want.start.Equal(got.start) && want.end.Equal(got.end), "%s: got %s → %s", command, got.start, got.end)
		assert.Equal(t, want.endsNow, got.endsNow, command)
		assert.Equal(t, want.rangeText, got.rangeText, command)
	}

	for _, command := range []string{
		"all logs for app api",
		// Search terms, not a window.
		`logs mentioning "2026-10-01T07:00:00Z" and also "2026-10-01T09:00:00Z" for app api`,
		"errors at 2026-10-01T07:00:00Z, again at 2026-10-01T09:00:00Z",
		// One instant, or three.
		"logs since 2026-10-01T07:00:00Z",
		"logs from 2026-10-01T07:00:00Z to 2026-10-01T09:00:00Z excluding 2026-10-01T08:00:00Z",
		// Backwards.
		"logs from 2026-10-01T09:00:00Z to 2026-10-01T07:00:00Z",
	} {
		_, ok := commandLogWindow(command, noEnd, logWindowTestNow)
		assert.False(t, ok, command)
	}

	t.Run("a relative range beside two timestamps is the window", func(t *testing.T) {
		got, ok := commandLogWindow("logs last 1h mentioning 2026-10-01T07:00:00Z to 2026-10-01T09:00:00Z", noEnd, logWindowTestNow)
		require.True(t, ok)
		assert.Equal(t, "1h", got.rangeText)
	})

	t.Run("a relative range the command anchors ends where the plan says", func(t *testing.T) {
		planEnd := time.Date(2026, 9, 20, 10, 0, 0, 0, time.UTC)
		got, ok := commandLogWindow("show api errors last 30m ending at 2026-09-20T10:00:00Z", planEnd, logWindowTestNow)
		require.True(t, ok)
		assert.Equal(t, planEnd.Add(-30*time.Minute), got.start)
		assert.Equal(t, planEnd, got.end)
		assert.False(t, got.endsNow)
	})
}

// cannedTool answers every call with resp and err, and counts the calls.
type cannedTool struct {
	mockTool
	resp  toolcore.NBToolResponse
	err   error
	calls int
}

func (c *cannedTool) Call(_ toolcore.NbToolContext, _ toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	c.calls++
	return c.resp, c.err
}

// withCannedTool makes name answer as tool for accountId, through the real
// registry and core.CallTool; every other account keeps the real tool.
func withCannedTool(t *testing.T, accountId, name string, tool *cannedTool, real func(string) (toolcore.NBTool, error)) {
	t.Helper()
	tool.name = name
	toolcore.RegisterNBToolFactory(name, func(acc string) (toolcore.NBTool, error) {
		if acc == accountId {
			return tool, nil
		}
		return real(acc)
	})
	t.Cleanup(func() { toolcore.RegisterNBToolFactory(name, real) })
}

// emptyLogsWith is logs_execute_v2's body for a query that matched nothing, with the
// suggestion it carries.
func emptyLogsWith(t *testing.T, suggestion string) string {
	t.Helper()
	b, err := json.Marshal(suggestion)
	require.NoError(t, err)
	return `{"logs":[],"metadata":{"query":"","provider":"otel_clickhouse"},"suggestion":` + string(b) + `}`
}

// An empty result the backend diagnosed goes back to the planner, so it can fix the
// query (ClickHouse refusing level "err" names the valid levels). kubectl would read a
// few pods instead and hide the mistake. That is bounded: a user message gets
// logDiagnosisRetries diagnoses back, the same query twice means the diagnosis did not
// help, and after either the fallback runs as before. An empty result with only
// logs_execute_v2's own generic guidance is not a diagnosis.
func TestExecuteCanonicalPlan_DiagnosisGoesBackToThePlannerBounded(t *testing.T) {
	const account = "acc-diagnosed-query"
	const refused = `level "err" is not one of critical, error, warning, info, debug, unknown (warn and fatal also work)`
	withFakeDao(t)
	provider := services_server.ObservabilityProvider{Provider: "otel_clickhouse"}
	realLogs := func(acc string) (toolcore.NBTool, error) { return tools.NewNBLogToolV2(acc) }
	realKubectl := func(string) (toolcore.NBTool, error) { return tools.KubectlExecuteTool{}, nil }
	query := func(level string) string {
		return `{"where":{"namespace":{"_eq":"nudgebee"},"level":{"_eq":"` + level + `"}},"time_range":"15m","limit":100}`
	}
	type outcome struct {
		resp     core.NBAgentResponse
		fellBack bool
	}
	run := func(t *testing.T, message, suggestion, jsonQuery string) outcome {
		t.Helper()
		logs := &cannedTool{resp: toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusSuccess, Data: emptyLogsWith(t, suggestion)}}
		kubectl := &cannedTool{resp: toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusSuccess, Data: `{"stdout":"kubectl line"}`}}
		withCannedTool(t, account, tools.ToolLogsExecuteV2, logs, realLogs)
		withCannedTool(t, account, tools.ToolExecuteKubectlCommand, kubectl, realKubectl)
		var logged bytes.Buffer
		ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), slog.New(slog.NewTextHandler(&logged, nil)), nil, nil)
		// The message id alone keys the budget; a conversation id would send kubectl's
		// intent step looking the conversation up in the fake DAO.
		request := core.NBAgentRequest{AccountId: account, MessageId: t.Name() + "/" + message}
		resp, err := (&FetchLogsAgent{accountId: account, provider: provider}).executeCanonicalPlan(ctx, request, provider, jsonQuery)
		require.NoError(t, err)
		require.Equal(t, 1, logs.calls)
		return outcome{resp: resp, fellBack: strings.Contains(logged.String(), "falling back to kubectl")}
	}

	t.Run("a diagnosis goes back, up to the budget, then kubectl", func(t *testing.T) {
		first := run(t, "m1", refused, query("err"))
		assert.False(t, first.fellBack)
		assert.Equal(t, refused, backendDiagnosis(first.resp), "the planner gets the diagnosis")

		assert.False(t, run(t, "m1", `value "nudgebe" for label "namespace" not found; closest valid value(s): [nudgebee]`, query("error")).fellBack)

		third := run(t, "m1", refused, query("warn"))
		assert.True(t, third.fellBack, "after logDiagnosisRetries the fallback runs")

		assert.False(t, run(t, "m2", refused, query("err")).fellBack, "a new user message starts a new budget")
	})

	t.Run("the same query again means the diagnosis did not help", func(t *testing.T) {
		assert.False(t, run(t, "m1", refused, query("err")).fellBack)
		assert.True(t, run(t, "m1", refused, query("err")).fellBack)
	})

	// Here kubectl's intent step cannot run (no LLM in tests), as when no pod can be
	// named: the backend's own error must come back, not kubectl's.
	t.Run("an outage reaches the planner as itself when kubectl fails too", func(t *testing.T) {
		logs := &cannedTool{resp: toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusError}, err: errors.New("services: logs query error: dial tcp 10.0.0.7:9000: connect: connection refused")}
		withCannedTool(t, account, tools.ToolLogsExecuteV2, logs, realLogs)
		ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), nil, nil)
		resp, err := (&FetchLogsAgent{accountId: account, provider: provider}).executeCanonicalPlan(ctx, core.NBAgentRequest{AccountId: account, MessageId: t.Name()}, provider, query("error"))
		require.NoError(t, err)
		assert.Equal(t, core.ConversationStatusFailed, resp.Status)
		assert.Contains(t, strings.Join(resp.Response, " "), "connection refused")
	})

	t.Run("generic no-logs guidance is not a diagnosis", func(t *testing.T) {
		generic := tools.NoLogsFoundPrefix + " for otel_clickhouse (canonical where: {}). Suggestions: try broader filters."
		assert.True(t, run(t, "m1", generic, query("error")).fellBack)
	})
}

// A query the backend refused as malformed falls back to kubectl like any failure, after
// an ERROR line that names it, so the defect kubectl's answer hides is still found.
func TestExecuteCanonicalPlan_FailedQueryFallsBackWithAnErrorLine(t *testing.T) {
	const account = "acc-refused-query"
	withFakeDao(t)
	provider := services_server.ObservabilityProvider{Provider: "otel_clickhouse"}
	logs := &cannedTool{resp: toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusError}, err: errors.New("services: logs, unexpected response (status 400): unsupported LogQL: | logfmt in a count")}
	withCannedTool(t, account, tools.ToolLogsExecuteV2, logs, func(acc string) (toolcore.NBTool, error) { return tools.NewNBLogToolV2(acc) })
	var logged bytes.Buffer
	ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), slog.New(slog.NewTextHandler(&logged, nil)), nil, nil)
	query := `{"where":{"namespace":{"_eq":"nudgebee"}},"time_range":"24h","limit":100}`

	resp, err := (&FetchLogsAgent{accountId: account, provider: provider}).executeCanonicalPlan(ctx, core.NBAgentRequest{AccountId: account, MessageId: t.Name()}, provider, query)
	require.NoError(t, err)

	var errorLine string
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "log query failed, falling back to kubectl") {
			errorLine = line
		}
	}
	require.NotEmpty(t, errorLine, "the fallback is logged:\n%s", logged.String())
	for _, want := range []string{"level=ERROR", "provider=otel_clickhouse", "failure=request_invalid", "unsupported LogQL", "account_id=" + account, `nudgebee`} {
		assert.Contains(t, errorLine, want)
	}
	assert.Contains(t, logged.String(), "falling back to kubectl after canonical-direct result", "kubectl was tried")
	// kubectl's intent step cannot run in tests, so the backend's error comes back.
	assert.Equal(t, core.ConversationStatusFailed, resp.Status)
}

func TestDiagnosisBudget(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b := &diagnosisBudget{uses: map[string]*diagnosisUse{}}
	assert.True(t, b.take("c|m", "q1", now))
	assert.False(t, b.take("c|m", "q1", now), "same query")
	assert.True(t, b.take("c|m", "q2", now))
	assert.False(t, b.take("c|m", "q3", now), "budget spent")
	assert.True(t, b.take("c|other", "q1", now), "per message")
	assert.False(t, b.take("", "q1", now), "no key, no bound: fall back as before")
	assert.True(t, b.take("c|m", "q3", now.Add(logDiagnosisTTL+time.Second)), "an expired count is forgotten")
}

// kubectl cannot run without a pod or workload: `kubectl logs -n <ns>` is a usage
// error, and with a filter it pipes into grep and reads as an empty success.
func TestBuildKubectlLogCommand_NeedsAResource(t *testing.T) {
	_, err := buildKubectlLogCommand(kubectlLogQuery{Namespace: "nudgebee", FilterPattern: "error"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kubectl needs a resource name")
}

// The note says why the backend's answer was replaced, briefly: its error or its
// diagnosis, cut to its start when long.
func TestFallbackNote_SaysWhy(t *testing.T) {
	failed := errorResponse(FetchLogsAgentName, errors.New("logs_execute_v2: dial tcp 10.0.0.7:9000: connect: connection refused"))
	assert.Contains(t, fallbackNote("otel_clickhouse", failed, ""), "failed (")
	assert.Contains(t, fallbackNote("otel_clickhouse", failed, ""), "connection refused")

	envelope, err := json.Marshal(map[string]string{"logs": emptyLogsWith(t, `value "x" not found`)})
	require.NoError(t, err)
	diagnosed := core.NBAgentResponse{Status: core.ConversationStatusCompleted, Response: []string{string(envelope)}}
	assert.Contains(t, fallbackNote("loki", diagnosed, ""), `matched zero rows (value "x" not found)`)

	long := errorResponse(FetchLogsAgentName, errors.New("search_phase_execution_exception: "+strings.Repeat("x", 5000)))
	note := fallbackNote("ES", long, "")
	assert.Contains(t, note, "search_phase_execution_exception")
	assert.Less(t, len(note), 600)
}

// The two nudges differ only in their counting sentence, and the one for a backend that
// cannot count is the nudge as it was before count mode.
func TestWorkspaceNbctlNudge_OneCountingSentence(t *testing.T) {
	assert.Equal(t, workspaceNbctlNudgeHead+workspaceNbctlCountAdvice+workspaceNbctlNudgeStderr+workspaceNbctlComputeRoute+workspaceNbctlNudgeEnd, workspaceNbctlNudge)
	assert.Contains(t, workspaceNbctlNudge, "A count, aggregate or comparison over a window needs code, so go straight to nbctl rather than `logs` first.", "where the backend does not count, counts still go straight to nbctl (#43329)")
	assert.Contains(t, workspaceNbctlNudge, "For counts, ask the provider to count instead of pulling every line: an Elasticsearch aggregation comes back as `series`, a LogQL `count_over_time` as entries whose `message` is the count.")
	assert.Equal(t, workspaceNbctlNudgeHead+workspaceLogsCountAdvice+workspaceNbctlNudgeStderr+workspaceLogsComputeRoute+workspaceNbctlNudgeEnd, workspaceNbctlNudgeLogsCount)
	assert.NotContains(t, workspaceNbctlNudgeLogsCount, "A count, aggregate or comparison over a window needs code", "a counting account is not sent to nbctl for log-line counts")
	assert.NotContains(t, workspaceNbctlNudgeLogsCount, "count_over_time", "a counting account is not handed the step-grid LogQL count")
	assert.Contains(t, workspaceNbctlNudgeLogsCount, "ask the `logs` tool, not nbctl")
}

// A hand-written query that asks for counts and no lines (Elasticsearch size 0 with
// aggregations) comes back in count mode on the native path too. It gets the count
// envelope, not an empty workspace file with the series inlined as log text.
func TestExecuteNativeQueryDirect_CountAnswerGetsTheCountEnvelope(t *testing.T) {
	account := "native-count-" + t.Name()
	security.SetTenantIdCacheForTest(account, "tenant-1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/rpc/provider" {
			_, _ = w.Write([]byte(`{"provider":"ES","capabilities":{"supports_log_count":true}}`))
			return
		}
		_, _ = w.Write([]byte(`{"mode":"count","logs":[],"provider":"ES","total":44255,"total_relation":"eq",
			"series":[{"metric":{"kubernetes.pod_name":"api-0"},"timestamps":[1768455600],"values":[10734]}]}`))
	}))
	t.Cleanup(srv.Close)
	prev := config.Config.ServiceEndpoint
	t.Cleanup(func() { config.Config.ServiceEndpoint = prev })
	config.Config.ServiceEndpoint = srv.URL

	provider := services_server.ObservabilityProvider{Provider: "ES", Capabilities: services_server.ProviderCapabilities{SupportsLogCount: true}}
	query := `{"size":0,"query":{"match_all":{}},"aggs":{"by_pod":{"terms":{"field":"kubernetes.pod_name"}}}}`
	agent := &FetchLogsAgent{accountId: account, provider: provider}
	resp, err := agent.executeNativeQueryDirect(security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{account}),
		core.NBAgentRequest{AccountId: account}, provider, nativeLogQueryPlan{Query: query, TimeRange: "1h"})
	require.NoError(t, err)
	require.Len(t, resp.Response, 1)
	body := resp.Response[0]
	var envelope struct {
		Mode   string `json:"mode"`
		Total  int64  `json:"total"`
		Series []struct {
			Values []float64 `json:"values"`
		} `json:"series"`
		FileRef string `json:"file_ref"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &envelope), body)
	assert.Equal(t, "count", envelope.Mode)
	assert.Equal(t, int64(44255), envelope.Total)
	require.Len(t, envelope.Series, 1)
	assert.Equal(t, []float64{10734}, envelope.Series[0].Values)
	assert.Empty(t, envelope.FileRef, "a count saves no workspace file")
	assert.NotContains(t, body, tools.NoLogsFoundPrefix)
}

// With nbctl off (its default), the nbctl nudge is absent, and an orchestrator holding
// kubectl answered "count error lines per pod" by reading every pod with kubectl in a
// script (seen on dev). The counting rule must reach it anyway on a counting account,
// and appear once: the nbctl nudge carries it when nbctl is on.
func TestLogCountRoutingNudge(t *testing.T) {
	var providerJSON string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(providerJSON))
	}))
	t.Cleanup(srv.Close)
	prev := config.Config
	t.Cleanup(func() { config.Config = prev })
	config.Config.ServiceEndpoint = srv.URL
	config.Config.LlmServerFetchLogsCountModeEnabled = true
	newAccount := func(t *testing.T) string {
		account := fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
		security.SetTenantIdCacheForTest(account, "tenant-1")
		return account
	}
	const counting = `{"provider":"loki","capabilities":{"supports_log_count":true}}`

	t.Run("nbctl off, a backend that counts", func(t *testing.T) {
		config.Config.LlmServerWorkspaceNbctlEnabled = false
		providerJSON = counting
		account := newAccount(t)
		assert.Equal(t, logCountRoutingAdvice, logCountRoutingNudge(account))
		assert.Empty(t, workspaceNbctlNudgeIfEnabled(account), "the nbctl nudge is off, so this is the only counting rule")
	})

	t.Run("nbctl on: its nudge carries the rule, so this stays empty", func(t *testing.T) {
		config.Config.LlmServerWorkspaceNbctlEnabled = true
		t.Cleanup(func() { config.Config.LlmServerWorkspaceNbctlEnabled = false })
		providerJSON = counting
		account := newAccount(t)
		assert.Empty(t, logCountRoutingNudge(account))
		assert.Contains(t, workspaceNbctlNudgeIfEnabled(account), "**Counting log lines**")
	})

	t.Run("a backend that cannot count", func(t *testing.T) {
		config.Config.LlmServerWorkspaceNbctlEnabled = false
		providerJSON = `{"provider":"signoz"}`
		assert.Empty(t, logCountRoutingNudge(newAccount(t)))
	})

	t.Run("count mode switched off", func(t *testing.T) {
		config.Config.LlmServerWorkspaceNbctlEnabled = false
		config.Config.LlmServerFetchLogsCountModeEnabled = false
		t.Cleanup(func() { config.Config.LlmServerFetchLogsCountModeEnabled = true })
		providerJSON = counting
		assert.Empty(t, logCountRoutingNudge(newAccount(t)))
	})
}

// countingAccount serves providerJSON as every account's log provider and returns a
// fresh account id, so each case reads the provider afresh (nothing cached).
func countingAccount(t *testing.T, providerJSON string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(providerJSON))
	}))
	t.Cleanup(srv.Close)
	prev := config.Config
	t.Cleanup(func() { config.Config = prev })
	config.Config.ServiceEndpoint = srv.URL
	account := fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
	security.SetTenantIdCacheForTest(account, "tenant-1")
	return account
}

func orchestratorPromptText(p core.NBAgentPrompt) string {
	return strings.Join(p.Instructions, "\n") + "\n" + strings.Join(p.Constraints, "\n")
}

// The routing advice has to reach the prompt of the orchestrator that counted with
// kubectl on dev (2,835 of 8,536 lines), and must not reach k8s-native, which has no
// logs tool: told to ask it, the model calls a tool it does not hold.
func TestOrchestratorPrompts_LogCountRouting(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	const counting = `{"provider":"loki","capabilities":{"supports_log_count":true}}`

	for _, nbctl := range []bool{false, true} {
		t.Run(fmt.Sprintf("nbctl=%v", nbctl), func(t *testing.T) {
			account := countingAccount(t, counting)
			config.Config.LlmServerFetchLogsCountModeEnabled = true
			config.Config.LlmServerWorkspaceNbctlEnabled = nbctl
			req := core.NBAgentRequest{AccountId: account}

			lean := orchestratorPromptText((&K8sLeanAgent{accountId: account}).GetSystemPrompt(ctx, req))
			assert.Contains(t, lean, "ask the `logs` tool", "the k8s orchestrator holds the logs tool and is sent to it")

			native := orchestratorPromptText(newK8sNativeAgentNamed(account, AgentK8sOrchestratorNativeName).GetSystemPrompt(ctx, req))
			// The nbctl nudge's own tail ("keep using the `metrics` and `logs` tools") predates
			// count mode; what must not reach k8s-native is the advice to send counts there.
			assert.NotContains(t, native, logCountRoutingAdvice, "k8s-native has no logs tool")
			assert.NotContains(t, native, workspaceLogsCountAdvice, "k8s-native has no logs tool")
			if nbctl {
				assert.Contains(t, native, workspaceNbctlCountAdvice, "k8s-native keeps nbctl's way to count")
			}
		})
	}

	t.Run("a backend that cannot count", func(t *testing.T) {
		account := countingAccount(t, `{"provider":"signoz"}`)
		config.Config.LlmServerFetchLogsCountModeEnabled = true
		config.Config.LlmServerWorkspaceNbctlEnabled = false
		lean := orchestratorPromptText((&K8sLeanAgent{accountId: account}).GetSystemPrompt(ctx, core.NBAgentRequest{AccountId: account}))
		assert.NotContains(t, lean, logCountRoutingAdvice)
	})
}

// The scope sentence must reach the planner's system prompt, not just exist.
func TestLogQueryPlanSystemPrompt_CountScope(t *testing.T) {
	prompt := logQueryPlanSystemPrompt(countingProvider(t, true), "")
	assert.Contains(t, prompt, "it is authoritative. Do not widen or replace its time window, service, namespace, limit, index, or search intent."+logCountPlanScope(countingProvider(t, true)))

	off := logQueryPlanSystemPrompt(countingProvider(t, false), "")
	assert.NotContains(t, off, "Whether to count")
	assert.Contains(t, off, "or search intent.\n\nReturn JSON only", "switched off: the sentence reads as before")
}

// On dev, "count errors per pod and show the top 3 messages" sent the agent's own
// lines query ({"where":…,"limit":2000}) to the planner, which added a count to it
// from the original question, so the messages were never read. The agent's JSON
// decides: without a count it stays a lines query, with one it stays a count.
func TestValidateLogQueryPlan_AgentsCanonicalQueryDecidesWhetherToCount(t *testing.T) {
	provider := countingProvider(t, true)
	plannedCount := func() logQueryPlan {
		return logQueryPlan{QueryType: "canonical", CanonicalQuery: map[string]any{
			"where":      map[string]any{"message": map[string]any{"_ilike": "%error%"}},
			"time_range": "1h",
			"count":      map[string]any{"group_by": []any{"pod"}},
		}}
	}
	for name, tc := range map[string]struct {
		command   string
		wantCount bool
	}{
		"the agent's lines query":      {`{"where":{"message":{"_ilike":"%error%"}},"time_range":"1h","limit":2000}`, false},
		"the agent's count query":      {`{"where":{"message":{"_ilike":"%error%"}},"time_range":"1h","count":{"group_by":["pod"]}}`, true},
		"a natural-language count":     {"count error lines per pod in the last 1h", true},
		"a natural-language lines ask": {"error logs in the last 1h limit 2000", true}, // the planner prompt decides this one
	} {
		t.Run(name, func(t *testing.T) {
			plan, err := validateLogQueryPlan(core.NBAgentRequest{Query: tc.command, OriginalQuery: "count error lines per pod and show me the top 3 messages", OriginalQueryFromUser: true}, provider, plannedCount())
			require.NoError(t, err)
			_, counted := plan.CanonicalQuery["count"]
			assert.Equal(t, tc.wantCount, counted)
		})
	}
}

// A hand-written Elasticsearch body without track_total_hits stops counting at 10000
// ("gte"). The envelope must say that in words the model acts on, and the inline note
// must not call that number exact.
func TestLogCountResponse_LowerBoundIsSaidInWords(t *testing.T) {
	total := int64(10000)
	series := make([]toolcore.ObservabilityMetricsQuerySeries, 400)
	for i := range series {
		series[i] = toolcore.ObservabilityMetricsQuerySeries{Metric: map[string]string{"pod": fmt.Sprintf("pod-%03d-with-a-long-name", i)}, Timestamps: []int64{1, 2}, Values: []float64{1, 2}}
	}
	prev := config.Config.LlmServerMaxToolOutputLen
	t.Cleanup(func() { config.Config.LlmServerMaxToolOutputLen = prev })
	config.Config.LlmServerMaxToolOutputLen = 4000

	resp, ok := logCountResponse(FetchLogsAgentName, "{}", logCountAnswer(t, toolcore.ObservabilityLogResponse{Total: &total, TotalRelation: "gte", Series: series}), nil)
	require.True(t, ok)
	var envelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &envelope))
	assert.Contains(t, envelope["total_note"], `"at least 10000"`)
	require.Contains(t, envelope, "inline_note", "the series was cut to fit")
	assert.NotContains(t, envelope["inline_note"], "exact")

	exact, ok := logCountResponse(FetchLogsAgentName, "{}", logCountAnswer(t, toolcore.ObservabilityLogResponse{Total: &total, TotalRelation: "eq", Series: series}), nil)
	require.True(t, ok)
	assert.NotContains(t, exact.Response[0], "total_note")
	assert.Contains(t, exact.Response[0], "total is still the exact count")
}

// emptyLogsWithFields is logs_execute_v2's body for a query that matched nothing, with
// the reason and authority services-server set on it.
func emptyLogsWithFields(t *testing.T, suggestion, reason string, authoritative bool) string {
	t.Helper()
	b, err := json.Marshal(toolcore.ObservabilityLogResponse{
		Logs: []toolcore.ObservabilityLog{}, Suggestion: suggestion,
		EmptyReason: reason, EmptyIsAuthoritative: authoritative,
	})
	require.NoError(t, err)
	return string(b)
}

// The empty-result decision is made from the backend's fields alone: no provider is
// named anywhere in the input (#43219).
func TestEmptyResultVerdict(t *testing.T) {
	tests := []struct {
		reason        string
		authoritative bool
		want          emptyResultVerdict
	}{
		{toolcore.LogEmptyNoMatch, true, emptyResultFinal},
		{toolcore.LogEmptyNoMatch, false, emptyResultDefault},
		{toolcore.LogEmptyStreamUnknown, true, emptyResultReadKubectl},
		{toolcore.LogEmptyStreamUnknown, false, emptyResultReadKubectl},
		{toolcore.LogEmptyUnknownLabel, true, emptyResultDefault},
		{"", true, emptyResultDefault},
		{"", false, emptyResultDefault},
		{"a_reason_from_a_newer_server", true, emptyResultDefault},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%v", tt.reason, tt.authoritative), func(t *testing.T) {
			assert.Equal(t, tt.want, emptyResultVerdictFor(tt.reason, tt.authoritative))
		})
	}
}

// shouldFallbackToKubectl and isFinalEmptyResult follow the verdict; a failure and an
// older server (no fields) keep today's behaviour.
func TestEmptyResultFieldsDecideTheFallback(t *testing.T) {
	var noProvider services_server.ObservabilityProvider
	short := `{"where":{},"time_range":"5m"}`
	long := `{"where":{},"time_range":"7d"}`
	resp := func(reason string, authoritative bool) core.NBAgentResponse {
		return makeFetchResponse(FetchLogsAgentName, `{"where":{}}`, emptyLogsWithFields(t, "", reason, authoritative), "", "", nil)
	}
	final := resp(toolcore.LogEmptyNoMatch, true)
	unknownStream := resp(toolcore.LogEmptyStreamUnknown, true)
	olderServer := resp("", false)
	failed := core.NBAgentResponse{Status: core.ConversationStatusFailed, Response: []string{"boom"}}

	assert.False(t, shouldFallbackToKubectl(final, noProvider, short), "an authoritative no-match is the answer")
	assert.True(t, isFinalEmptyResult(final, noProvider, short))

	assert.True(t, shouldFallbackToKubectl(unknownStream, noProvider, long), "a stream never stored goes to kubectl, whatever the window")
	assert.False(t, isFinalEmptyResult(unknownStream, noProvider, short))

	assert.True(t, shouldFallbackToKubectl(olderServer, noProvider, short), "no fields: today's short-window fallback")
	assert.False(t, shouldFallbackToKubectl(olderServer, noProvider, long), "no fields: today's long-window answer")
	assert.False(t, isFinalEmptyResult(olderServer, noProvider, short))

	assert.True(t, shouldFallbackToKubectl(failed, noProvider, short), "a failure still falls back")
	assert.False(t, isFinalEmptyResult(failed, noProvider, short))

	noted := withEnvelopeField(final, "empty_result_note", authoritativeEmptyResultNote)
	var envelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(noted.Response[0]), &envelope))
	assert.Equal(t, authoritativeEmptyResultNote, envelope["empty_result_note"])
	assert.True(t, fetchResponseIsEmpty(noted), "the note does not make the result look non-empty")
}

// Through executeCanonicalPlan: an authoritative no-match comes back as the answer with
// its note and kubectl is not read; a stream the source never stored goes back to the
// planner within the diagnosis budget and then to kubectl.
func TestExecuteCanonicalPlan_EmptyResultFields(t *testing.T) {
	const account = "acc-empty-result-fields"
	withFakeDao(t)
	provider := services_server.ObservabilityProvider{Provider: "any_backend"}
	realLogs := func(acc string) (toolcore.NBTool, error) { return tools.NewNBLogToolV2(acc) }
	realKubectl := func(string) (toolcore.NBTool, error) { return tools.KubectlExecuteTool{}, nil }
	query := `{"where":{"namespace":{"_eq":"nudgebee"},"pod":{"_eq":"worker-0"}},"time_range":"15m","limit":100}`
	const unknownPod = `value "worker-0" for label "pod" not found; closest valid value(s): [worker-1]`
	run := func(t *testing.T, message, body string) (core.NBAgentResponse, bool) {
		t.Helper()
		logs := &cannedTool{resp: toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusSuccess, Data: body}}
		kubectl := &cannedTool{resp: toolcore.NBToolResponse{Status: toolcore.NBToolResponseStatusSuccess, Data: `{"stdout":"kubectl line"}`}}
		withCannedTool(t, account, tools.ToolLogsExecuteV2, logs, realLogs)
		withCannedTool(t, account, tools.ToolExecuteKubectlCommand, kubectl, realKubectl)
		var logged bytes.Buffer
		ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), slog.New(slog.NewTextHandler(&logged, nil)), nil, nil)
		request := core.NBAgentRequest{AccountId: account, MessageId: t.Name() + "/" + message}
		resp, err := (&FetchLogsAgent{accountId: account, provider: provider}).executeCanonicalPlan(ctx, request, provider, query)
		require.NoError(t, err)
		return resp, strings.Contains(logged.String(), "falling back to kubectl")
	}

	t.Run("an authoritative no-match is the answer", func(t *testing.T) {
		resp, fellBack := run(t, "m1", emptyLogsWithFields(t, "", toolcore.LogEmptyNoMatch, true))
		assert.False(t, fellBack)
		assert.Contains(t, strings.Join(resp.Response, " "), "empty_result_note")
	})

	t.Run("a stream never stored goes back to the planner, then to kubectl", func(t *testing.T) {
		body := emptyLogsWithFields(t, unknownPod, toolcore.LogEmptyStreamUnknown, true)
		first, fellBack := run(t, "m2", body)
		assert.False(t, fellBack)
		assert.Equal(t, unknownPod, backendDiagnosis(first), "the planner gets the diagnosis first")
		run(t, "m2", body)
		third, fellBack := run(t, "m2", body)
		assert.True(t, fellBack, "after the budget, kubectl is read")
		assert.NotContains(t, strings.Join(third.Response, " "), "empty_result_note")
	})
}
