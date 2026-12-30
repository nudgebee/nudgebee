package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"nudgebee/llm/knowledge"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func startNudgebeeQueryStub(t *testing.T, handler func(action string, input map[string]any) (int, string)) func() {
	return startNudgebeeQueryStubWithExpectedUser(t, "user-1", handler)
}

func startNudgebeeQueryStubForSystemUser(t *testing.T, handler func(action string, input map[string]any) (int, string)) func() {
	return startNudgebeeQueryStubWithExpectedUser(t, "", handler)
}

func startNudgebeeQueryStubWithExpectedUser(t *testing.T, expectedUser string, handler func(action string, input map[string]any) (int, string)) func() {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/rpc/query", r.URL.Path)
		assert.Equal(t, "tenant-123", r.Header.Get("x-tenant-id"))
		assert.Equal(t, expectedUser, r.Header.Get("x-user-id"))

		var payload struct {
			Action struct {
				Name string `json:"name"`
			} `json:"action"`
			Input map[string]any `json:"input"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		status, body := handler(payload.Action.Name, payload.Input)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))

	previous := config.Config.ServiceEndpoint
	config.Config.ServiceEndpoint = srv.URL
	return func() {
		config.Config.ServiceEndpoint = previous
		srv.Close()
	}
}

func nudgebeeContextWithoutUser() core.NbToolContext {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	secCtx := &security.SecurityContext{}
	if err := json.Unmarshal([]byte(`{"TenantId":"tenant-123","Roles":["tenant_admin"]}`), secCtx); err != nil {
		panic(err)
	}
	return core.NbToolContext{
		AccountId: "acc-1",
		Ctx:       security.NewRequestContext(context.Background(), secCtx, logger, nil, nil),
	}
}

func nudgebeeContextWithSystemUser() core.NbToolContext {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	secCtx := &security.SecurityContext{}
	payload := fmt.Sprintf(`{"TenantId":"tenant-123","UserId":%q,"Roles":["tenant_admin"]}`, security.GetSystemUserId())
	if err := json.Unmarshal([]byte(payload), secCtx); err != nil {
		panic(err)
	}
	return core.NbToolContext{
		AccountId: "acc-1",
		Ctx:       security.NewRequestContext(context.Background(), secCtx, logger, nil, nil),
	}
}

func TestNudgebeeToolsAllowSystemUser(t *testing.T) {
	cleanup := startNudgebeeQueryStubForSystemUser(t, func(action string, input map[string]any) (int, string) {
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	calls := []func() (core.NBToolResponse, error){
		func() (core.NBToolResponse, error) {
			return NudgebeeAccountsListTool{}.Call(nudgebeeContextWithSystemUser(), core.NBToolCallRequest{Arguments: map[string]any{}})
		},
		func() (core.NBToolResponse, error) {
			return NudgebeeIntegrationsListTool{}.Call(nudgebeeContextWithSystemUser(), core.NBToolCallRequest{Arguments: map[string]any{}})
		},
		func() (core.NBToolResponse, error) {
			return NudgebeeAgentHealthGetTool{}.Call(nudgebeeContextWithSystemUser(), core.NBToolCallRequest{Arguments: map[string]any{"account_id": "acc-1"}})
		},
	}
	for _, call := range calls {
		resp, err := call()
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	}
}

func TestNudgebeeToolsRequireRequestingUser(t *testing.T) {
	calls := []func() (core.NBToolResponse, error){
		func() (core.NBToolResponse, error) {
			return NudgebeeAccountsListTool{}.Call(nudgebeeContextWithoutUser(), core.NBToolCallRequest{Arguments: map[string]any{}})
		},
		func() (core.NBToolResponse, error) {
			return NudgebeeDocsSearchTool{}.Call(nudgebeeContextWithoutUser(), core.NBToolCallRequest{Command: "what is an account?"})
		},
		func() (core.NBToolResponse, error) {
			return NudgebeeIntegrationDiagnoseTool{}.Call(nudgebeeContextWithoutUser(), core.NBToolCallRequest{Arguments: map[string]any{"id": "integration-1"}})
		},
		func() (core.NBToolResponse, error) {
			return NudgebeeAgentHealthGetTool{}.Call(nudgebeeContextWithoutUser(), core.NBToolCallRequest{})
		},
		func() (core.NBToolResponse, error) {
			return NudgebeeNotificationDeliveriesListTool{}.Call(nudgebeeContextWithoutUser(), core.NBToolCallRequest{Arguments: map[string]any{}})
		},
		func() (core.NBToolResponse, error) {
			return NudgebeeNotificationRulesListTool{}.Call(nudgebeeContextWithoutUser(), core.NBToolCallRequest{Arguments: map[string]any{}})
		},
	}
	for _, call := range calls {
		resp, err := call()
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		assert.Contains(t, resp.Data, "refusing tenant-admin fallback")
	}
}

func TestNudgebeeAccountsListTool(t *testing.T) {
	var gotAction string
	var gotInput map[string]any
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		gotAction, gotInput = action, input
		return http.StatusOK, `{"rows":[{"id":"a1","account_name":"prod","status":"active"}]}`
	})
	defer cleanup()

	resp, err := NudgebeeAccountsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
		"status": "active", "cloud_provider": "aws", "name": "prod", "limit": float64(500),
	}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.Equal(t, "accounts_list", gotAction)
	assert.Equal(t, float64(100), gotInput["limit"])
	where := gotInput["where"].(map[string]any)
	assert.Equal(t, "active", where["status"].(map[string]any)["_eq"])
	assert.Equal(t, "aws", where["cloud_provider"].(map[string]any)["_eq"])
	assert.Equal(t, "%prod%", where["account_name"].(map[string]any)["_ilike"])
	assert.NotContains(t, resp.Data, "account_access")
}

func TestNudgebeeIntegrationsListTool(t *testing.T) {
	t.Run("filter by category database", func(t *testing.T) {
		var gotAction string
		var gotInput map[string]any
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			gotAction, gotInput = action, input
			return http.StatusOK, `{"rows":[{"id":"i1","name":"Postgres Prod","type":"postgresql","status":"active"}]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"category": "database",
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		assert.Equal(t, "integrations_list", gotAction)
		where := gotInput["where"].(map[string]any)
		assert.Equal(t, "database", where["category"].(map[string]any)["_eq"])
		// Verify fetch limit is default 100 + 1 for category queries
		assert.EqualValues(t, 101, gotInput["limit"])
	})

	t.Run("filter by category alias databases", func(t *testing.T) {
		var gotInput map[string]any
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			gotInput = input
			return http.StatusOK, `{"rows":[]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"category": "databases",
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		where := gotInput["where"].(map[string]any)
		assert.Equal(t, "database", where["category"].(map[string]any)["_eq"])
	})

	t.Run("filter by category alias queue maps to messaging_queue", func(t *testing.T) {
		var gotInput map[string]any
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			gotInput = input
			return http.StatusOK, `{"rows":[]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"category": "queue",
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		where := gotInput["where"].(map[string]any)
		assert.Equal(t, "messaging_queue", where["category"].(map[string]any)["_eq"])
	})

	t.Run("filter by category alias observability maps to observability_platform", func(t *testing.T) {
		var gotInput map[string]any
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			gotInput = input
			return http.StatusOK, `{"rows":[]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"category": "observability",
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		where := gotInput["where"].(map[string]any)
		assert.Equal(t, "observability_platform", where["category"].(map[string]any)["_eq"])
	})

	t.Run("filter by explicit types slice preserving case", func(t *testing.T) {
		var gotInput map[string]any
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			gotInput = input
			return http.StatusOK, `{"rows":[]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"types": []string{"ES", "postgresql"},
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		where := gotInput["where"].(map[string]any)
		assert.Equal(t, []any{"ES", "postgresql"}, where["type"].(map[string]any)["_in"])
	})

	t.Run("filter by single exact type preserving case", func(t *testing.T) {
		var gotInput map[string]any
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			gotInput = input
			return http.StatusOK, `{"rows":[]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"type": "ES",
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		where := gotInput["where"].(map[string]any)
		assert.Equal(t, "ES", where["type"].(map[string]any)["_eq"])
		// Verify fetch limit is default 20 + 1
		assert.EqualValues(t, 21, gotInput["limit"])
	})

	t.Run("conflicting selectors return error", func(t *testing.T) {
		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"category": "database",
			"type":     "github",
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		assert.Contains(t, resp.Data, "specify at most one of 'category', 'type', or 'types'")
	})

	t.Run("exact limit rows returned is not marked truncated", func(t *testing.T) {
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			assert.EqualValues(t, 3, input["limit"]) // limit 2 + 1 probe
			return http.StatusOK, `{"rows":[{"id":"1"},{"id":"2"}]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"limit": 2,
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		assert.Contains(t, resp.Data, `"truncated":false`)
		assert.Contains(t, resp.Data, `"total_returned":2`)
	})

	t.Run("extra probe row marks truncated true and is trimmed", func(t *testing.T) {
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			assert.EqualValues(t, 3, input["limit"]) // limit 2 + 1 probe
			return http.StatusOK, `{"rows":[{"id":"1"},{"id":"2"},{"id":"3"}]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"limit": 2,
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		assert.Contains(t, resp.Data, `"truncated":true`)
		assert.Contains(t, resp.Data, `"total_returned":2`)
		assert.NotContains(t, resp.Data, `"id":"3"`, "extra probe row must be trimmed")
	})
}

func TestNudgebeeCountsUseAggregateActions(t *testing.T) {
	tests := []struct {
		name        string
		tool        core.NBTool
		action      string
		groupBy     string
		filterKey   string
		filterValue string
	}{
		{name: "accounts", tool: NudgebeeAccountsCountTool{}, action: "accounts_aggregate", groupBy: "cloud_provider", filterKey: "cloud_provider", filterValue: "K8s"},
		{name: "integrations", tool: NudgebeeIntegrationsCountTool{}, action: "integrations_aggregate", groupBy: "type", filterKey: "type", filterValue: "github"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
				assert.Equal(t, test.action, action)
				assert.Equal(t, []any{test.groupBy}, input["group_by"])
				assert.Equal(t, []any{test.groupBy, "count"}, input["columns"])
				where := input["where"].(map[string]any)
				assert.Equal(t, test.filterValue, where[test.filterKey].(map[string]any)["_eq"])
				return http.StatusOK, `{"rows":[{"count":2}]}`
			})
			defer cleanup()

			resp, err := test.tool.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
				"group_by": test.groupBy, test.filterKey: test.filterValue,
			}})
			require.NoError(t, err)
			assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		})
	}

	t.Run("integrations count by category", func(t *testing.T) {
		cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
			assert.Equal(t, "integrations_aggregate", action)
			where := input["where"].(map[string]any)
			assert.Equal(t, "database", where["category"].(map[string]any)["_eq"])
			return http.StatusOK, `{"rows":[{"count":5}]}`
		})
		defer cleanup()

		resp, err := NudgebeeIntegrationsCountTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"category": "database",
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	})

	t.Run("integrations count conflicting selectors return error", func(t *testing.T) {
		resp, err := NudgebeeIntegrationsCountTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
			"category": "database",
			"type":     "github",
		}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		assert.Contains(t, resp.Data, "specify at most one of 'category', 'type', or 'types'")
	})
}

func TestNudgebeeIntegrationGetStatusTool(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		assert.Equal(t, "integrations_list", action)
		where := input["where"].(map[string]any)
		assert.Equal(t, []any{
			map[string]any{"name": map[string]any{"_ilike": "%Datadog%"}},
			map[string]any{"type": map[string]any{"_ilike": "%Datadog%"}},
		}, where["_or"])
		assert.Equal(t, []any{"id", "name", "type", "status", "updated_at", "integration_health"}, input["columns"])
		return http.StatusOK, `{"rows":[{"name":"Datadog","status":"active","integration_health":{"overall":{"status":"unhealthy","reason":"The last automatic connection check failed."},"scopes":{"acc-1":{"status":"unhealthy","last_checked_at":"2026-10-30T09:00:00Z"}}}}]}`
	})
	defer cleanup()

	resp, err := NudgebeeIntegrationGetStatusTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{"name": "Datadog"}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	var out struct {
		Rows []map[string]any `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	require.Len(t, out.Rows, 1)
	assert.Equal(t, "active", out.Rows[0]["status"], "configured status is passed through unchanged")
	assert.NotContains(t, out.Rows[0], "integration_health")
	health := out.Rows[0]["health"].(map[string]any)
	assert.Equal(t, "unhealthy", health["overall"].(map[string]any)["status"])
	assert.Equal(t, "2026-10-30T09:00:00Z", health["scopes"].(map[string]any)["acc-1"].(map[string]any)["last_checked_at"])
}

func TestNudgebeeIntegrationsListReturnsHealth(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		assert.Contains(t, input["columns"], "integration_health")
		// The query engine serializes JSON columns as text; the tool returns an object.
		return http.StatusOK, `{"rows":[{"name":"Loki","status":"enabled","integration_health":"{\"overall\":{\"status\":\"unknown\",\"reason\":\"1 of 3 accounts: The agent is not connected.\"},\"scopes\":{\"a1\":{\"status\":\"unknown\"},\"a2\":{\"status\":\"healthy\"},\"a3\":{\"status\":\"healthy\"}}}"}]}`
	})
	defer cleanup()

	resp, err := NudgebeeIntegrationsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	var out struct {
		Rows      []map[string]any `json:"rows"`
		Truncated bool             `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	require.Len(t, out.Rows, 1)
	health := out.Rows[0]["health"].(map[string]any)
	assert.Equal(t, "unknown", health["overall"].(map[string]any)["status"])
	assert.EqualValues(t, 2, health["differing_scopes"], "the list returns how many accounts differ, not every scope")
	assert.NotContains(t, health, "scopes")
	assert.NotContains(t, out.Rows[0], "integration_health")
}

func TestNudgebeeIntegrationToolsDescribeStatusVersusHealth(t *testing.T) {
	for _, tool := range []core.NBTool{NudgebeeIntegrationsListTool{}, NudgebeeIntegrationGetStatusTool{}} {
		desc := tool.Description()
		assert.Contains(t, desc, "'status', the configured on/off state", tool.Name())
		assert.Contains(t, desc, "'health', the last known working state from signals Nudgebee already stores", tool.Name())
		assert.Contains(t, desc, "unknown", tool.Name())
	}
}

// A Slack app is named after its workspace id, so a type word must find it by type.
func TestNudgebeeIntegrationGetStatusMatchesTypeWord(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		clauses := input["where"].(map[string]any)["_or"].([]any)
		assert.Equal(t, map[string]any{"type": map[string]any{"_ilike": "%google_chat%"}}, clauses[1])
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	resp, err := NudgebeeIntegrationGetStatusTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{"name": "google chat"}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
}

func TestNudgebeeNotificationDeliveriesListReadsAnAlertsDeliveries(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		switch action {
		case "notifications_list_deliveries":
			where := input["where"].(map[string]any)
			assert.Equal(t, map[string]any{"_eq": true}, where["is_final"])
			assert.Equal(t, map[string]any{"_eq": "event-1"}, where["event_id"])
			assert.Equal(t, map[string]any{"_eq": "fp-1"}, where["fingerprint"])
			assert.NotContains(t, where, "created_at")
			assert.Contains(t, input["columns"], "routed_by")
			assert.Equal(t, float64(21), input["limit"])
			return http.StatusOK, `{"rows":[{"status":"sent","platform":"slack","destination_name":"#alerts","routed_by":"[{\"id\":\"r1\",\"name\":\"Allow dev\"}]"}]}`
		case "notifications_aggregate_deliveries":
			assert.Equal(t, []any{"first_at"}, input["columns"], "an alert lookup reads no summary")
			return http.StatusOK, `{"rows":[{"first_at":"2026-10-20T00:00:00Z"}]}`
		}
		t.Fatalf("unexpected action %s", action)
		return 0, ""
	})
	defer cleanup()

	resp, err := NudgebeeNotificationDeliveriesListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
		"event_id": "event-1", "fingerprint": "fp-1",
	}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	row := out["deliveries"].([]any)[0].(map[string]any)
	assert.Equal(t, []any{map[string]any{"id": "r1", "name": "Allow dev"}}, row["routed_by"])
	assert.Equal(t, "2026-10-20T00:00:00Z", out["history_starts_at"])
	assert.NotContains(t, out, "note")
}

func TestNudgebeeNotificationDeliveriesListExplainsAnAlertWithoutDeliveries(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	resp, err := NudgebeeNotificationDeliveriesListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{"event_id": "event-1"}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	assert.Contains(t, out["note"], "only HIGH-priority alerts that triage did not silence")
	assert.NotContains(t, out, "history_starts_at")
}

func TestNudgebeeNotificationDeliveriesListWithoutAnAlertReadsATimeWindow(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		where, _ := input["where"].(map[string]any)
		switch {
		case action == "notifications_list_deliveries":
			since, err := time.Parse(time.RFC3339, where["created_at"].(map[string]any)["_gte"].(string))
			require.NoError(t, err)
			assert.WithinDuration(t, time.Now().Add(-6*time.Hour), since, time.Minute)
			assert.Equal(t, map[string]any{"_eq": "slack"}, where["platform"])
			return http.StatusOK, `{"rows":[{"status":"sent","destination_name":"#alerts"}]}`
		case input["group_by"] != nil:
			assert.Equal(t, []any{"status", "platform", "destination"}, input["group_by"])
			assert.Equal(t, map[string]any{"_eq": "slack"}, where["platform"])
			assert.Contains(t, where, "created_at")
			return http.StatusOK, `{"rows":[{"status":"failed","destination":"C1","count":40,"last_reason":"channel_not_found"}]}`
		}
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	resp, err := NudgebeeNotificationDeliveriesListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
		"platform": "slack", "hours": float64(6),
	}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	assert.Equal(t, "channel_not_found", out["summary"].([]any)[0].(map[string]any)["last_reason"])
	assert.NotContains(t, out, "note")
}

func TestNudgebeeNotificationDeliveriesListMatchesAnAlertName(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		where, _ := input["where"].(map[string]any)
		switch {
		case action == "notifications_list_deliveries":
			assert.Equal(t, []any{
				map[string]any{"title": map[string]any{"_ilike": "%QA44040LinkDown%"}},
				map[string]any{"fingerprint": map[string]any{"_ilike": "%QA44040LinkDown%"}},
			}, where["_or"])
			assert.Equal(t, map[string]any{"_eq": "slack"}, where["platform"])
			assert.Equal(t, map[string]any{"_eq": true}, where["is_final"])
			since, err := time.Parse(time.RFC3339, where["created_at"].(map[string]any)["_gte"].(string))
			require.NoError(t, err)
			assert.WithinDuration(t, time.Now().Add(-48*time.Hour), since, time.Minute)
			return http.StatusOK, `{"rows":[]}`
		case input["group_by"] != nil:
			t.Fatalf("an alert-name lookup reads no summary: the grouped table has no title")
		}
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	resp, err := NudgebeeNotificationDeliveriesListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
		"alert": "QA44040LinkDown", "platform": "slack", "hours": float64(48),
	}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	assert.Contains(t, out["note"], "No delivery in this window has a title or fingerprint containing this alert name")
	assert.NotContains(t, out["note"], "only HIGH-priority alerts", "a name miss is not an event with no notification")
}

func TestNudgebeeNotificationDeliveriesListFlagsATruncatedWindow(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		if action == "notifications_list_deliveries" {
			assert.Equal(t, float64(3), input["limit"])
			return http.StatusOK, `{"rows":[{"status":"sent"},{"status":"sent"},{"status":"sent"}]}`
		}
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	resp, err := NudgebeeNotificationDeliveriesListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
		"platform": "slack", "limit": float64(2),
	}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	assert.Equal(t, true, out["truncated"])
	assert.Len(t, out["deliveries"], 2)
	assert.Contains(t, out["note"], "only the newest 2 deliveries in the window")
	assert.Contains(t, out["note"], "NOT shown to be unsent")
}

// A name match can also be cut off at the limit; the missing firing must not
// read as unsent then either.
func TestNudgebeeNotificationDeliveriesListFlagsATruncatedAlertNameRead(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		if action == "notifications_list_deliveries" {
			return http.StatusOK, `{"rows":[{"status":"sent"},{"status":"sent"},{"status":"sent"}]}`
		}
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	resp, err := NudgebeeNotificationDeliveriesListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
		"alert": "QA44040LinkDown", "limit": float64(2),
	}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	assert.Equal(t, true, out["truncated"])
	assert.Contains(t, out["note"], "newest 2 deliveries matching that alert name")
	assert.Contains(t, out["note"], "NOT shown to be unsent")
}

func TestNudgebeeNotificationDeliveriesListReportsAFailedRead(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		return http.StatusForbidden, `{"error":"permission denied"}`
	})
	defer cleanup()

	resp, err := NudgebeeNotificationDeliveriesListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{"event_id": "event-1"}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
}

func TestNudgebeeNotificationRulesListTool(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		assert.Equal(t, "notifications_list_rules", action)
		assert.Contains(t, input["columns"], "notification_rule_mappings")
		assert.Equal(t, "%dev%", input["where"].(map[string]any)["name"].(map[string]any)["_ilike"])
		return http.StatusOK, `{"rows":[{"name":"Allow dev","sources":["troubleshoot"]}]}`
	})
	defer cleanup()

	resp, err := NudgebeeNotificationRulesListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{"name": "dev"}})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.Contains(t, resp.Data, `"rules":[{"name":"Allow dev"`)
	assert.Contains(t, resp.Data, `"truncated":false`)
}

// For a reader without a tenant-wide role api-server returns only the rules of
// their own accounts, which would read as the tenant's whole list.
func TestNudgebeeNotificationRulesListRefusesAccountScopedReaders(t *testing.T) {
	called := false
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		called = true
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	readerContext := func(fields string) core.NbToolContext {
		secCtx := &security.SecurityContext{}
		require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"tenant-123","UserId":"user-1","AccountIds":["acc-1"],`+fields+`}`), secCtx))
		return core.NbToolContext{
			AccountId: "acc-1",
			Ctx:       security.NewRequestContext(context.Background(), secCtx, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil),
		}
	}

	resp, err := NudgebeeNotificationRulesListTool{}.Call(readerContext(`"Roles":["account_admin"]`), core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, "not permitted")
	assert.False(t, called)

	for _, fields := range []string{`"Roles":["tenant_admin_readonly"]`, `"Roles":[],"CustomPermissions":{"notifications:Read":true}`} {
		resp, err = NudgebeeNotificationRulesListTool{}.Call(readerContext(fields), core.NBToolCallRequest{Arguments: map[string]any{}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, fields)
	}
	assert.True(t, called)
}

func TestNudgebeeLookupToolsRequireIdentifier(t *testing.T) {
	for _, tool := range []core.NBTool{NudgebeeAccountGetTool{}, NudgebeeIntegrationGetStatusTool{}} {
		for _, arguments := range []map[string]any{{}, {"id": "  ", "name": "\t"}} {
			resp, err := tool.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: arguments})
			require.NoError(t, err)
			assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		}
	}
}

func TestNudgebeeStringArgumentsAreTrimmed(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		assert.Equal(t, "accounts_list", action)
		where := input["where"].(map[string]any)
		assert.Len(t, where, 1)
		assert.Equal(t, "active", where["status"].(map[string]any)["_eq"])
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()

	resp, err := NudgebeeAccountsListTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{
		"status": "  active  ", "cloud_provider": "  ", "name": "\t",
	}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
}

func TestNudgebeeToolsAreReadOnly(t *testing.T) {
	tools := []interface {
		InferToolRequestType(*security.RequestContext, string, string) (core.ToolRequestType, error)
	}{
		NudgebeeAccountsListTool{}, NudgebeeAccountsCountTool{}, NudgebeeAccountGetTool{},
		NudgebeeIntegrationsListTool{}, NudgebeeIntegrationsCountTool{}, NudgebeeIntegrationGetStatusTool{},
		NudgebeeIntegrationDiagnoseTool{},
		NudgebeeAgentHealthGetTool{},
		NudgebeeDocsSearchTool{},
		NudgebeeNotificationDeliveriesListTool{},
		NudgebeeNotificationRulesListTool{},
	}
	for _, tool := range tools {
		requestType, err := tool.InferToolRequestType(nil, "", "")
		require.NoError(t, err)
		assert.Equal(t, core.ToolRequestTypeRead, requestType)
	}
}

func TestNudgebeeAgentHealthGetSanitizesConnectionStatus(t *testing.T) {
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		assert.Equal(t, "agents_list_health", action)
		where := input["where"].(map[string]any)
		assert.Equal(t, "acc-1", where["cloud_account_id"].(map[string]any)["_eq"])
		return http.StatusOK, `{"rows":[null,{"cloud_account_id":"acc-1","type":"k8s","status":"CONNECTED","connection_status":{"prometheusConnection":false,"logsConnection":true,"nodeAgentCount":3,"prometheusUrl":"http://secret.internal","logProviderConfig":{"token":"secret"},"schedule_jobs":[{"id":"internal"}]}}]}`
	})
	defer cleanup()

	resp, err := NudgebeeAgentHealthGetTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.Contains(t, resp.Data, `"prometheusConnection":false`)
	assert.Contains(t, resp.Data, `"nodeAgentCount":3`)
	assert.Contains(t, resp.Data, `"deployment_model":"kubernetes_agent"`)
	assert.Contains(t, resp.Data, `"overall_health":"degraded"`)
	assert.Contains(t, resp.Data, `"prometheus":"disconnected"`)
	assert.Contains(t, resp.Data, `"kind":"heartbeat"`)
	assert.NotContains(t, resp.Data, "prometheusUrl")
	assert.NotContains(t, resp.Data, "logProviderConfig")
	assert.NotContains(t, resp.Data, "schedule_jobs")
	assert.NotContains(t, resp.Data, "secret")
	var normalized struct {
		Rows []map[string]any `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &normalized))
	require.Len(t, normalized.Rows, 1, "null rows must be removed before normalization")
	require.NotNil(t, normalized.Rows[0])
}

func TestNudgebeeHealthNormalization(t *testing.T) {
	healthyKubernetesFeatures := map[string]any{
		"relayConnection": true, "prometheusConnection": true,
		"alertManagerConnection": true, "logsConnection": true,
		"nodeAgentConnection": true, "opencostConnection": true,
	}
	tests := []struct {
		name      string
		agentType any
		status    any
		features  map[string]any
		model     string
		signal    string
		overall   string
		opencost  string
	}{
		{name: "healthy kubernetes", agentType: "k8s", status: "CONNECTED", features: healthyKubernetesFeatures, model: "kubernetes_agent", signal: "heartbeat", overall: "healthy", opencost: "healthy"},
		{name: "degraded kubernetes", agentType: "k8s", status: "CONNECTED", features: map[string]any{"logsConnection": false}, model: "kubernetes_agent", signal: "heartbeat", overall: "degraded", opencost: "unknown"},
		{name: "incomplete kubernetes", agentType: "k8s", status: "CONNECTED", features: map[string]any{"prometheusConnection": true}, model: "kubernetes_agent", signal: "heartbeat", overall: "unknown", opencost: "unknown"},
		{name: "server managed opencost", agentType: "k8s", status: "CONNECTED", features: map[string]any{"relayConnection": true, "prometheusConnection": true, "alertManagerConnection": true, "logsConnection": true, "nodeAgentConnection": true, "opencostConnection": false, "opencostServerSide": true}, model: "kubernetes_agent", signal: "heartbeat", overall: "healthy", opencost: "server_managed"},
		{name: "disconnected proxy", agentType: "proxy", status: "NOT_CONNECTED", features: map[string]any{}, model: "vm_proxy", signal: "heartbeat", overall: "disconnected", opencost: "unknown"},
		{name: "connected proxy lacks datasource health", agentType: "proxy", status: "CONNECTED", features: map[string]any{}, model: "vm_proxy", signal: "heartbeat", overall: "unknown", opencost: "unknown"},
		{name: "agentless cloud lacks sync evidence", agentType: "AWS", status: "CONNECTED", features: map[string]any{}, model: "agentless_cloud", signal: "synchronization", overall: "unknown", opencost: "unknown"},
		{name: "agentless disconnected record lacks sync evidence", agentType: "Azure", status: "NOT_CONNECTED", features: map[string]any{}, model: "agentless_cloud", signal: "synchronization", overall: "unknown", opencost: "unknown"},
		{name: "agentless stale record lacks sync evidence", agentType: "GCP", status: "STALE", features: map[string]any{}, model: "agentless_cloud", signal: "synchronization", overall: "unknown", opencost: "unknown"},
		{name: "unknown type and status", agentType: "other", status: nil, features: map[string]any{}, model: "unknown", signal: "unknown", overall: "unknown", opencost: "unknown"},
		{name: "nil feature evidence", agentType: "k8s", status: "CONNECTED", features: nil, model: "kubernetes_agent", signal: "heartbeat", overall: "unknown", opencost: "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			featureHealth := nudgebeeFeatureHealth(tc.features)
			assert.Equal(t, tc.model, nudgebeeDeploymentModel(tc.agentType))
			assert.Equal(t, tc.signal, nudgebeeHealthSignalKind(tc.agentType))
			assert.Equal(t, tc.overall, nudgebeeRowHealth(tc.agentType, tc.status, featureHealth, nil, nil))
			assert.Equal(t, tc.opencost, featureHealth["opencost"])
		})
	}
	assert.Equal(t, "unknown", nudgebeeHealthSignalStatus("AWS", "CONNECTED", nil))
	assert.Equal(t, "2026-09-06T00:00:00Z", nudgebeeHealthSignalObservedAt("AWS", nil, "2026-09-06T00:00:00Z", nil))
	for _, status := range []string{"CONNECTED", "NOT_CONNECTED"} {
		assert.Equal(t, "unknown", nudgebeeHealthSignalStatus("future_agent", status, nil))
		assert.Nil(t, nudgebeeHealthSignalObservedAt("future_agent", "2026-09-06T00:00:00Z", "2026-09-06T01:00:00Z", nil))
	}
	model, overall := nudgebeeAggregateHealth(nil)
	assert.Equal(t, "unknown", model)
	assert.Equal(t, "unknown", overall)

	rows := []map[string]any{
		nil,
		{"deployment_model": "kubernetes_agent", "overall_health": "degraded"},
		nil,
		{"deployment_model": "vm_proxy", "overall_health": "stale"},
	}
	model, overall = nudgebeeAggregateHealth(rows)
	assert.Equal(t, "mixed", model)
	assert.Equal(t, "degraded", overall, "aggregate severity must not depend on row order")
	slices.Reverse(rows)
	_, reversedOverall := nudgebeeAggregateHealth(rows)
	assert.Equal(t, overall, reversedOverall)
}

func TestNudgebeeFeatureHealthForModelFiltersIrrelevantFeatures(t *testing.T) {
	features := map[string]any{
		"relayConnection":        true,
		"prometheusConnection":   false,
		"alertManagerConnection": true,
		"logsConnection":         false,
		"nodeAgentConnection":    true,
		"opencostConnection":     false,
		"opencostServerSide":     true,
	}

	assert.Empty(t, nudgebeeFeatureHealthForModel(features, "agentless_cloud"))
	assert.Equal(t, map[string]string{"relay": "healthy"}, nudgebeeFeatureHealthForModel(features, "vm_proxy"))
	assert.Equal(t, map[string]string{
		"relay":        "healthy",
		"prometheus":   "disconnected",
		"alertmanager": "healthy",
		"logs":         "disconnected",
		"node_agents":  "healthy",
		"opencost":     "server_managed",
	}, nudgebeeFeatureHealthForModel(features, "kubernetes_agent"))
	assert.Empty(t, nudgebeeFeatureHealthForModel(features, "unknown"))
}

// When the cluster's logs come from the agent's ClickHouse, logsConnection (the agent's
// Loki / Elasticsearch check) says nothing about them: logs health is the ClickHouse
// logs check, which means the logs table is present. The server's provider check
// finding them unusable reads as down, as it does on the agent page.
func TestNudgebeeFeatureHealthClickHouseLogs(t *testing.T) {
	status := func(provider string, chLogs any, stampErr string) map[string]any {
		s := map[string]any{
			"logsConnection":           false,
			"clickhouseLogsConnection": chLogs,
			"logProviderConfig":        map[string]any{"secret": "x"},
		}
		if provider != "" {
			entry := map[string]any{"provider": provider, "source": "agent"}
			if stampErr != "" {
				entry["error"] = stampErr
			}
			s["providerStatus"] = map[string]any{"checkedAt": "2026-10-17T10:00:00Z", "logs": entry}
		}
		return s
	}
	logsHealth := func(s map[string]any) string { return nudgebeeFeatureHealth(nudgebeeAgentFeatures(s))["logs"] }

	features := nudgebeeAgentFeatures(status("otel_clickhouse", true, ""))
	assert.Equal(t, "otel_clickhouse", features["logsServedBy"])
	assert.Equal(t, true, features["clickhouseLogsConnection"])
	assert.NotContains(t, features, "providerStatus", "the stamp itself is never passed through")
	assert.NotContains(t, features, "logProviderConfig")
	assert.Equal(t, "healthy", logsHealth(status("otel_clickhouse", true, "")))

	assert.Equal(t, "disconnected", logsHealth(status("otel_clickhouse", false, "")))
	// An agent that does not report the check.
	assert.Equal(t, "unknown", logsHealth(status("otel_clickhouse", nil, "")))

	// The server could not use ClickHouse logs, whatever the agent's flag says.
	failed := nudgebeeAgentFeatures(status("otel_clickhouse", true, "raw resolver text"))
	assert.Equal(t, true, failed["logsServedByFailed"])
	assert.NotContains(t, failed, "error", "the error text is never passed through")
	assert.Equal(t, "disconnected", nudgebeeFeatureHealth(failed)["logs"])
	assert.Equal(t, "disconnected", logsHealth(status("otel_clickhouse", nil, "raw resolver text")))

	// Any other logs provider is still judged by logsConnection.
	for _, provider := range []string{"", "loki"} {
		features := nudgebeeAgentFeatures(status(provider, true, "raw resolver text"))
		assert.NotContains(t, features, "logsServedBy")
		assert.NotContains(t, features, "logsServedByFailed")
		assert.Equal(t, "disconnected", nudgebeeFeatureHealth(features)["logs"])
	}
}

func TestNudgebeeHealthErrorClassification(t *testing.T) {
	tests := []struct {
		message string
		want    string
	}{
		{message: "ClientSecretCredential authentication failed: RESPONSE 401 Unauthorized; permission denied", want: "AUTHENTICATION_FAILED"},
		{message: "operation error STS: InvalidClientTokenId", want: "AUTHENTICATION_FAILED"},
		{message: "ExpiredTokenException: the security token expired", want: "AUTHENTICATION_FAILED"},
		{message: "request failed: HTTP 403 Forbidden", want: "AUTHORIZATION_FAILED"},
		{message: "AccessDeniedException on the CUR bucket", want: "AUTHORIZATION_FAILED"},
		{message: "rpc error: code = PermissionDenied", want: "AUTHORIZATION_FAILED"},
		{message: "AuthorizationFailed for subscription", want: "AUTHORIZATION_FAILED"},
		{message: "dial tcp: DNS lookup: no such host", want: "DNS_FAILED"},
		{message: "x509: certificate signed by unknown authority", want: "TLS_FAILED"},
		{message: "context deadline exceeded", want: "TIMEOUT"},
		{message: "dial tcp: connection refused", want: "ENDPOINT_UNREACHABLE"},
		{message: "invalid configuration: missing required region", want: "INVALID_CONFIGURATION"},
		{message: "503 Service Unavailable", want: "PROVIDER_UNAVAILABLE"},
		{message: "no recent data was received", want: "NO_RECENT_DATA"},
		{message: "provider returned an unfamiliar failure", want: "UNKNOWN_FAILURE"},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			got, ok := nudgebeeHealthError(tc.message)
			require.True(t, ok)
			assert.Equal(t, tc.want, got["reason_code"])
			assert.NotEmpty(t, got["summary"])
		})
	}
	for _, empty := range []any{nil, "", "   ", float64(403)} {
		_, ok := nudgebeeHealthError(empty)
		assert.False(t, ok)
	}

	for _, nearMiss := range []string{
		"provider connected through port 5030",
		"request id 403abc completed",
		"certificate rotation is scheduled",
		"using timeout-service.example.com",
	} {
		got, ok := nudgebeeHealthError(nearMiss)
		require.True(t, ok)
		assert.Equal(t, "UNKNOWN_FAILURE", got["reason_code"])
	}
}

func TestNudgebeeAgentHealthGetSanitizesProviderError(t *testing.T) {
	rawError := "ClientSecretCredential authentication failed at https://login.microsoftonline.com/tenant-id/oauth2/v2.0/token: 401 Unauthorized: invalid_client, invalid client secret; trace ID secret-trace-id"
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		assert.Equal(t, "agents_list_health", action)
		body, err := json.Marshal(map[string]any{"rows": []map[string]any{
			{
				"cloud_account_id": "acc-1", "type": "Azure", "status": "CONNECTED",
				"last_connected_at": "2026-09-06T00:00:00Z", "status_message": rawError,
			},
			{
				"cloud_account_id": "acc-1", "type": "k8s", "status": "CONNECTED",
				"status_message": "certificate rotation is scheduled",
			},
		}})
		require.NoError(t, err)
		return http.StatusOK, string(body)
	})
	defer cleanup()

	resp, err := NudgebeeAgentHealthGetTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.NotContains(t, resp.Data, "login.microsoftonline.com")
	assert.NotContains(t, resp.Data, "tenant-id")
	assert.NotContains(t, resp.Data, "secret-trace-id")

	var normalized struct {
		Rows []struct {
			StatusMessage string            `json:"status_message"`
			HealthError   map[string]string `json:"health_error"`
			HealthSignal  map[string]any    `json:"health_signal"`
			OverallHealth string            `json:"overall_health"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &normalized))
	require.Len(t, normalized.Rows, 2)
	row := normalized.Rows[0]
	assert.Equal(t, "AUTHENTICATION_FAILED", row.HealthError["reason_code"])
	assert.Equal(t, "The provider rejected authentication.", row.HealthError["summary"])
	assert.Equal(t, row.HealthError["summary"], row.StatusMessage)
	assert.Equal(t, "unknown", row.HealthSignal["status"])
	assert.Nil(t, row.HealthSignal["observed_at"])
	assert.Equal(t, "unknown", row.OverallHealth)
	assert.Equal(t, "certificate rotation is scheduled", normalized.Rows[1].StatusMessage)
	assert.Empty(t, normalized.Rows[1].HealthError)
}

