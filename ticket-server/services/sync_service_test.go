package services

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nudgebee/tickets-server/clients"
	"nudgebee/tickets-server/models"
	ticketmgr "nudgebee/tickets-server/services/ticket"

	"github.com/gin-gonic/gin"
)

// captureSlog swaps the default slog logger for one writing text-formatted
// records to a buffer, restoring the original on test cleanup.
func captureSlog(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	original := slog.Default()
	t.Cleanup(func() { slog.SetDefault(original) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: level})))
	return &buf
}

// stubTicketManager answers Get from a canned map keyed by ticket ID, or an
// error for IDs not present (or explicitly listed in errs).
type stubTicketManager struct {
	ticketmgr.TicketManager
	byID        map[string]*models.Ticket
	errs        map[string]error
	gets        []string // ticket IDs Get was called with, in order
	getProjects []string // config.Projects[0].Key Get was called with, in order ("" if none configured)
}

func (m *stubTicketManager) Get(_ *gin.Context, config models.TicketConfigurations, ticketID string) (*models.Ticket, error) {
	m.gets = append(m.gets, ticketID)
	if len(config.Projects) > 0 {
		m.getProjects = append(m.getProjects, config.Projects[0].Key)
	} else {
		m.getProjects = append(m.getProjects, "")
	}
	if err, ok := m.errs[ticketID]; ok {
		return nil, err
	}
	if t, ok := m.byID[ticketID]; ok {
		return t, nil
	}
	return nil, errors.New("not found")
}

// A ServiceNow (or any non-Jira) ticket resolved upstream must produce an
// update once synced — this was a bug: SyncTickets
// used to hard-skip every tool but Jira, so a ServiceNow incident closed
// upstream stayed "open" in Nudgebee forever.
func TestCollectManagerUpdates_NonJiraToolProducesUpdate(t *testing.T) {
	stored := []models.Ticket{
		{ID: "row-1", TicketID: "INC001", Status: "open"},
	}
	manager := &stubTicketManager{byID: map[string]*models.Ticket{
		"INC001": {TicketID: "INC001", Status: "Resolved"},
	}}

	updates := collectManagerUpdates(newSafeGinContext(), manager, models.TicketConfigurations{Tool: "servicenow"}, stored)

	if len(updates) != 1 {
		t.Fatalf("got %d updates, want 1", len(updates))
	}
	if updates[0].rowID != "row-1" || updates[0].fields.Status != "Resolved" {
		t.Fatalf("update = %+v, want rowID=row-1 status=Resolved", updates[0])
	}
}

// A multi-project GitHub/GitLab integration must query each ticket's own
// repo, not always the integration's first-configured one.
func TestCollectManagerUpdates_UsesEachTicketsOwnProjectKey(t *testing.T) {
	stored := []models.Ticket{
		{ID: "row-1", TicketID: "1", Status: "open", ProjectKey: "org/first-repo"},
		{ID: "row-2", TicketID: "2", Status: "open", ProjectKey: "org/second-repo"},
	}
	manager := &stubTicketManager{byID: map[string]*models.Ticket{
		"1": {TicketID: "1", Status: "closed"},
		"2": {TicketID: "2", Status: "closed"},
	}}
	configuration := models.TicketConfigurations{
		Tool:     "github",
		Projects: []models.Project{{Key: "org/first-repo"}, {Key: "org/second-repo"}},
	}

	updates := collectManagerUpdates(newSafeGinContext(), manager, configuration, stored)

	if len(updates) != 2 {
		t.Fatalf("got %d updates, want 2", len(updates))
	}
	want := []string{"org/first-repo", "org/second-repo"}
	for i, got := range manager.getProjects {
		if got != want[i] {
			t.Fatalf("Get call %d used project %q, want %q (got_projects=%v)", i, got, want[i], manager.getProjects)
		}
	}
}

