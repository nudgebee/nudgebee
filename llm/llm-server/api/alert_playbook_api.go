package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"nudgebee/llm/common"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
)

// Alert playbooks for people to read and correct (#44035): list an account's playbooks, read one (from an event of
// its alert, or by its key), and change one finding, data-guide note or check.

// AlertPlaybookRequest names a playbook: by an event of its alert (which also gives what that event changed), or by
// its key.
type AlertPlaybookRequest struct {
	AccountId string `json:"account_id"`
	EventId   string `json:"event_id"`
	Key       string `json:"key"`
}

// AlertPlaybookItemRequest is a person's change to one entry: edit, mark_wrong or undo. Part is findings (default),
// data_guide, checks or fixes. Version is the playbook version the person read; a change against an older one is refused so
// it cannot overwrite what they did not see.
type AlertPlaybookItemRequest struct {
	AccountId string `json:"account_id"`
	EventId   string `json:"event_id"`
	Key       string `json:"key"`
	Part      string `json:"part"`
	ItemId    string `json:"item_id"`
	Op        string `json:"op"`
	Text      string `json:"text"`
	Verify    string `json:"verify"`
	Reason    string `json:"reason"`
	Version   int    `json:"version"`
}

// alertPlaybookView is a playbook as the page shows it.
type alertPlaybookView struct {
	Found      bool                       `json:"found"`
	Key        string                     `json:"key,omitempty"`
	Version    int                        `json:"version,omitempty"`
	UpdatedAt  *time.Time                 `json:"updated_at,omitempty"`
	CanEdit    bool                       `json:"can_edit"`
	Workload   string                     `json:"workload,omitempty"`
	Firings30d int                        `json:"firings_30d"`
	Definition string                     `json:"definition,omitempty"`
	DataGuide  []alertPlaybookItemView    `json:"data_guide"`
	Checks     []alertPlaybookItemView    `json:"checks"`
	Fixes      []alertPlaybookItemView    `json:"fixes"`
	Findings   []alertPlaybookFindingView `json:"findings"`
	// EventChanges is what the event's run and chat follow-ups did to the playbook, oldest first (empty when read by
	// key).
	EventChanges []alertPlaybookEventChange `json:"event_changes"`
}

type alertPlaybookItemView struct {
	Id        string          `json:"id"`
	Text      string          `json:"text"`
	ChangedAt time.Time       `json:"changed_at"`
	Person    *playbookPerson `json:"person,omitempty"`
	CanUndo   bool            `json:"can_undo"`
}

type alertPlaybookFindingView struct {
	Id               string     `json:"id"`
	Scope            string     `json:"scope"`
	Workload         string     `json:"workload"`
	Kind             string     `json:"kind"`
	Cause            string     `json:"cause"`
	Verify           string     `json:"verify,omitempty"`
	Chain            []string   `json:"chain,omitempty"`
	ConfirmedInject  int        `json:"confirmed_inject"`
	ConfirmedControl int        `json:"confirmed_control"`
	ConfirmedChat    int        `json:"confirmed_chat"`
	Reconfirmed      int        `json:"reconfirmed"`
	Contradicted     int        `json:"contradicted"`
	FirstSeenAt      time.Time  `json:"first_seen_at"`
	LastSeenAt       time.Time  `json:"last_seen_at"`
	LastConfirmedAt  *time.Time `json:"last_confirmed_at,omitempty"`
	ChatStance       string     `json:"chat_stance,omitempty"`
	ChatQuote        string     `json:"chat_quote,omitempty"`
	// ChatSource is "vote" when the stance came from feedback on an investigation; ChatAt is when it was given.
	ChatSource string          `json:"chat_source,omitempty"`
	ChatAt     *time.Time      `json:"chat_at,omitempty"`
	Person     *playbookPerson `json:"person,omitempty"`
	CanUndo    bool            `json:"can_undo"`
}

type alertPlaybookEventChange struct {
	Source     string          `json:"source"`
	State      string          `json:"state"`
	Reason     string          `json:"reason,omitempty"`
	FinishedAt string          `json:"finished_at,omitempty"`
	AppliedOps json.RawMessage `json:"applied_ops,omitempty"`
	Counted    json.RawMessage `json:"counted,omitempty"`
}