func TestNudgebeeAgentHealthGetNormalizesAgentlessSynchronization(t *testing.T) {
	previousNow := nudgebeeNow
	t.Cleanup(func() { nudgebeeNow = previousNow })
	nudgebeeNow = func() time.Time { return time.Date(2026, 9, 6, 10, 5, 0, 0, time.UTC) }
	rawError := "AccessDeniedException for https://provider.example/account/secret-id"
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		assert.Equal(t, "agents_list_health", action)
		assert.Contains(t, input["columns"], "last_synced_at")
		return http.StatusOK, `{"rows":[{"cloud_account_id":"acc-1","type":"AWS","status":"CONNECTED","last_synced_at":"2026-09-06T10:00:00Z","connection_status":{"events":{"end":"2026-09-06T09:59:00Z","err":""},"resources":{"updated_at":"2026-09-06T09:58:00Z","err":"` + rawError + `"},"recommendations":{"updated_at":"2026-09-06T09:57:00Z","err":""},"spends":{"updated_at":"2026-09-06T09:56:00Z","err":""},"account_number":"123456789012","cf_stack":{"stack_name":"secret"}}}]} `
	})
	defer cleanup()

	resp, err := NudgebeeAgentHealthGetTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.NotContains(t, resp.Data, "provider.example")
	assert.NotContains(t, resp.Data, "123456789012")
	assert.NotContains(t, resp.Data, "cf_stack")

	var normalized struct {
		Rows []struct {
			OverallHealth         string                    `json:"overall_health"`
			HealthSignal          map[string]any            `json:"health_signal"`
			FeatureHealth         map[string]string         `json:"feature_health"`
			SynchronizationHealth map[string]map[string]any `json:"synchronization_health"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &normalized))
	require.Len(t, normalized.Rows, 1)
	row := normalized.Rows[0]
	assert.Equal(t, "degraded", row.OverallHealth)
	assert.Empty(t, row.FeatureHealth)
	assert.Equal(t, "degraded", row.HealthSignal["status"])
	assert.Equal(t, "2026-09-06T10:00:00Z", row.HealthSignal["observed_at"])
	assert.Equal(t, "healthy", row.SynchronizationHealth["events"]["status"])
	assert.Equal(t, "2026-09-06T09:59:00Z", row.SynchronizationHealth["events"]["observed_at"])
	assert.Equal(t, "disconnected", row.SynchronizationHealth["resources"]["status"])
	resourceError := row.SynchronizationHealth["resources"]["health_error"].(map[string]any)
	assert.Equal(t, "AUTHORIZATION_FAILED", resourceError["reason_code"])
}

func TestNudgebeeAgentHealthGetKeepsIncompleteSynchronizationUnknown(t *testing.T) {
	previousNow := nudgebeeNow
	t.Cleanup(func() { nudgebeeNow = previousNow })
	nudgebeeNow = func() time.Time { return time.Date(2026, 9, 6, 10, 5, 0, 0, time.UTC) }
	cleanup := startNudgebeeQueryStub(t, func(string, map[string]any) (int, string) {
		return http.StatusOK, `{"rows":[{"cloud_account_id":"acc-1","type":"GCP","status":"CONNECTED","last_synced_at":"2026-09-06T10:00:00Z","connection_status":{"events":{"end":"2026-09-06T09:59:00Z","err":""},"resources":{"updated_at":"timestamp-secret","err":""},"recommendations":{"updated_at":{"token":"object-secret"},"err":""},"spends":{"end":["list-secret"],"err":""}}}]}`
	})
	defer cleanup()

	resp, err := NudgebeeAgentHealthGetTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{})
	require.NoError(t, err)
	assert.Contains(t, resp.Data, `"overall_health":"unknown"`)
	assert.Contains(t, resp.Data, `"status":"unknown"`)
	assert.NotContains(t, resp.Data, "timestamp-secret")
	assert.NotContains(t, resp.Data, "object-secret")
	assert.NotContains(t, resp.Data, "list-secret")
}

func TestNudgebeeAgentHealthGetNormalizesProxyDatasources(t *testing.T) {
	previousNow := nudgebeeNow
	t.Cleanup(func() { nudgebeeNow = previousNow })
	nudgebeeNow = func() time.Time { return time.Date(2026, 9, 6, 10, 5, 0, 0, time.UTC) }
	rawError := "dial tcp database.internal:5432: connection refused; password=secret"
	cleanup := startNudgebeeQueryStub(t, func(string, map[string]any) (int, string) {
		return http.StatusOK, `{"rows":[{"cloud_account_id":"acc-1","type":"proxy","status":"CONNECTED","connection_status":{"datasources":{"ds-secret-id":{"name":"orders","type":"postgresql","proxy_type":"database","status":"unhealthy","last_check":"timestamp-secret","error":"` + rawError + `","token":"secret"},"ds-2":{"name":"cache","type":"redis","status":"healthy","last_check":"2026-09-06T09:59:00Z"}}}}]}`
	})
	defer cleanup()

	resp, err := NudgebeeAgentHealthGetTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{})
	require.NoError(t, err)
	assert.NotContains(t, resp.Data, "database.internal")
	assert.NotContains(t, resp.Data, "password")
	assert.NotContains(t, resp.Data, "ds-secret-id")
	assert.NotContains(t, resp.Data, `"token"`)
	assert.NotContains(t, resp.Data, "timestamp-secret")

	var normalized struct {
		Rows []struct {
			OverallHealth    string            `json:"overall_health"`
			FeatureHealth    map[string]string `json:"feature_health"`
			DatasourceHealth []map[string]any  `json:"datasource_health"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &normalized))
	require.Len(t, normalized.Rows, 1)
	assert.Equal(t, "degraded", normalized.Rows[0].OverallHealth)
	assert.Equal(t, map[string]string{"relay": "unknown"}, normalized.Rows[0].FeatureHealth)
	require.Len(t, normalized.Rows[0].DatasourceHealth, 2)
	assert.Equal(t, "cache", normalized.Rows[0].DatasourceHealth[0]["name"])
	assert.Equal(t, "orders", normalized.Rows[0].DatasourceHealth[1]["name"])
	assert.Equal(t, "disconnected", normalized.Rows[0].DatasourceHealth[1]["status"])
	healthError := normalized.Rows[0].DatasourceHealth[1]["health_error"].(map[string]any)
	assert.Equal(t, "ENDPOINT_UNREACHABLE", healthError["reason_code"])
}

