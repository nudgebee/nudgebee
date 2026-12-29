package cloud

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nudgebee/runbook/config"
	"nudgebee/runbook/services/security"
)

// A proxy or ingress failure returns HTML, not JSON. The caller needs the
// status, not a syntax error from trying to parse the error page.
func TestCredentialsErrorFallsBackToStatus(t *testing.T) {
	got := credentialsError(map[string]any{}, 502)
	if got != "cloud collector returned status 502" {
		t.Fatalf("got %q, want the status", got)
	}
}

// When the collector does send a reason, that reason is what the step shows —
// "assume role ... AccessDenied" is actionable, a status code is not.
func TestCredentialsErrorPrefersTheProviderMessage(t *testing.T) {
	body := map[string]any{"errors": []any{map[string]any{"message": "aws: assume role arn:...:role/x: AccessDenied"}}}

	got := credentialsError(body, 500)
	if got != "aws: assume role arn:...:role/x: AccessDenied" {
		t.Fatalf("got %q, want the provider message", got)
	}
}

func TestCredentialsExpiringReportsWhetherTheyRevokeThemselves(t *testing.T) {
	if (AccountCredentials{}).Expiring() {
		t.Fatal("credentials without an expiry reported as expiring")
	}
}

// cloud-collector records who asked for credentials and for which automation
// run (#43751); a request from a run must say so.
func TestGetAccountCredentialsNamesCallerAndRun(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"env":{"AWS_ACCESS_KEY_ID":"x"}}}`))
	}))
	defer server.Close()
	originalURL := config.Config.CloudCollectorServerUrl
	config.Config.CloudCollectorServerUrl = server.URL
	t.Cleanup(func() { config.Config.CloudCollectorServerUrl = originalURL })

	ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acct-1"}).
		WithWorkflowRun("wf-1", "run-1")
	if _, err := GetAccountCredentials(ctx, "acct-1", 15*time.Minute); err != nil {
		t.Fatalf("GetAccountCredentials: %v", err)
	}

	for header, want := range map[string]string{
		"x-nb-source":          "runbook-server",
		"x-nb-workflow-id":     "wf-1",
		"x-nb-workflow-run-id": "run-1",
		"x-nb-trigger":         "",
	} {
		if got.Get(header) != want {
			t.Errorf("%s = %q, want %q", header, got.Get(header), want)
		}
	}
}

// A step a person runs by hand names no run; it says so, so the collector's
// alert for credentials outside a run can leave it out.
func TestGetAccountCredentialsNamesTaskRunner(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"data":{"env":{"AWS_ACCESS_KEY_ID":"x"}}}`))
	}))
	defer server.Close()
	originalURL := config.Config.CloudCollectorServerUrl
	config.Config.CloudCollectorServerUrl = server.URL
	t.Cleanup(func() { config.Config.CloudCollectorServerUrl = originalURL })

	ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acct-1"}).
		WithTrigger(security.TriggerTaskRunner)
	if _, err := GetAccountCredentials(ctx, "acct-1", 15*time.Minute); err != nil {
		t.Fatalf("GetAccountCredentials: %v", err)
	}
	if got.Get("x-nb-trigger") != "task_runner" || got.Get("x-nb-workflow-run-id") != "" {
		t.Errorf("trigger = %q, run = %q; want task_runner and no run", got.Get("x-nb-trigger"), got.Get("x-nb-workflow-run-id"))
	}
}