// alertPlaybookSummary is one row of an account's playbook list.
type alertPlaybookSummary struct {
	Key         string    `json:"key"`
	Version     int       `json:"version"`
	UpdatedAt   time.Time `json:"updated_at"`
	Definition  string    `json:"definition,omitempty"`
	Findings    int       `json:"findings"`
	Refound     int       `json:"refound"`
	Reviewed    int       `json:"reviewed"`
	MarkedWrong int       `json:"marked_wrong"`
	Notes       int       `json:"notes"`
	Checks      int       `json:"checks"`
}

func handleAlertPlaybookApis(r *gin.Engine, tracer trace.Tracer, meter metric.Meter) {
	group := r.Group("/v1/analyze/alert-playbook")
	group.POST("/list", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("alert_playbook_list")
		processAlertPlaybookList(c, tracer, meter)
	})
	group.POST("/get", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("alert_playbook_get")
		processAlertPlaybookGet(c, tracer, meter)
	})
	group.POST("/item/update", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("alert_playbook_item_update")
		processAlertPlaybookItemUpdate(c, tracer, meter)
	})
}

// decodeActionRequest reads an action's input into out and builds its request context.
func decodeActionRequest(c *gin.Context, tracer trace.Tracer, meter metric.Meter, out any) (*security.RequestContext, bool) {
	var actionRequest ActionRequest
	if err := c.ShouldBindJSON(&actionRequest); err != nil {
		c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return nil, false
	}
	payload := actionRequest.Input
	if v, ok := payload["request"].(map[string]any); ok {
		payload = v
	}
	if err := common.DecodeMapToStruct(payload, out); err != nil {
		c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return nil, false
	}
	ctx, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
	if err != nil {
		slog.Warn("alert playbook: request context not built", "error", err)
		c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{common.Error{Message: "the request could not be processed, try again"}}))
		return nil, false
	}
	return ctx, true
}

func badRequest(c *gin.Context, message string) {
	c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: message}}))
}

// validPlaybookRef checks the account and that the playbook is named by an event id or a key.
func validPlaybookRef(c *gin.Context, accountId, eventId, key string) bool {
	if _, err := uuid.Parse(accountId); err != nil {
		badRequest(c, "account_id must be a UUID")
		return false
	}
	if eventId == "" && strings.TrimSpace(key) == "" {
		badRequest(c, "event_id or key is required")
		return false
	}
	if eventId != "" {
		if _, err := uuid.Parse(eventId); err != nil {
			badRequest(c, "event_id must be a UUID")
			return false
		}
	}
	return true
}

func playbookUnavailable(c *gin.Context, message string) {
	c.JSON(http.StatusServiceUnavailable, BuildApiResponse(nil, []error{common.Error{Message: message}}))
}

func processAlertPlaybookList(c *gin.Context, tracer trace.Tracer, meter metric.Meter) {
	var request AlertPlaybookRequest
	ctx, ok := decodeActionRequest(c, tracer, meter, &request)
	if !ok {
		return
	}
	if _, err := uuid.Parse(request.AccountId); err != nil {
		badRequest(c, "account_id must be a UUID")
		return
	}
	sc := ctx.GetSecurityContext()
	if sc == nil || !sc.HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) {
		c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
		return
	}
	dbm, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		playbookUnavailable(c, "playbooks could not be read, try again")
		return
	}
	list, err := listAlertPlaybooks(ctx.GetContext(), dbm.Db, request.AccountId)
	if err != nil {
		ctx.GetLogger().Warn("alert playbook: list not read", "error", err)
		playbookUnavailable(c, "playbooks could not be read, try again")
		return
	}
	c.JSON(http.StatusOK, BuildApiResponse(map[string]any{"playbooks": list, "can_edit": canEditAlertPlaybook(sc, request.AccountId)}, nil))
}