func TestNudgebeeHealthFreshnessRejectsMissingMalformedAndExpiredTimestamps(t *testing.T) {
	now := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	assert.Equal(t, "unknown", nudgebeeFreshnessVerdict(nil, time.Hour, now))
	assert.Equal(t, "unknown", nudgebeeFreshnessVerdict("not-a-time", time.Hour, now))
	assert.Equal(t, "unknown", nudgebeeFreshnessVerdict("2026-09-06T12:06:00Z", time.Hour, now))
	assert.Equal(t, "stale", nudgebeeFreshnessVerdict("2026-09-06T10:59:59Z", time.Hour, now))
	assert.Equal(t, "healthy", nudgebeeFreshnessVerdict("2026-09-06T11:00:00Z", time.Hour, now))

	missingTimestamps := map[string]any{
		"events":          map[string]any{"err": ""},
		"resources":       map[string]any{"err": ""},
		"recommendations": map[string]any{"err": ""},
		"spends":          map[string]any{"err": ""},
	}
	assert.Equal(t, "unknown", nudgebeeEvidenceHealth(nudgebeeSynchronizationHealth(missingTimestamps, now)))

	staleDatasource := nudgebeeDatasourceHealth(map[string]any{"datasources": map[string]any{
		"ds-1": map[string]any{"name": "orders", "status": "healthy", "last_check": "2026-09-06T11:29:59Z"},
	}}, now)
	require.Len(t, staleDatasource, 1)
	assert.Equal(t, "stale", staleDatasource[0]["status"])
	assert.Equal(t, "stale", nudgebeeDatasourceOverallHealth(staleDatasource))
}

