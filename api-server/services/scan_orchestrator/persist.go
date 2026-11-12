package scan_orchestrator

import (
	"fmt"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/internal/database/pgbatch"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// Persist archives the previous run's recommendations for (account_id, category,
// rule_name) and UPSERTs the new ones. Mirrors the collector's
// archive_existing_with_rules + upsert_recommendations pattern
// (event_handler.py:1831-1832, 1950-1961) so the UI's open/archive transitions
// behave identically to the legacy path.
//
// Empty `recs` is a valid input — it archives the rule's open rows, which is
// the correct behaviour for "scan succeeded, found nothing".
func Persist(ctx *security.RequestContext, account ScanAccount, scannerName string, recs []Recommendation) error {
	scanner, ok := ScannerCatalog[scannerName]
	if !ok {
		return fmt.Errorf("scan_orchestrator.Persist: unknown scanner %q", scannerName)
	}

	// Every archive/upsert below is scoped by tenant_id + cloud_account_id. Fail
	// fast on empty identifiers rather than run queries with blank scoping keys —
	// a bad upstream caller shouldn't reach the DB with an empty tenant/account.
	if account.TenantID == "" || account.AccountID == "" {
		return fmt.Errorf("scan_orchestrator.Persist: tenant_id and account_id are required (scanner=%s)", scannerName)
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("scan_orchestrator.Persist: db: %w", err)
	}

	// Dedupe by conflict tuple before opening the transaction — pure, no DB
	// dependency. Some scanners (notably trivy_cis) emit the same (check,
	// class, target) finding multiple times in one report; the UPSERT below
	// would otherwise fail with "ON CONFLICT DO UPDATE command cannot affect
	// row a second time". Mirrors the collector's dedup_recommendations
	// (event_handler.py:1963-1979) — keep the first occurrence, drop later
	// ones with the same conflict key.
	recs = dedupeByConflictKey(recs)

	// The shared vulnerabilities rows are upserted in their own transaction.
	// ON CONFLICT locks every conflicting row until commit, and these rows are
	// shared by every image with the same CVE, so holding them through the
	// archive + recommendation upsert below made concurrent scans queue for
	// minutes. The upsert is idempotent, so committing it separately is safe:
	// if the second transaction fails, the rows are simply reused next scan.
	var vulnIDs map[string]string
	if vulnRows := collectVulnerabilityRows(recs); len(vulnRows) > 0 {
		if _, err := dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
			var err error
			vulnIDs, err = models.UpsertVulnerabilities(tx, vulnRows)
			return nil, err
		}); err != nil {
			return fmt.Errorf("upsert vulnerabilities: %w", err)
		}
	}

	_, err = dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		if err := persistArchive(tx, ctx, account, scannerName, scanner, recs); err != nil {
			return nil, err
		}

		if len(recs) == 0 {
			ctx.GetLogger().Info("scan_orchestrator: no recommendations to upsert (rules archived)",
				"scanner", scannerName, "account_id", account.AccountID)
			return nil, nil
		}

		if scannerName == "popeye_scan" {
			if err := linkPopeyeResources(tx, account, recs); err != nil {
				return nil, err
			}
		}

		if err := persistUpsertRecommendations(tx, recs, vulnIDs); err != nil {
			if pgErr, ok := err.(*pq.Error); ok {
				ctx.GetLogger().Error("scan_orchestrator: upsert pg error",
					"scanner", scannerName, "constraint", pgErr.Constraint, "detail", pgErr.Detail, "error", err)
			}
			return nil, fmt.Errorf("upsert recommendations: %w", err)
		}
		return nil, nil
	})
	if err != nil {
		return err
	}
	if len(recs) > 0 {
		ctx.GetLogger().Info("scan_orchestrator: persisted",
			"scanner", scannerName, "account_id", account.AccountID, "rows", len(recs))
	}
	UpsertScheduleJobState(ctx, account, scannerName)
	return nil
}