func processAlertPlaybookGet(c *gin.Context, tracer trace.Tracer, meter metric.Meter) {
	var request AlertPlaybookRequest
	ctx, ok := decodeActionRequest(c, tracer, meter, &request)
	if !ok || !validPlaybookRef(c, request.AccountId, request.EventId, request.Key) {
		return
	}
	sc := ctx.GetSecurityContext()
	if sc == nil || !sc.HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) {
		c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
		return
	}
	dbm, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		playbookUnavailable(c, "playbook could not be read, try again")
		return
	}
	view, err := readAlertPlaybookView(ctx.GetContext(), dbm.Db, request.AccountId, request.EventId, request.Key)
	if err != nil {
		ctx.GetLogger().Warn("alert playbook: view not read", "error", err, "event_id", request.EventId)
		playbookUnavailable(c, "playbook could not be read, try again")
		return
	}
	view.CanEdit = canEditAlertPlaybook(sc, request.AccountId)
	c.JSON(http.StatusOK, BuildApiResponse(view, nil))
}

func processAlertPlaybookItemUpdate(c *gin.Context, tracer trace.Tracer, meter metric.Meter) {
	var request AlertPlaybookItemRequest
	ctx, ok := decodeActionRequest(c, tracer, meter, &request)
	if !ok || !validPlaybookRef(c, request.AccountId, request.EventId, request.Key) {
		return
	}
	sc := ctx.GetSecurityContext()
	// The playbook is text the next investigation is told to act on first, so changing it takes the same role as
	// changing a knowledge base, on an account the caller can write to (a tenant admin role alone does not say which
	// tenant's accounts).
	if !canEditAlertPlaybook(sc, request.AccountId) {
		c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
		return
	}
	dbm, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		playbookUnavailable(c, "playbook could not be changed, try again")
		return
	}
	by := sc.GetDisplayName()
	if by == "" {
		by = sc.GetUserId()
	}
	status, err := updateAlertPlaybookItem(ctx.GetContext(), dbm.Db, request, by, time.Now().UTC())
	if err != nil {
		if status >= http.StatusInternalServerError {
			ctx.GetLogger().Warn("alert playbook: item not changed", "error", err, "event_id", request.EventId)
		}
		// 4xx errors are this handler's own messages; a 5xx carries database or driver text, which stays in the log.
		message := err.Error()
		if status >= http.StatusInternalServerError {
			message = "playbook could not be changed, try again"
		}
		c.JSON(status, BuildApiResponse(nil, []error{common.Error{Message: message}}))
		return
	}
	view, err := readAlertPlaybookView(ctx.GetContext(), dbm.Db, request.AccountId, request.EventId, request.Key)
	if err != nil {
		playbookUnavailable(c, "changed; reload to see it")
		return
	}
	view.CanEdit = true
	c.JSON(http.StatusOK, BuildApiResponse(view, nil))
}

// canEditAlertPlaybook reports an admin of the account's tenant or of the account itself.
func canEditAlertPlaybook(sc *security.SecurityContext, accountId string) bool {
	return sc != nil && sc.HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) && isSecurityContextAdmin(sc, accountId)
}

var (
	errPlaybookEventNotFound = errors.New("event not found")
	errPlaybookNone          = errors.New("this alert has no playbook")
	errPlaybookStale         = errors.New("the playbook changed since you opened it; reload and try again")
)

// playbookKeyFor is the key a request names: its event's alert key, or the key given.
func playbookKeyFor(ctx context.Context, db sqlx.QueryerContext, accountId, eventId, key string) (string, error) {
	if eventId == "" {
		return events.PlaybookKey(key), nil
	}
	var aggregationKey sql.NullString
	err := sqlx.GetContext(ctx, db, &aggregationKey, `SELECT aggregation_key FROM events WHERE id = $1::uuid AND cloud_account_id = $2::uuid`, eventId, accountId)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errPlaybookEventNotFound
	}
	if err != nil {
		return "", err
	}
	return events.PlaybookKey(aggregationKey.String), nil
}