func TestNudgebeeIntegrationDiagnoseTool(t *testing.T) {
	cleanup := startRPCStub(t, "/rpc/integration", func(action string, input map[string]any) (int, string) {
		assert.Equal(t, "integrations_diagnose_connection", action)
		request := input["request"].(map[string]any)
		assert.Equal(t, "integration-1", request["integration_id"])
		return http.StatusOK, `{"success":false,"health":"unhealthy","stage":"authentication","reason_code":"AUTHENTICATION_FAILED","summary":"The integration endpoint rejected authentication."}`
	})
	defer cleanup()

	resp, err := NudgebeeIntegrationDiagnoseTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{"id": "  integration-1  "}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.Contains(t, resp.Data, `"reason_code":"AUTHENTICATION_FAILED"`)
	assert.Contains(t, NudgebeeIntegrationDiagnoseTool{}.Description(), "unsupported")
}

func TestNudgebeeIntegrationDiagnoseToolRequiresID(t *testing.T) {
	resp, err := NudgebeeIntegrationDiagnoseTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, "exact integration id")
}

func TestNudgebeeDocsSearchFiltersAndFormatsProductDocs(t *testing.T) {
	previous := queryNudgebeeDocs
	t.Cleanup(func() { queryNudgebeeDocs = previous })
	queryNudgebeeDocs = func(_ context.Context, userID, accountID, _, query, module, _ string, count int, conversationID, messageID, agentID string, track bool, filters ...map[string]any) knowledge.RAGSearchResults {
		assert.Equal(t, "user-1", userID)
		assert.Equal(t, "acc-1", accountID)
		assert.Equal(t, "what is an account?", query)
		assert.Equal(t, nudgebeeDocsModule, module)
		assert.Equal(t, nudgebeeDocsResultLimit, count)
		assert.True(t, track)
		require.Equal(t, []map[string]any{{"source": nudgebeeDocsSource}}, filters)
		return knowledge.RAGSearchResults{
			{Document: "<p>An account&nbsp;groups   resources.</p>", Metadata: map[string]any{
				"title": "Accounts &amp; access", "section": " Concepts ", "url": "https://docs.nudgebee.com/accounts",
			}},
			{Document: "<p>An account&nbsp;groups   resources.</p>", Metadata: map[string]any{
				"title": "Accounts &amp; access", "section": " Concepts ", "url": "https://docs.nudgebee.com/accounts",
			}},
			{Document: "Accounts can contain integrations.", Metadata: map[string]any{
				"title": "Accounts &amp; access", "section": "Integrations", "url": "https://docs.nudgebee.com/accounts",
			}},
			{Document: "A second useful result.", Metadata: map[string]any{
				"title": 123, "section": []string{"bad"}, "url": 42,
			}},
		}
	}

	resp, err := NudgebeeDocsSearchTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Command: "  what is an account?  "})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
	assert.Equal(t, core.NBToolResponseTypeText, resp.Type)
	assert.Contains(t, resp.Data, "Title: Accounts & access")
	assert.Contains(t, resp.Data, "Evidence: An account groups resources.")
	assert.Contains(t, resp.Data, "A second useful result.")
	assert.NotContains(t, resp.Data, "<p>")
	assert.Contains(t, resp.Data, "Accounts can contain integrations.")
	assert.Equal(t, 1, strings.Count(resp.Data, "Evidence: An account groups resources."))
	assert.NotContains(t, resp.Data, "Note:", "four results is under the top-K limit, so nothing was cut")
	require.Len(t, resp.References, 1)
	assert.Equal(t, "https://docs.nudgebee.com/accounts", resp.References[0].Url)
	assert.Equal(t, "Accounts & access", resp.References[0].Text)
}

