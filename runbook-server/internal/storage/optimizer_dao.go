package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

type OptimizerDao struct {
	db *sqlx.DB
}

func NewOptimizerDao() (*OptimizerDao, error) {
	db, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, err
	}
	return &OptimizerDao{db: db.Db}, nil
}

func (d *OptimizerDao) Db() *sqlx.DB {
	return d.db
}

// AutoOptimize operations

func (d *OptimizerDao) SaveAutoOptimize(ctx context.Context, ao model.AutoOptimize) error {
	ruleBytes, err := json.Marshal(ao.Rule)
	if err != nil {
		return fmt.Errorf("failed to marshal rule: %w", err)
	}
	notificationBytes, err := json.Marshal(ao.Notification)
	if err != nil {
		return fmt.Errorf("failed to marshal notification: %w", err)
	}
	attributesBytes, err := json.Marshal(ao.Attributes)
	if err != nil {
		return fmt.Errorf("failed to marshal attributes: %w", err)
	}

	query := `
		INSERT INTO auto_pilot (
			id, name, account_id, source, rule, creation_date, update_date, created_by, update_by,
			schedule_time, last_schedule_time, last_executed_time, status, execution_status,
			tenant_id, category, start_at, end_at, notification, next_schedule_time, attributes
		) VALUES (
			:id, :name, :account_id, :source, :rule, :creation_date, :update_date, :created_by, :update_by,
			:schedule_time, :last_schedule_time, :last_executed_time, :status, :execution_status,
			:tenant_id, :category, :start_at, :end_at, :notification, :next_schedule_time, :attributes
		) ON CONFLICT (id) DO UPDATE SET
			status = EXCLUDED.status,
			execution_status = EXCLUDED.execution_status,
			last_schedule_time = EXCLUDED.last_schedule_time,
			last_executed_time = EXCLUDED.last_executed_time,
			next_schedule_time = EXCLUDED.next_schedule_time,
			attributes = EXCLUDED.attributes,
			end_at = EXCLUDED.end_at,
			rule = EXCLUDED.rule,
			schedule_time = EXCLUDED.schedule_time,
			notification = EXCLUDED.notification,
			name = EXCLUDED.name,
			update_date = EXCLUDED.update_date,
			update_by = EXCLUDED.update_by
	`

	params := map[string]interface{}{
		"id":                 ao.ID,
		"name":               ao.Name,
		"account_id":         ao.AccountID,
		"source":             ao.Source,
		"rule":               string(ruleBytes), // CAST TO STRING
		"creation_date":      ao.CreationDate,
		"update_date":        ao.UpdateDate,
		"created_by":         ao.CreatedBy,
		"update_by":          ao.UpdatedBy,
		"schedule_time":      ao.ScheduleTime,
		"last_schedule_time": ao.LastScheduleTime,
		"last_executed_time": ao.LastExecutedTime,
		"status":             ao.Status,
		"execution_status":   ao.ExecutionStatus,
		"tenant_id":          ao.TenantID,
		"category":           ao.Category,
		"start_at":           ao.StartAt,
		"end_at":             ao.EndAt,
		"notification":       string(notificationBytes), // CAST TO STRING
		"next_schedule_time": ao.NextScheduleTime,
		"attributes":         string(attributesBytes), // CAST TO STRING
	}

	_, err = d.db.NamedExecContext(ctx, query, params)
	if err != nil {
		return fmt.Errorf("failed to save auto_optimize: %w", err)
	}
	return nil
}

func (d *OptimizerDao) GetAutoOptimize(ctx context.Context, id uuid.UUID) (*model.AutoOptimize, error) {
	query := `SELECT id, name, account_id, source, rule, creation_date, update_date,
			created_by, update_by, schedule_time, last_schedule_time, last_executed_time,
			status, execution_status, tenant_id, category, start_at, end_at, notification,
			next_schedule_time, attributes
		FROM auto_pilot WHERE id = $1`
	var ao model.AutoOptimize

	// Create a helper struct to scan into
	var dbModel struct {
		ID               uuid.UUID  `db:"id"`
		Name             *string    `db:"name"`
		AccountID        uuid.UUID  `db:"account_id"`
		Source           *string    `db:"source"`
		Rule             []byte     `db:"rule"`
		CreationDate     time.Time  `db:"creation_date"`
		UpdateDate       time.Time  `db:"update_date"`
		CreatedBy        uuid.UUID  `db:"created_by"`
		UpdatedBy        *uuid.UUID `db:"update_by"`
		ScheduleTime     string     `db:"schedule_time"`
		LastScheduleTime *time.Time `db:"last_schedule_time"`
		LastExecutedTime *time.Time `db:"last_executed_time"`
		Status           string     `db:"status"`
		ExecutionStatus  string     `db:"execution_status"`
		TenantID         uuid.UUID  `db:"tenant_id"`
		Category         string     `db:"category"`
		StartAt          time.Time  `db:"start_at"`
		EndAt            *time.Time `db:"end_at"`
		Notification     []byte     `db:"notification"`
		NextScheduleTime *time.Time `db:"next_schedule_time"`
		Attributes       []byte     `db:"attributes"`
	}

	err := d.db.GetContext(ctx, &dbModel, query, id)
	if err != nil {
		return nil, err
	}

	ao.ID = dbModel.ID
	ao.Name = dbModel.Name
	ao.AccountID = dbModel.AccountID
	ao.Source = dbModel.Source
	ao.CreationDate = dbModel.CreationDate
	ao.UpdateDate = dbModel.UpdateDate
	ao.CreatedBy = dbModel.CreatedBy
	ao.UpdatedBy = dbModel.UpdatedBy
	ao.ScheduleTime = dbModel.ScheduleTime
	ao.LastScheduleTime = dbModel.LastScheduleTime
	ao.LastExecutedTime = dbModel.LastExecutedTime
	ao.Status = model.AutoOptimizeStatus(dbModel.Status)
	ao.ExecutionStatus = dbModel.ExecutionStatus
	ao.TenantID = dbModel.TenantID
	ao.Category = dbModel.Category
	ao.StartAt = dbModel.StartAt
	ao.EndAt = dbModel.EndAt
	ao.NextScheduleTime = dbModel.NextScheduleTime

	if len(dbModel.Rule) > 0 {
		if err := json.Unmarshal(dbModel.Rule, &ao.Rule); err != nil {
			return nil, fmt.Errorf("failed to unmarshal rule: %w", err)
		}
	}
	if len(dbModel.Notification) > 0 {
		if err := json.Unmarshal(dbModel.Notification, &ao.Notification); err != nil {
			return nil, fmt.Errorf("failed to unmarshal notification: %w", err)
		}
	}
	if len(dbModel.Attributes) > 0 {
		if err := json.Unmarshal(dbModel.Attributes, &ao.Attributes); err != nil {
			return nil, fmt.Errorf("failed to unmarshal attributes: %w", err)
		}
	}

	filters, err := d.GetFiltersForAutoOptimize(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch filters for auto optimize %s: %w", id, err)
	}
	ao.ResourceFilters = filters

	return &ao, nil
}