// alertFirings30d is how often the alert fired in the last 30 days, so a reader can weigh "re-found twice". It matches
// the alert's stored aggregation key exactly — taken from the event, or from the newest event folded into this
// playbook — so the count runs on the (tenant, account, aggregation_key) index instead of scanning the account's month
// of events; a key spelled differently on other firings is not counted. Capped at 10000.
func alertFirings30d(ctx context.Context, db sqlx.QueryerContext, accountId, eventId, key string) (int, error) {
	var raw sql.NullString
	var err error
	if eventId != "" {
		err = sqlx.GetContext(ctx, db, &raw, `SELECT aggregation_key FROM events WHERE id = $1::uuid AND cloud_account_id = $2::uuid`, eventId, accountId)
	} else {
		err = sqlx.GetContext(ctx, db, &raw, `SELECT e.aggregation_key FROM event_log_analysis a JOIN events e ON e.id = a.event_id
			 WHERE a.cloud_account_id = $1::uuid AND a.analysis_type = 'playbook_fold'
			   AND (CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'key' END) = $2
			 ORDER BY a.recorded_at DESC LIMIT 1`, accountId, key)
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && raw.String == "") {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n int
	err = sqlx.GetContext(ctx, db, &n, `SELECT count(*) FROM (SELECT 1 FROM events
		 WHERE tenant = (SELECT tenant FROM cloud_accounts WHERE id = $1::uuid) AND cloud_account_id = $1::uuid
		   AND aggregation_key = $2 AND created_at > now() - interval '30 days'
		 LIMIT 10000) recent`, accountId, raw.String)
	return n, err
}

func itemViews(items []playbookItem) []alertPlaybookItemView {
	out := []alertPlaybookItemView{}
	for _, it := range items {
		out = append(out, alertPlaybookItemView{Id: it.Id, Text: it.Text, ChangedAt: it.ChangedAt, Person: it.Person, CanUndo: len(it.PersonHistory) > 0})
	}
	return out
}

func readAlertPlaybookView(ctx context.Context, db *sqlx.DB, accountId, eventId, key string) (alertPlaybookView, error) {
	view := alertPlaybookView{DataGuide: []alertPlaybookItemView{}, Checks: []alertPlaybookItemView{}, Fixes: []alertPlaybookItemView{}, Findings: []alertPlaybookFindingView{}, EventChanges: []alertPlaybookEventChange{}}
	key, err := playbookKeyFor(ctx, db, accountId, eventId, key)
	if errors.Is(err, errPlaybookEventNotFound) {
		return view, nil
	}
	if err != nil || key == "" {
		return view, err
	}
	row, err := events.GetPlaybookDoc(ctx, db, accountId, key)
	if err != nil || row == nil {
		return view, err
	}
	doc, err := decodePlaybookDoc(row.Data)
	if err != nil {
		return view, err
	}
	view.Found, view.Key, view.Version, view.Definition = true, key, doc.Version, doc.Definition
	if !doc.UpdatedAt.IsZero() {
		at := doc.UpdatedAt
		view.UpdatedAt = &at
	}
	view.DataGuide, view.Checks, view.Fixes = itemViews(doc.DataGuide), itemViews(doc.Checks), itemViews(doc.Fixes)
	for _, f := range doc.Findings {
		view.Findings = append(view.Findings, alertPlaybookFindingView{Id: f.Id, Scope: f.Scope, Workload: f.Workload, Kind: f.Kind,
			Cause: f.Cause, Verify: f.Verify, Chain: chainTextOnly(f.Chain), ConfirmedInject: f.ConfirmedInject,
			ConfirmedControl: f.ConfirmedControl, ConfirmedChat: f.ConfirmedChat, Reconfirmed: f.Reconfirmed,
			Contradicted: f.Contradicted, FirstSeenAt: f.FirstSeenAt, LastSeenAt: f.LastSeenAt, LastConfirmedAt: f.LastConfirmedAt,
			ChatStance: f.User, ChatQuote: f.UserQuote, ChatSource: f.UserSource, ChatAt: f.UserAt, Person: f.Person, CanUndo: len(f.PersonHistory) > 0})
	}
	if view.Firings30d, err = alertFirings30d(ctx, db, accountId, eventId, key); err != nil {
		return view, err
	}
	if eventId == "" {
		return view, nil
	}
	var changes []struct {
		Analysis string `db:"analysis"`
	}
	if err := sqlx.SelectContext(ctx, db, &changes, `SELECT analysis FROM event_log_analysis
		 WHERE event_id = $1::uuid AND cloud_account_id = $2::uuid AND analysis_type = 'playbook_fold'
		 ORDER BY recorded_at LIMIT 50`, eventId, accountId); err != nil {
		return view, err
	}
	for _, ch := range changes {
		var fold struct {
			Source     string          `json:"source"`
			State      string          `json:"state"`
			Reason     string          `json:"reason"`
			Workload   string          `json:"workload"`
			FinishedAt string          `json:"finished_at"`
			AppliedOps json.RawMessage `json:"applied_ops"`
			Counted    json.RawMessage `json:"counted"`
		}
		if json.Unmarshal([]byte(ch.Analysis), &fold) != nil {
			continue
		}
		if fold.Source == events.FoldSourceRun && fold.Workload != "" {
			view.Workload = normalizePlaybookWorkload(fold.Workload)
		}
		view.EventChanges = append(view.EventChanges, alertPlaybookEventChange{Source: fold.Source, State: fold.State, Reason: fold.Reason,
			FinishedAt: fold.FinishedAt, AppliedOps: nullIfEmpty(fold.AppliedOps), Counted: nullIfEmpty(fold.Counted)})
	}
	return view, nil
}

// listAlertPlaybooks is an account's playbooks, most recently changed first.
func listAlertPlaybooks(ctx context.Context, db *sqlx.DB, accountId string) ([]alertPlaybookSummary, error) {
	rows, err := events.ListPlaybookDocs(ctx, db, accountId, 200)
	if err != nil {
		return nil, err
	}
	out := []alertPlaybookSummary{}
	for _, r := range rows {
		doc, err := decodePlaybookDoc(r.Data)
		if err != nil || doc.Key == "" {
			continue
		}
		s := alertPlaybookSummary{Key: doc.Key, Version: doc.Version, UpdatedAt: doc.UpdatedAt, Definition: doc.Definition,
			Findings: len(doc.Findings), Notes: len(doc.DataGuide), Checks: len(doc.Checks)}
		for _, f := range doc.Findings {
			if f.Reconfirmed > 0 {
				s.Refound++
			}
			if f.Person != nil {
				s.Reviewed++
				if f.Person.State == playbookPersonWrong {
					s.MarkedWrong++
				}
			}
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].UpdatedAt.After(out[b].UpdatedAt) })
	return out, nil
}

