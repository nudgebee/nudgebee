package anomoly

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/google/uuid"
)

const (
	// staleAfterDays is how long an account may send no spend before its open
	// anomalies stop counting as open.
	staleAfterDays = 7
	// staleResolveAfterDays is how long a stale anomaly waits for data before it
	// resolves for good.
	staleResolveAfterDays = 30
	// accountJumpExplainedShare is the share of an account's excess that recent
	// service anomalies must carry for the account anomaly to raise no event of
	// its own.
	accountJumpExplainedShare = 0.8
	// explainingServiceWindowDays is how far back a still-open service anomaly
	// counts toward explaining an account jump. On a ramp the service usually
	// crosses first: the account's own noise is wider.
	explainingServiceWindowDays = 3
	maxAcceptReasonLen          = 500
)

var (
	ErrInvalidSpendAnomalyRequest = errors.New("invalid spend anomaly request")
	ErrSpendAnomalyNotFound       = errors.New("spend anomaly not found")
	ErrSpendAnomalyNotOpen        = errors.New("only an open spend anomaly can be marked expected")
	ErrSpendAnomalyForbidden      = errors.New("access denied for the anomaly's account")
)

// acceptedFloorCTE is the accepted_floor CTE for a detection query: per name,
// the day the latest anomaly a person marked expected began. The baseline counts
// only days from then, so the accepted level becomes normal without the old
// level blended in. $1 is the account id.
func acceptedFloorCTE(anomalyType AnomalyType) string {
	if anomalyType == MetricAnomolyTypeCloudSpendAccount {
		return `accepted_floor AS (
			SELECT MAX((reference_value->>'start_date')::date) AS floor_date
			FROM anomaly
			WHERE account_id = $1 AND anomaly_type = 'CloudSpendAccount'
			  AND anomaly_status = 'RESOLVED' AND reference_value->>'resolution' = 'accepted'
		)`
	}
	return `accepted_floor AS (
		SELECT name, MAX((reference_value->>'start_date')::date) AS floor_date
		FROM anomaly
		WHERE account_id = $1 AND anomaly_type = 'CloudSpendService'
		  AND anomaly_status = 'RESOLVED' AND reference_value->>'resolution' = 'accepted'
		GROUP BY name
	)`
}

// servicesExplainingAccountJump returns the open service anomalies opened in
// the last explainingServiceWindowDays that together carry at least
// accountJumpExplainedShare of the account's excess, or nil when they don't.
// Their current_value is the target day's spend: processOpenAnomalies has
// already refreshed it in this run.
func servicesExplainingAccountJump(dbms *database.DatabaseManager, accountId string, accountExcess float64, cfg spendAnomalyConfig) []string {
	if accountExcess <= 0 {
		return nil
	}
	var rows []struct {
		ID     string  `db:"id"`
		Excess float64 `db:"excess"`
	}
	err := dbms.Db.Select(&rows, `
		SELECT id::text AS id, current_value - COALESCE((reference_value->>'mean')::numeric, 0) AS excess
		FROM anomaly
		WHERE account_id = $1 AND anomaly_type = 'CloudSpendService' AND anomaly_status = 'OPEN'
		  AND (reference_value->>'start_date')::date BETWEEN $2::date - $3::int AND $2::date
	`, accountId, cfg.targetDateValue().Format("2006-01-02"), explainingServiceWindowDays)
	if err != nil {
		slog.Error("spend-anomaly: failed to read recent service anomalies", "error", err, "account", accountId)
		return nil
	}
	var explained float64
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		explained += r.Excess
		ids = append(ids, r.ID)
	}
	if len(ids) == 0 || explained < accountJumpExplainedShare*accountExcess {
		return nil
	}
	return ids
}