func (d *OptimizerDao) GetActiveAutoOptimizes(ctx context.Context) ([]model.AutoOptimize, error) {
	query := `SELECT id, name, account_id, source, rule, creation_date, update_date,
			created_by, update_by, schedule_time, last_schedule_time, last_executed_time,
			status, execution_status, tenant_id, category, start_at, end_at, notification,
			next_schedule_time, attributes
		FROM auto_pilot WHERE status IN ('Active', 'Dryrun') AND execution_status = 'Idle'`

	var dbModels []struct {
		ID               uuid.UUID  `db:"id"`
		Name             *string    `db:"name"`
		AccountID        uuid.UUID  `db:"account_id"`
		Source           *string    `db:"source"`
		Rule             []byte     `db:"rule"`
		CreationDate     time.Time  `db:"creation_date"`
		UpdateDate       time.Time  `db:"update_date"`
		CreatedBy        uuid.UUID  `db:"created_by"`
		UpdatedBy        *uuid.UUID `db:"update_by"`
		ScheduleTime     string     `db:"schedule_time"`
		LastScheduleTime *time.Time `db:"last_schedule_time"`
		LastExecutedTime *time.Time `db:"last_executed_time"`
		Status           string     `db:"status"`
		ExecutionStatus  string     `db:"execution_status"`
		TenantID         uuid.UUID  `db:"tenant_id"`
		Category         string     `db:"category"`
		StartAt          time.Time  `db:"start_at"`
		EndAt            *time.Time `db:"end_at"`
		Notification     []byte     `db:"notification"`
		NextScheduleTime *time.Time `db:"next_schedule_time"`
		Attributes       []byte     `db:"attributes"`
	}

	if err := d.db.SelectContext(ctx, &dbModels, query); err != nil {
		return nil, err
	}

	var aos []model.AutoOptimize
	var ids []uuid.UUID
	for _, dbModel := range dbModels {
		ao := model.AutoOptimize{
			ID:               dbModel.ID,
			Name:             dbModel.Name,
			AccountID:        dbModel.AccountID,
			Source:           dbModel.Source,
			CreationDate:     dbModel.CreationDate,
			UpdateDate:       dbModel.UpdateDate,
			CreatedBy:        dbModel.CreatedBy,
			UpdatedBy:        dbModel.UpdatedBy,
			ScheduleTime:     dbModel.ScheduleTime,
			LastScheduleTime: dbModel.LastScheduleTime,
			LastExecutedTime: dbModel.LastExecutedTime,
			Status:           model.AutoOptimizeStatus(dbModel.Status),
			ExecutionStatus:  dbModel.ExecutionStatus,
			TenantID:         dbModel.TenantID,
			Category:         dbModel.Category,
			StartAt:          dbModel.StartAt,
			EndAt:            dbModel.EndAt,
			NextScheduleTime: dbModel.NextScheduleTime,
		}

		if len(dbModel.Rule) > 0 {
			if err := json.Unmarshal(dbModel.Rule, &ao.Rule); err != nil {
				slog.Error("Failed to unmarshal rule for auto pilot", "id", ao.ID, "error", err)
			}
		}
		if len(dbModel.Notification) > 0 {
			if err := json.Unmarshal(dbModel.Notification, &ao.Notification); err != nil {
				slog.Error("Failed to unmarshal notification for auto pilot", "id", ao.ID, "error", err)
			}
		}
		if len(dbModel.Attributes) > 0 {
			if err := json.Unmarshal(dbModel.Attributes, &ao.Attributes); err != nil {
				slog.Error("Failed to unmarshal attributes for auto pilot", "id", ao.ID, "error", err)
			}
		}

		aos = append(aos, ao)
		ids = append(ids, ao.ID)
	}

	filtersMap, err := d.GetFiltersForAutoOptimizes(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch filters for active auto optimizes: %w", err)
	}

	for i := range aos {
		if filters, ok := filtersMap[aos[i].ID]; ok {
			aos[i].ResourceFilters = filters
		}
	}

	return aos, nil
}

// Resource Map operations

func (d *OptimizerDao) DeleteScheduledTasks(ctx context.Context, autoOptimizeID uuid.UUID) error {
	query := `DELETE FROM auto_pilot_task WHERE auto_pilot_id = $1 AND status = 'Scheduled'`
	_, err := d.db.ExecContext(ctx, query, autoOptimizeID)
	return err
}

func (d *OptimizerDao) DeleteResourceFilters(ctx context.Context, autoOptimizeID uuid.UUID) error {
	_, err := d.db.ExecContext(ctx, "DELETE FROM auto_optimize_resource_map WHERE auto_optimize_id = $1", autoOptimizeID)
	return err
}

func (d *OptimizerDao) SaveResourceFilters(ctx context.Context, filters []model.AutoOptimizeResourceMap) error {
	if len(filters) == 0 {
		return nil
	}
	query := `
		INSERT INTO auto_optimize_resource_map (
			id, resource_identifier, auto_optimize_id, tenant_id, account_id, auto_optimize_type
		) VALUES (
			:id, :resource_identifier, :auto_optimize_id, :tenant_id, :account_id, :auto_optimize_type
		)
	`
	// We need to marshal resource_identifier to JSONB
	var dbFilters []map[string]interface{}
	for _, f := range filters {
		riBytes, err := json.Marshal(f.ResourceIdentifier)
		if err != nil {
			return err
		}
		dbFilters = append(dbFilters, map[string]interface{}{
			"id":                  f.ID,
			"resource_identifier": string(riBytes), // CAST TO STRING
			"auto_optimize_id":    f.AutoOptimizeID,
			"tenant_id":           f.TenantID,
			"account_id":          f.AccountID,
			"auto_optimize_type":  f.AutoOptimizeType,
		})
	}

	_, err := d.db.NamedExecContext(ctx, query, dbFilters)
	return err
}

