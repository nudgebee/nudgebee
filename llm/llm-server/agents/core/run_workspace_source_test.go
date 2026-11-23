package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/workspace"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A run nobody is watching gets its own workspace directory; a person's chat
// keeps the conversation's, so a later turn still finds what an earlier turn
// saved there.
func TestOnlyUnattendedSourcesGetTheirOwnWorkspace(t *testing.T) {
	for _, source := range []ConversationSource{
		ConversationSourceInvestigation,
		ConversationSourceAutomation,
		ConversationSourceInstantNotification,
	} {
		assert.True(t, isOwnRunWorkspaceSource(source), "%s reuses one conversation per alert or run", source)
	}

	for _, source := range []ConversationSource{
		ConversationSourceUserInvestigation,
		ConversationSourceUserInvestigationCLI,
		ConversationSourceLogQuery,
		ConversationSourcePrometheusQuery,
		ConversationSourceDashboardBuilder,
		ConversationSourceWorkflowBuilder,
		ConversationSourceOptimize,
		"",
	} {
		assert.False(t, isOwnRunWorkspaceSource(source), "%s is a person's session", source)
	}
}

func TestSavePreRunWorkspaceFilesUsesActiveRunScope(t *testing.T) {
	oldURL := config.Config.LlmServerWorkspaceLocalUrl
	t.Cleanup(func() { config.Config.LlmServerWorkspaceLocalUrl = oldURL })

	saved := map[string]string{}
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/api/v1/files/save", r.URL.Path)
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, "conv-1", body["conversation_id"])
		saved[body["path"]] = body["content"]
		_, _ = io.WriteString(w, `{}`)
	}))
	defer ws.Close()
	config.Config.LlmServerWorkspaceLocalUrl = ws.URL

	cfg := resolveSessionRequestConfigs(ConversationSessionRequestWithWorkspaceFiles(
		PreRunWorkspaceFile{
			Path:     "alert_metric_history_evt1.json",
			Content:  `{"now":[]}`,
			OnSaved:  "metric history saved note",
			OnFailed: "metric history fallback note",
		},
		PreRunWorkspaceFile{
			Path:    "event_evt1_evidence.json",
			Content: `{"pod_data":{}}`,
			OnSaved: "structured evidence saved note",
		},
	))
	ctx := security.NewRequestContextForSuperAdmin()
	ctx.SetContext(workspace.WithRunScope(ctx.GetContext(), "msg-123"))

	notes := savePreRunWorkspaceFiles(ctx, "acct-1", "conv-1", cfg.preRunWorkspaceFiles)

	assert.Equal(t, map[string]string{
		"runs/msg-123/alert_metric_history_evt1.json": `{"now":[]}`,
		"runs/msg-123/event_evt1_evidence.json":       `{"pod_data":{}}`,
	}, saved)
	assert.Equal(t, "metric history saved note\n\nstructured evidence saved note", notes)
}

func TestConversationSessionRequestWithWorkspaceFilesMergesAndCopies(t *testing.T) {
	first := []PreRunWorkspaceFile{{Path: "a.json", Content: "1", OnSaved: "note-a"}}
	second := []PreRunWorkspaceFile{{Path: "b.json", Content: "2", OnSaved: "note-b"}}
	cfg := resolveSessionRequestConfigs(
		ConversationSessionRequestWithWorkspaceFiles(first...),
		ConversationSessionRequestWithWorkspaceFiles(second...),
	)
	first[0].Content = "mutated"
	assert.Equal(t, []PreRunWorkspaceFile{
		{Path: "a.json", Content: "1", OnSaved: "note-a"},
		{Path: "b.json", Content: "2", OnSaved: "note-b"},
	}, cfg.preRunWorkspaceFiles)
}

func TestSavePreRunWorkspaceFilesAbortsOnUnavailableAndContinuesOnPerFileError(t *testing.T) {
	oldFn := savePreRunWorkspaceFileFn
	t.Cleanup(func() { savePreRunWorkspaceFileFn = oldFn })

	t.Run("aborts on workspace unavailability and emits fallback/missing notices", func(t *testing.T) {
		var seen []string
		savePreRunWorkspaceFileFn = func(ctx *security.RequestContext, _, _, filename, _ string) error {
			_, hasDeadline := ctx.GetContext().Deadline()
			assert.True(t, hasDeadline)
			seen = append(seen, filename)
			return errors.New("failed to create workspace: pod unschedulable")
		}
		ctx := security.NewRequestContextForSuperAdmin()
		notes := savePreRunWorkspaceFiles(ctx, "acct-1", "conv-1", []PreRunWorkspaceFile{
			{Path: "event_investigation_context_evt1.txt", Content: "inline overflow"},
			{Path: "evidence_logs_evt1.txt", Content: "logs", OnSaved: "use evidence logs"},
			{Path: "alert_metric_history_evt1.json", Content: "{}", OnSaved: "use metric history", OnFailed: "history fallback"},
		})
		assert.Equal(t, []string{"event_investigation_context_evt1.txt"}, seen)
		assert.NotContains(t, notes, "use evidence logs")
		assert.NotContains(t, notes, "use metric history")
		assert.Contains(t, notes, "history fallback")
		assert.Contains(t, notes, "Note: workspace file(s) event_investigation_context_evt1.txt could not be saved for this turn; rely on the inline evidence and do not try to read them.")
	})

	t.Run("continues on per-file error and omits failed note", func(t *testing.T) {
		var saved []string
		savePreRunWorkspaceFileFn = func(_ *security.RequestContext, _, _, filename, _ string) error {
			if filename == "evidence_logs_evt1.txt" {
				return errors.New("status 413: payload too large")
			}
			saved = append(saved, filename)
			return nil
		}
		ctx := security.NewRequestContextForSuperAdmin()
		notes := savePreRunWorkspaceFiles(ctx, "acct-1", "conv-1", []PreRunWorkspaceFile{
			{Path: "evidence_logs_evt1.txt", Content: "too big", OnSaved: "use logs"},
			{Path: "alert_metric_history_evt1.json", Content: "ok", OnSaved: "use history", OnFailed: "history fallback"},
		})
		assert.Equal(t, []string{"alert_metric_history_evt1.json"}, saved)
		assert.Equal(t, "use history", notes)
	})
}

func TestIsPreRunWorkspaceUnavailableError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "proxy call failed connection refused", err: errors.New("proxy call failed: dial tcp 10.0.0.1:8080: connect: connection refused"), want: true},
		{name: "connection refused", err: errors.New("Post http://pod/api/v1/files/save: connection refused"), want: true},
		{name: "dial tcp", err: errors.New("dial tcp 10.0.0.1:8080: i/o timeout"), want: true},
		{name: "load kubeconfig", err: errors.New(`failed to load workspace kubeconfig "/bad": no such file`), want: true},
		{name: "create kube config", err: errors.New("failed to create kubernetes config: invalid configuration"), want: true},
		{name: "create kube client", err: errors.New("failed to create kubernetes client: unauthorized"), want: true},
		{name: "payload too large", err: errors.New("status 413: payload too large"), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isPreRunWorkspaceUnavailableError(tc.err))
		})
	}
}
