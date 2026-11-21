package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

type WorkflowDao struct {
	db *sqlx.DB
}

func NewWorkflowDao() (*WorkflowDao, error) {
	db, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, err
	}
	return &WorkflowDao{db: db.Db}, nil
}

func (s *WorkflowDao) Db() *sqlx.DB {
	return s.db
}

// CreateWorkflowWithInitialVersion inserts a new workflow row, snapshots it as
// version 1 (source='create'), and points workflows.live_version_id at that
// version — all inside a single transaction. Doing this atomically guarantees a
// workflow is never left created-but-not-executable (no live version) if a
// later step fails.
//
// Named returns (workflowID, version, err) are required so the deferred
// tx.Commit() error is propagated to the caller.
func (s *WorkflowDao) CreateWorkflowWithInitialVersion(ctx context.Context, tenantID, accountID string, wf model.Workflow) (workflowID string, version *model.WorkflowVersion, err error) {
	id := wf.ID
	if id == "" {
		id = uuid.New().String()
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return "", nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in CreateWorkflowWithInitialVersion: %v", p)
			err = fmt.Errorf("failed to create workflow due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	wfBytes, err := json.Marshal(wf.Definition)
	if err != nil {
		return "", nil, fmt.Errorf("failed to marshal workflow: %w", err)
	}
	tagBytes, err := json.Marshal(wf.Tags)
	if err != nil {
		return "", nil, fmt.Errorf("failed to marshal tags: %w", err)
	}

	var createdFromSessionID sql.NullString
	if wf.CreatedFromSessionID != nil && *wf.CreatedFromSessionID != "" {
		createdFromSessionID = sql.NullString{String: *wf.CreatedFromSessionID, Valid: true}
	}
	// Initial state for a brand-new workflow is PAUSED at both the workflow row
	// and v1. Service layer overrides only when an explicit non-default status is
	// supplied (currently unused — the API does not let callers pre-activate).
	status := wf.Status
	if status == "" {
		status = model.WorkflowStatusPaused
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO workflows (id, tenant_id, account_id, name, description, definition, tags, status, ai_invocable, ai_auto_approve, created_by, updated_by, created_from_session_id, run_as_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NULLIF($14::text, '')::uuid)
	`, id, tenantID, accountID, wf.Name, nullableString(wf.Description), wfBytes, tagBytes, status, wf.AIInvocable, wf.AIAutoApprove, wf.CreatedBy, wf.UpdatedBy, createdFromSessionID, wf.CreatedBy)
	if err != nil {
		return "", nil, fmt.Errorf("failed to save workflow: %w", err)
	}

	var createdByVal sql.NullString
	if wf.CreatedBy != "" {
		createdByVal = sql.NullString{String: wf.CreatedBy, Valid: true}
	}
	var versionID string
	var createdAt time.Time
	err = tx.QueryRowContext(ctx, `
		INSERT INTO workflow_versions (workflow_id, version_number, definition, source, status, created_by)
		VALUES ($1, 1, $2, $3, $4, $5)
		RETURNING id::text, created_at
	`, id, wfBytes, string(model.WorkflowVersionSourceCreate), status, createdByVal).Scan(&versionID, &createdAt)
	if err != nil {
		return "", nil, fmt.Errorf("failed to insert initial workflow version: %w", err)
	}

	// Point both live_version_id and draft_version_id at the just-created v1.
	// Doing this in the same tx as the inserts guarantees the workflow is never
	// observable in a half-set state (live but no draft, or vice versa).
	if _, err = tx.ExecContext(ctx, `UPDATE workflows SET live_version_id = $1, draft_version_id = $1 WHERE id = $2`, versionID, id); err != nil {
		return "", nil, fmt.Errorf("failed to set initial live/draft version: %w", err)
	}

	version = &model.WorkflowVersion{
		ID:            versionID,
		WorkflowID:    id,
		VersionNumber: 1,
		Definition:    wf.Definition,
		Source:        model.WorkflowVersionSourceCreate,
		Status:        status,
		IsLive:        true,
		CreatedBy:     wf.CreatedBy,
		CreatedAt:     createdAt,
	}
	return id, version, nil
}

// List returns the workflows for `accountIDs` within `tenantID`. The listing is
// tenant-level with an account filter (see #35113), so callers pass the set of
// accounts the requester may read rather than a single account. `accountIDs`
// must never be empty: `account_id = ANY('{}')` matches nothing but still costs
// a scan, and an accidentally-blank scope is a bug worth surfacing rather than
// answering with an empty page (same reasoning as the blank-id guards in
// ListCallers and UpdateWorkflowStatus).
func (s *WorkflowDao) List(ctx context.Context, tenantID string, accountIDs []string, request model.ListWorkflowRequest) ([]model.Workflow, int, error) {
	var workflows []model.Workflow

	if tenantID == "" || len(accountIDs) == 0 {
		return nil, 0, fmt.Errorf("List: tenantID and at least one accountID are required")
	}

	// Build the base WHERE clause with filters (shared by both queries)
	// Note: Main query uses 'w.' prefix, count query uses no prefix
	whereClause := "WHERE tenant_id = $1 AND account_id = ANY($2) AND " + notHiddenBoundTrigger("")
	whereClauseWithAlias := "WHERE w.tenant_id = $1 AND w.account_id = ANY($2) AND " + notHiddenBoundTrigger("w.")
	baseArgs := []any{tenantID, pq.Array(accountIDs)}
	argId := 3

	if request.Name != "" {
		whereClause += fmt.Sprintf(" AND name ILIKE $%d", argId)
		whereClauseWithAlias += fmt.Sprintf(" AND w.name ILIKE $%d", argId)
		baseArgs = append(baseArgs, "%"+request.Name+"%")
		argId++
	}

	if request.Status != "" {
		whereClause += fmt.Sprintf(" AND status = $%d", argId)
		whereClauseWithAlias += fmt.Sprintf(" AND w.status = $%d", argId)
		baseArgs = append(baseArgs, request.Status)
		argId++
	}

	if request.LastExecutionStatus != "" {
		whereClause += fmt.Sprintf(" AND last_execution_status = $%d", argId)
		whereClauseWithAlias += fmt.Sprintf(" AND w.last_execution_status = $%d", argId)
		baseArgs = append(baseArgs, request.LastExecutionStatus)
		argId++
	}

	if request.AIInvocable != nil {
		whereClause += fmt.Sprintf(" AND ai_invocable = $%d", argId)
		whereClauseWithAlias += fmt.Sprintf(" AND w.ai_invocable = $%d", argId)
		baseArgs = append(baseArgs, *request.AIInvocable)
		argId++
	}

	if request.TriggerType != "" {
		// Accepts either a single value or a comma-separated list.
		// Each value becomes a JSON-containment clause OR'd together so the
		// listing can filter by multiple trigger types at once.
		var triggerTypes []string
		for _, t := range strings.Split(request.TriggerType, ",") {
			t = strings.TrimSpace(t)
			if t != "" {
				triggerTypes = append(triggerTypes, t)
			}
		}
		if len(triggerTypes) > 0 {
			clauses := make([]string, 0, len(triggerTypes))
			clausesWithAlias := make([]string, 0, len(triggerTypes))
			for _, t := range triggerTypes {
				filter := map[string]any{
					"triggers": []map[string]any{
						{"type": t},
					},
				}
				filterBytes, err := json.Marshal(filter)
				if err != nil {
					return nil, 0, fmt.Errorf("failed to marshal trigger type filter: %w", err)
				}
				clauses = append(clauses, fmt.Sprintf("definition @> $%d", argId))
				clausesWithAlias = append(clausesWithAlias, fmt.Sprintf("w.definition @> $%d", argId))
				baseArgs = append(baseArgs, filterBytes)
				argId++
			}
			whereClause += " AND (" + strings.Join(clauses, " OR ") + ")"
			whereClauseWithAlias += " AND (" + strings.Join(clausesWithAlias, " OR ") + ")"
		}
	}

	if len(request.Tags) > 0 {
		for key, value := range request.Tags {
			if key == "" {
				continue
			}
			// Bind the key as a text parameter: a quoted identifier (`tags->>"team"`) is read as a column.
			whereClause += fmt.Sprintf(" AND tags->>$%d = $%d", argId, argId+1)
			whereClauseWithAlias += fmt.Sprintf(" AND w.tags->>$%d = $%d", argId, argId+1)
			baseArgs = append(baseArgs, key, value)
			argId += 2
		}
	}

	if request.CreatedBy != "" {
		whereClause += fmt.Sprintf(" AND created_by IN (SELECT id FROM users WHERE display_name = $%d)", argId)
		whereClauseWithAlias += fmt.Sprintf(" AND w.created_by IN (SELECT id FROM users WHERE display_name = $%d)", argId)
		baseArgs = append(baseArgs, request.CreatedBy)
		argId++
	}

	for _, tag := range request.TagsText {
		// Text-based search on tags column - works for both JSON arrays and objects
		whereClause += fmt.Sprintf(" AND tags::text ILIKE $%d", argId)
		whereClauseWithAlias += fmt.Sprintf(" AND w.tags::text ILIKE $%d", argId)
		baseArgs = append(baseArgs, "%"+tag+"%")
		argId++
	}

	// Build count query (with all filters, no LIMIT/OFFSET)
	countQuery := "SELECT COUNT(*) FROM workflows " + whereClause

	// Get total count
	var totalCount int
	err := s.db.QueryRowContext(ctx, countQuery, baseArgs...).Scan(&totalCount)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get workflow count: %w", err)
	}

	// Build main query (with all filters + LIMIT/OFFSET)
	// Join with users table to get user details for created_by and updated_by
	mainQuery := `
		SELECT w.id::text, w.account_id::text, w.name, w.description, w.ai_invocable, w.ai_auto_approve, w.definition, w.tags, w.status, w.last_execution_status, w.last_execution_status_message, w.last_execution_time, w.last_execution_version, w.created_by, w.updated_by, w.created_at, w.updated_at, w.created_from_session_id,
			cu.id::text as created_by_user_id, cu.display_name as created_by_display_name, cu.username as created_by_username,
			uu.id::text as updated_by_user_id, uu.display_name as updated_by_display_name, uu.username as updated_by_username,
			w.live_version_id::text, lv.version_number, lv.name, lv.status,
			w.draft_version_id::text, dv.version_number, dv.name
		FROM workflows w
		LEFT JOIN users cu ON w.created_by = cu.id
		LEFT JOIN users uu ON w.updated_by = uu.id
		LEFT JOIN workflow_versions lv ON lv.id = w.live_version_id
		LEFT JOIN workflow_versions dv ON dv.id = w.draft_version_id ` + whereClauseWithAlias + ` order by w.created_at DESC`

	// Copy baseArgs for main query and add LIMIT/OFFSET
	mainArgs := make([]any, len(baseArgs))
	copy(mainArgs, baseArgs)
	mainArgId := argId

	if request.Limit > 0 {
		mainQuery += fmt.Sprintf(" LIMIT $%d", mainArgId)
		mainArgs = append(mainArgs, request.Limit)
		mainArgId++
	}

	if request.NextPageToken != "" {
		offset, err := strconv.Atoi(request.NextPageToken)
		if err != nil {
			return nil, 0, fmt.Errorf("invalid next_page_token: %w", err)
		}
		mainQuery += fmt.Sprintf(" OFFSET $%d", mainArgId)
		mainArgs = append(mainArgs, offset)
	}

	rows, err := s.db.QueryContext(ctx, mainQuery, mainArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to retrieve workflows: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("failed to close rows: %v", err)
		}
	}()

	for rows.Next() {
		var wfID string
		var wfAccountID string
		var wfName string
		var wfDescription sql.NullString
		var aiInvocable, aiAutoApprove bool
		var wfBytes []byte
		var tagBytes []byte
		var status model.WorkflowStatus
		var lastExecutionStatus sql.NullString
		var lastExecutionStatusMessage sql.NullString
		var lastExecutionTime sql.NullTime
		var lastExecutionVersion sql.NullInt64
		var createdBy, updatedBy string
		var createdAt, updatedAt time.Time
		var createdFromSessionID sql.NullString
		// User detail fields from JOIN
		var createdByUserID, createdByDisplayName, createdByUsername sql.NullString
		var updatedByUserID, updatedByDisplayName, updatedByUsername sql.NullString
		var liveVersionID sql.NullString
		var liveVersionNumber sql.NullInt64
		var liveVersionName sql.NullString
		var liveVersionStatus sql.NullString
		var draftVersionID sql.NullString
		var draftVersionNumber sql.NullInt64
		var draftVersionName sql.NullString

		if err := rows.Scan(&wfID, &wfAccountID, &wfName, &wfDescription, &aiInvocable, &aiAutoApprove, &wfBytes, &tagBytes, &status, &lastExecutionStatus, &lastExecutionStatusMessage, &lastExecutionTime, &lastExecutionVersion, &createdBy, &updatedBy, &createdAt, &updatedAt, &createdFromSessionID,
			&createdByUserID, &createdByDisplayName, &createdByUsername, &updatedByUserID, &updatedByDisplayName, &updatedByUsername,
			&liveVersionID, &liveVersionNumber, &liveVersionName, &liveVersionStatus,
			&draftVersionID, &draftVersionNumber, &draftVersionName); err != nil {
			return nil, 0, fmt.Errorf("failed to scan workflow: %w", err)
		}

		var wf model.Workflow
		if err := json.Unmarshal(wfBytes, &wf.Definition); err != nil {
			return nil, 0, fmt.Errorf("failed to unmarshal workflow definition: %w", err)
		}
		if err := json.Unmarshal(tagBytes, &wf.Tags); err != nil {
			return nil, 0, fmt.Errorf("failed to unmarshal workflow tags: %w", err)
		}
		wf.ID = wfID
		wf.Name = wfName
		if wfDescription.Valid {
			wf.Description = &wfDescription.String
		}
		wf.AIInvocable = aiInvocable
		wf.AIAutoApprove = aiAutoApprove
		wf.Status = status
		if lastExecutionStatus.Valid {
			wf.LastExecutionStatus = model.WorkflowExecutionStatus(lastExecutionStatus.String)
		}
		if lastExecutionStatusMessage.Valid {
			wf.LastExecutionStatusMessage = &lastExecutionStatusMessage.String
		}
		if lastExecutionTime.Valid {
			wf.LastExecutionTime = &lastExecutionTime.Time
		}
		if lastExecutionVersion.Valid {
			v := int(lastExecutionVersion.Int64)
			wf.LastExecutionVersion = &v
		}
		// Read the account off the row, not off the request — a page can now
		// span several accounts.
		wf.AccountID = wfAccountID
		wf.TenantID = tenantID
		wf.CreatedBy = createdBy
		wf.UpdatedBy = updatedBy
		wf.CreatedAt = createdAt
		wf.UpdatedAt = updatedAt
		if createdFromSessionID.Valid {
			wf.CreatedFromSessionID = &createdFromSessionID.String
		}

		// Build user objects if data exists
		if createdByUserID.Valid {
			wf.CreatedByUser = &model.WorkflowUser{
				ID:          createdByUserID.String,
				DisplayName: createdByDisplayName.String,
				Username:    createdByUsername.String,
			}
		}
		if updatedByUserID.Valid {
			wf.UpdatedByUser = &model.WorkflowUser{
				ID:          updatedByUserID.String,
				DisplayName: updatedByDisplayName.String,
				Username:    updatedByUsername.String,
			}
		}
		applyVersionRefs(&wf,
			liveVersionID, liveVersionNumber, liveVersionName, liveVersionStatus,
			draftVersionID, draftVersionNumber, draftVersionName)

		workflows = append(workflows, wf)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("failed to iterate workflows: %w", err)
	}
	return workflows, totalCount, nil
}

func (s *WorkflowDao) Find(ctx context.Context, tenantID, accountID string, id string) (*model.Workflow, error) {
	var wfID string
	var wfName string
	var wfDescription sql.NullString
	var aiInvocable, aiAutoApprove bool
	var wfBytes []byte
	var tagBytes []byte
	var status model.WorkflowStatus
	var lastExecutionStatus sql.NullString
	var lastExecutionStatusMessage sql.NullString
	var lastExecutionTime sql.NullTime
	var lastExecutionVersion sql.NullInt64
	var createdBy, updatedBy string
	var createdAt, updatedAt time.Time
	var createdFromSessionID sql.NullString
	var liveVersionID sql.NullString
	var liveVersionNumber sql.NullInt64
	var liveVersionName sql.NullString
	var liveVersionStatus sql.NullString
	var draftVersionID sql.NullString
	var draftVersionNumber sql.NullInt64
	var draftVersionName sql.NullString
	var draftDiffersFromLive bool
	var runAsUserID sql.NullString
	var beeBytes []byte

	// draft_differs_from_live: JSONB semantic comparison (key order irrelevant)
	// between the draft and the live snapshot. IS DISTINCT FROM makes a missing
	// live version (lv.definition NULL) count as "differs", so never-published
	// workflows stay publishable.
	query := `
		SELECT w.id::text, w.name, w.description, w.ai_invocable, w.ai_auto_approve, w.definition, w.tags, w.status, w.last_execution_status, w.last_execution_status_message, w.last_execution_time, w.last_execution_version, w.created_by, w.updated_by, w.created_at, w.updated_at, w.created_from_session_id,
		       w.live_version_id::text, lv.version_number, lv.name, lv.status,
		       w.draft_version_id::text, dv.version_number, dv.name,
		       (w.definition IS DISTINCT FROM lv.definition) AS draft_differs_from_live,
		       w.run_as_user_id::text, w.bee
		FROM workflows w
		LEFT JOIN workflow_versions lv ON lv.id = w.live_version_id
		LEFT JOIN workflow_versions dv ON dv.id = w.draft_version_id
		WHERE w.tenant_id = $1 AND w.account_id = $2 AND w.id = $3
	`
	err := s.db.QueryRowContext(ctx, query, tenantID, accountID, id).Scan(
		&wfID, &wfName, &wfDescription, &aiInvocable, &aiAutoApprove, &wfBytes, &tagBytes, &status,
		&lastExecutionStatus, &lastExecutionStatusMessage, &lastExecutionTime, &lastExecutionVersion,
		&createdBy, &updatedBy, &createdAt, &updatedAt, &createdFromSessionID,
		&liveVersionID, &liveVersionNumber, &liveVersionName, &liveVersionStatus,
		&draftVersionID, &draftVersionNumber, &draftVersionName,
		&draftDiffersFromLive, &runAsUserID, &beeBytes,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve workflow: %w", err)
	}

	var wf model.Workflow
	if err := json.Unmarshal(wfBytes, &wf.Definition); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow definition: %w", err)
	}
	if err := json.Unmarshal(tagBytes, &wf.Tags); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow tags: %w", err)
	}
	wf.ID = wfID
	wf.Name = wfName
	if wfDescription.Valid {
		wf.Description = &wfDescription.String
	}
	wf.AIInvocable = aiInvocable
	wf.AIAutoApprove = aiAutoApprove
	wf.Status = status
	if lastExecutionStatus.Valid {
		wf.LastExecutionStatus = model.WorkflowExecutionStatus(lastExecutionStatus.String)
	}
	if lastExecutionStatusMessage.Valid {
		wf.LastExecutionStatusMessage = &lastExecutionStatusMessage.String
	}
	if lastExecutionTime.Valid {
		wf.LastExecutionTime = &lastExecutionTime.Time
	}
	if lastExecutionVersion.Valid {
		v := int(lastExecutionVersion.Int64)
		wf.LastExecutionVersion = &v
	}
	wf.AccountID = accountID
	wf.TenantID = tenantID
	wf.CreatedBy = createdBy
	wf.UpdatedBy = updatedBy
	wf.CreatedAt = createdAt
	wf.UpdatedAt = updatedAt
	if createdFromSessionID.Valid {
		wf.CreatedFromSessionID = &createdFromSessionID.String
	}
	applyVersionRefs(&wf,
		liveVersionID, liveVersionNumber, liveVersionName, liveVersionStatus,
		draftVersionID, draftVersionNumber, draftVersionName)
	wf.DraftDiffersFromLive = draftDiffersFromLive
	wf.RunAsUserID = runAsUserID.String
	if wf.Binding, err = decodeBinding(beeBytes); err != nil {
		return nil, err
	}

	return &wf, nil
}

// notHiddenBoundTrigger is the condition that keeps an agent's trigger
// automations out of automation lists and counts. They still fire: trigger
// matching reads every ACTIVE workflow. Bound automations stay listed (they are
// ordinary automations), but never in the AI assistant's search
// (ListAIInvocableWorkflows).
func notHiddenBoundTrigger(alias string) string {
	return "(" + alias + "bee IS NULL OR COALESCE(" + alias + "bee->>'role', '') <> '" + model.BindingRoleTrigger + "')"
}

// decodeBinding reads workflows.bee; NULL is no binding.
func decodeBinding(raw []byte) (*model.WorkflowBinding, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var b model.WorkflowBinding
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow binding: %w", err)
	}
	return &b, nil
}

// GetRunAsUserID returns the user a workflow's unattended runs act as, or ""
// when none is recorded (the owner was deleted).
func (s *WorkflowDao) GetRunAsUserID(ctx context.Context, tenantID, workflowID string) (string, error) {
	var runAs sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT run_as_user_id::text FROM workflows WHERE tenant_id = $1 AND id = $2`,
		tenantID, workflowID).Scan(&runAs)
	if err != nil {
		return "", fmt.Errorf("failed to read workflow owner: %w", err)
	}
	return runAs.String, nil
}

// SetRunAsUserID records the user a workflow's unattended runs act as. Called
// on publish and make-live, which are the deliberate "this is now mine" acts;
// pause/resume and draft edits never call it.
func (s *WorkflowDao) SetRunAsUserID(ctx context.Context, tenantID, accountID, workflowID, userID string) error {
	if userID == "" {
		return fmt.Errorf("workflow owner must not be empty")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE workflows SET run_as_user_id = $1 WHERE id = $2 AND tenant_id = $3 AND account_id = $4`,
		userID, workflowID, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to set workflow owner: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("workflow %s not found", workflowID)
	}
	return nil
}

// uuidsOnly drops the ids Postgres cannot cast to uuid.
//
// Every id resolved for the executions views comes from a Temporal search
// attribute, which as far as Postgres is concerned is free-form text: dry-run
// and inline runs stamp synthetic values like "dry-run-<uuid>" there. A single
// one of those fails the whole `= ANY($n::uuid[])` batch with "invalid input
// syntax for type uuid", and the callers treat that error as "no names" — so one
// bad id blanks the name on every row of the page. Drop them instead.
func uuidsOnly(ids []string) []string {
	valid := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, err := uuid.Parse(id); err == nil {
			valid = append(valid, id)
		}
	}
	return valid
}

func (s *WorkflowDao) GetWorkflowNames(ctx context.Context, tenantID string, accountIDs []string, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	if tenantID == "" || len(accountIDs) == 0 {
		return nil, fmt.Errorf("tenantID and at least one accountID are required")
	}
	// dry-run/inline runs stamp a non-UUID nb_workflow_id ("dry-run-<uuid>"), and
	// one of those failed the whole batch and blanked the name on every row.
	validIDs := uuidsOnly(ids)
	if len(validIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id::text, name FROM workflows WHERE tenant_id = $1 AND account_id = ANY($2) AND id = ANY($3::uuid[])`,
		tenantID, pq.Array(accountIDs), pq.Array(validIDs))
	if err != nil {
		return nil, fmt.Errorf("failed to fetch workflow names: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			log.Printf("workflow_dao: failed to close rows: %v", cerr)
		}
	}()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("failed to scan workflow name row: %w", err)
		}
		out[id] = name
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating workflow name rows: %w", err)
	}
	return out, nil
}