func (d *OptimizerDao) GetFiltersForAutoOptimize(ctx context.Context, autoOptimizeID uuid.UUID) ([]model.AutoOptimizeResourceFilter, error) {
	query := `SELECT resource_identifier FROM auto_optimize_resource_map WHERE auto_optimize_id = $1`
	var filters []model.AutoOptimizeResourceFilter
	rows, err := d.db.QueryContext(ctx, query, autoOptimizeID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var riBytes []byte
		if err := rows.Scan(&riBytes); err != nil {
			return nil, err
		}
		var ri model.AutoOptimizeResourceFilter
		if err := json.Unmarshal(riBytes, &ri); err != nil {
			continue
		}
		filters = append(filters, ri)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return filters, nil
}

func (d *OptimizerDao) GetFiltersForAutoOptimizes(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]model.AutoOptimizeResourceFilter, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query := `SELECT auto_optimize_id, resource_identifier FROM auto_optimize_resource_map WHERE auto_optimize_id = ANY($1)`
	rows, err := d.db.QueryContext(ctx, query, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	res := make(map[uuid.UUID][]model.AutoOptimizeResourceFilter)
	for rows.Next() {
		var id uuid.UUID
		var riBytes []byte
		if err := rows.Scan(&id, &riBytes); err != nil {
			return nil, err
		}
		var ri model.AutoOptimizeResourceFilter
		if err := json.Unmarshal(riBytes, &ri); err != nil {
			continue
		}
		res[id] = append(res[id], ri)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return res, nil
}

func (d *OptimizerDao) GetResourceFilters(ctx context.Context, accountID, tenantID uuid.UUID, categories []string) ([]string, []string, error) {
	// Equivalent to get_auto_pilots_resource_filters in controller
	// returns like_filter, in_filter
	query := `SELECT resource_identifier FROM auto_optimize_resource_map WHERE account_id = $1 AND tenant_id = $2`
	args := []interface{}{accountID, tenantID}

	if len(categories) > 0 {
		query += " AND auto_optimize_type = ANY($3)"
		args = append(args, pq.Array(categories))
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	var likeFilters []string
	var inFilters []string

	for rows.Next() {
		var riBytes []byte
		if err := rows.Scan(&riBytes); err != nil {
			return nil, nil, err
		}
		var ri model.AutoOptimizeResourceFilter
		if err := json.Unmarshal(riBytes, &ri); err != nil {
			continue
		}

		if ri.OnlyNamespace() {
			if ri.Namespace != nil {
				// Escape % and _ for LIKE pattern
				escaped := sqlEscapeLike(*ri.Namespace)
				likeFilters = append(likeFilters, fmt.Sprintf("%s/%%", escaped))
			}
		} else {
			inFilters = append(inFilters, ri.String())
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return likeFilters, inFilters, nil
}

func sqlEscapeLike(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "_", "\\_")
	s = strings.ReplaceAll(s, "%", "\\%")
	return s
}

func (d *OptimizerDao) GetAutoOptimizeIdsByFilter(ctx context.Context, accountID, tenantID uuid.UUID, status *string, resourceFilters []model.AutoOptimizeResourceFilter) ([]uuid.UUID, error) {
	// Equivalent to get_auto_optimizer_get
	query := `
		SELECT m.auto_optimize_id, m.resource_identifier
		FROM auto_optimize_resource_map m
		JOIN auto_pilot a ON m.auto_optimize_id = a.id
		WHERE m.account_id = $1 AND m.tenant_id = $2
	`
	args := []interface{}{accountID, tenantID}
	argIdx := 3

	if status != nil {
		query += fmt.Sprintf(" AND a.status = $%d", argIdx)
		args = append(args, *status)
	}

	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ids []uuid.UUID

	for rows.Next() {
		var id uuid.UUID
		var riBytes []byte
		if err := rows.Scan(&id, &riBytes); err != nil {
			return nil, err
		}

		if len(resourceFilters) > 0 {
			var ri model.AutoOptimizeResourceFilter
			if err := json.Unmarshal(riBytes, &ri); err != nil {
				continue
			}

			match := false
			for _, trf := range resourceFilters {
				// Check if the DB rule (ri) covers the input query (trf)
				// Logic: Rule is a "Pattern". Query is a "Target".
				// 1. Namespace must always match (no global wildcard allowed usually, or handled same way)
				// 2. Name/Type in Rule can be nil/empty (Wildcard) to match any Query value.

				if matches(ri.Namespace, trf.Namespace) &&
					matches(ri.Type, trf.Type) &&
					matches(ri.Name, trf.Name) {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// matches returns true if the scopes intersect (one is a subset of the other, or they are equal).
// If ruleVal is empty, it's a wildcard matching any queryVal.
// If queryVal is empty, it's a filter that accepts any ruleVal.
func matches(ruleVal, queryVal *string) bool {
	r := ""
	if ruleVal != nil {
		r = *ruleVal
	}
	q := ""
	if queryVal != nil {
		q = *queryVal
	}

	// If query has no constraint, it matches anything (User filtering down to a Namespace)
	if q == "" {
		return true
	}

	// If rule has no constraint, it matches any query (Wildcard rule covering a resource)
	if r == "" {
		return true
	}

	// Both have specific constraints, must match exactly
	return r == q
}

// Recommendations

func (d *OptimizerDao) GetRecommendations(ctx context.Context, accountID, tenantID uuid.UUID, ruleName *string, status []string, inFilter, likeFilter []string) ([]uuid.UUID, error) {
	// Equivalent to get_auto_optimizer_recommendation query

	// mainArgs starts with $1=accountID, $2=tenantID
	allArgs := []interface{}{accountID, tenantID}
	currIdx := 3
	mainQuery := `SELECT id FROM recommendation WHERE cloud_account_id = $1 AND tenant_id = $2`

	if ruleName != nil && *ruleName != "" {
		mainQuery += fmt.Sprintf(" AND rule_name = $%d", currIdx)
		allArgs = append(allArgs, *ruleName)
		currIdx++
	}

	if len(status) > 0 {
		mainQuery += fmt.Sprintf(" AND status = ANY($%d)", currIdx)
		allArgs = append(allArgs, pq.Array(status))
		currIdx++
	}

	// Now build the subquery for cloud_resourses
	// We need to pass account and tenant again for the subquery
	resQuery := fmt.Sprintf("SELECT id FROM cloud_resourses WHERE account = $%d AND tenant = $%d AND status = 'Active'", currIdx, currIdx+1)
	allArgs = append(allArgs, accountID, tenantID)
	currIdx += 2

	var shiftedConditions []string
	if len(inFilter) > 0 {
		shiftedConditions = append(shiftedConditions, fmt.Sprintf("resourse_id = ANY($%d)", currIdx))
		allArgs = append(allArgs, pq.Array(inFilter))
		currIdx++
	}
	if len(likeFilter) > 0 {
		shiftedConditions = append(shiftedConditions, fmt.Sprintf("resourse_id LIKE ANY($%d) ESCAPE '\\'", currIdx))
		allArgs = append(allArgs, pq.Array(likeFilter))
	}

	if len(shiftedConditions) > 0 {
		resQuery += " AND (" + joinOR(shiftedConditions) + ")"
	}

	finalQuery := mainQuery + " AND resource_id IN (" + resQuery + ")"

	rows, err := d.db.QueryContext(ctx, finalQuery, allArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var recIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		recIDs = append(recIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return recIDs, nil
}

func (d *OptimizerDao) GetFullRecommendationsForOptimizerCategory(ctx context.Context, accountID uuid.UUID, category string) ([]model.RecommendationWithResource, error) {

	recommendationRuleName := category
	recommendationCategories := []string{category}
	switch category {
	case "vertical_rightsize":
		recommendationRuleName = "pod_right_sizing"
		// requests-unset pod recs are stored under Configuration but remain
		// vertical-rightsize targets
		recommendationCategories = []string{"RightSizing", "Configuration"}
	case "horizontal_rightsize":
		recommendationRuleName = "replica_right_sizing"
		recommendationCategories = []string{"RightSizing"}
	case "pvc_rightsize":
		recommendationRuleName = "pv_rightsize"
		recommendationCategories = []string{"RightSizing"}
	case "continuous_rightsize":
		recommendationRuleName = "continuous_rightsize"
		recommendationCategories = []string{"RightSizing"}
	}

	query := `
			SELECT r.id, r.created_at, r.updated_at, r.tenant_id, r.cloud_account_id,
				r.resource_id, r.recommendation, r.recommendation_action, r.severity,
				r.rule_name, r.estimated_savings, r.status, r.category, r.is_dismissed,
				r.dismissed_reason, r.finops_score, r.finops_band, r.finops_score_breakdown,
				r.last_nudged_at, r.dedupe_group, r.note, r.account_object_id, r.updated_by,
				cr.resourse_id as resource_identifier, cr.meta as resource_metadata
			FROM recommendation r
			LEFT JOIN cloud_resourses cr ON r.resource_id = cr.id
			WHERE r.cloud_account_id = $1
			AND cr.status = 'Active'
			AND r.category = ANY($2)
			AND r.rule_name = $3
			AND r.is_dismissed = false
			AND (
				r.status = 'Open'
				OR (
					-- A recommendation whose only blocker is the pull request THIS
					-- auto optimize raised itself. Raising that pull request flips the
					-- recommendation to InProgress, so on 'Open' alone the workload is
					-- never recomputed again and the api-server's refresh guard is
					-- never reached — which is the whole of #34959: "nobody merges it,
					-- the recommendation underneath keeps moving". Nothing else frees
					-- it either; reopenOrphanedInProgressRecommendations only reopens
					-- rows with NO resolutions at all.
					--
					-- Deliberately narrow. InProgress for any other reason — a ticket
					-- in flight, a pull request a person raised, a deployment change
					-- mid-apply — stays excluded, because re-running those would
					-- duplicate work that is genuinely still happening.
					r.status = 'InProgress'
					AND EXISTS (
						SELECT 1 FROM recommendation_resolution own
						WHERE own.recommendation_id = r.id
						  AND own.type = 'PullRequest'
						  AND own.status = 'InProgress'
						  AND own.resolver_type = $4
						  AND own.type_reference_id LIKE 'http%'
						  AND (own.pr_lifecycle_state IS NULL
						       OR own.pr_lifecycle_state <> ALL($5))
						  -- The cooldown lives HERE, not downstream. The generator's
						  -- change_pct cannot throttle this: it compares against the
						  -- live cluster allocation, which by construction does not
						  -- change while the pull request sits unmerged, so it would
						  -- report a large change on every single run forever. Without
						  -- this clause every open pull request becomes a standing
						  -- hourly generate-execute-apply cycle that decides to do
						  -- nothing.
						  -- (now() AT TIME ZONE 'UTC') because the column is a
						  -- timestamp without time zone holding naive UTC; bare now()
						  -- is timestamptz and Postgres would reinterpret the stored
						  -- value in the session timezone, shrinking this cooldown by
						  -- the offset. make_interval rather than a Go duration string
						  -- so the unit is explicit rather than relying on Postgres to
						  -- parse Go's "6h0m0s" formatting.
						  AND (own.last_value_refresh_at IS NULL
						       OR own.last_value_refresh_at
						            < (now() AT TIME ZONE 'UTC') - make_interval(secs => $6))
						  -- The cap is mirrored for the same reason as the cooldown. Once
						  -- the budget is spent the guard refuses at valueRefreshBlocked
						  -- BEFORE claiming, so nothing re-stamps last_value_refresh_at:
						  -- the stamp ages past the cooldown, reads as "due" forever, and
						  -- the exhausted workload is reselected on every run for the rest
						  -- of that pull request's life.
						  AND own.value_refresh_count < $7
					)
					AND NOT EXISTS (
						SELECT 1 FROM recommendation_resolution other
						WHERE other.recommendation_id = r.id
						  AND other.status = 'InProgress'
						  AND NOT (
							other.type = 'PullRequest'
							AND other.resolver_type = $4
							AND other.type_reference_id LIKE 'http%'
						  )
					)
				)
			)
		`
	var dbRecs []struct {
		ID                   uuid.UUID  `db:"id"`
		CreatedAt            time.Time  `db:"created_at"`
		UpdatedAt            time.Time  `db:"updated_at"`
		TenantID             uuid.UUID  `db:"tenant_id"`
		CloudAccountID       uuid.UUID  `db:"cloud_account_id"`
		ResourceID           *uuid.UUID `db:"resource_id"`
		Recommendation       []byte     `db:"recommendation"`
		RecommendationAction *string    `db:"recommendation_action"`
		Severity             *string    `db:"severity"`
		RuleName             *string    `db:"rule_name"`
		EstimatedSavings     *float64   `db:"estimated_savings"`
		Status               string     `db:"status"`
		Category             *string    `db:"category"`
		IsDismissed          bool       `db:"is_dismissed"`
		DismissedReason      *string    `db:"dismissed_reason"`
		ResourceIdentifier   *string    `db:"resource_identifier"`
		ResourceMetadata     []byte     `db:"resource_metadata"`
		FinopsScore          *float64   `db:"finops_score"`
		FinopsBand           *string    `db:"finops_band"`
		FinopsScoreBreakdown []byte     `db:"finops_score_breakdown"`
		LastNudgedAt         *time.Time `db:"last_nudged_at"`
		DedupeGroup          *string    `db:"dedupe_group"`
		Note                 *string    `db:"note"`
		AccountObjectID      *string    `db:"account_object_id"`
		UpdatedBy            *uuid.UUID `db:"updated_by"`
	}

	if err := d.db.SelectContext(ctx, &dbRecs, query, accountID, pq.Array(recommendationCategories), recommendationRuleName,
		string(model.RecommendationResolutionResolverTypeAutoOptimize),
		pq.Array(model.PRLifecycleTerminalStates),
		model.ValueRefreshCooldown.Seconds(),
		model.ValueRefreshCap); err != nil {
		return nil, err
	}

	var recs []model.RecommendationWithResource
	for _, r := range dbRecs {
		savings := 0.0
		if r.EstimatedSavings != nil {
			savings = *r.EstimatedSavings
		}
		recAction := ""
		if r.RecommendationAction != nil {
			recAction = *r.RecommendationAction
		}
		severity := ""
		if r.Severity != nil {
			severity = *r.Severity
		}
		ruleName := ""
		if r.RuleName != nil {
			ruleName = *r.RuleName
		}
		category := ""
		if r.Category != nil {
			category = *r.Category
		}

		rec := model.Recommendation{
			ID:                   r.ID,
			CreatedAt:            r.CreatedAt,
			UpdatedAt:            r.UpdatedAt,
			TenantID:             r.TenantID,
			CloudAccountID:       r.CloudAccountID,
			ResourceID:           r.ResourceID,
			RecommendationAction: recAction,
			Severity:             severity,
			RuleName:             ruleName,
			FinopsScore:          r.FinopsScore,
			EstimatedSavings:     savings,
			Status:               r.Status,
			Category:             category,
			IsDismissed:          r.IsDismissed,
			DismissedReason:      r.DismissedReason,
			AccountObjectID:      r.AccountObjectID,
			UpdatedBy:            r.UpdatedBy,
		}
		if len(r.Recommendation) > 0 {
			if err := json.Unmarshal(r.Recommendation, &rec.Recommendation); err != nil {
				slog.Error("Failed to unmarshal recommendation blob", "id", rec.ID, "error", err)
			}
		}

		resIdent := ""
		if r.ResourceIdentifier != nil {
			resIdent = *r.ResourceIdentifier
		}
		resMeta := map[string]any{}
		if len(r.ResourceMetadata) > 0 {
			err := common.UnmarshalJson(r.ResourceMetadata, &resMeta)
			if err != nil {
				slog.Error("Failed to unmarshal resource metadata", "error", err)
			}
		}

		recs = append(recs, model.RecommendationWithResource{
			Recommendation:     rec,
			ResourceIdentifier: resIdent,
			ResourceMetadata:   resMeta,
		})
	}
	return recs, nil
}

func (d *OptimizerDao) SaveAutoOptimizeTasks(ctx context.Context, tasks []model.AutoOptimizeTask) error {
	return saveAutoOptimizeTasks(ctx, d.db, tasks)
}

func saveAutoOptimizeTasks(ctx context.Context, ext sqlx.ExtContext, tasks []model.AutoOptimizeTask) error {
	if len(tasks) == 0 {
		return nil
	}
	query := `
		INSERT INTO auto_pilot_task (
			id, auto_pilot_id, tenant_id, account_id, recommendation_id, 
			status, created_at, updated_at, meta, attributes, resource_filter, scheduled_time, name,
			reason, error, command, task_id, skipped_by
		) VALUES (
			:id, :auto_pilot_id, :tenant_id, :account_id, :recommendation_id, 
			:status, :created_at, :updated_at, :meta, :attributes, :resource_filter, :scheduled_time, :name,
			:reason, :error, :command, :task_id, :skipped_by
		) ON CONFLICT (id) DO UPDATE SET
			status = EXCLUDED.status,
			updated_at = EXCLUDED.updated_at,
			reason = EXCLUDED.reason,
			error = EXCLUDED.error,
			command = EXCLUDED.command,
			task_id = EXCLUDED.task_id,
			skipped_by = EXCLUDED.skipped_by,
			meta = EXCLUDED.meta,
			attributes = EXCLUDED.attributes
	`
	// Helper struct for NamedExec
	var dbTasks []map[string]interface{}
	for _, t := range tasks {
		metaBytes, _ := json.Marshal(t.Meta)
		attrBytes, _ := json.Marshal(t.Attributes)
		rfBytes, _ := json.Marshal(t.ResourceFilter)

		dbTasks = append(dbTasks, map[string]interface{}{
			"id":                t.ID,
			"auto_pilot_id":     t.AutoPilotID,
			"tenant_id":         t.TenantID,
			"account_id":        t.AccountID,
			"recommendation_id": t.RecommendationID,
			"status":            t.Status,
			"created_at":        t.CreatedAt,
			"updated_at":        t.UpdatedAt,
			"meta":              string(metaBytes), // CAST TO STRING
			"attributes":        string(attrBytes), // CAST TO STRING
			"resource_filter":   string(rfBytes),   // CAST TO STRING
			"scheduled_time":    t.ScheduledTime,
			"name":              t.Name,
			"reason":            t.Reason,
			"error":             t.Error,
			"command":           t.Command,
			"task_id":           t.TaskID,
			"skipped_by":        t.SkippedBy,
		})
	}

	_, err := sqlx.NamedExecContext(ctx, ext, query, dbTasks)
	return err
}

func (d *OptimizerDao) SaveAutoOptimizeTask(ctx context.Context, task model.AutoOptimizeTask) error {
	return d.SaveAutoOptimizeTasks(ctx, []model.AutoOptimizeTask{task})
}

// MarkAutoOptimizeTaskTerminal records a terminal status for a task whose normal
// save could not be completed, so it never stays in Scheduled and blocks its
// recommendation (#34943).
//
// It writes only the status columns — no task_id, no meta, no attributes — so it
// cannot fail for whatever reason the full save did. The status guard keeps it
// from overwriting an outcome that did land.
//
// status is the outcome the run actually reached, not always Failed: the save
// this backstops trips most easily on a task that succeeded and produced a
// resolution id, so hardcoding Failed here would report a success as a failure.
// error is only set when the run itself failed, so a Complete row does not carry
// one. A status that is empty or still Scheduled is coerced to Failed, since the
// whole point is to leave nothing non-terminal.
func (d *OptimizerDao) MarkAutoOptimizeTaskTerminal(ctx context.Context, id uuid.UUID, status, reason string) error {
	if status == "" || status == string(model.AutopilotTaskStatusScheduled) {
		status = string(model.AutopilotTaskStatusFailed)
	}
	_, err := d.db.ExecContext(ctx, `UPDATE auto_pilot_task
			SET status = $1,
				reason = $2,
				error = CASE WHEN $1 = $6 THEN $2 ELSE error END,
				updated_at = $3
			WHERE id = $4 AND status = $5`,
		status, reason, time.Now().UTC(), id,
		string(model.AutopilotTaskStatusScheduled),
		string(model.AutopilotTaskStatusFailed))
	return err
}

func (d *OptimizerDao) GetAutoOptimizeTask(ctx context.Context, id uuid.UUID) (*model.AutoOptimizeTask, error) {
	query := `SELECT id, auto_pilot_id, tenant_id, account_id, recommendation_id, status,
			created_at, updated_at, meta, attributes, resource_filter, scheduled_time, name,
			reason, error, command, task_id, skipped_by
		FROM auto_pilot_task WHERE id = $1`
	var dbTask struct {
		ID               uuid.UUID  `db:"id"`
		AutoPilotID      uuid.UUID  `db:"auto_pilot_id"`
		TenantID         uuid.UUID  `db:"tenant_id"`
		AccountID        uuid.UUID  `db:"account_id"`
		RecommendationID *uuid.UUID `db:"recommendation_id"`
		Status           string     `db:"status"`
		CreatedAt        time.Time  `db:"created_at"`
		UpdatedAt        time.Time  `db:"updated_at"`
		Meta             []byte     `db:"meta"`
		Attributes       []byte     `db:"attributes"`
		ResourceFilter   []byte     `db:"resource_filter"`
		ScheduledTime    time.Time  `db:"scheduled_time"`
		Name             string     `db:"name"`
		Reason           *string    `db:"reason"`
		Error            *string    `db:"error"`
		Command          *string    `db:"command"`
		TaskID           *uuid.UUID `db:"task_id"`
		SkippedBy        *uuid.UUID `db:"skipped_by"`
	}

	if err := d.db.GetContext(ctx, &dbTask, query, id); err != nil {
		return nil, err
	}

	task := model.AutoOptimizeTask{
		ID:               dbTask.ID,
		AutoPilotID:      dbTask.AutoPilotID,
		TenantID:         dbTask.TenantID,
		AccountID:        dbTask.AccountID,
		RecommendationID: dbTask.RecommendationID,
		Status:           dbTask.Status,
		CreatedAt:        dbTask.CreatedAt,
		UpdatedAt:        dbTask.UpdatedAt,
		ScheduledTime:    dbTask.ScheduledTime,
		Name:             dbTask.Name,
		Reason:           dbTask.Reason,
		Error:            dbTask.Error,
		Command:          dbTask.Command,
		TaskID:           dbTask.TaskID,
		SkippedBy:        dbTask.SkippedBy,
	}

	if len(dbTask.Meta) > 0 {
		if err := json.Unmarshal(dbTask.Meta, &task.Meta); err != nil {
			slog.Error("Failed to unmarshal meta for task", "id", task.ID, "error", err)
		}
	}
	if len(dbTask.Attributes) > 0 {
		if err := json.Unmarshal(dbTask.Attributes, &task.Attributes); err != nil {
			slog.Error("Failed to unmarshal attributes for task", "id", task.ID, "error", err)
		}
	}
	if len(dbTask.ResourceFilter) > 0 {
		if err := json.Unmarshal(dbTask.ResourceFilter, &task.ResourceFilter); err != nil {
			slog.Error("Failed to unmarshal resource filter for task", "id", task.ID, "error", err)
		}
	}

	return &task, nil
}

// GetAutoOptimizeTasksByIDs fetches the terminal state of a set of tasks (used to
// build the completion-time change summary). Missing IDs are silently omitted.
func (d *OptimizerDao) GetAutoOptimizeTasksByIDs(ctx context.Context, ids []uuid.UUID) ([]model.AutoOptimizeTask, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	query := `SELECT id, auto_pilot_id, tenant_id, account_id, recommendation_id, status,
			created_at, updated_at, meta, attributes, resource_filter, scheduled_time, name,
			reason, error, command, task_id, skipped_by
		FROM auto_pilot_task WHERE id = ANY($1)`

	var dbTasks []struct {
		ID               uuid.UUID  `db:"id"`
		AutoPilotID      uuid.UUID  `db:"auto_pilot_id"`
		TenantID         uuid.UUID  `db:"tenant_id"`
		AccountID        uuid.UUID  `db:"account_id"`
		RecommendationID *uuid.UUID `db:"recommendation_id"`
		Status           string     `db:"status"`
		CreatedAt        time.Time  `db:"created_at"`
		UpdatedAt        time.Time  `db:"updated_at"`
		Meta             []byte     `db:"meta"`
		Attributes       []byte     `db:"attributes"`
		ResourceFilter   []byte     `db:"resource_filter"`
		ScheduledTime    time.Time  `db:"scheduled_time"`
		Name             string     `db:"name"`
		Reason           *string    `db:"reason"`
		Error            *string    `db:"error"`
		Command          *string    `db:"command"`
		TaskID           *uuid.UUID `db:"task_id"`
		SkippedBy        *uuid.UUID `db:"skipped_by"`
	}

	if err := d.db.SelectContext(ctx, &dbTasks, query, pq.Array(ids)); err != nil {
		return nil, err
	}

	tasks := make([]model.AutoOptimizeTask, 0, len(dbTasks))
	for _, dbTask := range dbTasks {
		task := model.AutoOptimizeTask{
			ID:               dbTask.ID,
			AutoPilotID:      dbTask.AutoPilotID,
			TenantID:         dbTask.TenantID,
			AccountID:        dbTask.AccountID,
			RecommendationID: dbTask.RecommendationID,
			Status:           dbTask.Status,
			CreatedAt:        dbTask.CreatedAt,
			UpdatedAt:        dbTask.UpdatedAt,
			ScheduledTime:    dbTask.ScheduledTime,
			Name:             dbTask.Name,
			Reason:           dbTask.Reason,
			Error:            dbTask.Error,
			Command:          dbTask.Command,
			TaskID:           dbTask.TaskID,
			SkippedBy:        dbTask.SkippedBy,
		}

		if len(dbTask.Meta) > 0 {
			if err := json.Unmarshal(dbTask.Meta, &task.Meta); err != nil {
				slog.Error("Failed to unmarshal meta for task", "id", task.ID, "error", err)
			}
		}
		if len(dbTask.Attributes) > 0 {
			if err := json.Unmarshal(dbTask.Attributes, &task.Attributes); err != nil {
				slog.Error("Failed to unmarshal attributes for task", "id", task.ID, "error", err)
			}
		}
		if len(dbTask.ResourceFilter) > 0 {
			if err := json.Unmarshal(dbTask.ResourceFilter, &task.ResourceFilter); err != nil {
				slog.Error("Failed to unmarshal resource filter for task", "id", task.ID, "error", err)
			}
		}

		tasks = append(tasks, task)
	}

	return tasks, nil
}

func (d *OptimizerDao) GetAgent(ctx context.Context, accountID uuid.UUID) (*model.Agent, error) {
	query := `
		SELECT
			id, created_at, updated_at, tenant, cloud_account_id, type, status,
			last_connected_at, last_synced_at, version, k8s_version
		FROM agent WHERE cloud_account_id = $1
	`
	var agent model.Agent
	if err := d.db.GetContext(ctx, &agent, query, accountID); err != nil {
		return nil, err
	}
	return &agent, nil
}

func (d *OptimizerDao) GetWorkloadFiltersForNamespace(ctx context.Context, accountID, tenantID uuid.UUID, namespace string, category string) ([]model.AutoOptimizeResourceFilter, error) {
	query := `
		SELECT resource_identifier 
		FROM auto_optimize_resource_map 
		WHERE account_id = $1 AND tenant_id = $2 AND auto_optimize_type = $3
		AND resource_identifier->>'namespace' = $4
		AND resource_identifier->>'name' IS NOT NULL
	`
	rows, err := d.db.QueryContext(ctx, query, accountID, tenantID, category, namespace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var filters []model.AutoOptimizeResourceFilter
	for rows.Next() {
		var riBytes []byte
		if err := rows.Scan(&riBytes); err != nil {
			return nil, err
		}
		var ri model.AutoOptimizeResourceFilter
		if err := json.Unmarshal(riBytes, &ri); err != nil {
			continue
		}
		filters = append(filters, ri)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return filters, nil
}

func (d *OptimizerDao) UpdateRecommendationStatus(ctx context.Context, id uuid.UUID, status string) error {
	_, err := d.db.ExecContext(ctx, "UPDATE recommendation SET status = $1, updated_at = NOW() WHERE id = $2", status, id)
	return err
}

// GetRecommendationsSettledInPlace returns the recommendations whose latest
// in-place resize by this rule, under its current plan, still covers every pod.
//
// The row stays Open after a resize, so this is what ends the run-after-run
// no-op. It compares creation times because a recreated StatefulSet pod keeps its
// name. A workload with no pod rows, or a pod with no creation time, is not
// settled: no data must not read as done.
func (d *OptimizerDao) GetRecommendationsSettledInPlace(ctx context.Context, autoPilotID uuid.UUID, planFingerprint string, recommendationIDs []uuid.UUID) (map[uuid.UUID]struct{}, error) {
	settled := make(map[uuid.UUID]struct{})
	if len(recommendationIDs) == 0 {
		return settled, nil
	}
	query := `
		WITH latest AS (
			SELECT DISTINCT ON (t.recommendation_id)
				t.recommendation_id, t.tenant_id, t.account_id,
				t.meta->>'namespace' AS namespace,
				t.meta->>'name' AS name,
				t.attributes->>'plan_fingerprint' AS plan_fingerprint,
				(t.attributes->>'in_place_newest_pod_at')::timestamptz AT TIME ZONE 'UTC' AS newest_pod_at
			FROM auto_pilot_task t
			WHERE t.auto_pilot_id = $1
			  AND t.recommendation_id = ANY($2)
			  AND COALESCE(t.attributes->>'in_place_newest_pod_at', '') <> ''
			ORDER BY t.recommendation_id, t.updated_at DESC
		), workload_pods AS (
			SELECT l.recommendation_id, l.newest_pod_at, p.creation_time
			FROM latest l
			JOIN k8s_pods p
			  ON p.cloud_account_id = l.account_id
			 AND p.tenant_id = l.tenant_id
			 AND p.namespace = l.namespace
			 AND (p.workload_name = l.name OR p.name = l.name)
			 AND p.is_active IS NOT FALSE
			WHERE l.plan_fingerprint = $3
		)
		SELECT recommendation_id
		FROM workload_pods
		GROUP BY recommendation_id, newest_pod_at
		HAVING BOOL_AND(creation_time IS NOT NULL AND creation_time <= newest_pod_at)`

	var ids []uuid.UUID
	if err := d.db.SelectContext(ctx, &ids, query, autoPilotID, pq.Array(recommendationIDs), planFingerprint); err != nil {
		return nil, fmt.Errorf("failed to get recommendations settled in place: %w", err)
	}
	for _, id := range ids {
		settled[id] = struct{}{}
	}
	return settled, nil
}

// GetActiveTasksForRecommendations returns the tasks that are still in flight
// for the given recommendations, so a run does not schedule the same work twice.
//
// Only recent Scheduled tasks count. A task left behind by a run that died
// before writing a terminal status is indistinguishable from one waiting its
// turn, and without the age bound it held its recommendation back from every
// later run forever (#34943). See model.ScheduledTaskStaleAfter. An approved
// task is moved back to Scheduled with a fresh updated_at, so its age runs from
// the approval, not from when it was planned.
//
// A task parked for approval counts for the approval window, so no other run
// plans the same recommendation while it waits.
func (d *OptimizerDao) GetActiveTasksForRecommendations(ctx context.Context, recommendationIDs []uuid.UUID) (map[uuid.UUID]model.AutoOptimizeTask, error) {
	if len(recommendationIDs) == 0 {
		return nil, nil
	}
	query := `SELECT id, auto_pilot_id, tenant_id, account_id, recommendation_id, status,
			created_at, updated_at, meta, attributes, resource_filter, scheduled_time, name,
			reason, error, command, task_id, skipped_by
		FROM auto_pilot_task WHERE recommendation_id = ANY($1)
			AND ((status = $2 AND GREATEST(created_at, updated_at) > $3)
				OR (status = $4 AND created_at > $5))`

	var dbTasks []struct {
		ID               uuid.UUID  `db:"id"`
		AutoPilotID      uuid.UUID  `db:"auto_pilot_id"`
		TenantID         uuid.UUID  `db:"tenant_id"`
		AccountID        uuid.UUID  `db:"account_id"`
		RecommendationID *uuid.UUID `db:"recommendation_id"`
		Status           string     `db:"status"`
		CreatedAt        time.Time  `db:"created_at"`
		UpdatedAt        time.Time  `db:"updated_at"`
		Meta             []byte     `db:"meta"`
		Attributes       []byte     `db:"attributes"`
		ResourceFilter   []byte     `db:"resource_filter"`
		ScheduledTime    time.Time  `db:"scheduled_time"`
		Name             string     `db:"name"`
		Reason           *string    `db:"reason"`
		Error            *string    `db:"error"`
		Command          *string    `db:"command"`
		TaskID           *uuid.UUID `db:"task_id"`
		SkippedBy        *uuid.UUID `db:"skipped_by"`
	}

	now := time.Now().UTC()
	staleBefore := now.Add(-model.ScheduledTaskStaleAfter)
	approvalOpenSince := now.Add(-model.AutoOptimizeApprovalWindow)
	if err := d.db.SelectContext(ctx, &dbTasks, query, pq.Array(recommendationIDs), model.AutopilotTaskStatusScheduled, staleBefore,
		model.AutopilotTaskStatusPendingApproval, approvalOpenSince); err != nil {
		return nil, err
	}

	res := make(map[uuid.UUID]model.AutoOptimizeTask)
	for _, dt := range dbTasks {
		task := model.AutoOptimizeTask{
			ID:               dt.ID,
			AutoPilotID:      dt.AutoPilotID,
			TenantID:         dt.TenantID,
			AccountID:        dt.AccountID,
			RecommendationID: dt.RecommendationID,
			Status:           dt.Status,
			CreatedAt:        dt.CreatedAt,
			UpdatedAt:        dt.UpdatedAt,
			ScheduledTime:    dt.ScheduledTime,
			Name:             dt.Name,
			Reason:           dt.Reason,
			Error:            dt.Error,
			Command:          dt.Command,
			TaskID:           dt.TaskID,
			SkippedBy:        dt.SkippedBy,
		}
		if len(dt.Meta) > 0 {
			if err := json.Unmarshal(dt.Meta, &task.Meta); err != nil {
				slog.Error("Failed to unmarshal meta for task in batch", "id", task.ID, "error", err)
			}
		}
		if len(dt.Attributes) > 0 {
			if err := json.Unmarshal(dt.Attributes, &task.Attributes); err != nil {
				slog.Error("Failed to unmarshal attributes for task in batch", "id", task.ID, "error", err)
			}
		}
		if len(dt.ResourceFilter) > 0 {
			if err := json.Unmarshal(dt.ResourceFilter, &task.ResourceFilter); err != nil {
				slog.Error("Failed to unmarshal resource filter for task in batch", "id", task.ID, "error", err)
			}
		}
		if dt.RecommendationID != nil {
			res[*dt.RecommendationID] = task
		}
	}
	return res, nil
}

// GetActiveResolutionsForRecommendations returns the resolutions that make a
// recommendation ineligible for a fresh run. A resolution blocks when either:
//
//   - it is still InProgress with no pull request URL — creation is genuinely in
//     flight, so there is nothing to compare against yet; or
//   - it is an open pull request that the auto optimize does not own. The
//     api-server's open-PR guard would return it rather than raise a second one
//     (see model.PRLifecycleTerminalStates), and we do not rewrite a pull request
//     a person raised by hand.
//
// An open pull request the auto optimize raised itself deliberately does *not*
// block. The run proceeds, recomputes the values, and the api-server guard decides
// whether they have moved far enough to rewrite that pull request in place
// (#34959). Raising a second pull request is still prevented — by the guard, which
// is where that check belongs.
//
// Relaxing this is safe only because the trap it used to guard against is gone:
// the run no longer aborts on a duplicate resolution id (the UNIQUE constraint was
// dropped in V818), the task now always records a terminal status, and a stale
// Scheduled task no longer blocks its recommendation — all of #34943.
//
// BOTH arms must stay reachable by the reconciler, or they block forever. The
// binding rule: this predicate may only block on a row that api-server's
// findOpenPRResolution would ALSO return. Whenever the two disagree, the row in
// the gap is unreleasable — nothing can ever advance it, and its recommendation
// is skipped for good:
//
//   - the terminal-state guard on the first arm. Without it a creation the
//     reconciler already gave up on ('unresolvable') keeps blocking. Observed on
//     dev: resolution 6204dca2, "PR creation in progress" with no URL since
//     2026-03-06, blocking ml-k8s-server for five months.
//   - the status guard on the second arm. Without it a resolution whose pull
//     request closed months ago keeps blocking, because the reconciler only ever
//     selects status = 'InProgress' and so never terminalises it. Observed on
//     dev: resolution fae6ace9, pinned to a pull request closed on 2026-03-13,
//     blocking workflow-server for five months.
//
// #35523 narrowed findOpenPRResolution to InProgress and its commit message
// claimed to close this class — but it only changed api-server's copy of the
// predicate and left this one alone, which is what let the second case above
// survive. That is the third recurrence (#34943, #35523, this); the two copies
// are collapsed into one definition in the follow-up, and until then any edit
// here has to be mirrored there by hand.
func (d *OptimizerDao) GetActiveResolutionsForRecommendations(ctx context.Context, recommendationIDs []uuid.UUID) (map[uuid.UUID][]model.RecommendationResolution, error) {
	return d.getResolutions(ctx, recommendationIDs,
		`((status = $2 AND type_reference_id NOT LIKE 'http%'
				AND (pr_lifecycle_state IS NULL OR pr_lifecycle_state <> ALL($4)))
			OR (type = $3 AND type_reference_id LIKE 'http%'
				AND status = $2
				AND resolver_type <> $5
				AND (pr_lifecycle_state IS NULL OR pr_lifecycle_state <> ALL($4))))`,
		string(model.RecommendationResolutionStatusInProgress),
		string(model.RecommendationResolutionTypePullRequest),
		pq.Array(model.PRLifecycleTerminalStates),
		string(model.RecommendationResolutionResolverTypeAutoOptimize))
}

// GetResolutionsForRecommendations returns resolutions that are either still
// InProgress (a GitOps PR that has been created carries its URL in
// type_reference_id while staying InProgress) or Failed (async PR creation
// failed). Used by the PR-ready follow-up notification.
func (d *OptimizerDao) GetResolutionsForRecommendations(ctx context.Context, recommendationIDs []uuid.UUID) (map[uuid.UUID][]model.RecommendationResolution, error) {
	return d.getResolutions(ctx, recommendationIDs, `status = ANY($2)`,
		pq.Array([]string{
			string(model.RecommendationResolutionStatusInProgress),
			string(model.RecommendationResolutionStatusFailed),
		}))
}

// getResolutions loads resolutions for the given recommendations, narrowed by
// cond. cond is appended to the recommendation_id filter and may reference $2
// onwards, matching args.
func (d *OptimizerDao) getResolutions(ctx context.Context, recommendationIDs []uuid.UUID, cond string, args ...any) (map[uuid.UUID][]model.RecommendationResolution, error) {
	if len(recommendationIDs) == 0 || cond == "" {
		return nil, nil
	}
	query := `SELECT id, recommendation_id, type, data, status, type_reference_id,
			resolver_type, resolver_id, created_at, updated_at, status_message,
			pr_iteration_count, pr_lifecycle_state, last_pr_check_at
		FROM recommendation_resolution WHERE recommendation_id = ANY($1) AND ` + cond

	var dbResolutions []struct {
		ID               uuid.UUID  `db:"id"`
		RecommendationID uuid.UUID  `db:"recommendation_id"`
		Type             string     `db:"type"`
		Data             []byte     `db:"data"`
		Status           string     `db:"status"`
		TypeReferenceID  string     `db:"type_reference_id"`
		ResolverType     string     `db:"resolver_type"`
		ResolverID       uuid.UUID  `db:"resolver_id"`
		CreatedAt        time.Time  `db:"created_at"`
		UpdatedAt        *time.Time `db:"updated_at"`
		StatusMessage    *string    `db:"status_message"`
		PRIterationCount *int       `db:"pr_iteration_count"`
		PRLifecycleState *string    `db:"pr_lifecycle_state"`
		LastPRCheckAt    *time.Time `db:"last_pr_check_at"`
	}

	if err := d.db.SelectContext(ctx, &dbResolutions, query, append([]any{pq.Array(recommendationIDs)}, args...)...); err != nil {
		return nil, err
	}

	res := make(map[uuid.UUID][]model.RecommendationResolution)
	for _, dr := range dbResolutions {
		resolution := model.RecommendationResolution{
			ID:               dr.ID,
			RecommendationID: dr.RecommendationID,
			Type:             dr.Type,
			Status:           dr.Status,
			TypeReferenceID:  dr.TypeReferenceID,
			ResolverType:     dr.ResolverType,
			ResolverID:       dr.ResolverID,
			CreatedAt:        dr.CreatedAt,
			StatusMessage:    dr.StatusMessage,
			PRLifecycleState: dr.PRLifecycleState,
		}
		if dr.UpdatedAt != nil {
			resolution.UpdatedAt = *dr.UpdatedAt
		}
		if len(dr.Data) > 0 {
			if err := json.Unmarshal(dr.Data, &resolution.Data); err != nil {
				slog.Error("Failed to unmarshal resolution data", "id", dr.ID, "error", err)
			}
		}
		res[dr.RecommendationID] = append(res[dr.RecommendationID], resolution)
	}
	return res, nil
}

func joinOR(conds []string) string {
	res := ""
	for i, c := range conds {
		if i > 0 {
			res += " OR "
		}
		res += c
	}
	return res
}