func TestCollectManagerUpdates_NoChangeProducesNoUpdate(t *testing.T) {
	stored := []models.Ticket{{ID: "row-1", TicketID: "INC001", Status: "open"}}
	manager := &stubTicketManager{byID: map[string]*models.Ticket{
		"INC001": {TicketID: "INC001", Status: "open"},
	}}

	updates := collectManagerUpdates(newSafeGinContext(), manager, models.TicketConfigurations{Tool: "servicenow"}, stored)
	if len(updates) != 0 {
		t.Fatalf("got %d updates, want 0", len(updates))
	}
}

// A field the platform reports blank (unassigned, no severity concept) must
// not clear a previously recorded value — only a platform-reported value
// overwrites what's stored.
func TestDiffTicketUpdate_BlankFieldDoesNotClearStoredValue(t *testing.T) {
	stored := models.Ticket{Status: "open", Severity: "P2", Assignee: "jdoe"}
	current := models.Ticket{Status: "closed"} // severity/assignee left blank, as GitHub/GitLab always report

	fields, update := diffTicketUpdate(stored, current)
	if !update {
		t.Fatal("expected an update for the changed status")
	}
	if fields.Status != "closed" {
		t.Errorf("Status = %q, want closed", fields.Status)
	}
	if fields.Severity != "" {
		t.Errorf("Severity = %q, want empty (blank platform field must not clear stored value)", fields.Severity)
	}
	if fields.Assignee != "" {
		t.Errorf("Assignee = %q, want empty (blank platform field must not clear stored value)", fields.Assignee)
	}
}

// consecutiveFetchFailureLimit consecutive errors abort the remaining tickets
// for that configuration's run, but a success in between resets the streak.
func TestCollectManagerUpdates_AbortsAfterConsecutiveFailures(t *testing.T) {
	stored := []models.Ticket{
		{ID: "row-1", TicketID: "T1", Status: "open"},
		{ID: "row-2", TicketID: "T2", Status: "open"},
		{ID: "row-3", TicketID: "T3", Status: "open"},
		{ID: "row-4", TicketID: "T4", Status: "open"}, // never reached
	}
	manager := &stubTicketManager{
		byID: map[string]*models.Ticket{},
		errs: map[string]error{
			"T1": errors.New("boom"),
			"T2": errors.New("boom"),
			"T3": errors.New("boom"),
		},
	}

	collectManagerUpdates(newSafeGinContext(), manager, models.TicketConfigurations{Tool: "github"}, stored)

	if len(manager.gets) != 3 {
		t.Fatalf("Get was called %d times, want 3 (abort before T4)", len(manager.gets))
	}
}

func TestCollectManagerUpdates_SuccessResetsFailureStreak(t *testing.T) {
	stored := []models.Ticket{
		{ID: "row-1", TicketID: "T1", Status: "open"},
		{ID: "row-2", TicketID: "T2", Status: "open"},
		{ID: "row-3", TicketID: "T3", Status: "open"},
		{ID: "row-4", TicketID: "T4", Status: "open"},
	}
	manager := &stubTicketManager{
		byID: map[string]*models.Ticket{
			"T2": {TicketID: "T2", Status: "open"}, // success, resets the streak
			"T4": {TicketID: "T4", Status: "closed"},
		},
		errs: map[string]error{
			"T1": errors.New("boom"),
			"T3": errors.New("boom"),
		},
	}

	updates := collectManagerUpdates(newSafeGinContext(), manager, models.TicketConfigurations{Tool: "github"}, stored)

	if len(manager.gets) != 4 {
		t.Fatalf("Get was called %d times, want 4 (no abort, since no 3 consecutive failures)", len(manager.gets))
	}
	if len(updates) != 1 || updates[0].rowID != "row-4" {
		t.Fatalf("updates = %+v, want a single update for row-4", updates)
	}
}