func nullIfEmpty(m json.RawMessage) json.RawMessage {
	if len(m) == 0 || string(m) == "null" {
		return nil
	}
	return m
}

// updateAlertPlaybookItem applies a person's change through the same version fence the fold uses, and returns the
// HTTP status for an error.
func updateAlertPlaybookItem(ctx context.Context, db *sqlx.DB, r AlertPlaybookItemRequest, by string, now time.Time) (int, error) {
	key, err := playbookKeyFor(ctx, db, r.AccountId, r.EventId, r.Key)
	if errors.Is(err, errPlaybookEventNotFound) {
		return http.StatusNotFound, err
	}
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if key == "" {
		return http.StatusNotFound, errPlaybookNone
	}
	row, err := events.GetPlaybookDoc(ctx, db, r.AccountId, key)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if row == nil {
		return http.StatusNotFound, errPlaybookNone
	}
	doc, err := decodePlaybookDoc(row.Data)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if r.Version != doc.Version {
		return http.StatusConflict, errPlaybookStale
	}
	switch err := applyPlaybookReview(doc, r.Part, r.ItemId, playbookFindingEdit{Op: r.Op, Cause: r.Text, Verify: r.Verify, Reason: r.Reason}, by, now); {
	case errors.Is(err, errPlaybookFindingNotFound):
		return http.StatusNotFound, err
	case err != nil:
		return http.StatusBadRequest, err
	}
	expected := doc.Version
	doc.Version, doc.UpdatedAt = expected+1, now
	data, err := json.Marshal(doc)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	defer func() { _ = tx.Rollback() }()
	written, err := events.WritePlaybookDoc(ctx, tx, r.AccountId, key, expected, data)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if !written {
		return http.StatusConflict, errPlaybookStale
	}
	if err := tx.Commit(); err != nil {
		return http.StatusServiceUnavailable, err
	}
	return http.StatusOK, nil
}