// persistArchive runs the archive step (see the scanner-shape comment on
// Persist above), scoped by tx so it commits/rolls back with the upsert.
func persistArchive(tx *sqlx.Tx, ctx *security.RequestContext, account ScanAccount, scannerName string, scanner Scanner, recs []Recommendation) error {
	// Archive previous run's rows so resources that disappear from the new
	// scan transition Open → Archive. Two shapes here:
	//
	//   1. Most scanners write under a single (category, rule_name) tuple — we
	//      can archive by exact match. archiveKeys collects them: always
	//      include the scanner's primary tuple (so empty scans still clear
	//      yesterday's rows) plus every distinct tuple in `recs`.
	//   2. popeye writes per-linter rule_names ("deployments_misconfigurations",
	//      "clusterroles_misconfigurations", ...). Exact-match archive can't
	//      cover all of them up-front, so we archive by LIKE pattern instead.
	//      The bare "misconfigurations" is matched too: the LIKE needs a
	//      character before "_misconfigurations", and this scanner is the only
	//      remaining owner of rows written under the bare name.
	//
	// Every archive below tombstones status = 'Open' rows ONLY. Open is the sole
	// scanner-owned live state; the archive must never overwrite a user-owned
	// state (Dismissed/snoozed, InProgress, Closed). A rescan of a still-present
	// finding resurrects Open below via the upsert; a user decision must survive
	// it. Pairs with the CASE guard on the upsert's status column.
	switch scannerName {
	case "popeye_scan":
		_, err := tx.Exec(
			`UPDATE recommendation SET status = 'Archive', updated_at = $1
			 WHERE tenant_id = $2 AND cloud_account_id = $3 AND category = 'Configuration'
			   AND (rule_name LIKE '%\_misconfigurations' OR rule_name = 'misconfigurations') AND status = 'Open'`,
			time.Now(), account.TenantID, account.AccountID,
		)
		if err != nil {
			ctx.GetLogger().Error("scan_orchestrator: popeye archive failed",
				"account_id", account.AccountID, "error", err)
			return fmt.Errorf("archive popeye misconfigurations: %w", err)
		}
	case "image_scanner":
		// image_scanner runs once PER IMAGE — archiving the whole (Security,
		// image_scan) rule (the generic branch below) would flip every OTHER
		// image's open rows to Archive on each call, leaving only the last image
		// scanned in a cycle visible in the UI. Scope the archive to THIS image,
		// keyed on the image_name the parser embeds. account.TargetImage is the
		// image being scanned; rides idx_recommendation_image_scan_account_image_name.
		// Empty TargetImage matches no rows (image_name is never "") — a safe no-op.
		//
		// Do NOT narrow this with `account_object_id IS NOT NULL` to court an index:
		// V733's index carried that predicate, which is why this statement could not
		// use it at all (the planner can't prove an unasserted predicate) and fell
		// back to scanning every image_scan row in the account, detoasting the
		// recommendation JSONB per row to evaluate image_name as a filter. V902
		// widened the index instead — adding the predicate here would leave rows with
		// a NULL account_object_id permanently un-archived. That is not hypothetical:
		// dev carries one such row today, status 'Open', which the narrowed form
		// would strand forever.
		//
		// rule_name is spelled as a literal rather than bound so the planner can
		// prove the second conjunct of V902's partial predicate (category='Security'
		// AND rule_name='image_scan') without depending on plan type. With
		// `rule_name = $4` the proof needs a CUSTOM plan; lib/pq issues unnamed
		// prepared statements, which Postgres does plan with the actual values, so
		// it works today — but a move to a driver with statement caching (pgx) or a
		// named statement would silently fall back to a generic plan and lose the
		// index again. Verified: under force_generic_plan the planner drops to
		// idx_recommendation_tenant_account_status and filters image_name post-scan.
		// The literal is a no-op on the result set — this branch runs only for
		// image_scanner, whose RuleName is the ImageScanRuleName constant.
		//
		// Only findings that vanished from this scan are archived. Archiving every
		// Open row and letting the upsert reopen the survivors rewrote each finding
		// twice per scan, and left the upsert nothing it could skip. A row with a
		// NULL account_object_id can never be in the keep-set, so it stays
		// archivable (see above).
		keep := make([]string, 0, len(recs))
		for _, r := range recs {
			if r.AccountObjectID != "" {
				keep = append(keep, r.AccountObjectID)
			}
		}
		_, err := tx.Exec(
			`UPDATE recommendation SET status = 'Archive', updated_at = $1
			 WHERE tenant_id = $2 AND cloud_account_id = $3 AND category = 'Security'
			   AND rule_name = 'image_scan' AND recommendation->>'image_name' = $4 AND status = 'Open'
			   AND (account_object_id IS NULL OR NOT (account_object_id = ANY($5)))`,
			time.Now(), account.TenantID, account.AccountID, account.TargetImage, pq.Array(keep),
		)
		if err != nil {
			ctx.GetLogger().Error("scan_orchestrator: image_scan archive failed",
				"account_id", account.AccountID, "image", account.TargetImage, "error", err)
			return fmt.Errorf("archive image_scan for %q: %w", account.TargetImage, err)
		}
	default:
		type archiveKey struct{ category, ruleName string }
		archiveKeys := map[archiveKey]struct{}{
			{category: scanner.RuleName, ruleName: scanner.RuleName}: {},
		}
		for _, r := range recs {
			archiveKeys[archiveKey{category: r.Category, ruleName: r.RuleName}] = struct{}{}
		}
		for k := range archiveKeys {
			_, err := tx.Exec(
				`UPDATE recommendation SET status = 'Archive', updated_at = $1
				 WHERE tenant_id = $2 AND cloud_account_id = $3 AND category = $4 AND rule_name = $5 AND status = 'Open'`,
				time.Now(), account.TenantID, account.AccountID, k.category, k.ruleName,
			)
			if err != nil {
				ctx.GetLogger().Error("scan_orchestrator: archive failed",
					"scanner", scannerName, "category", k.category, "rule_name", k.ruleName, "error", err)
				return fmt.Errorf("archive existing %s/%s: %w", k.category, k.ruleName, err)
			}
		}
	}
	return nil
}