// A ticket deleted upstream (404/410) is a permanent, ticket-specific
// condition, not a transient one — it must never count toward the
// consecutive-failure abort guard, or a backlog containing a few deleted
// tickets would stop sync from ever reaching healthy ones after them
// (this is exactly why GitHub's 407-ticket
// backlog, which has deleted issues scattered through it, never synced a
// single ticket, while ServiceNow's much smaller backlog did).
func TestCollectManagerUpdates_NotFoundDoesNotCountTowardFailureLimit(t *testing.T) {
	stored := []models.Ticket{
		{ID: "row-1", TicketID: "T1", Status: "open"},
		{ID: "row-2", TicketID: "T2", Status: "open"},
		{ID: "row-3", TicketID: "T3", Status: "open"},
		{ID: "row-4", TicketID: "T4", Status: "open"}, // must still be reached
	}
	manager := &stubTicketManager{
		byID: map[string]*models.Ticket{
			"T4": {TicketID: "T4", Status: "closed"},
		},
		errs: map[string]error{
			"T1": fmt.Errorf("github issue not found: %w", ticketmgr.ErrNotFound),
			"T2": fmt.Errorf("github issue not found: %w", ticketmgr.ErrNotFound),
			"T3": fmt.Errorf("github issue not found: %w", ticketmgr.ErrNotFound),
		},
	}

	updates := collectManagerUpdates(newSafeGinContext(), manager, models.TicketConfigurations{Tool: "github"}, stored)

	if len(manager.gets) != 4 {
		t.Fatalf("Get was called %d times, want 4 (not-found errors must not abort)", len(manager.gets))
	}
	if len(updates) != 1 || updates[0].rowID != "row-4" {
		t.Fatalf("updates = %+v, want a single update for row-4", updates)
	}
}

// Skipping not-found tickets must stay visible in production: the per-ticket
// line is Debug (filtered out by main.go's Info floor), so a summary line
// carries the signal — Info for ordinary backlog noise, Warn when every
// ticket in the run came back not-found, which usually means a config
// pointing at the wrong project/repo rather than a few deleted tickets.
func TestCollectManagerUpdates_NotFoundSummaryLogLevel(t *testing.T) {
	t.Run("some not found logs at Info", func(t *testing.T) {
		buf := captureSlog(t, slog.LevelInfo)
		stored := []models.Ticket{
			{ID: "row-1", TicketID: "T1", Status: "open"},
			{ID: "row-2", TicketID: "T2", Status: "open"},
		}
		manager := &stubTicketManager{
			byID: map[string]*models.Ticket{"T2": {TicketID: "T2", Status: "open"}},
			errs: map[string]error{"T1": fmt.Errorf("not found: %w", ticketmgr.ErrNotFound)},
		}

		collectManagerUpdates(newSafeGinContext(), manager, models.TicketConfigurations{Tool: "github"}, stored)

		out := buf.String()
		if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "not_found_count=1") {
			t.Fatalf("log output = %q, want an INFO summary with not_found_count=1", out)
		}
		if strings.Contains(out, "level=WARN") {
			t.Fatalf("log output = %q, want no WARN (not every ticket was not-found)", out)
		}
	})

	t.Run("every ticket not found logs at Warn", func(t *testing.T) {
		buf := captureSlog(t, slog.LevelInfo)
		stored := []models.Ticket{
			{ID: "row-1", TicketID: "T1", Status: "open"},
			{ID: "row-2", TicketID: "T2", Status: "open"},
		}
		manager := &stubTicketManager{
			errs: map[string]error{
				"T1": fmt.Errorf("not found: %w", ticketmgr.ErrNotFound),
				"T2": fmt.Errorf("not found: %w", ticketmgr.ErrNotFound),
			},
		}

		collectManagerUpdates(newSafeGinContext(), manager, models.TicketConfigurations{Tool: "github"}, stored)

		out := buf.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "not_found_count=2") {
			t.Fatalf("log output = %q, want a WARN summary with not_found_count=2 (every ticket missing signals misconfiguration)", out)
		}
	})

	t.Run("no not-found tickets logs no summary", func(t *testing.T) {
		buf := captureSlog(t, slog.LevelInfo)
		stored := []models.Ticket{{ID: "row-1", TicketID: "T1", Status: "open"}}
		manager := &stubTicketManager{byID: map[string]*models.Ticket{"T1": {TicketID: "T1", Status: "open"}}}

		collectManagerUpdates(newSafeGinContext(), manager, models.TicketConfigurations{Tool: "github"}, stored)

		if out := buf.String(); strings.Contains(out, "not found upstream") {
			t.Fatalf("log output = %q, want no not-found summary when nothing was skipped", out)
		}
	})
}