// markStaleAnomalies runs for an account with no spend on the target date. When
// it has sent none for staleAfterDays, its open anomalies become STALE; stale
// ones waiting longer than staleResolveAfterDays resolve. Neither sends a
// resolved event: missing data is not a recovery.
func markStaleAnomalies(dbms *database.DatabaseManager, accountId, accountName string, cfg spendAnomalyConfig) {
	target := cfg.targetDateValue().Format("2006-01-02")
	var lastSpend sql.NullString
	if err := dbms.Db.Get(&lastSpend, `
		SELECT MAX(date)::date::text FROM spends WHERE cloud_account = $1 AND exclude_aggregate = false
	`, accountId); err != nil {
		slog.Error("spend-anomaly: failed to read last spend date", "error", err, "account", accountName)
		return
	}

	res, err := dbms.Db.Exec(`
		UPDATE anomaly
		SET anomaly_status = $1,
		    reference_value = reference_value || jsonb_build_object('anomaly_status', $1::text, 'stale_since', $2::text, 'last_spend_date', $3::text)
		WHERE account_id = $4 AND anomaly_status = $5 AND anomaly_type IN ($6, $7)
		  AND ($3::date IS NULL OR $3::date <= $2::date - $8::int)
	`, string(SpendAnomalyStatusStale), target, lastSpend, accountId, string(SpendAnomalyStatusOpen),
		string(MetricAnomolyTypeCloudSpendAccount), string(MetricAnomolyTypeCloudSpendService), staleAfterDays)
	if err != nil {
		slog.Error("spend-anomaly: failed to mark anomalies stale", "error", err, "account", accountName)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		slog.Info("spend-anomaly: marked anomalies stale", "account", accountName, "count", n, "last_spend_date", lastSpend.String)
	}

	var resolved []quietlyResolvedAnomaly
	err = dbms.Db.Select(&resolved, `
		UPDATE anomaly
		SET anomaly_status = $1,
		    reference_value = reference_value || jsonb_build_object('anomaly_status', $1::text, 'resolution', $2::text,
		        'end_date', COALESCE(reference_value->>'last_spend_date', reference_value->>'stale_since'))
		WHERE account_id = $3 AND anomaly_status = $4 AND anomaly_type IN ($5, $6)
		  AND (reference_value->>'stale_since')::date <= $7::date - $8::int
		RETURNING id::text AS id, tenant::text AS tenant, account_id::text AS account_id
	`, string(SpendAnomalyStatusResolved), spendResolutionNoData, accountId, string(SpendAnomalyStatusStale),
		string(MetricAnomolyTypeCloudSpendAccount), string(MetricAnomolyTypeCloudSpendService), target, staleResolveAfterDays)
	if err != nil {
		slog.Error("spend-anomaly: failed to resolve long-stale anomalies", "error", err, "account", accountName)
		return
	}
	closeEventsQuietly(dbms, resolved)
}

// reopenStaleAnomalies runs once the account sends spend again: its stale
// anomalies carry on as OPEN, and the usual tracking decides whether they are
// still elevated.
func reopenStaleAnomalies(dbms *database.DatabaseManager, accountId, accountName string) {
	res, err := dbms.Db.Exec(`
		UPDATE anomaly
		SET anomaly_status = $1,
		    reference_value = (reference_value - 'stale_since' - 'last_spend_date') || jsonb_build_object('anomaly_status', $1::text)
		WHERE account_id = $2 AND anomaly_status = $3 AND anomaly_type IN ($4, $5)
	`, string(SpendAnomalyStatusOpen), accountId, string(SpendAnomalyStatusStale),
		string(MetricAnomolyTypeCloudSpendAccount), string(MetricAnomolyTypeCloudSpendService))
	if err != nil {
		slog.Error("spend-anomaly: failed to reopen stale anomalies", "error", err, "account", accountName)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		slog.Info("spend-anomaly: spend is back, reopened stale anomalies", "account", accountName, "count", n)
	}
}

// resolveAnomaliesOfDeletedAccounts resolves open and stale anomalies whose
// cloud account is deleted or gone. The daily run never visits those accounts,
// so nothing else would.
func resolveAnomaliesOfDeletedAccounts(dbms *database.DatabaseManager) {
	var resolved []quietlyResolvedAnomaly
	err := dbms.Db.Select(&resolved, `
		UPDATE anomaly a
		SET anomaly_status = $1,
		    reference_value = a.reference_value || jsonb_build_object('anomaly_status', $1::text, 'resolution', $2::text, 'end_date', (now() AT TIME ZONE 'UTC')::date::text)
		WHERE a.anomaly_type IN ($3, $4) AND a.anomaly_status IN ($5, $6)
		  AND NOT EXISTS (
		      SELECT 1 FROM cloud_accounts ca WHERE ca.id = a.account_id AND ca.status IS DISTINCT FROM 'DELETED')
		RETURNING a.id::text AS id, a.tenant::text AS tenant, a.account_id::text AS account_id
	`, string(SpendAnomalyStatusResolved), spendResolutionAccountDeleted,
		string(MetricAnomolyTypeCloudSpendAccount), string(MetricAnomolyTypeCloudSpendService),
		string(SpendAnomalyStatusOpen), string(SpendAnomalyStatusStale))
	if err != nil {
		slog.Error("spend-anomaly: failed to resolve anomalies of deleted accounts", "error", err)
		return
	}
	if len(resolved) > 0 {
		slog.Info("spend-anomaly: resolved anomalies of deleted accounts", "count", len(resolved))
	}
	closeEventsQuietly(dbms, resolved)
}