// collectVulnerabilityRows extracts the non-nil Vulnerability from each rec,
// for image_scanner's rows (every other scanner leaves it nil).
func collectVulnerabilityRows(recs []Recommendation) []models.Vulnerability {
	vulnRows := make([]models.Vulnerability, 0, len(recs))
	for _, r := range recs {
		if r.Vulnerability != nil {
			vulnRows = append(vulnRows, *r.Vulnerability)
		}
	}
	return vulnRows
}

// persistUpsertRecommendations UPSERTs recs, batched under Postgres's
// bind-parameter limit (a single image can carry thousands of CVEs). Shares its shape
// with recommendation.upsertRecommendationData; the on-conflict tuple is the
// recommendation table's unique index on
// (rule_name, cloud_account_id, resource_id, category, account_object_id).
//
// The status column is guarded by a CASE (below): a re-scan may move a row
// between the scanner-owned Open/Archive states, but never OUT of a
// user-owned state (Dismissed/snoozed, InProgress, Closed). Without it a
// rescan reopened a finding the user had dismissed. Matches the legacy
// collector's upsert (event_handler.py upsert_recommendations).
//
// vulnIDs maps models.VulnerabilityKey(...) to the upserted vulnerabilities
// row's id; rows whose Vulnerability is nil (every non-image_scanner rec) get
// vulnerability_id = NULL.
func persistUpsertRecommendations(tx *sqlx.Tx, recs []Recommendation, vulnIDs map[string]string) error {
	now := time.Now()
	rows := make([]map[string]any, 0, len(recs))
	for _, r := range recs {
		var vulnerabilityID any
		if r.Vulnerability != nil {
			key := models.VulnerabilityKey(r.Vulnerability.Source, r.Vulnerability.VulnId,
				r.Vulnerability.PackageName, r.Vulnerability.PackageArch)
			id, ok := vulnIDs[key]
			if !ok {
				// Storing NULL here would overwrite the finding's existing link
				// on every rescan; fail the scan instead so it is visible.
				return fmt.Errorf("no vulnerability id for %s (finding %s)", key, r.AccountObjectID)
			}
			vulnerabilityID = id
		}
		row := map[string]any{
			"status":                 r.Status,
			"tenant_id":              r.TenantID,
			"cloud_account_id":       r.CloudAccountID,
			"recommendation":         r.Recommendation,
			"severity":               r.Severity,
			"category":               r.Category,
			"rule_name":              r.RuleName,
			"estimated_savings":      0,
			"recommendation_action":  r.RecommendationAction,
			"resource_id":            nullIfEmpty(r.ResourceID),
			"account_object_id":      r.AccountObjectID,
			"updated_at":             now,
			"finops_score":           0,
			"finops_band":            "",
			"finops_score_breakdown": "{}",
			"vulnerability_id":       vulnerabilityID,
		}
		// finops_score / finops_band / finops_score_breakdown are inserted as zero
		// values and filled by the score-recompute crons — computing them inline
		// would create an import cycle with services/recommendation. They are NOT
		// in the ON CONFLICT update below: overwriting on re-scan wiped real
		// scores back to zero until the next cron pass.
		rows = append(rows, row)
	}

	return pgbatch.NamedExec(tx,
		`INSERT INTO recommendation
		   (status, tenant_id, cloud_account_id, recommendation, severity, category, rule_name,
		    estimated_savings, recommendation_action, resource_id, account_object_id, updated_at,
		    finops_score, finops_band, finops_score_breakdown, vulnerability_id)
		 VALUES
		   (:status, :tenant_id, :cloud_account_id, :recommendation, :severity, :category, :rule_name,
		    :estimated_savings, :recommendation_action, :resource_id, :account_object_id, :updated_at,
		    :finops_score, :finops_band, :finops_score_breakdown, :vulnerability_id)
		 ON CONFLICT (rule_name, cloud_account_id, resource_id, category, account_object_id)
		 DO UPDATE SET recommendation = EXCLUDED.recommendation,
		               status = CASE WHEN recommendation.status NOT IN ('Open', 'Archive')
		                             THEN recommendation.status ELSE EXCLUDED.status END,
		               updated_at = EXCLUDED.updated_at,
		               estimated_savings = EXCLUDED.estimated_savings,
		               severity = EXCLUDED.severity,
		               recommendation_action = EXCLUDED.recommendation_action,
		               vulnerability_id = EXCLUDED.vulnerability_id
		 WHERE (recommendation.recommendation, recommendation.estimated_savings, recommendation.severity,
		        recommendation.recommendation_action, recommendation.vulnerability_id,
		        recommendation.status)
		       IS DISTINCT FROM
		       (EXCLUDED.recommendation, EXCLUDED.estimated_savings, EXCLUDED.severity,
		        EXCLUDED.recommendation_action, EXCLUDED.vulnerability_id,
		        CASE WHEN recommendation.status NOT IN ('Open', 'Archive')
		             THEN recommendation.status ELSE EXCLUDED.status END)`,
		rows,
	)
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// dedupeByConflictKey returns recs with duplicates by the recommendation
// table's unique conflict tuple removed (first occurrence kept). The tuple is
// (rule_name, cloud_account_id, resource_id, category, account_object_id) —
// matches the unique index recommendation_cloud_account_id_rule_name_resource_id_category_.
func dedupeByConflictKey(recs []Recommendation) []Recommendation {
	type key struct {
		ruleName, accountID, resourceID, category, objectID string
	}
	seen := make(map[key]struct{}, len(recs))
	out := make([]Recommendation, 0, len(recs))
	for _, r := range recs {
		k := key{r.RuleName, r.CloudAccountID, r.ResourceID, r.Category, r.AccountObjectID}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, r)
	}
	return out
}