// ListWorkflowIDNames returns id -> name for every workflow in scope, capped at
// limit rows. Callers pass one more than they can handle so an overflow is
// detectable from the result size alone.
func (s *WorkflowDao) ListWorkflowIDNames(ctx context.Context, tenantID string, accountIDs []string, limit int) (map[string]string, error) {
	out := map[string]string{}
	if limit <= 0 {
		return out, nil
	}
	if tenantID == "" || len(accountIDs) == 0 {
		return nil, fmt.Errorf("tenantID and at least one accountID are required")
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id::text, name FROM workflows WHERE tenant_id = $1 AND account_id = ANY($2) AND `+notHiddenBoundTrigger("")+` ORDER BY id LIMIT $3`,
		tenantID, pq.Array(accountIDs), limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list workflow names: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			log.Printf("workflow_dao: failed to close rows: %v", cerr)
		}
	}()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("failed to scan workflow name row: %w", err)
		}
		out[id] = name
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating workflow name rows: %w", err)
	}
	return out, nil
}

// GetUserNames resolves user ids to display names. Ids with no matching user
// row are simply absent from the result, so callers render whatever fallback
// suits them (executions triggered by a schedule carry no user id at all).
func (s *WorkflowDao) GetUserNames(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	validIDs := uuidsOnly(ids)
	if len(validIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id::text, display_name FROM users WHERE id = ANY($1::uuid[])`,
		pq.Array(validIDs))
	if err != nil {
		return nil, fmt.Errorf("failed to fetch user names: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			log.Printf("workflow_dao: failed to close rows: %v", cerr)
		}
	}()
	for rows.Next() {
		var id string
		var displayName sql.NullString
		if err := rows.Scan(&id, &displayName); err != nil {
			return nil, fmt.Errorf("failed to scan user name row: %w", err)
		}
		if displayName.Valid {
			out[id] = displayName.String
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating user name rows: %w", err)
	}
	return out, nil
}

// ListAIInvocableWorkflows returns the automations an AI caller may run for an
// account, each with its LIVE version definition.
//
// INNER JOIN on live_version_id is deliberate: a workflow with no published
// version has nothing an execution could run, so it is not a candidate. The
// ai_invocable + ACTIVE predicates mirror the run-time gate, so search cannot
// surface something the gate would then refuse.
func (s *WorkflowDao) ListAIInvocableWorkflows(ctx context.Context, tenantID, accountID string) ([]model.AIInvocableWorkflow, error) {
	if tenantID == "" || accountID == "" {
		return nil, fmt.Errorf("tenantID and accountID must not be empty")
	}

	const query = `
		SELECT w.id::text, w.name, w.description, w.ai_auto_approve, w.live_version_id::text, lv.definition
		FROM workflows w
		JOIN workflow_versions lv ON lv.id = w.live_version_id
		WHERE w.tenant_id = $1 AND w.account_id = $2
		  AND w.ai_invocable
		  AND w.status = $3
		  AND ` + aiToolNotBound + `
		ORDER BY w.name
	`

	rows, err := s.db.QueryContext(ctx, query, tenantID, accountID, model.WorkflowStatusActive)
	if err != nil {
		return nil, fmt.Errorf("failed to list AI-invocable workflows: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("failed to close rows: %v", err)
		}
	}()

	var out []model.AIInvocableWorkflow
	for rows.Next() {
		var (
			id, name    string
			desc        sql.NullString
			autoApprove bool
			version     string
			defBytes    []byte
		)
		if err := rows.Scan(&id, &name, &desc, &autoApprove, &version, &defBytes); err != nil {
			return nil, fmt.Errorf("failed to scan AI-invocable workflow: %w", err)
		}
		var def model.WorkflowDefinition
		if err := json.Unmarshal(defBytes, &def); err != nil {
			// One unreadable definition should not blind the AI to every other
			// automation in the account.
			log.Printf("skipping AI-invocable workflow %s: failed to unmarshal live definition: %v", id, err)
			continue
		}
		out = append(out, model.AIInvocableWorkflow{
			ID:          id,
			Name:        name,
			Description: desc.String,
			AutoApprove: autoApprove,
			Version:     version,
			Definition:  def,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate AI-invocable workflows: %w", err)
	}
	return out, nil
}

// aiToolNotBound keeps an agent's automations out of everything offered to the
// AI assistant as a tool, and out of the list of what could be.
const aiToolNotBound = "w.bee IS NULL"

// ListAIToolCandidates returns the automations across accountIDs that are or
// could be offered to the AI assistant: not an agent's, and either opted in or
// with an AI description in the draft (the one precondition only an author can
// meet). LEFT JOIN on the live version so an unpublished one is listed too,
// with a nil Live, and the caller can say why it is not offered.
func (s *WorkflowDao) ListAIToolCandidates(ctx context.Context, tenantID string, accountIDs []string) ([]model.AIToolCandidate, error) {
	if tenantID == "" || len(accountIDs) == 0 {
		return nil, fmt.Errorf("tenantID and at least one accountID must not be empty")
	}

	query := `
		SELECT w.id::text, w.name, COALESCE(w.description, ''), w.account_id::text, w.status, w.ai_invocable, w.ai_auto_approve,
			cu.id::text, cu.display_name, cu.username, lv.definition
		FROM workflows w
		LEFT JOIN users cu ON w.created_by = cu.id
		LEFT JOIN workflow_versions lv ON lv.id = w.live_version_id
		WHERE w.tenant_id = $1 AND w.account_id = ANY($2)
		  AND ` + aiToolNotBound + `
		  AND (w.ai_invocable OR btrim(COALESCE(w.definition->>'llm_description', '')) <> '')
		ORDER BY w.name
	`
	rows, err := s.db.QueryContext(ctx, query, tenantID, pq.Array(accountIDs))
	if err != nil {
		return nil, fmt.Errorf("failed to list AI tool candidates: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("failed to close rows: %v", err)
		}
	}()

	var out []model.AIToolCandidate
	for rows.Next() {
		var (
			c                             model.AIToolCandidate
			userID, displayName, username sql.NullString
			liveBytes                     []byte
		)
		if err := rows.Scan(&c.ID, &c.Name, &c.Description, &c.AccountID, &c.Status, &c.AIInvocable, &c.AIAutoApprove,
			&userID, &displayName, &username, &liveBytes); err != nil {
			return nil, fmt.Errorf("failed to scan AI tool candidate: %w", err)
		}
		if userID.Valid {
			c.CreatedBy = &model.WorkflowUser{ID: userID.String, DisplayName: displayName.String, Username: username.String}
		}
		if len(liveBytes) > 0 {
			var live model.WorkflowDefinition
			if err := json.Unmarshal(liveBytes, &live); err != nil {
				// Listed as unpublished rather than dropped: the row still needs
				// to be visible to the admin looking for it.
				log.Printf("AI tool candidate %s: failed to unmarshal live definition: %v", c.ID, err)
			} else {
				c.Live = &live
			}
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate AI tool candidates: %w", err)
	}
	return out, nil
}

// UpdateAISettings sets only the two AI flags, bumping updated_at/updated_by as
// any user edit does. It returns sql.ErrNoRows when no such workflow exists.
func (s *WorkflowDao) UpdateAISettings(ctx context.Context, tenantID, accountID, id, updatedBy string, aiInvocable, aiAutoApprove bool) error {
	if tenantID == "" || accountID == "" {
		return fmt.Errorf("tenantID and accountID must not be empty")
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE workflows
		SET ai_invocable = $1, ai_auto_approve = $2, updated_at = now(), updated_by = $3
		WHERE id = $4 AND tenant_id = $5 AND account_id = $6
	`, aiInvocable, aiAutoApprove, updatedBy, id, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to update workflow AI settings: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

const approvalSkipColumns = `approval_task_id, gated_task_id, answer, step_hash, undo, clean_runs, qualifying_runs, allowed_by::text, allowed_at`

func scanApprovalSkip(row interface{ Scan(...any) error }) (model.ApprovalSkip, error) {
	var skip model.ApprovalSkip
	var runs []byte
	if err := row.Scan(&skip.TaskID, &skip.GatedTaskID, &skip.Answer, &skip.StepHash, &skip.Undo, &skip.CleanRuns, &runs, &skip.AllowedBy, &skip.AllowedAt); err != nil {
		return skip, err
	}
	if err := json.Unmarshal(runs, &skip.QualifyingRuns); err != nil {
		return skip, fmt.Errorf("failed to decode approval skip runs: %w", err)
	}
	return skip, nil
}

// ListApprovalSkips returns a workflow's approval steps marked to run without
// asking, ordered by step id.
func (s *WorkflowDao) ListApprovalSkips(ctx context.Context, tenantID, accountID, workflowID string) ([]model.ApprovalSkip, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+approvalSkipColumns+` FROM workflow_approval_skips
		WHERE tenant_id = $1 AND account_id = $2 AND workflow_id = $3 ORDER BY approval_task_id`, tenantID, accountID, workflowID)
	if err != nil {
		return nil, fmt.Errorf("failed to list approval skips: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			log.Printf("workflow_dao: failed to close rows: %v", cerr)
		}
	}()
	var out []model.ApprovalSkip
	for rows.Next() {
		skip, err := scanApprovalSkip(rows)
		if err != nil {
			return nil, fmt.Errorf("failed to scan approval skip: %w", err)
		}
		out = append(out, skip)
	}
	return out, rows.Err()
}

// FindApprovalSkip returns the mark on one approval step, nil when there is none.
func (s *WorkflowDao) FindApprovalSkip(ctx context.Context, tenantID, accountID, workflowID, taskID string) (*model.ApprovalSkip, error) {
	skip, err := scanApprovalSkip(s.db.QueryRowContext(ctx, `SELECT `+approvalSkipColumns+` FROM workflow_approval_skips
		WHERE tenant_id = $1 AND account_id = $2 AND workflow_id = $3 AND approval_task_id = $4`, tenantID, accountID, workflowID, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read approval skip: %w", err)
	}
	return &skip, nil
}

// UpsertApprovalSkip writes the mark on one approval step. The workflow must
// belong to the tenant and account; sql.ErrNoRows when it does not.
func (s *WorkflowDao) UpsertApprovalSkip(ctx context.Context, tenantID, accountID, workflowID string, skip model.ApprovalSkip) error {
	runs, err := json.Marshal(skip.QualifyingRuns)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO workflow_approval_skips (workflow_id, approval_task_id, tenant_id, account_id, gated_task_id, answer, step_hash, undo, clean_runs, qualifying_runs, allowed_by, allowed_at)
		SELECT w.id, $4, w.tenant_id, w.account_id, $5, $6, $7, $8, $9, $10, $11, $12
		FROM workflows w WHERE w.id = $3 AND w.tenant_id = $1 AND w.account_id = $2
		ON CONFLICT (workflow_id, approval_task_id) DO UPDATE SET
			gated_task_id = EXCLUDED.gated_task_id, answer = EXCLUDED.answer, step_hash = EXCLUDED.step_hash,
			undo = EXCLUDED.undo, clean_runs = EXCLUDED.clean_runs, qualifying_runs = EXCLUDED.qualifying_runs,
			allowed_by = EXCLUDED.allowed_by, allowed_at = EXCLUDED.allowed_at
	`, tenantID, accountID, workflowID, skip.TaskID, skip.GatedTaskID, skip.Answer, skip.StepHash, skip.Undo, skip.CleanRuns, runs, skip.AllowedBy, skip.AllowedAt)
	if err != nil {
		return fmt.Errorf("failed to save approval skip: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteApprovalSkip removes the mark on one approval step and reports
// whether there was one.
func (s *WorkflowDao) DeleteApprovalSkip(ctx context.Context, tenantID, accountID, workflowID, taskID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM workflow_approval_skips
		WHERE tenant_id = $1 AND account_id = $2 AND workflow_id = $3 AND approval_task_id = $4`, tenantID, accountID, workflowID, taskID)
	if err != nil {
		return false, fmt.Errorf("failed to delete approval skip: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// nullableString maps an optional string field to a NULL-able column value, so
// "not set" round-trips as SQL NULL rather than an empty string.
func nullableString(s *string) sql.NullString {
	if s == nil || *s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

// applyVersionRefs copies the joined live + draft version columns onto wf if
// present. Centralized so List / Find / FindByName / FindByIntegrationName stay
// consistent. liveStatus is mirrored to workflows.status by the DAO, but kept as
// a separate field so the UI can render the per-version state without re-reading
// the workflow row.
func applyVersionRefs(
	wf *model.Workflow,
	liveID sql.NullString, liveNumber sql.NullInt64, liveName sql.NullString, liveStatus sql.NullString,
	draftID sql.NullString, draftNumber sql.NullInt64, draftName sql.NullString,
) {
	if liveID.Valid && liveID.String != "" {
		s := liveID.String
		wf.LiveVersionID = &s
	}
	if liveNumber.Valid {
		n := int(liveNumber.Int64)
		wf.LiveVersionNumber = &n
	}
	if liveName.Valid && liveName.String != "" {
		s := liveName.String
		wf.LiveVersionName = &s
	}
	if liveStatus.Valid && liveStatus.String != "" {
		wf.LiveVersionStatus = model.WorkflowStatus(liveStatus.String)
	}
	if draftID.Valid && draftID.String != "" {
		s := draftID.String
		wf.DraftVersionID = &s
	}
	if draftNumber.Valid {
		n := int(draftNumber.Int64)
		wf.DraftVersionNumber = &n
	}
	if draftName.Valid && draftName.String != "" {
		s := draftName.String
		wf.DraftVersionName = &s
	}
}

// FindAccountID resolves a workflow id to its account, for links that carry no account.
func (s *WorkflowDao) FindAccountID(ctx context.Context, tenantID, id string) (string, error) {
	var accountID string
	err := s.db.QueryRowContext(ctx, "SELECT account_id FROM workflows WHERE tenant_id = $1 AND id = $2", tenantID, id).Scan(&accountID)
	if err != nil {
		return "", fmt.Errorf("failed to resolve workflow account: %w", err)
	}
	return accountID, nil
}

func (s *WorkflowDao) FindByName(ctx context.Context, tenantID, accountID, name string) (*model.Workflow, error) {
	var id string
	var wfName string
	var wfDescription sql.NullString
	var aiInvocable, aiAutoApprove bool
	var wfBytes []byte
	var tagBytes []byte
	var status model.WorkflowStatus
	var lastExecutionStatus sql.NullString
	var lastExecutionStatusMessage sql.NullString
	var lastExecutionTime sql.NullTime
	var lastExecutionVersion sql.NullInt64
	var createdBy, updatedBy string
	var createdAt, updatedAt time.Time
	var createdFromSessionID sql.NullString
	var liveVersionID sql.NullString
	var liveVersionNumber sql.NullInt64
	var liveVersionName sql.NullString
	var liveVersionStatus sql.NullString
	var draftVersionID sql.NullString
	var draftVersionNumber sql.NullInt64
	var draftVersionName sql.NullString
	var beeBytes []byte

	query := `
		SELECT w.id::text, w.name, w.description, w.ai_invocable, w.ai_auto_approve, w.definition, w.tags, w.status, w.last_execution_status, w.last_execution_status_message, w.last_execution_time, w.last_execution_version, w.created_by, w.updated_by, w.created_at, w.updated_at, w.created_from_session_id,
		       w.live_version_id::text, lv.version_number, lv.name, lv.status,
		       w.draft_version_id::text, dv.version_number, dv.name, w.bee
		FROM workflows w
		LEFT JOIN workflow_versions lv ON lv.id = w.live_version_id
		LEFT JOIN workflow_versions dv ON dv.id = w.draft_version_id
		WHERE w.tenant_id = $1 AND w.account_id = $2 AND w.name = $3
	`
	err := s.db.QueryRowContext(ctx, query, tenantID, accountID, name).Scan(
		&id, &wfName, &wfDescription, &aiInvocable, &aiAutoApprove, &wfBytes, &tagBytes, &status,
		&lastExecutionStatus, &lastExecutionStatusMessage, &lastExecutionTime, &lastExecutionVersion,
		&createdBy, &updatedBy, &createdAt, &updatedAt, &createdFromSessionID,
		&liveVersionID, &liveVersionNumber, &liveVersionName, &liveVersionStatus,
		&draftVersionID, &draftVersionNumber, &draftVersionName, &beeBytes,
	)
	if err != nil {
		return nil, err // sql.ErrNoRows will be returned here if not found
	}

	var wf model.Workflow
	if err := json.Unmarshal(wfBytes, &wf.Definition); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow definition: %w", err)
	}
	if err := json.Unmarshal(tagBytes, &wf.Tags); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow tags: %w", err)
	}
	wf.ID = id
	wf.Name = wfName
	if wfDescription.Valid {
		wf.Description = &wfDescription.String
	}
	wf.AIInvocable = aiInvocable
	wf.AIAutoApprove = aiAutoApprove
	wf.Status = status
	if lastExecutionStatus.Valid {
		wf.LastExecutionStatus = model.WorkflowExecutionStatus(lastExecutionStatus.String)
	}
	if lastExecutionStatusMessage.Valid {
		wf.LastExecutionStatusMessage = &lastExecutionStatusMessage.String
	}
	if lastExecutionTime.Valid {
		wf.LastExecutionTime = &lastExecutionTime.Time
	}
	if lastExecutionVersion.Valid {
		v := int(lastExecutionVersion.Int64)
		wf.LastExecutionVersion = &v
	}
	wf.AccountID = accountID
	wf.TenantID = tenantID
	wf.CreatedBy = createdBy
	wf.UpdatedBy = updatedBy
	wf.CreatedAt = createdAt
	wf.UpdatedAt = updatedAt
	if createdFromSessionID.Valid {
		wf.CreatedFromSessionID = &createdFromSessionID.String
	}
	applyVersionRefs(&wf,
		liveVersionID, liveVersionNumber, liveVersionName, liveVersionStatus,
		draftVersionID, draftVersionNumber, draftVersionName)
	if wf.Binding, err = decodeBinding(beeBytes); err != nil {
		return nil, err
	}

	return &wf, nil
}

func (s *WorkflowDao) FindEventTriggers(ctx context.Context) ([]model.WorkflowEventTriggerRule, error) {
	// The tenant/account check runs on the expanded rules, behind a MATERIALIZED CTE.
	// Inside each branch the planner joined workflows to their tenant's accounts
	// first and re-read every definition once per account.
	query := `
		WITH rules AS MATERIALIZED (
		SELECT
			id, tenant_id, account_id,
			COALESCE(event_type_item, '') as event_type,
			COALESCE(trigger->'params'->>'filter', '') as filter,
			'event' as trigger_type,
			COALESCE(trigger->'params'->>'on', 'event.created') as lifecycle_phase,
			listen_account
		FROM workflows,
			 jsonb_array_elements(
				CASE
					WHEN jsonb_typeof(definition->'triggers') = 'array' THEN definition->'triggers'
					ELSE '[]'::jsonb
				END
			 ) as trigger,
			 LATERAL jsonb_array_elements_text(
				CASE
					WHEN jsonb_typeof(trigger->'params'->'event_type') = 'array'
						 AND jsonb_array_length(trigger->'params'->'event_type') > 0
						THEN trigger->'params'->'event_type'
					WHEN jsonb_typeof(trigger->'params'->'event_type') = 'string'
						 AND length(trigger->'params'->>'event_type') > 0
						THEN jsonb_build_array(trigger->'params'->>'event_type')
					ELSE '[null]'::jsonb
				END
			 ) as event_type_item,
			 LATERAL jsonb_array_elements_text(
				CASE
					WHEN jsonb_typeof(trigger->'params'->'accounts') = 'array'
						 AND jsonb_array_length(trigger->'params'->'accounts') > 0
						THEN trigger->'params'->'accounts'
					ELSE jsonb_build_array(account_id::text)
				END
			 ) as listen_account
		WHERE status = 'ACTIVE'
		  AND trigger->>'type' = 'event'

		UNION ALL

		SELECT
			id, tenant_id, account_id,
			'optimization.recommendation' as event_type,
			COALESCE((trigger->'params')::text, '') as filter,
			'optimization' as trigger_type,
			'event.created' as lifecycle_phase,
			listen_account
		FROM workflows,
			 jsonb_array_elements(
				CASE
					WHEN jsonb_typeof(definition->'triggers') = 'array' THEN definition->'triggers'
					ELSE '[]'::jsonb
				END
			 ) as trigger,
			 LATERAL jsonb_array_elements_text(
				CASE
					WHEN jsonb_typeof(trigger->'params'->'clusters') = 'array'
						 AND jsonb_array_length(trigger->'params'->'clusters') > 0
						THEN trigger->'params'->'clusters'
					ELSE jsonb_build_array(account_id::text)
				END
			 ) as listen_account
		WHERE status = 'ACTIVE'
		  AND trigger->>'type' = 'optimization'
		)
		SELECT DISTINCT
			id, tenant_id, account_id, event_type, filter, trigger_type, lifecycle_phase, listen_account
		FROM rules
		WHERE EXISTS (
			SELECT 1 FROM cloud_accounts ca
			WHERE ca.id::text = rules.listen_account AND ca.tenant::text = rules.tenant_id::text
		)
	`
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query event triggers: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("failed to close rows: %v", err)
		}
	}()

	var rules []model.WorkflowEventTriggerRule
	for rows.Next() {
		var rule model.WorkflowEventTriggerRule
		if err := rows.Scan(&rule.WorkflowID, &rule.TenantID, &rule.AccountID, &rule.EventType, &rule.Filter, &rule.TriggerType, &rule.LifecyclePhase, &rule.ListenAccountID); err != nil {
			return nil, fmt.Errorf("failed to scan event trigger rule: %w", err)
		}
		// For optimization triggers, build Jinja filter from structured params.
		// Skip rows that produce no filter (missing/empty params) — registering an
		// unfiltered optimization rule would match every recommendation event.
		if rule.TriggerType == model.WorkflowTriggerOptimization {
			rule.Filter = BuildOptimizationFilter(rule.Filter)
			if rule.Filter == "" {
				continue
			}
		}
		rules = append(rules, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating event trigger rows: %w", err)
	}
	return rules, nil
}

// BuildOptimizationFilter converts optimization trigger params JSON into a Jinja
// filter. Exported so the trigger simulator builds the exact expression the
// registry evaluates, rather than a second copy that could disagree.
func BuildOptimizationFilter(paramsJSON string) string {
	if paramsJSON == "" {
		return ""
	}

	var params map[string]any
	if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
		return ""
	}

	var conditions []string

	// Build "in" conditions for array params
	for _, field := range []struct {
		paramKey string
		eventKey string
	}{
		{"categories", "category"},
		{"rule_names", "rule_name"},
		// `clusters` carries cloud_account UUIDs from the frontend (the cluster picker
		// stores account_id as the option value), so match against event.cloud_account_id
		// — already populated by the poller from recommendation.cloud_account_id —
		// instead of resolving UUIDs back to names at filter build time.
		{"clusters", "cloud_account_id"},
	} {
		if val, ok := params[field.paramKey]; ok {
			if arr, arrOk := val.([]any); arrOk && len(arr) > 0 {
				var items []string
				hasString := false
				for _, item := range arr {
					if s, sOk := item.(string); sOk {
						hasString = true
						// gonja's lexer has no reliable backslash escape: it ends
						// a string at any quote not preceded by a backslash and
						// unescapes \" and \' before anything else. A value with
						// a backslash cannot be written as a literal, so leave it
						// out. It matches nothing, and the list is kept (even
						// empty) so the filter never widens.
						if strings.Contains(s, `\`) {
							continue
						}
						// Escape single quotes to prevent Jinja injection
						escaped := strings.ReplaceAll(s, "'", `\'`)
						items = append(items, fmt.Sprintf("'%s'", escaped))
					}
				}
				if hasString {
					conditions = append(conditions, fmt.Sprintf("event.%s in [%s]", field.eventKey, strings.Join(items, ", ")))
				}
			}
		}
	}

	// Append explicit filter if present, wrapped in parens to preserve precedence
	if filterVal, ok := params["filter"]; ok {
		if filterStr, strOk := filterVal.(string); strOk && filterStr != "" {
			// Strip template braces if present to combine
			trimmed := strings.TrimSpace(filterStr)
			trimmed = strings.TrimPrefix(trimmed, "{{")
			trimmed = strings.TrimSuffix(trimmed, "}}")
			trimmed = strings.TrimSpace(trimmed)
			if trimmed != "" {
				conditions = append(conditions, "("+trimmed+")")
			}
		}
	}

	if len(conditions) == 0 {
		return ""
	}

	return "{{ " + strings.Join(conditions, " and ") + " }}"
}

func (s *WorkflowDao) GetState(ctx context.Context, workflowID string) ([]model.WorkflowStateItem, error) {
	query := `SELECT key, value, updated_at, expires_at, last_updated_by_execution_id, last_updated_by_task_id FROM workflow_state WHERE workflow_id = $1`
	rows, err := s.db.QueryContext(ctx, query, workflowID)
	if err != nil {
		return nil, fmt.Errorf("failed to query workflow state: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("failed to close rows: %v", err)
		}
	}()

	var items []model.WorkflowStateItem
	for rows.Next() {
		var item model.WorkflowStateItem
		var valueBytes []byte
		var expiresAt sql.NullTime
		var lastExecID, lastTaskID sql.NullString

		if err := rows.Scan(&item.Key, &valueBytes, &item.UpdatedAt, &expiresAt, &lastExecID, &lastTaskID); err != nil {
			return nil, fmt.Errorf("failed to scan workflow state: %w", err)
		}

		if err := json.Unmarshal(valueBytes, &item.Value); err != nil {
			return nil, fmt.Errorf("failed to unmarshal workflow state value for key %s: %w", item.Key, err)
		}

		if expiresAt.Valid {
			item.ExpiresAt = &expiresAt.Time
		}
		if lastExecID.Valid {
			item.LastUpdatedByExecutionID = lastExecID.String
		}
		if lastTaskID.Valid {
			item.LastUpdatedByTaskID = lastTaskID.String
		}

		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate workflow state: %w", err)
	}
	return items, nil
}

func (s *WorkflowDao) SetState(ctx context.Context, workflowID string, updates []model.WorkflowStateUpdate) (err error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in SetState: %v", p)
			err = fmt.Errorf("failed to set workflow state due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	query := `
		INSERT INTO workflow_state (workflow_id, key, value, updated_at, last_updated_by_execution_id, last_updated_by_task_id, expires_at)
		VALUES ($1, $2, $3, NOW(), $4, $5, $6)
		ON CONFLICT (workflow_id, key)
		DO UPDATE SET 
			value = EXCLUDED.value, 
			updated_at = NOW(),
			last_updated_by_execution_id = EXCLUDED.last_updated_by_execution_id,
			last_updated_by_task_id = EXCLUDED.last_updated_by_task_id,
			expires_at = EXCLUDED.expires_at
	`

	for _, update := range updates {
		valueBytes, err := json.Marshal(update.Value)
		if err != nil {
			return fmt.Errorf("failed to marshal state value for key %s: %w", update.Key, err)
		}
		_, err = tx.ExecContext(ctx, query, workflowID, update.Key, valueBytes, update.ExecutionID, update.TaskID, update.ExpiresAt)
		if err != nil {
			return fmt.Errorf("failed to upsert workflow state for key %s: %w", update.Key, err)
		}
	}

	return nil
}

func (s *WorkflowDao) DeleteExpiredState(ctx context.Context, limit int) (int64, error) {
	query := `
		WITH deleted AS (
			DELETE FROM workflow_state
			WHERE expires_at < NOW()
			AND ctid IN (
				SELECT ctid FROM workflow_state
				WHERE expires_at < NOW()
				LIMIT $1
			)
			RETURNING *
		)
		SELECT count(*) FROM deleted
	`
	var count int64
	err := s.db.GetContext(ctx, &count, query, limit)
	if err != nil {
		return 0, fmt.Errorf("failed to delete expired state: %w", err)
	}
	return count, nil
}

// Update is the genuine user-edit persist path: it writes the definition AND
// stamps the audit columns (updated_by, updated_at). Named return is required so
// the deferred tx.Commit() error actually propagates to the caller.
func (s *WorkflowDao) Update(ctx context.Context, tenantID, accountID, id string, wf model.Workflow) (err error) {
	if tenantID == "" || accountID == "" {
		return fmt.Errorf("tenantID and accountID must not be empty")
	}

	wfBytes, err := json.Marshal(wf.Definition)
	if err != nil {
		return fmt.Errorf("failed to marshal workflow: %w", err)
	}

	tagBytes, err := json.Marshal(wf.Tags)
	if err != nil {
		return fmt.Errorf("failed to marshal tags: %w", err)
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in Update: %v", p)
			err = fmt.Errorf("failed to update workflow due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	// updated_at is set explicitly here (not by a DB trigger) so only genuine
	// user edits bump it; internal/system writes leave it untouched.
	query := `
		UPDATE workflows
		SET name = $1, description = $2, definition = $3, tags = $4, status = $5, ai_invocable = $6, ai_auto_approve = $7, last_execution_status = $8, updated_by = $9, updated_at = now()
		WHERE id = $10 AND tenant_id = $11 AND account_id = $12
	`
	_, err = tx.ExecContext(ctx, query, wf.Name, nullableString(wf.Description), wfBytes, tagBytes, wf.Status, wf.AIInvocable, wf.AIAutoApprove, wf.LastExecutionStatus, wf.UpdatedBy, id, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to update workflow: %w", err)
	}

	return nil
}

// UpdateInternal persists a workflow's definition WITHOUT touching the audit
// columns (updated_by / updated_at). Used for internal touch-ups that are not
// user edits (e.g. injecting a generated webhook secret during trigger
// registration) so the "last edited by / at" trail is preserved.
func (s *WorkflowDao) UpdateInternal(ctx context.Context, tenantID, accountID, id string, wf model.Workflow) (err error) {
	if tenantID == "" || accountID == "" {
		return fmt.Errorf("tenantID and accountID must not be empty")
	}

	wfBytes, err := json.Marshal(wf.Definition)
	if err != nil {
		return fmt.Errorf("failed to marshal workflow: %w", err)
	}

	tagBytes, err := json.Marshal(wf.Tags)
	if err != nil {
		return fmt.Errorf("failed to marshal tags: %w", err)
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in UpdateInternal: %v", p)
			err = fmt.Errorf("failed to update workflow due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	query := `
		UPDATE workflows
		SET name = $1, definition = $2, tags = $3, status = $4, last_execution_status = $5
		WHERE id = $6 AND tenant_id = $7 AND account_id = $8
	`
	_, err = tx.ExecContext(ctx, query, wf.Name, wfBytes, tagBytes, wf.Status, wf.LastExecutionStatus, id, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to update workflow: %w", err)
	}

	return nil
}

func (s *WorkflowDao) Delete(ctx context.Context, tenantID, accountID, id string) (err error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in Delete: %v", p)
			err = fmt.Errorf("failed to delete workflow due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	query := `
		DELETE FROM workflows
		WHERE id = $1 AND tenant_id = $2 AND account_id = $3
	`
	_, err = tx.ExecContext(ctx, query, id, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to delete workflow: %w", err)
	}

	return nil
}

func (s *WorkflowDao) UpdateWorkflowStatus(ctx context.Context, tenantID, accountID, id, updatedBy string, status model.WorkflowStatus) (err error) {
	// Multi-tenant fail-fast: blank scoping IDs would collapse the WHERE clause
	// on the UPDATE to "WHERE id=… AND tenant_id='' AND account_id=''", which
	// matches no production row but is a noisy footgun in tests / fixtures and
	// a real risk if a caller forgets to populate them. Same guard the other
	// tenant-scoped DAO writes (SetLiveVersion, UpdateVersionStatus) carry.
	if tenantID == "" || accountID == "" {
		return fmt.Errorf("tenantID and accountID must not be empty")
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in UpdateWorkflowStatus: %v", p)
			err = fmt.Errorf("failed to update workflow status due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	// Bump updated_at/updated_by alongside status — same rationale as the
	// UpdateVersionStatus mirror: V758 dropped the auto-bump trigger, and an
	// Active↔Paused flip is a user action that belongs on the same audit
	// footing as a Definition edit. Empty updatedBy → nil-UUID system user.
	actor := updatedBy
	if actor == "" {
		actor = "00000000-0000-0000-0000-000000000000"
	}
	query := `
		UPDATE workflows
		SET status = $1, updated_at = now(), updated_by = $2
		WHERE id = $3 AND tenant_id = $4 AND account_id = $5
	`
	_, err = tx.ExecContext(ctx, query, status, actor, id, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to update workflow status: %w", err)
	}

	return nil
}

func (s *WorkflowDao) SetLastExecutionStatus(ctx context.Context, tenantID, accountID, id string, status model.WorkflowExecutionStatus, executionTime time.Time, statusMessage string, version *int) (err error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in SetLastExecutionStatus: %v", p)
			err = fmt.Errorf("failed to update last execution status due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	nullStatusMessage := sql.NullString{
		String: statusMessage,
		Valid:  statusMessage != "",
	}

	var nullVersion sql.NullInt64
	if version != nil {
		nullVersion = sql.NullInt64{Int64: int64(*version), Valid: true}
	}

	query := `
		UPDATE workflows
		SET last_execution_status = $1, last_execution_time = $2, last_execution_status_message = $3, last_execution_version = $4
		WHERE id = $5 AND tenant_id = $6 AND account_id = $7
	`
	_, err = tx.ExecContext(ctx, query, status, executionTime, nullStatusMessage, nullVersion, id, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to update last execution status: %w", err)
	}

	return nil
}

func (s *WorkflowDao) FindByIntegrationName(ctx context.Context, tenantID, accountID, integrationName string) (*model.Workflow, error) {
	var id string
	var wfName string
	var wfBytes []byte
	var tagBytes []byte
	var status model.WorkflowStatus
	var lastExecutionStatus sql.NullString
	var lastExecutionTime sql.NullTime
	var createdBy, updatedBy string
	var createdAt, updatedAt time.Time
	var wfDescription sql.NullString
	var aiInvocable, aiAutoApprove bool
	var liveVersionID sql.NullString
	var liveVersionNumber sql.NullInt64
	var liveVersionName sql.NullString
	var liveVersionStatus sql.NullString
	var draftVersionID sql.NullString
	var draftVersionNumber sql.NullInt64
	var draftVersionName sql.NullString

	// Query to find a workflow that has a webhook trigger with the specific integration_name
	// Assuming definition is JSONB
	query := `
		SELECT w.id::text, w.name, w.description, w.ai_invocable, w.ai_auto_approve, w.definition, w.tags, w.status, w.last_execution_status, w.last_execution_time, w.created_by, w.updated_by, w.created_at, w.updated_at,
		       w.live_version_id::text, lv.version_number, lv.name, lv.status,
		       w.draft_version_id::text, dv.version_number, dv.name
		FROM workflows w
		LEFT JOIN workflow_versions lv ON lv.id = w.live_version_id
		LEFT JOIN workflow_versions dv ON dv.id = w.draft_version_id
		WHERE w.tenant_id = $1 AND w.account_id = $2
		AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(w.definition->'triggers') AS trigger
			WHERE trigger->>'type' = 'webhook'
			AND trigger->'params'->>'integration_name' = $3
		)
		LIMIT 1
	`
	err := s.db.QueryRowContext(ctx, query, tenantID, accountID, integrationName).Scan(
		&id, &wfName, &wfDescription, &aiInvocable, &aiAutoApprove, &wfBytes, &tagBytes, &status,
		&lastExecutionStatus, &lastExecutionTime,
		&createdBy, &updatedBy, &createdAt, &updatedAt,
		&liveVersionID, &liveVersionNumber, &liveVersionName, &liveVersionStatus,
		&draftVersionID, &draftVersionNumber, &draftVersionName,
	)
	if err != nil {
		return nil, err
	}

	var wf model.Workflow
	if err := json.Unmarshal(wfBytes, &wf.Definition); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow definition: %w", err)
	}
	if err := json.Unmarshal(tagBytes, &wf.Tags); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow tags: %w", err)
	}
	wf.ID = id
	wf.Name = wfName
	if wfDescription.Valid {
		wf.Description = &wfDescription.String
	}
	wf.AIInvocable = aiInvocable
	wf.AIAutoApprove = aiAutoApprove
	wf.Status = status
	if lastExecutionStatus.Valid {
		wf.LastExecutionStatus = model.WorkflowExecutionStatus(lastExecutionStatus.String)
	}
	if lastExecutionTime.Valid {
		wf.LastExecutionTime = &lastExecutionTime.Time
	}
	wf.AccountID = accountID
	wf.TenantID = tenantID
	wf.CreatedBy = createdBy
	wf.UpdatedBy = updatedBy
	wf.CreatedAt = createdAt
	wf.UpdatedAt = updatedAt
	applyVersionRefs(&wf,
		liveVersionID, liveVersionNumber, liveVersionName, liveVersionStatus,
		draftVersionID, draftVersionNumber, draftVersionName)

	return &wf, nil
}

// ListByIntegrationName returns every active workflow whose definition.triggers
// contains a webhook trigger with params.integration_name == integrationName,
// scoped to the tenant only (no account filter). One physical webhook URL can
// route to subscribers across multiple accounts within the same tenant, so the
// query intentionally drops the account_id predicate present on FindByIntegrationName.
//
// Status filter is enforced here so the caller doesn't fan out to paused / draft
// workflows. The JSONB EXISTS subquery mirrors FindByIntegrationName so existing
// integrations bound by either params.integration_name or the equivalent legacy
// path stay matchable without a schema migration.
func (s *WorkflowDao) ListByIntegrationName(ctx context.Context, tenantID, integrationName string) ([]model.Workflow, error) {
	// Match on either trigger.params.integration_name OR trigger.internal.name.
	//
	// normalizeWebhookTriggers (see service.go) stores the api-server integration
	// row's name in trigger.internal.name and the user-visible (un-prefixed)
	// name in trigger.params.integration_name. For "picker flow" workflows the
	// two are identical, but for legacy workflows internal.name carries the
	// `wf-<workflowID>-<name>` prefix while params.integration_name does not.
	//
	// The api-server forwarder always sends the integration row's name on the
	// URL path, so matching only on params.integration_name silently drops
	// every legacy subscriber (fan-out returns 200 with fired=0).
	//
	// The third branch reconstructs the legacy prefixed name from the row's own
	// id + the bare params name ("wf-<id>-<params.integration_name>"). This is
	// the exact shape normalizeWebhookTriggers stores in internal.name for a
	// legacy row, so it still matches a prefixed URL even when internal.name has
	// been clobbered back to the bare form — which happens whenever the workflow
	// is saved from the builder, because the canvas rebuild (extractTriggersFromNodes)
	// drops the internal-only block and the backend re-derives the bare name.
	// Without this, editing/publishing a legacy webhook automation permanently
	// breaks fan-out until the integration binding is repaired by hand.
	query := `
		SELECT id::text, account_id::text, name, definition, tags, status, last_execution_status, last_execution_time, created_by, updated_by, created_at, updated_at
		FROM workflows
		WHERE tenant_id = $1
		  AND status = $2
		  AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(definition->'triggers') AS trigger
			WHERE trigger->>'type' = 'webhook'
			  AND (trigger->'params'->>'integration_name' = $3
			       OR trigger->'internal'->>'name' = $3
			       OR ('wf-' || workflows.id::text || '-' || (trigger->'params'->>'integration_name')) = $3)
		  )
	`
	rows, err := s.db.QueryContext(ctx, query, tenantID, model.WorkflowStatusActive, integrationName)
	if err != nil {
		return nil, fmt.Errorf("failed to query workflows by integration_name: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			log.Printf("workflow_dao: failed to close rows: %v", cerr)
		}
	}()

	var workflows []model.Workflow
	for rows.Next() {
		var id, accountID, wfName string
		var wfBytes, tagBytes []byte
		var status model.WorkflowStatus
		var lastExecutionStatus sql.NullString
		var lastExecutionTime sql.NullTime
		var createdBy, updatedBy string
		var createdAt, updatedAt time.Time

		if err := rows.Scan(&id, &accountID, &wfName, &wfBytes, &tagBytes, &status, &lastExecutionStatus, &lastExecutionTime, &createdBy, &updatedBy, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan workflow row: %w", err)
		}

		var wf model.Workflow
		if err := json.Unmarshal(wfBytes, &wf.Definition); err != nil {
			return nil, fmt.Errorf("failed to unmarshal workflow definition (id=%s): %w", id, err)
		}
		if err := json.Unmarshal(tagBytes, &wf.Tags); err != nil {
			return nil, fmt.Errorf("failed to unmarshal workflow tags (id=%s): %w", id, err)
		}
		wf.ID = id
		wf.Name = wfName
		wf.Status = status
		if lastExecutionStatus.Valid {
			wf.LastExecutionStatus = model.WorkflowExecutionStatus(lastExecutionStatus.String)
		}
		if lastExecutionTime.Valid {
			wf.LastExecutionTime = &lastExecutionTime.Time
		}
		wf.AccountID = accountID
		wf.TenantID = tenantID
		wf.CreatedBy = createdBy
		wf.UpdatedBy = updatedBy
		wf.CreatedAt = createdAt
		wf.UpdatedAt = updatedAt

		workflows = append(workflows, wf)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("workflow row iteration error: %w", err)
	}
	return workflows, nil
}

// ListCallers returns every workflow in the same tenant + account whose
// definition contains a `core.call-workflow` task referencing `calleeName`.
// Uses jsonb_path_query with `**` so the search descends into nested task
// containers (group / foreach bodies) — not just top-level tasks. Templated
// names (`{{ Inputs.x }}`) are matched literally; we can't resolve a template
// statically and don't pretend to. Excludes `excludeID` so the calling
// workflow doesn't show itself if it happens to call by name.
func (s *WorkflowDao) ListCallers(ctx context.Context, tenantID, accountID, calleeName string) ([]model.WorkflowCaller, error) {
	// Fail-fast multi-tenant guards: blank scoping IDs would collapse the
	// WHERE clause to "true" semantics for one column and either hit a
	// full-table scan or leak rows across tenants. Reject before querying.
	if tenantID == "" {
		return nil, fmt.Errorf("tenantID cannot be empty")
	}
	if accountID == "" {
		return nil, fmt.Errorf("accountID cannot be empty")
	}
	if calleeName == "" {
		return nil, nil
	}
	// $.** descends recursively; the predicate filters to core.call-workflow
	// tasks whose params.workflow_name equals the bound `$name` jsonpath var.
	const pathExpr = `$.** ? (@.type == "core.call-workflow" && @.params.workflow_name == $name)`
	pathVars, err := json.Marshal(map[string]string{"name": calleeName})
	if err != nil {
		return nil, fmt.Errorf("failed to encode jsonpath vars: %w", err)
	}
	query := `
		SELECT id::text, name, status
		FROM workflows
		WHERE tenant_id = $1
		  AND account_id = $2
		  AND jsonb_path_exists(definition, $3::jsonpath, $4::jsonb)
	`
	rows, err := s.db.QueryContext(ctx, query, tenantID, accountID, pathExpr, string(pathVars))
	if err != nil {
		return nil, fmt.Errorf("failed to query call-workflow callers: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			log.Printf("workflow_dao: failed to close rows: %v", cerr)
		}
	}()

	var callers []model.WorkflowCaller
	for rows.Next() {
		var caller model.WorkflowCaller
		if err := rows.Scan(&caller.ID, &caller.Name, &caller.Status); err != nil {
			return nil, fmt.Errorf("failed to scan caller row: %w", err)
		}
		callers = append(callers, caller)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("caller row iteration error: %w", err)
	}
	return callers, nil
}

// CountWorkflows counts workflows with optional filters for status and trigger type.
// Like List, it counts across the set of accounts the caller may read; an empty
// set is rejected rather than silently counted as zero.
func (s *WorkflowDao) CountWorkflows(ctx context.Context, tenantID string, accountIDs []string, status model.WorkflowStatus, triggerType string) (int64, error) {
	if tenantID == "" || len(accountIDs) == 0 {
		return 0, fmt.Errorf("CountWorkflows: tenantID and at least one accountID are required")
	}

	// Build the query with dynamic filters
	query := `SELECT COUNT(*) FROM workflows WHERE tenant_id = $1 AND account_id = ANY($2) AND ` + notHiddenBoundTrigger("")
	args := []any{tenantID, pq.Array(accountIDs)}
	argID := 3

	if status != "" {
		query += fmt.Sprintf(" AND status = $%d", argID)
		args = append(args, status)
		argID++
	}

	if triggerType != "" {
		// Filter by trigger type using JSONB containment
		filter := map[string]any{
			"triggers": []map[string]any{
				{"type": triggerType},
			},
		}
		filterBytes, err := json.Marshal(filter)
		if err != nil {
			return 0, fmt.Errorf("failed to marshal trigger type filter: %w", err)
		}
		query += fmt.Sprintf(" AND definition @> $%d", argID)
		args = append(args, filterBytes)
	}

	var count int64
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count workflows: %w", err)
	}

	return count, nil
}

// PublishVersion snapshots the workflow's current draft (workflows.definition)
// as a new immutable workflow_versions row, then prunes back to
// MaxWorkflowVersionsPerWorkflow rows (skipping whichever row is currently
// live).
//
// The workflows row is FOR-UPDATE locked inside the tx so two concurrent
// publishes get sequential version_number values.
//
// Named returns (v, err) are required so the deferred tx.Commit() error is
// propagated — assigning to a non-named err inside the defer would not change
// the returned value, making a commit failure silent.
func (s *WorkflowDao) PublishVersion(ctx context.Context, workflowID, createdBy string, source model.WorkflowVersionSource, name, description *string, restoredFromVersion *int, status model.WorkflowStatus) (v *model.WorkflowVersion, err error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in PublishVersion: %v", p)
			err = fmt.Errorf("failed to publish workflow version due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	// Lock the workflow row and read current draft definition.
	var defBytes []byte
	if err = tx.QueryRowContext(ctx, `SELECT definition FROM workflows WHERE id = $1 FOR UPDATE`, workflowID).Scan(&defBytes); err != nil {
		return nil, fmt.Errorf("failed to lock workflow row: %w", err)
	}

	var next int
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_number), 0) + 1 FROM workflow_versions WHERE workflow_id = $1`, workflowID).Scan(&next); err != nil {
		return nil, fmt.Errorf("failed to compute next version_number: %w", err)
	}

	var restoredFrom sql.NullInt64
	if restoredFromVersion != nil {
		restoredFrom = sql.NullInt64{Int64: int64(*restoredFromVersion), Valid: true}
	}
	var createdByVal sql.NullString
	if createdBy != "" {
		createdByVal = sql.NullString{String: createdBy, Valid: true}
	}
	var nameVal, descVal sql.NullString
	if name != nil && *name != "" {
		nameVal = sql.NullString{String: *name, Valid: true}
	}
	if description != nil && *description != "" {
		descVal = sql.NullString{String: *description, Valid: true}
	}

	// Default new versions to PAUSED so a publish (or a restore that snapshots
	// the older definition into a new version) never silently auto-activates.
	// Service layer picks the status; this is just the safety net.
	if status == "" {
		status = model.WorkflowStatusPaused
	}

	var versionID string
	var createdAt time.Time
	err = tx.QueryRowContext(ctx, `
		INSERT INTO workflow_versions (workflow_id, version_number, definition, source, restored_from_version, status, created_by, name, description)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id::text, created_at
	`, workflowID, next, defBytes, string(source), restoredFrom, status, createdByVal, nameVal, descVal).Scan(&versionID, &createdAt)
	if err != nil {
		return nil, fmt.Errorf("failed to insert workflow version: %w", err)
	}

	// The draft is now identical to what we just snapshotted, so advance
	// draft_version_id to match. Keeps the editor's "Draft based on vN" chip
	// accurate without a second roundtrip from the caller.
	if _, err = tx.ExecContext(ctx, `UPDATE workflows SET draft_version_id = $1 WHERE id = $2`, versionID, workflowID); err != nil {
		return nil, fmt.Errorf("failed to advance draft_version_id: %w", err)
	}

	if err = pruneVersionsTx(ctx, tx, workflowID, model.MaxWorkflowVersionsPerWorkflow); err != nil {
		return nil, err
	}

	v = &model.WorkflowVersion{
		ID:                  versionID,
		WorkflowID:          workflowID,
		VersionNumber:       next,
		Source:              source,
		RestoredFromVersion: restoredFromVersion,
		Status:              status,
		CreatedBy:           createdBy,
		CreatedAt:           createdAt,
		Name:                strPtrIfNonEmpty(name),
		Description:         strPtrIfNonEmpty(description),
	}
	if err = json.Unmarshal(defBytes, &v.Definition); err != nil {
		return nil, fmt.Errorf("failed to unmarshal version definition: %w", err)
	}
	return v, nil
}