// resolveAnomaliesWithDetectionOff resolves an account's open and stale
// anomalies once its tenant has turned spend anomaly detection off. Nothing
// would track or close them otherwise, and their events would stay FIRING.
func resolveAnomaliesWithDetectionOff(dbms *database.DatabaseManager, accountId, accountName string) {
	var resolved []quietlyResolvedAnomaly
	err := dbms.Db.Select(&resolved, `
		UPDATE anomaly
		SET anomaly_status = $1,
		    reference_value = reference_value || jsonb_build_object('anomaly_status', $1::text, 'resolution', $2::text, 'end_date', (now() AT TIME ZONE 'UTC')::date::text)
		WHERE account_id = $3 AND anomaly_type IN ($4, $5) AND anomaly_status IN ($6, $7)
		RETURNING id::text AS id, tenant::text AS tenant, account_id::text AS account_id
	`, string(SpendAnomalyStatusResolved), spendResolutionDetectionOff, accountId,
		string(MetricAnomolyTypeCloudSpendAccount), string(MetricAnomolyTypeCloudSpendService),
		string(SpendAnomalyStatusOpen), string(SpendAnomalyStatusStale))
	if err != nil {
		slog.Error("spend-anomaly: failed to resolve anomalies with detection off", "error", err, "account", accountName)
		return
	}
	if len(resolved) > 0 {
		slog.Info("spend-anomaly: detection is off, resolved open anomalies", "account", accountName, "count", len(resolved))
	}
	closeEventsQuietly(dbms, resolved)
}

type quietlyResolvedAnomaly struct {
	ID        string `db:"id"`
	Tenant    string `db:"tenant"`
	AccountID string `db:"account_id"`
}

// closeEventsQuietly marks the anomalies' firing events resolved in place, the
// way closeAnomalyEventIfOpen does for metric anomalies: nothing is published,
// so no "Resolved" message goes out for a close that is not a recovery.
func closeEventsQuietly(dbms *database.DatabaseManager, anomalies []quietlyResolvedAnomaly) {
	now := time.Now().UTC()
	for _, a := range anomalies {
		if _, err := dbms.Db.Exec(`
			UPDATE events SET status = 'RESOLVED', ends_at = GREATEST($4::timestamp, starts_at)
			WHERE tenant = $1 AND cloud_account_id = $2 AND finding_id = $3 AND status = 'FIRING'
		`, a.Tenant, a.AccountID, a.ID, now); err != nil {
			slog.Error("spend-anomaly: failed to close event", "error", err, "anomaly", a.ID)
		}
	}
}