func TestNudgebeeDocsSearchNoResultDoesNotFallback(t *testing.T) {
	previous := queryNudgebeeDocs
	t.Cleanup(func() { queryNudgebeeDocs = previous })
	calls := 0
	queryNudgebeeDocs = func(_ context.Context, _, _, _, _, _, _ string, _ int, _, _, _ string, _ bool, _ ...map[string]any) knowledge.RAGSearchResults {
		calls++
		return nil
	}

	resp, err := NudgebeeDocsSearchTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Command: "unknown feature"})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, nudgebeeDocsNoResult, resp.Data)
	assert.Empty(t, resp.References)
}

func TestFormatNudgebeeDocsResultsBoundsAndDeduplicates(t *testing.T) {
	longDocument := strings.Repeat("évidence ", nudgebeeDocsExcerptMaxRunes)
	data, references, selected, truncated := formatNudgebeeDocsResults(knowledge.RAGSearchResults{
		{Document: longDocument, Metadata: map[string]any{"title": "Long", "url": "https://docs.nudgebee.com/long"}},
		{Document: longDocument, Metadata: map[string]any{"title": "Long", "url": "https://docs.nudgebee.com/long"}},
		{Document: "unsafe URL remains evidence-only", Metadata: map[string]any{"url": "javascript:alert(1)"}},
	})

	assert.True(t, truncated)
	assert.Equal(t, 2, selected)
	assert.LessOrEqual(t, len([]rune(data)), nudgebeeDocsOutputMaxRunes)
	assert.Contains(t, data, "…")
	assert.NotContains(t, data, "ignored duplicate")
	assert.NotContains(t, data, "javascript:")
	require.Len(t, references, 1)
}