func jiraSearchStub(t *testing.T, search http.HandlerFunc) models.TicketConfigurations {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/api/2/serverInfo", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"deploymentType":"Server"}`))
	})
	mux.HandleFunc("/rest/api/2/search", search)
	stub := httptest.NewServer(mux)
	t.Cleanup(stub.Close)
	return models.TicketConfigurations{ID: "cfg", Tool: "jira", URL: stub.URL, Username: "user", Password: "token"}
}

// Jira leaves a missing key out of its answer without an error, so this summary
// is the only sign of it.
func TestSyncJiraTickets_NotFoundSummary(t *testing.T) {
	stored := []models.Ticket{
		{ID: "row-1", TicketID: "PROJ-1", Status: "Open"},
		{ID: "row-2", TicketID: "PROJ-2", Status: "Open"},
	}

	t.Run("a key missing from a clean search is counted", func(t *testing.T) {
		buf := captureSlog(t, slog.LevelInfo)
		cfg := jiraSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"issues":[{"key":"PROJ-1","fields":{"status":{"name":"Open"}}}]}`))
		})

		syncJiraTickets(nil, cfg, stored)

		if out := buf.String(); !strings.Contains(out, "not_found_count=1") || !strings.Contains(out, "total_tickets=2") {
			t.Fatalf("log output = %q, want a summary with not_found_count=1 total_tickets=2", out)
		}
	})

	// Two rows can share a key, and keys in different batches then return the
	// same issue twice.
	t.Run("an issue returned twice is counted once", func(t *testing.T) {
		buf := captureSlog(t, slog.LevelInfo)
		cfg := jiraSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
			issue := `{"key":"PROJ-1","fields":{"status":{"name":"Open"}}}`
			_, _ = w.Write([]byte(`{"issues":[` + issue + `,` + issue + `]}`))
		})

		syncJiraTickets(nil, cfg, stored)

		if out := buf.String(); !strings.Contains(out, "not_found_count=1") || !strings.Contains(out, "total_tickets=2") {
			t.Fatalf("log output = %q, want a summary with not_found_count=1 total_tickets=2", out)
		}
	})

	t.Run("a failed search reports no missing keys", func(t *testing.T) {
		buf := captureSlog(t, slog.LevelInfo)
		cfg := jiraSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})

		syncJiraTickets(nil, cfg, stored)

		if out := buf.String(); strings.Contains(out, "not found upstream") {
			t.Fatalf("log output = %q, want no not-found summary when the search failed", out)
		}
	})
}

// Jira issue keys are case-insensitive; the batch sync path matches a search
// result back to its stored ticket by key, so a case mismatch there would
// silently skip that ticket's update.
func TestNormalizeJiraKey(t *testing.T) {
	cases := map[string]string{
		"PROJ-123":  "PROJ-123",
		"proj-123":  "PROJ-123",
		" PROJ-123": "PROJ-123",
		"Proj-123 ": "PROJ-123",
	}
	for in, want := range cases {
		if got := normalizeJiraKey(in); got != want {
			t.Errorf("normalizeJiraKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// A TicketManager.Get implementation receives the concrete *gin.Context, not
// just the context.Context interface, so it could call a gin-specific method
// like GetHeader or ClientIP that dereferences Request directly — those would
// nil-panic the background sync goroutine on a zero-value &gin.Context{}.
func TestNewSafeGinContext_HasNonNilRequest(t *testing.T) {
	ctx := newSafeGinContext()
	if ctx.Request == nil {
		t.Fatal("Request is nil; a gin.Context method that reads it directly would panic")
	}
}

// isAuthFailure is what SyncConfigurations relies on to tell a real
// credential rejection (which should disable the integration) apart from a
// transient failure (which should not — a brief
// upstream outage used to disable the integration permanently since any
// error, transient or not, was treated as fatal). Every tool's SDK formats
// its error differently, so each one is exercised with its actual wording.
func TestIsAuthFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"jira 401", errors.New("request failed. Please analyze the request body for more details. Status code: 401"), true},
		{"jira 403", errors.New("request failed. Please analyze the request body for more details. Status code: 403"), true},
		{"github 401", errors.New("GET https://api.github.com/user: 401 Bad credentials []"), true},
		{"gitlab 403", errors.New("GET https://gitlab.example.com/api/v4/projects: 403 Forbidden"), true},
		{"pagerduty 401", errors.New("HTTP response failed with status code 401 and no JSON error object was present"), true},
		{"zenduty 403", errors.New("request failed with status 403: forbidden"), true},
		{"freshdesk 401", errors.New("freshdesk GET /tickets failed: authentication failed (invalid API key)"), true},
		{"freshdesk 403", errors.New("freshdesk GET /groups failed: API key lacks permission"), true},
		{"servicenow 401", errors.New("servicenow authentication failed: invalid username or password"), true},
		{"servicenow 403", errors.New("servicenow authentication failed: user lacks permission to read the incident table"), true},
		{"timeout", errors.New("context deadline exceeded"), false},
		{"server error", errors.New("request failed. Please analyze the request body for more details. Status code: 503"), false},
		{"rate limited", errors.New("request failed with status 429: too many requests"), false},
		{"dns failure", errors.New(`Get "https://jira.example.com": dial tcp: lookup jira.example.com: no such host`), false},
		{"transient error with ticket ID containing 403", errors.New(`Get "https://jira.example.com/rest/api/2/issue/PROJ-403": dial tcp: lookup jira.example.com: no such host`), false},
		{"nil error", nil, false},
		{"github app token rejected", errors.New(`failed to create installation token, status: 401, body: {"message":"Bad credentials"}`), true},
		{"github app token rate limited", errors.New(`failed to create installation token, status: 403, body: {"message":"API rate limit exceeded for installation ID 1."}`), false},
		{"collaborator fetch rejected", fmt.Errorf("%w for acme/one: %w", errGithubCollaborators, errors.New("GET https://api.github.com/repos/acme/one/collaborators: 401 Bad credentials []")), false},
		{"github app not installed", fmt.Errorf("%w: failed to create installation token, status: 404", clients.ErrGithubInstallationNotFound), true},
		{"github repository list 404", errors.New("GET https://api.github.com/orgs/acme/repos: 404 Not Found []"), false},
		{"jira html where json was expected", errors.New("invalid character '<' looking for beginning of value"), false},
		{"zenduty revoked token", clients.ZenDutyStatusError{StatusCode: 403, Body: `{"error":"Invalid or Inactive Token","is_authenticated":"False"}`}, true},
		{"zenduty email not in account", errors.New("zenduty user 'a@example.com' not found in this account"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isAuthFailure(c.err); got != c.want {
				t.Errorf("isAuthFailure(%q) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

func TestNextAuthFailureStep(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time {
		at := now.Add(-d)
		return &at
	}
	cases := []struct {
		name                  string
		failedAt, lastConnect *time.Time
		want                  authFailureStep
	}{
		{"single 401 after a healthy sync", nil, ago(2 * time.Hour), authFailureRecord},
		{"single 401 on an integration that never connected", nil, nil, authFailureRecord},
		{"repeated 401 on the next scheduled run", ago(2 * time.Hour), ago(4 * time.Hour), authFailureDisable},
		{"repeated 401 with no last_connected", ago(2 * time.Hour), nil, authFailureDisable},
		{"repeat exactly at the minimum gap", ago(authFailureMinGap), ago(4 * time.Hour), authFailureDisable},
		{"manual re-run minutes later", ago(5 * time.Minute), ago(4 * time.Hour), authFailureWait},
		{"re-saved since the first 401", ago(2 * time.Hour), ago(time.Hour), authFailureRecord},
		{"connected in the same second as the first 401", ago(2 * time.Hour), ago(2 * time.Hour), authFailureRecord},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := nextAuthFailureStep(c.failedAt, c.lastConnect, now); got != c.want {
				t.Errorf("nextAuthFailureStep() = %v, want %v", got, c.want)
			}
		})
	}
}