// UpdateSpendAnomalyStatus records a person's decision on an open or stale
// spend anomaly. "accepted" (Expected) resolves it with the reason and who gave
// it; the baseline for its account or service then restarts from the day it
// began (acceptedFloorCTE). Accepting a service anomaly also resolves the
// account anomaly whose jump it explained, once no other service anomaly that
// explained it is still open.
func UpdateSpendAnomalyStatus(ctx *security.RequestContext, req UpdateSpendAnomalyStatusRequest) (*UpdateSpendAnomalyStatusResponse, error) {
	reason := strings.TrimSpace(req.Reason)
	switch {
	case req.Status != spendResolutionAccepted:
		return nil, fmt.Errorf("%w: status must be %q", ErrInvalidSpendAnomalyRequest, spendResolutionAccepted)
	case uuid.Validate(req.AnomalyId) != nil:
		return nil, fmt.Errorf("%w: anomaly_id must be a UUID", ErrInvalidSpendAnomalyRequest)
	case reason == "":
		return nil, fmt.Errorf("%w: a reason is required", ErrInvalidSpendAnomalyRequest)
	case utf8.RuneCountInString(reason) > maxAcceptReasonLen:
		return nil, fmt.Errorf("%w: the reason may be at most %d characters", ErrInvalidSpendAnomalyRequest, maxAcceptReasonLen)
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	sc := ctx.GetSecurityContext()

	var oa OpenSpendAnomaly
	err = dbms.Db.Get(&oa, `
		SELECT id, tenant, account_id, name, namespace, anomaly_type, anomaly_status, reference_value, current_value
		FROM anomaly
		WHERE id = $1 AND tenant = $2 AND anomaly_type IN ($3, $4)
	`, req.AnomalyId, sc.GetTenantId(), string(MetricAnomolyTypeCloudSpendAccount), string(MetricAnomolyTypeCloudSpendService))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSpendAnomalyNotFound
	}
	if err != nil {
		return nil, err
	}
	if !sc.CanAccessAccount(oa.AccountID, security.SecurityAccessTypeUpdate) {
		return nil, ErrSpendAnomalyForbidden
	}
	if oa.AnomalyStatus != string(SpendAnomalyStatusOpen) && oa.AnomalyStatus != string(SpendAnomalyStatusStale) {
		return nil, ErrSpendAnomalyNotOpen
	}
	oa.ParseReferenceValue()

	now := time.Now().UTC()
	acceptance := map[string]any{
		"anomaly_status": string(SpendAnomalyStatusResolved),
		"resolution":     spendResolutionAccepted,
		"accepted_by":    sc.GetUserId(),
		"accepted_at":    now.Format(time.RFC3339),
		"accept_reason":  reason,
		"end_date":       now.Format("2006-01-02"),
	}
	acceptanceJSON, err := json.Marshal(acceptance)
	if err != nil {
		return nil, err
	}
	acceptance["accepted_with"] = oa.ID
	linkedJSON, err := json.Marshal(acceptance)
	if err != nil {
		return nil, err
	}

	tx, err := dbms.Db.Beginx()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the account anomalies this service explained before anything else, so
	// two of their services accepted at once run one after the other: the second
	// then sees the first resolved and closes the account anomaly.
	if oa.AnomalyType == MetricAnomolyTypeCloudSpendService {
		var locked []string
		if err := tx.Select(&locked, `
			SELECT id::text FROM anomaly
			WHERE account_id = $1 AND anomaly_type = $2 AND anomaly_status IN ($3, $4)
			  AND reference_value->'explained_by' @> jsonb_build_array($5::text)
			FOR UPDATE
		`, oa.AccountID, string(MetricAnomolyTypeCloudSpendAccount),
			string(SpendAnomalyStatusOpen), string(SpendAnomalyStatusStale), oa.ID); err != nil {
			return nil, err
		}
	}

	res, err := tx.Exec(`
		UPDATE anomaly SET anomaly_status = $1, reference_value = reference_value || $2::jsonb
		WHERE id = $3 AND anomaly_status IN ($4, $5)
	`, string(SpendAnomalyStatusResolved), string(acceptanceJSON), oa.ID,
		string(SpendAnomalyStatusOpen), string(SpendAnomalyStatusStale))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrSpendAnomalyNotOpen
	}

	// An account anomaly closes with the last of the service anomalies that
	// explained it: while another is still open, part of its jump is unexplained.
	alsoClosed := []string{}
	if oa.AnomalyType == MetricAnomolyTypeCloudSpendService {
		if err := tx.Select(&alsoClosed, `
			UPDATE anomaly acc SET anomaly_status = $1, reference_value = acc.reference_value || $2::jsonb
			WHERE acc.account_id = $3 AND acc.anomaly_type = $4 AND acc.anomaly_status IN ($5, $6)
			  AND acc.reference_value->'explained_by' @> jsonb_build_array($7::text)
			  AND NOT EXISTS (
			      SELECT 1 FROM anomaly s
			      WHERE s.id IN (SELECT jsonb_array_elements_text(acc.reference_value->'explained_by')::uuid)
			        AND s.anomaly_status IN ($5, $6))
			RETURNING acc.id::text
		`, string(SpendAnomalyStatusResolved), string(linkedJSON), oa.AccountID,
			string(MetricAnomolyTypeCloudSpendAccount), string(SpendAnomalyStatusOpen), string(SpendAnomalyStatusStale), oa.ID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	// The linked account anomalies raised no event (their jump was this
	// service's), so only this anomaly's event closes.
	if !oa.EventSuppressed {
		var acc struct {
			Name     string `db:"account_name"`
			Provider string `db:"cloud_provider"`
		}
		if err := dbms.Db.Get(&acc, `SELECT account_name, cloud_provider FROM cloud_accounts WHERE id = $1`, oa.AccountID); err != nil {
			slog.Warn("spend-anomaly: account not found for the expected event; using the anomaly's names", "error", err, "account", oa.AccountID)
			acc.Name = oa.Name
		}
		cfg := getSpendAnomalyConfig(ctx, oa.Tenant)
		cfg.CurrencySymbol = getAccountCurrencySymbol(dbms, oa.AccountID)
		resolveAnomalyEvent(dbms, oa, acc.Name, acc.Provider, oa.AccountID, now, reason, cfg)
	}

	return &UpdateSpendAnomalyStatusResponse{
		AnomalyId:  oa.ID,
		Status:     spendResolutionAccepted,
		AlsoClosed: alsoClosed,
	}, nil
}