// SetLiveVersion flips workflows.live_version_id and mirrors the target
// version's status onto workflows.status in the same UPDATE. The draft
// (workflows.definition) and draft_version_id are NOT touched — that invariant
// protects unpublished edits during a rollback.
//
// The mirror step is what makes workflows.status a true derived view of the
// live version: every other write path (UpdateVersionStatus on the live
// version, publish-with-setLive) re-enters this method or replicates the same
// mirror so listing-level filters stay consistent without a separate sweep job.
//
// The version must already exist for this workflow. Returns sql.ErrNoRows if
// the version isn't found.
func (s *WorkflowDao) SetLiveVersion(ctx context.Context, tenantID, accountID, workflowID, versionID, updatedBy string) error {
	// Multi-tenant fail-fast: blank scoping IDs would collapse the WHERE clause
	// on the UPDATE below to "WHERE … AND tenant_id = '' AND account_id = ''"
	// — which legitimately matches no production row but is a noisy footgun in
	// tests / fixtures and a real risk if a caller forgets to populate them.
	if tenantID == "" || accountID == "" {
		return fmt.Errorf("tenantID and accountID must not be empty")
	}
	var versionStatus model.WorkflowStatus
	err := s.db.QueryRowContext(ctx, `
		SELECT status FROM workflow_versions WHERE id = $1 AND workflow_id = $2
	`, versionID, workflowID).Scan(&versionStatus)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sql.ErrNoRows
		}
		return fmt.Errorf("failed to load version status: %w", err)
	}
	// Promote-to-live is a user action; bump updated_at / updated_by so the
	// listing's "Updated" reflects the publish / restore. Empty updatedBy →
	// nil-UUID system user (background callers).
	actor := updatedBy
	if actor == "" {
		actor = "00000000-0000-0000-0000-000000000000"
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE workflows
		SET live_version_id = $1, status = $2, updated_at = now(), updated_by = $3
		WHERE id = $4 AND tenant_id = $5 AND account_id = $6
	`, versionID, versionStatus, actor, workflowID, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to set live version: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteWorkflowVersion hard-deletes a single workflow_versions row. The
// EXISTS guard is the single source of truth for both authorization and
// safety: the row is deleted ONLY when its parent workflow belongs to the
// caller's tenant+account AND the version is neither the live nor the
// draft-base pointer. Scoping the DELETE to the tenant-owned workflow closes
// a cross-tenant IDOR — a caller from another tenant passing a foreign
// (workflowID, versionID) finds no matching workflow row, so the guard fails
// and nothing is deleted. The live/draft check inside the same statement also
// keeps the protection correct under a concurrent make-live / checkout without
// a serializable transaction. Returns sql.ErrNoRows when the row doesn't
// exist, isn't owned by this tenant/account, or is currently protected.
func (s *WorkflowDao) DeleteWorkflowVersion(ctx context.Context, tenantID, accountID, workflowID, versionID string) error {
	if tenantID == "" || accountID == "" {
		return fmt.Errorf("tenantID and accountID must not be empty")
	}
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM workflow_versions
		WHERE id = $1 AND workflow_id = $2
		  AND EXISTS (
		    SELECT 1 FROM workflows w
		    WHERE w.id = $2 AND w.tenant_id = $3 AND w.account_id = $4
		      AND (w.live_version_id IS NULL OR w.live_version_id <> $1)
		      AND (w.draft_version_id IS NULL OR w.draft_version_id <> $1)
		  )
	`, versionID, workflowID, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to delete workflow version: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// SetDraftVersionID points workflows.draft_version_id at versionID without
// touching definition / status / live pointer. Used by the Restore service
// path after the draft definition has been overwritten with a target version's
// content so the editor's lineage chip ("Draft based on v2") tracks the user's
// branch instead of last-known live.
//
// Verifies the version belongs to the workflow to fail loudly on a foreign-key
// mismatch caller bug (ON DELETE SET NULL handles the deletion race).
func (s *WorkflowDao) SetDraftVersionID(ctx context.Context, tenantID, accountID, workflowID, versionID string) error {
	if tenantID == "" || accountID == "" {
		return fmt.Errorf("tenantID and accountID must not be empty")
	}
	var belongs bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM workflow_versions WHERE id = $1 AND workflow_id = $2)
	`, versionID, workflowID).Scan(&belongs); err != nil {
		return fmt.Errorf("failed to check version existence: %w", err)
	}
	if !belongs {
		return sql.ErrNoRows
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE workflows
		SET draft_version_id = $1
		WHERE id = $2 AND tenant_id = $3 AND account_id = $4
	`, versionID, workflowID, tenantID, accountID)
	if err != nil {
		return fmt.Errorf("failed to set draft_version_id: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// UpdateVersionStatus writes a new status onto a single workflow_versions row.
// When versionID happens to be the live version, workflows.status is mirrored
// in the same transaction so listing-level filters stay consistent.
//
// Returns wasLive so the caller (service layer) knows whether to re-register
// scheduled / webhook triggers — the runtime gate uses live_version.status, so
// flipping the live version's status is what makes triggers (un)register.
func (s *WorkflowDao) UpdateVersionStatus(ctx context.Context, tenantID, accountID, workflowID, versionID, updatedBy string, status model.WorkflowStatus) (wasLive bool, err error) {
	if tenantID == "" || accountID == "" {
		return false, fmt.Errorf("tenantID and accountID must not be empty")
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			log.Printf("panic in UpdateVersionStatus: %v", p)
			err = fmt.Errorf("failed to update version status due to an unexpected error")
		} else if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
	}()

	// workflow_versions has no tenant_id / account_id columns; scoping lives on
	// the parent workflows row. JOIN here so the multi-tenant guard runs at the
	// UPDATE itself — a mismatched tenant/account never locks the version row
	// and never leaves the tx implicitly relying on the live-check SELECT
	// below to fail and trigger rollback.
	res, err := tx.ExecContext(ctx, `
		UPDATE workflow_versions wv
		SET status = $1
		FROM workflows w
		WHERE wv.id = $2
		  AND wv.workflow_id = $3
		  AND wv.workflow_id = w.id
		  AND w.tenant_id = $4
		  AND w.account_id = $5
	`, status, versionID, workflowID, tenantID, accountID)
	if err != nil {
		return false, fmt.Errorf("failed to update workflow version status: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return false, sql.ErrNoRows
	}

	// COALESCE so a workflow with NULL live_version_id (defensive — CreateWorkflow
	// always sets one, but legacy / corrupted rows could exist) scans as FALSE
	// instead of failing with `converting NULL to bool is incompatible`.
	if err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(live_version_id = $1, FALSE) FROM workflows WHERE id = $2 AND tenant_id = $3 AND account_id = $4
	`, versionID, workflowID, tenantID, accountID).Scan(&wasLive); err != nil {
		return false, fmt.Errorf("failed to check live-version match: %w", err)
	}
	if wasLive {
		// Bump updated_at/updated_by so the listing's "Updated" reflects a
		// user-initiated pause/resume — V758 dropped the auto-bump trigger, and
		// an Active↔Paused flip is a genuine user action (not an execution-status
		// write), so it belongs on the same audit footing as a Definition edit.
		// Empty updatedBy → nil-UUID system user (background / migration paths).
		actor := updatedBy
		if actor == "" {
			actor = "00000000-0000-0000-0000-000000000000"
		}
		if _, err = tx.ExecContext(ctx, `
			UPDATE workflows SET status = $1, updated_at = now(), updated_by = $2 WHERE id = $3 AND tenant_id = $4 AND account_id = $5
		`, status, actor, workflowID, tenantID, accountID); err != nil {
			return false, fmt.Errorf("failed to mirror status onto workflow row: %w", err)
		}
	}
	return wasLive, nil
}

// UpdateVersionMetadata patches the mutable metadata fields (name, description)
// on a workflow_versions row. Both fields are independently optional — a nil
// pointer leaves the column untouched; a non-nil pointer overwrites (use "" to
// clear). version_number, definition, source, created_by are immutable here.
func (s *WorkflowDao) UpdateVersionMetadata(ctx context.Context, workflowID string, versionNumber int, name, description *string) (*model.WorkflowVersion, error) {
	sets := []string{}
	args := []any{}
	argID := 1
	if name != nil {
		var v sql.NullString
		if *name != "" {
			v = sql.NullString{String: *name, Valid: true}
		}
		sets = append(sets, fmt.Sprintf("name = $%d", argID))
		args = append(args, v)
		argID++
	}
	if description != nil {
		var v sql.NullString
		if *description != "" {
			v = sql.NullString{String: *description, Valid: true}
		}
		sets = append(sets, fmt.Sprintf("description = $%d", argID))
		args = append(args, v)
		argID++
	}
	if len(sets) == 0 {
		return s.GetWorkflowVersion(ctx, workflowID, versionNumber)
	}
	args = append(args, workflowID, versionNumber)
	query := fmt.Sprintf(
		"UPDATE workflow_versions SET %s WHERE workflow_id = $%d AND version_number = $%d",
		strings.Join(sets, ", "), argID, argID+1,
	)
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to update version metadata: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return nil, sql.ErrNoRows
	}
	return s.GetWorkflowVersion(ctx, workflowID, versionNumber)
}

// pruneVersionsTx keeps only the most recent `keep` versions per workflow,
// always preserving the rows pointed at by workflows.live_version_id and
// workflows.draft_version_id. The boolean sort key wins for both pinned rows
// regardless of version_number, so a long-running draft branched off a much
// older live version still survives when N newer non-live, non-draft versions
// exist. ON DELETE SET NULL on the FKs is a backstop, but pinning here keeps
// the lineage chip and rollback story coherent.
func pruneVersionsTx(ctx context.Context, tx *sqlx.Tx, workflowID string, keep int) error {
	if keep <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		DELETE FROM workflow_versions
		WHERE workflow_id = $1
		  AND id NOT IN (
		    SELECT id FROM workflow_versions
		    WHERE workflow_id = $1
		    ORDER BY (id = (SELECT live_version_id FROM workflows WHERE id = $1)) DESC,
		             (id = (SELECT draft_version_id FROM workflows WHERE id = $1)) DESC,
		             version_number DESC
		    LIMIT $2
		  )
	`, workflowID, keep)
	if err != nil {
		return fmt.Errorf("failed to prune workflow versions: %w", err)
	}
	return nil
}

// ListWorkflowVersions returns up to `limit` most-recent versions of a workflow.
// Pass limit <= 0 for the full retained history.
func (s *WorkflowDao) ListWorkflowVersions(ctx context.Context, workflowID string, limit int) ([]model.WorkflowVersion, error) {
	query := `
		SELECT v.id::text, v.workflow_id::text, v.version_number, v.definition,
		       v.source, v.restored_from_version, v.name, v.description,
		       (v.id = w.live_version_id) AS is_live,
		       v.status,
		       COALESCE(v.created_by::text, '') AS created_by,
		       u.id::text AS created_by_user_id, u.display_name AS created_by_display_name,
		       v.created_at
		FROM workflow_versions v
		JOIN workflows w ON v.workflow_id = w.id
		LEFT JOIN users u ON v.created_by = u.id
		WHERE v.workflow_id = $1
		ORDER BY v.version_number DESC
	`
	args := []any{workflowID}
	if limit > 0 {
		query += " LIMIT $2"
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query workflow versions: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("failed to close rows: %v", err)
		}
	}()

	var versions []model.WorkflowVersion
	for rows.Next() {
		v, err := scanWorkflowVersion(rows)
		if err != nil {
			return nil, err
		}
		versions = append(versions, *v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating workflow versions: %w", err)
	}
	return versions, nil
}

// GetWorkflowVersion fetches a single workflow_versions row by workflow_id + version_number.
func (s *WorkflowDao) GetWorkflowVersion(ctx context.Context, workflowID string, versionNumber int) (*model.WorkflowVersion, error) {
	query := `
		SELECT v.id::text, v.workflow_id::text, v.version_number, v.definition,
		       v.source, v.restored_from_version, v.name, v.description,
		       (v.id = w.live_version_id) AS is_live,
		       v.status,
		       COALESCE(v.created_by::text, '') AS created_by,
		       u.id::text AS created_by_user_id, u.display_name AS created_by_display_name,
		       v.created_at
		FROM workflow_versions v
		JOIN workflows w ON v.workflow_id = w.id
		LEFT JOIN users u ON v.created_by = u.id
		WHERE v.workflow_id = $1 AND v.version_number = $2
	`
	row := s.db.QueryRowxContext(ctx, query, workflowID, versionNumber)
	return scanWorkflowVersion(row)
}

// GetWorkflowVersionByID fetches a single workflow_versions row by its UUID.
// Used by GetDetailedWorkflowExecution to load the snapshot a run executed
// against, given the version_id stamped in the Temporal Memo.
func (s *WorkflowDao) GetWorkflowVersionByID(ctx context.Context, versionID string) (*model.WorkflowVersion, error) {
	query := `
		SELECT v.id::text, v.workflow_id::text, v.version_number, v.definition,
		       v.source, v.restored_from_version, v.name, v.description,
		       (v.id = w.live_version_id) AS is_live,
		       v.status,
		       COALESCE(v.created_by::text, '') AS created_by,
		       u.id::text AS created_by_user_id, u.display_name AS created_by_display_name,
		       v.created_at
		FROM workflow_versions v
		JOIN workflows w ON v.workflow_id = w.id
		LEFT JOIN users u ON v.created_by = u.id
		WHERE v.id = $1
	`
	row := s.db.QueryRowxContext(ctx, query, versionID)
	return scanWorkflowVersion(row)
}

// GetLiveWorkflowVersion returns the workflow_versions row currently pointed at
// by workflows.live_version_id. Returns sql.ErrNoRows when no live version is
// set (which should be transient — CreateWorkflow always auto-publishes v1 and
// marks it live).
func (s *WorkflowDao) GetLiveWorkflowVersion(ctx context.Context, workflowID string) (*model.WorkflowVersion, error) {
	query := `
		SELECT v.id::text, v.workflow_id::text, v.version_number, v.definition,
		       v.source, v.restored_from_version, v.name, v.description,
		       TRUE AS is_live,
		       v.status,
		       COALESCE(v.created_by::text, '') AS created_by,
		       u.id::text AS created_by_user_id, u.display_name AS created_by_display_name,
		       v.created_at
		FROM workflows w
		JOIN workflow_versions v ON v.id = w.live_version_id
		LEFT JOIN users u ON v.created_by = u.id
		WHERE w.id = $1
	`
	row := s.db.QueryRowxContext(ctx, query, workflowID)
	return scanWorkflowVersion(row)
}

func scanWorkflowVersion(r rowScanner) (*model.WorkflowVersion, error) {
	var (
		id, workflowID                        string
		versionNumber                         int
		defBytes                              []byte
		source                                string
		restoredFrom                          sql.NullInt64
		name, description                     sql.NullString
		isLive                                bool
		status                                model.WorkflowStatus
		createdBy                             string
		createdByUserID, createdByDisplayName sql.NullString
		createdAt                             time.Time
	)
	if err := r.Scan(&id, &workflowID, &versionNumber, &defBytes, &source, &restoredFrom, &name, &description, &isLive, &status, &createdBy, &createdByUserID, &createdByDisplayName, &createdAt); err != nil {
		return nil, err
	}
	v := model.WorkflowVersion{
		ID:            id,
		WorkflowID:    workflowID,
		VersionNumber: versionNumber,
		Source:        model.WorkflowVersionSource(source),
		IsLive:        isLive,
		Status:        status,
		CreatedBy:     createdBy,
		CreatedAt:     createdAt,
	}
	if err := json.Unmarshal(defBytes, &v.Definition); err != nil {
		return nil, fmt.Errorf("failed to unmarshal workflow version definition: %w", err)
	}
	if restoredFrom.Valid {
		n := int(restoredFrom.Int64)
		v.RestoredFromVersion = &n
	}
	if name.Valid {
		s := name.String
		v.Name = &s
	}
	if description.Valid {
		s := description.String
		v.Description = &s
	}
	if createdByUserID.Valid {
		v.CreatedByUser = &model.WorkflowUser{
			ID:          createdByUserID.String,
			DisplayName: createdByDisplayName.String,
		}
	}
	return &v, nil
}

func strPtrIfNonEmpty(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	v := *s
	return &v
}

// RecommendationEvent represents a recommendation record for optimization trigger matching.
type RecommendationEvent struct {
	ID               string    `db:"id"`
	TenantID         string    `db:"tenant_id"`
	CloudAccountID   string    `db:"cloud_account_id"`
	ResourceID       string    `db:"resource_id"`
	Category         string    `db:"category"`
	RuleName         string    `db:"rule_name"`
	Severity         string    `db:"severity"`
	EstimatedSavings float64   `db:"estimated_savings"`
	Status           string    `db:"status"`
	Cluster          string    `db:"cluster"`
	CreatedAt        time.Time `db:"created_at"`
}

// FindNewRecommendations returns recommendations created since the given time.
// Uses created_at (immutable) to avoid re-triggering on edits.
// Returns up to pageSize rows ordered by (created_at, id) for stable cursor-based pagination.
func (s *WorkflowDao) FindNewRecommendations(ctx context.Context, since time.Time) ([]RecommendationEvent, error) {
	const pageSize = 500
	var allResults []RecommendationEvent
	cursorTime := since
	cursorID := ""

	for {
		var page []RecommendationEvent
		var err error

		if cursorID == "" {
			query := `
				SELECT
					r.id::text, r.tenant_id::text, r.cloud_account_id::text, COALESCE(r.resource_id::text, '') as resource_id,
					COALESCE(r.category, '') as category, COALESCE(r.rule_name, '') as rule_name, COALESCE(r.severity, '') as severity,
					COALESCE(r.estimated_savings, 0) as estimated_savings,
					COALESCE(r.status, '') as status,
					COALESCE(r.recommendation->>'cluster_name', '') as cluster,
					r.created_at
				FROM recommendation r
				WHERE r.created_at >= $1
				  AND r.status = 'Open'
				ORDER BY r.created_at ASC, r.id ASC
				LIMIT $2
			`
			err = s.db.SelectContext(ctx, &page, query, cursorTime, pageSize)
		} else {
			query := `
				SELECT
					r.id::text, r.tenant_id::text, r.cloud_account_id::text, COALESCE(r.resource_id::text, '') as resource_id,
					COALESCE(r.category, '') as category, COALESCE(r.rule_name, '') as rule_name, COALESCE(r.severity, '') as severity,
					COALESCE(r.estimated_savings, 0) as estimated_savings,
					COALESCE(r.status, '') as status,
					COALESCE(r.recommendation->>'cluster_name', '') as cluster,
					r.created_at
				FROM recommendation r
				WHERE r.created_at >= $1
				  AND r.status = 'Open'
				  AND (r.created_at, r.id) > ($1, $3::uuid)
				ORDER BY r.created_at ASC, r.id ASC
				LIMIT $2
			`
			err = s.db.SelectContext(ctx, &page, query, cursorTime, pageSize, cursorID)
		}

		if err != nil {
			return nil, fmt.Errorf("failed to query new recommendations: %w", err)
		}

		allResults = append(allResults, page...)

		if len(page) < pageSize {
			break
		}

		// Advance cursor to last row for next page
		last := page[len(page)-1]
		cursorTime = last.CreatedAt
		cursorID = last.ID
	}

	return allResults, nil
}

// FindRecommendationStatuses returns the current status of each given
// recommendation, keyed by id. Ids that no longer exist are absent.
func (s *WorkflowDao) FindRecommendationStatuses(ctx context.Context, ids []string) (map[string]string, error) {
	statuses := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return statuses, nil
	}
	var rows []struct {
		ID     string `db:"id"`
		Status string `db:"status"`
	}
	err := s.db.SelectContext(ctx, &rows,
		`SELECT r.id::text AS id, COALESCE(r.status, '') AS status FROM recommendation r WHERE r.id = ANY($1::uuid[])`,
		pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("failed to query recommendation statuses: %w", err)
	}
	for _, r := range rows {
		statuses[r.ID] = r.Status
	}
	return statuses, nil
}