func TestFormatNudgebeeDocsResultsDeduplicatesTruncatedEvidence(t *testing.T) {
	sharedPrefix := strings.Repeat("same ", nudgebeeDocsExcerptMaxRunes)
	_, _, selected, truncated := formatNudgebeeDocsResults(knowledge.RAGSearchResults{
		{Document: sharedPrefix + "first suffix"},
		{Document: sharedPrefix + "second suffix"},
	})

	assert.True(t, truncated)
	assert.Equal(t, 1, selected)
}

func TestNormalizeNudgebeeDocsTextHandlesEscapedAndAttributedTags(t *testing.T) {
	input := `2 < 3 &amp;&amp; &lt;p note="latency > 500ms"&gt;healthy&nbsp;now&lt;/p&gt;`
	assert.Equal(t, "2 < 3 && healthy now", normalizeNudgebeeDocsText(input))
}

func TestNudgebeeDocsURLPreservesQueryParameters(t *testing.T) {
	assert.Equal(t,
		"https://docs.nudgebee.com/search?q=accounts&section=setup",
		nudgebeeDocsURL(map[string]any{"url": "  https://docs.nudgebee.com/search?q=accounts&amp;section=setup  "}),
	)
}

func TestTruncateNudgebeeDocsTextPreservesRuneBound(t *testing.T) {
	assert.Empty(t, truncateNudgebeeDocsText("content", 0))
	assert.Equal(t, "…", truncateNudgebeeDocsText("évidence", 1))
	assert.Equal(t, "év…", truncateNudgebeeDocsText("évidence", 3))
	assert.Equal(t, "short", truncateNudgebeeDocsText("short", 5))
}

func TestNudgebeeDocsSearchSaysWhenTopKIsFull(t *testing.T) {
	previous := queryNudgebeeDocs
	t.Cleanup(func() { queryNudgebeeDocs = previous })
	queryNudgebeeDocs = func(_ context.Context, _, _, _, _, _, _ string, count int, _, _, _ string, _ bool, _ ...map[string]any) knowledge.RAGSearchResults {
		var out knowledge.RAGSearchResults
		for i := range count {
			out = append(out, knowledge.RAGSearchResult{Document: fmt.Sprintf("result %d", i)})
		}
		return out
	}

	resp, err := NudgebeeDocsSearchTool{}.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{Command: "accounts"})
	require.NoError(t, err)
	assert.Contains(t, resp.Data, fmt.Sprintf("the search returned its limit of %d matches; more documentation may match", nudgebeeDocsResultLimit))
}

func TestFormatNudgebeeDocsResultsNotesCutOffs(t *testing.T) {
	t.Run("output budget cut says how many were shown", func(t *testing.T) {
		var results knowledge.RAGSearchResults
		for i := range 10 {
			results = append(results, knowledge.RAGSearchResult{Document: fmt.Sprintf("%d %s", i, strings.Repeat("x", nudgebeeDocsExcerptMaxRunes-10))})
		}
		data, _, selected, truncated := formatNudgebeeDocsResults(results)
		assert.True(t, truncated)
		assert.Less(t, selected, len(results))
		assert.Contains(t, data, fmt.Sprintf("output limit of %d characters reached; %d results shown and more matched", nudgebeeDocsOutputMaxRunes, selected))
		assert.NotContains(t, data, "excerpts marked")
		assert.LessOrEqual(t, utf8.RuneCountInString(data), nudgebeeDocsOutputMaxRunes)
	})

	t.Run("shortened excerpt points to the source", func(t *testing.T) {
		data, _, _, truncated := formatNudgebeeDocsResults(knowledge.RAGSearchResults{
			{Document: strings.Repeat("word ", nudgebeeDocsExcerptMaxRunes)},
		})
		assert.True(t, truncated)
		assert.Contains(t, data, fmt.Sprintf("cut at %d characters; open the Source URL", nudgebeeDocsExcerptMaxRunes))
		assert.NotContains(t, data, "output limit")
	})

	t.Run("nothing cut adds no note", func(t *testing.T) {
		data, _, _, truncated := formatNudgebeeDocsResults(knowledge.RAGSearchResults{{Document: "short"}})
		assert.False(t, truncated)
		assert.NotContains(t, data, "Note:")
	})
}

func TestNudgebeeIntegrationDiagnoseIsNotForUnknownHealth(t *testing.T) {
	desc := NudgebeeIntegrationDiagnoseTool{}.Description()
	assert.Contains(t, desc, "Use only when the user explicitly asks why an integration is not working or connected")
	assert.Contains(t, desc, "Unknown stored health is not a reason to run it")
}

func TestNudgebeeToolsStayOnOwnAccountWhenCrossAccountIsOff(t *testing.T) {
	stubCrossAccount(t, false)
	var got map[string]map[string]any
	cleanup := startNudgebeeQueryStub(t, func(action string, input map[string]any) (int, string) {
		if got == nil {
			got = map[string]map[string]any{}
		}
		if where, ok := input["where"].(map[string]any); ok {
			got[action] = where
		}
		return http.StatusOK, `{"rows":[]}`
	})
	defer cleanup()
	ctx := newTriageToolContext("acc-1")

	_, err := NudgebeeAccountsListTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"_eq": "acc-1"}, got["accounts_list"]["id"])

	resp, err := NudgebeeAccountGetTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"id": "acc-2"}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status, "another account is refused")

	_, err = NudgebeeNotificationDeliveriesListTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"_eq": "acc-1"}, got["notifications_list_deliveries"]["account_id"])

	_, err = NudgebeeNotificationRulesListTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"_contains": `["acc-1"]`}, got["notifications_list_rules"]["account_ids"], "a JSON literal, as the query layer expects")

	prev := integrationsLinkedOnlyElsewhere
	integrationsLinkedOnlyElsewhere = func(string) ([]string, error) { return []string{"int-elsewhere"}, nil }
	t.Cleanup(func() { integrationsLinkedOnlyElsewhere = prev })
	_, err = NudgebeeIntegrationsListTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"_not_in": []any{"int-elsewhere"}}, got["integrations_list"]["id"], "only integrations linked only to other accounts are hidden")
	_, err = NudgebeeIntegrationsCountTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"_not_in": []any{"int-elsewhere"}}, got["integrations_aggregate"]["id"])
	resp, err = NudgebeeIntegrationGetStatusTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"id": "INT-ELSEWHERE"}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status, "an integration linked only to other accounts is refused")
	resp, err = NudgebeeIntegrationDiagnoseTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"id": "int-elsewhere"}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	delete(got, "integrations_list")
	resp, err = NudgebeeIntegrationGetStatusTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{"id": "int-tenant"}})
	require.NoError(t, err)
	assert.NotEqual(t, core.NBToolResponseStatusError, resp.Status, "an integration linked here or to no account is shown")
	assert.Equal(t, map[string]any{"_eq": "int-tenant"}, got["integrations_list"]["id"])

	integrationsLinkedOnlyElsewhere = func(string) ([]string, error) { return nil, nil }
	delete(got, "integrations_list")
	_, err = NudgebeeIntegrationsListTool{}.Call(ctx, core.NBToolCallRequest{Arguments: map[string]any{}})
	require.NoError(t, err)
	assert.NotContains(t, got["integrations_list"], "id", "nothing linked elsewhere: nothing hidden")
}

// A session that stays up never moves last_connected_at; the relay heartbeat does.
func TestNudgebeeHealthSignalObservedAt_PrefersLaterRelayHeartbeat(t *testing.T) {
	start, beat := "2026-11-19T08:00:00Z", "2026-11-22T11:40:00.123456+00:00"
	for _, agentType := range []string{"proxy", "k8s"} {
		assert.Equal(t, beat, nudgebeeHealthSignalObservedAt(agentType, start, nil, beat), agentType)
		assert.Equal(t, "2026-11-22T12:00:00Z", nudgebeeHealthSignalObservedAt(agentType, "2026-11-22T12:00:00Z", nil, beat), "a fresh session is newer than the last heartbeat")
		assert.Equal(t, start, nudgebeeHealthSignalObservedAt(agentType, start, nil, nil))
		assert.Equal(t, start, nudgebeeHealthSignalObservedAt(agentType, start, nil, "garbage"))
	}
}
