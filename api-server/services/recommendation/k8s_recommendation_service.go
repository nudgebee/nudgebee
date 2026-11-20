package recommendation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/account"
	"nudgebee/services/common"
	"nudgebee/services/integrations"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/internal/database/pgbatch"
	"nudgebee/services/ml"
	"nudgebee/services/observability"
	"nudgebee/services/scan_orchestrator"
	"nudgebee/services/security"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

const abandonedResourceNetworkThresholdDefault = 5000
const abandonedResourceObservationPeriodDaysDefault = 7

var runningAccountJobs = map[string]string{}
var runningAccountJobsMu sync.Mutex

// tryStartAccountJob registers an in-flight job under key, returning false if one is already
// running for that key. Access to runningAccountJobs is serialized to avoid concurrent map
// access from the per-account cron loop and the on-demand job goroutines.
func tryStartAccountJob(key, label string) bool {
	runningAccountJobsMu.Lock()
	defer runningAccountJobsMu.Unlock()
	if _, ok := runningAccountJobs[key]; ok {
		return false
	}
	runningAccountJobs[key] = label
	return true
}

// finishAccountJob clears an in-flight job previously registered by tryStartAccountJob.
func finishAccountJob(key string) {
	runningAccountJobsMu.Lock()
	delete(runningAccountJobs, key)
	runningAccountJobsMu.Unlock()
}

// clearRecommendationData archives a producer's Open rows, except those whose
// account_object_id is in keepObjectIds. IS NOT TRUE keeps a nil keep-set, or a row
// with no object id, archivable: either makes the comparison NULL.
func clearRecommendationData(ctx *security.RequestContext, tx *sqlx.Tx, accountId string, category string, ruleName string, keepObjectIds []string) error {
	_, err := tx.Exec(` update recommendation
	set
		status = $1
	where
		cloud_account_id = $2
		and category = $3
		and rule_name = $4
		and status = $5
		and (account_object_id = any($6)) is not true`, models.RecommendationStatusArchive, accountId, category, ruleName, models.RecommendationStatusOpen, pq.Array(keepObjectIds))
	if err != nil {
		ctx.GetLogger().Error("error clearing recommendation data", "error", err)
		return err
	}

	return nil
}

// replaceRecommendationData swaps a producer's Open rows for a fresh scan in one
// transaction, so a failed write leaves the old rows in place. Call it only once
// every read has succeeded: empty data means the scan found nothing, and the rows
// are archived. keepObjectIds names objects the scan could not read, whose rows
// stay as they are.
func replaceRecommendationData(ctx *security.RequestContext, dbms *database.DatabaseManager, accountId string, category string, ruleName string, data []map[string]any, keepObjectIds []string) error {
	_, err := dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		if err := clearRecommendationData(ctx, tx, accountId, category, ruleName, keepObjectIds); err != nil {
			return nil, err
		}
		return nil, upsertRecommendationData(ctx, tx, accountId, data)
	})
	return err
}

// archiveRecommendationsForInactiveResources archives Open recommendations whose
// target resource has been marked inactive (deleted from the cluster/cloud). The
// per-producer clear-then-upsert cycle normally retires stale rows, but it only
// runs for accounts whose agent connected within the last day — an account whose
// agent goes away keeps its last batch of recommendations Open forever. This sweep
// runs across all accounts, outside that gate, so recommendations for dead
// resources are retired regardless of agent connectivity. InProgress rows are
// deliberately left alone: they may have an in-flight resolution attached.
func archiveRecommendationsForInactiveResources(ctx *security.RequestContext, dbms *database.DatabaseManager) error {
	res, err := dbms.Db.Exec(`update recommendation r
	set
		status = $1
	from cloud_resourses cr
	where
		cr.id = r.resource_id
		and cr.is_active = false
		and r.status = $2`, models.RecommendationStatusArchive, models.RecommendationStatusOpen)
	if err != nil {
		ctx.GetLogger().Error("error archiving recommendations for inactive resources", "error", err)
		return err
	}
	if count, err := res.RowsAffected(); err == nil && count > 0 {
		ctx.GetLogger().Info("archived recommendations for inactive resources", "count", count)
	}

	return nil
}

// archiveRecommendationsForDisabledAccounts archives Open recommendations on
// accounts that are no longer active. Every producer selects only active
// accounts, so a disabled account never runs the per-account archive step again
// and its last batch would stay Open forever; its resources also keep
// is_active = true, so archiveRecommendationsForInactiveResources misses them.
// Re-enabling needs no counterpart here: the producers' upsert moves a re-emitted
// Archive row back to Open. InProgress, Assigned, Closed and Dismissed rows are
// left alone.
func archiveRecommendationsForDisabledAccounts(ctx *security.RequestContext, dbms *database.DatabaseManager) error {
	count, err := archiveOpenRecommendationsOnDisabledAccounts(ctx.GetContext(), dbms.Db, "recommendation", "cloud_accounts")
	if count > 0 {
		ctx.GetLogger().Info("archived recommendations for disabled accounts", "count", count)
	}
	return err
}

// archiveOpenRecommendationsOnDisabledAccounts runs one UPDATE per account so
// each statement's row locks are bounded by a single account's backlog, rather
// than one transaction over every disabled account's rows at once. A failure on
// one account does not stop the others.
func archiveOpenRecommendationsOnDisabledAccounts(ctx context.Context, db *sqlx.DB, recommendationTable, accountTable string) (int64, error) {
	var accountIds []string
	err := db.SelectContext(ctx, &accountIds, fmt.Sprintf(`select ca.id::text
		from %[2]s ca
		where ca.status <> 'active'
		  and exists (select 1 from %[1]s r where r.cloud_account_id = ca.id and r.status = $1)`,
		recommendationTable, accountTable), models.RecommendationStatusOpen)
	if err != nil {
		return 0, fmt.Errorf("list disabled accounts with open recommendations: %w", err)
	}

	var archived int64
	var errs []error
	for _, accountId := range accountIds {
		res, err := db.ExecContext(ctx, fmt.Sprintf(`update %s set status = $1 where cloud_account_id = $2 and status = $3`, recommendationTable),
			models.RecommendationStatusArchive, accountId, models.RecommendationStatusOpen)
		if err != nil {
			errs = append(errs, fmt.Errorf("archive recommendations for account %s: %w", accountId, err))
			continue
		}
		if count, err := res.RowsAffected(); err == nil {
			archived += count
		}
	}
	return archived, errors.Join(errs...)
}

// deadAgentAccountDays is how long a Kubernetes account's agent must have been
// gone before its recommendations are retired. Long enough that an agent upgrade,
// a cluster maintenance window or a holiday shutdown never trips it.
const deadAgentAccountDays = 30

// deadAgentArchiveRunLimit caps rows archived per sweep. The first run on a large
// estate has millions of rows to retire; the retention job deletes Archive rows
// 30 days after their last update at 100k per run, so a larger pass would hand it
// a backlog it cannot clear for weeks. Matching its rate keeps it level.
const deadAgentArchiveRunLimit = 100000

// deadAgentArchiveBatch bounds one UPDATE's row locks and WAL.
const deadAgentArchiveBatch = 20000

// archiveRecommendationsForDeadAgentAccounts retires Open recommendations on
// Kubernetes accounts that are still enabled but whose agent has not been alive
// for deadAgentAccountDays. Producers only run for accounts with a live agent, so
// such an account's last batch would otherwise stay Open forever; the account is
// enabled, so archiveRecommendationsForDisabledAccounts skips it, and its frozen
// inventory stays active, so archiveRecommendationsForInactiveResources does too.
//
// A dead agent means the cluster is unobserved, not that its problems are fixed.
// Archive is still the right state: nothing we can show for it is current, and if
// the agent comes back the producers' upsert re-opens whatever is still true.
func archiveRecommendationsForDeadAgentAccounts(ctx *security.RequestContext, dbms *database.DatabaseManager) error {
	archived, exhausted, err := archiveOpenRecommendationsOnDeadAgentAccounts(ctx.GetContext(), dbms.Db,
		"recommendation", "cloud_accounts", "agent", deadAgentAccountDays, deadAgentArchiveRunLimit, deadAgentArchiveBatch)
	if archived > 0 || exhausted {
		ctx.GetLogger().Info("archived recommendations for accounts with a dead agent",
			"count", archived, "run_limit_reached", exhausted)
	}
	return err
}

// archiveOpenRecommendationsOnDeadAgentAccounts archives Open rows of dead-agent
// accounts, one account and one batch at a time, until runLimit rows are archived.
// It reports whether the limit stopped it, in which case the next run continues:
// archived rows leave the Open set, so each run starts on what is left.
//
// An account with no agent row at all counts once it is older than the window,
// which also keeps a newly added account safe while its agent is being installed.
func archiveOpenRecommendationsOnDeadAgentAccounts(ctx context.Context, db *sqlx.DB, recommendationTable, accountTable, agentTable string, days, runLimit, batch int) (int64, bool, error) {
	var accountIds []string
	err := db.SelectContext(ctx, &accountIds, fmt.Sprintf(`select ca.id::text
		from %[2]s ca
		where ca.status = 'active'
		  and ca.account_type = 'kubernetes'
		  and ca.created_at < now() - make_interval(days => $1)
		  and not exists (select 1 from %[3]s a
			where a.cloud_account_id = ca.id and %[4]s > now() - make_interval(days => $1))
		  and exists (select 1 from %[1]s r where r.cloud_account_id = ca.id and r.status = $2)`,
		recommendationTable, accountTable, agentTable, database.AgentLastAlive), days, models.RecommendationStatusOpen)
	if err != nil {
		return 0, false, fmt.Errorf("list dead-agent accounts with open recommendations: %w", err)
	}

	update := fmt.Sprintf(`update %[1]s set status = $1
		where id in (select id from %[1]s where cloud_account_id = $2 and status = $3 limit $4)
		  and status = $3`, recommendationTable)
	var archived int64
	var errs []error
	for _, accountId := range accountIds {
		for {
			if archived >= int64(runLimit) {
				return archived, true, errors.Join(errs...)
			}
			res, err := db.ExecContext(ctx, update, models.RecommendationStatusArchive, accountId,
				models.RecommendationStatusOpen, min(int64(batch), int64(runLimit)-archived))
			if err != nil {
				errs = append(errs, fmt.Errorf("archive recommendations for dead-agent account %s: %w", accountId, err))
				break
			}
			count, err := res.RowsAffected()
			if err != nil {
				errs = append(errs, fmt.Errorf("archive recommendations for dead-agent account %s: %w", accountId, err))
				break
			}
			archived += count
			if count < int64(batch) {
				break
			}
		}
	}
	return archived, archived >= int64(runLimit), errors.Join(errs...)
}

// upsertRecommendationData UPSERTs a producer's rows. The status column is
// guarded by a CASE: a re-scan may move a row between the scanner-owned
// Open/Archive states, but never out of a user-owned one (Dismissed/snoozed,
// InProgress, Closed). Without it a re-scan reopened findings the user had
// dismissed. clearRecommendationData tombstones Open rows only, which is the
// other half of the same invariant; retiring user-owned rows whose resource is
// gone belongs to archiveRecommendationsForInactiveResources, not to this path.
func upsertRecommendationData(ctx *security.RequestContext, tx *sqlx.Tx, accountId string, data []map[string]any) error {
	if len(data) == 0 {
		return nil
	}
	// Compute finops score for the INSERT case only. On conflict finops_* are
	// deliberately not overwritten: this path scores recency from now(), which
	// inflated re-upserted old rows until the next cron pass. The daily recompute
	// cron owns score refresh for existing rows.
	for _, d := range data {
		ComputeAndSetFinOpsScoreFields(d)
	}
	err := pgbatch.NamedExec(tx, ` INSERT INTO recommendation
		(status, tenant_id, cloud_account_id, recommendation, severity, category, rule_name, estimated_savings, recommendation_action, resource_id, account_object_id, updated_at, finops_score, finops_band, finops_score_breakdown)
		values (:status, :tenant_id, :cloud_account_id, :recommendation, :severity, :category, :rule_name, :estimated_savings, :recommendation_action, :resource_id, :account_object_id, :updated_at, :finops_score, :finops_band, :finops_score_breakdown)
		ON CONFLICT (rule_name, cloud_account_id, resource_id, category, account_object_id)
		DO UPDATE SET recommendation = (EXCLUDED.recommendation),
		              status = CASE WHEN recommendation.status NOT IN ('Open', 'Archive')
		                            THEN recommendation.status ELSE EXCLUDED.status END,
		              updated_at = (EXCLUDED.updated_at), estimated_savings = (EXCLUDED.estimated_savings) `, data)
	if err != nil {
		ctx.GetLogger().Error("error upserting recommendation data", "error", err)
		return err
	}
	return nil
}

func processAbandonedRecommendations(ctx *security.RequestContext, accountId string, dbms *database.DatabaseManager) error {
	runningAccountJobsKey := fmt.Sprintf("abanadoned_resource:%s", accountId)
	if !tryStartAccountJob(runningAccountJobsKey, "abanadoned_resource") {
		ctx.GetLogger().Info("job already running for account", "account_id", accountId)
		return nil
	}
	t0 := time.Now()
	defer func() {
		finishAccountJob(runningAccountJobsKey)
		ctx.GetLogger().Info("processAbandonedRecommendations", "time", time.Since(t0))
	}()
	recommendationName := "abandoned_resource"

	settings, err := getAbandonedResourceSettings(ctx, dbms, accountId)
	if err != nil {
		ctx.GetLogger().Error("error getting abandoned resource settings", "error", err)
		return err
	}
	networkThreshold := settings.NetworkThreshold
	observationPeriodDays := settings.ObservationDays

	ctx.GetLogger().Info("Processing abandoned recommendations", "account_id", accountId)

	// Network traffic is fetched live from the account's configured metrics provider (Prometheus,
	// Datadog, Chronosphere, ...) rather than read from the cloud_resource_metrics table, which is
	// populated by a separate ETL that can silently go stale and yield false "no abandoned" results.
	abandonedResources, unread, err := findAbandonedWorkloads(ctx, dbms, accountId, observationPeriodDays, networkThreshold)
	if err != nil {
		ctx.GetLogger().Error("error finding abandoned workloads", "error", err, "account_id", accountId)
		return err
	}

	if len(abandonedResources) == 0 {
		ctx.GetLogger().Info("No abandoned resources found", "account_id", accountId)
	}

	recommendations := make([]map[string]any, 0)
	for _, row := range abandonedResources {
		cloudResourceId := row["cloud_resource_id"].(string)
		avgRate := row["avg_rate"].(float64)
		amount := row["amount"].(float64)
		r := map[string]any{
			"message":   fmt.Sprintf("network traffic %f in last %d days is less than threshold %d", avgRate, observationPeriodDays, networkThreshold),
			"traffic":   avgRate,
			"threshold": networkThreshold,
			"window":    fmt.Sprintf("%d DAY", observationPeriodDays),
		}
		jsonStr, err := common.MarshalJson(r)
		if err != nil {
			ctx.GetLogger().Error("error marshalling recommendation", "error", err)
			return err
		}

		recommendation := map[string]any{
			"tenant_id":             row["tenant_id"].(string),
			"recommendation":        string(jsonStr),
			"cloud_account_id":      accountId,
			"resource_id":           cloudResourceId,
			"category":              "RightSizing",
			"rule_name":             recommendationName,
			"severity":              "Medium",
			"estimated_savings":     amount * 30,
			"account_object_id":     cloudResourceId,
			"status":                models.RecommendationStatusOpen,
			"recommendation_action": "Modify",
			"updated_at":            time.Now().UTC(),
		}
		recommendations = append(recommendations, recommendation)
	}

	err = replaceRecommendationData(ctx, dbms, accountId, "RightSizing", recommendationName, recommendations, unread)
	if err != nil {
		ctx.GetLogger().Error("error refreshing abandoned resource recommendations", "error", err)
		return err
	}

	return nil
}

// spotNodeExcluded keeps pods whose node (alias intnc) is not spot. The k8s
// collector normalises the node's capacity type into k8s_nodes.node_type from
// the Karpenter, EKS, AKS, GKE and spot.io labels, so this reads that column
// rather than re-deriving it from a subset of the labels.
const spotNodeExcluded = `coalesce(lower(intnc.node_type), 'on-demand') != 'spot'`

// spotSavingsRate is the share of on-demand cost a move to spot is expected to
// save. Providers advertise up to 90%; AWS spot prices for the instance types in
// use average about 62%, so the estimate uses a flat 60% on every cloud.
const spotSavingsRate = "0.6"

// spotEligibleWorkloadsQuery selects long-running workloads (Deployment/
// ReplicaSet/Rollout) whose currently-running pods sit on non-spot nodes and
// are therefore candidates for moving to spot. Terminated/non-running pods are
// excluded via `cr.status = 'Running'` so they neither pollute the node/cost
// aggregation nor surface workloads whose only on-demand association came from
// a dead pod. Bind param $1 is the cloud account id.
//
// estimated_saving is the average full-day pod spend over the last 30 days,
// times the workload's running pods on non-spot nodes, times 30 days, times
// spotSavingsRate. The pod count is count(distinct) because the spends join
// repeats each pod row. Pricing is averaged per instance type and region in a
// lateral subquery, so a type with several pricing rows does not weigh its pods'
// spend more than others in the average. A workload with no spend in the window
// gets NULL (not estimated), not 0.
const spotEligibleWorkloadsQuery = `select cr2.cloud_account_id::varchar , cr2.cloud_resource_id::varchar, cr2."name" as controller_name, cr2.namespace as namespace, cr2.kind as type, avg(s.amount) * count(distinct cr.cloud_resource_id) * 30 * ` + spotSavingsRate + ` as "estimated_saving", max(cr2.meta ->> 'total_pods'::text) as "total_pods", string_agg(distinct case when (intnc.meta -> 'node_info' -> 'labels' ->> 'karpenter.sh/capacity-type'::text) is not null then intnc.meta -> 'node_info' -> 'labels' ->> 'karpenter.sh/capacity-type'::text when (intnc.meta -> 'node_info' -> 'labels' ->> 'eks.amazonaws.com/capacityType'::text) is not null then intnc.meta -> 'node_info' -> 'labels' ->> 'eks.amazonaws.com/capacityType'::text else 'on-demand'::text end, ',') as node_type, string_agg(distinct (intnc.meta -> 'node_info' -> 'labels'::text) ->>'node.kubernetes.io/instance-type'::text, ',') as node_flavor, avg(crd.resource_cost) as instance_cost_on_demand from k8s_pods cr left join k8s_workloads cr2 on cr.meta ->>'controller'::text = cr2."name" and cr.meta ->> 'namespace' = cr2.namespace and cr2.cloud_account_id = cr.cloud_account_id left join k8s_nodes intnc on intnc.tenant_id = cr.tenant_id and intnc.cloud_account_id = cr.cloud_account_id and (cr.meta ->> 'node'::text) = intnc.name left join spends s on s.cloud_account = cr.cloud_account_id and s.cloud_resource_id = cr.cloud_resource_id and s.date >= current_date - 30 and s.date < current_date left join lateral ( select avg(d.resource_cost) as resource_cost from cloud_resource_details d where d.resource_type = (((intnc.meta ->'node_info'::text) -> 'labels'::text) ->> 'node.kubernetes.io/instance-type'::text) and d.resource_region = (((intnc.meta -> 'node_info'::text) -> 'labels'::text) ->> 'topology.kubernetes.io/region'::text) ) crd on true where cr.meta ->> 'controllerKind' in ('ReplicaSet', 'Deployment', 'Rollout') and cr2.is_active is not false and cr.is_active is not false and cr.status = 'Running' and (cr2.meta ->> 'total_pods'::text):: int > 1 and cr.meta ->> 'namespace' not in ('kube-system', 'nudgebee-agent') and (cr.meta ->> 'node'::text) is not null and ` + spotNodeExcluded + ` and cr2.cloud_account_id = $1 group by cr2.cloud_resource_id, cr2.cloud_account_id, cr2.namespace, cr2.kind, cr.meta ->> 'namespace', cr2.name`

// spotEligibleCronJobQuery selects recurring CronJobs whose recent (last 7 days)
// job pods ran on non-spot nodes, deduped to one row per CronJob. Job pods are
// resolved to their owning CronJob via the workload's job_data.parents; one-off
// Jobs with no CronJob parent are excluded. Bind param $1 is the cloud account id.
//
// estimated_saving is the spend of those job pods over the last 7 full days,
// scaled to 30 days, times spotSavingsRate. The spend is summed once per CronJob
// over its distinct pod ids, after grouping, so the node and CronJob joins
// cannot repeat a pod's spend.
//
// pod_info is MATERIALIZED on purpose (load-bearing). Every join predicate in the
// CTE is a jsonb extraction (meta->>'namespace', ->'config'->'labels'->>'job-name',
// ->'job_data'->'parents'->0->>'name'), so the planner cannot estimate selectivity
// and assumes rows=1 at each join. Inlined, it flattens pod_info into the outer
// query and probes k8s_pods *last* via an index whose only bindable prefix is
// tenant_id -- re-scanning the entire tenant's pods (300k+) once per surviving
// outer row. On the largest account that degraded to a 17h runaway that pinned a
// CPU core. MATERIALIZED forces pod_info to build once with a concrete row count
// (account-scoped pod scan), after which the downstream joins are bounded index
// probes. Measured 17h -> ~7s cold / sub-second warm on the worst account, same
// rows returned. Same fix shape as the image-scanner running_images CTE.
const spotEligibleCronJobQuery = `WITH pod_info AS MATERIALIZED ( SELECT cr.tenant_id, cr.cloud_account_id, cr.cloud_resource_id AS pod_id, cr.meta -> 'config' -> 'labels' ->> 'job-name' AS job_name, cr.meta ->> 'namespace'::text AS namespace, cr.meta ->>'node'::text AS node, cr.last_seen, cr2.meta -> 'job_data' -> 'parents' -> 0 ->> 'name' AS cronjob_name, cr2.meta -> 'job_data' -> 'parents' -> 0 ->> 'kind' AS parent_kind FROM k8s_pods cr LEFT JOIN k8s_workloads cr2 ON cr2."name" = cr.meta -> 'config' -> 'labels' ->> 'job-name' AND cr2.meta ->> 'namespace' = cr.meta ->> 'namespace' AND cr2.tenant_id = cr.tenant_id AND cr2.cloud_account_id = cr.cloud_account_id where cr.meta -> 'config' -> 'labels' ->> 'job-name' is not null and cr.cloud_account_id = $1 ), cronjobs AS ( SELECT pod_info.cronjob_name as controller_name, pod_info.namespace, pod_info.cloud_account_id, pod_info.tenant_id, max(cj.cloud_resource_id::text) AS resource_id, array_agg(DISTINCT pod_info.pod_id) AS pod_ids FROM pod_info INNER JOIN k8s_nodes intnc ON intnc.tenant_id = pod_info.tenant_id AND intnc.cloud_account_id = pod_info.cloud_account_id AND pod_info.node = intnc.name INNER JOIN k8s_workloads cj ON cj."name" = pod_info.cronjob_name AND cj.meta ->> 'namespace' = pod_info.namespace AND cj.tenant_id = pod_info.tenant_id AND cj.cloud_account_id = pod_info.cloud_account_id AND cj.kind = 'CronJob' WHERE pod_info.cronjob_name IS NOT NULL AND pod_info.parent_kind = 'CronJob' AND pod_info.last_seen > NOW() - INTERVAL '7 day' AND ` + spotNodeExcluded + ` GROUP BY pod_info.cronjob_name, pod_info.namespace, pod_info.cloud_account_id, pod_info.tenant_id ) SELECT c.controller_name, c.namespace, coalesce(sp.amount, 0) / 7 * 30 * ` + spotSavingsRate + ` AS estimated_saving, c.cloud_account_id, c.tenant_id, c.resource_id, 'CronJob' AS type FROM cronjobs c LEFT JOIN LATERAL ( SELECT sum(s.amount) AS amount FROM spends s WHERE s.cloud_account = c.cloud_account_id AND s.cloud_resource_id = ANY(c.pod_ids) AND s.date >= current_date - 7 AND s.date < current_date ) sp ON true`

// spotRecommendationQueryTimeout caps a single per-account spot-candidate query.
// These queries join k8s_pods/k8s_workloads/k8s_nodes on jsonb-extracted keys, so
// the planner's selectivity estimates can be badly wrong on outlier accounts; a
// bounded context deadline (which the driver turns into a server-side cancel) is a
// belt-and-suspenders guard so a single pathological plan can never again pin a CPU
// core for hours. Comfortably above the worst observed healthy runtime (~7s cold).
const spotRecommendationQueryTimeout = 5 * time.Minute

// querySpotRecommendations runs a spot-candidate query and scans each row into the
// loose map form the recommendation upsert expects. The query runs under a bounded
// context deadline (spotRecommendationQueryTimeout) so a runaway plan is cancelled
// rather than left to burn CPU; ctx is the parent so caller cancellation still
// propagates. q is sqlx.QueryerContext so production can pass *sqlx.DB and tests can
// pass a *sqlx.Tx.
func querySpotRecommendations(ctx context.Context, q sqlx.QueryerContext, query, accountId string) ([]map[string]any, error) {
	// Fail fast on an empty account id. cloud_account_id is a uuid column so an empty
	// bind would error at parse rather than full-scan, but guarding here gives a clear
	// caller-side error and avoids a pointless round-trip.
	if accountId == "" {
		return nil, errors.New("querySpotRecommendations: accountId must not be empty")
	}

	queryCtx, cancel := context.WithTimeout(ctx, spotRecommendationQueryTimeout)
	defer cancel()

	rows, err := q.QueryxContext(queryCtx, query, accountId)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	results := make([]map[string]any, 0)
	for rows.Next() {
		d := make(map[string]any)
		if err := rows.MapScan(d); err != nil {
			return nil, err
		}
		results = append(results, d)
	}
	return results, rows.Err()
}

func getSpotEligibleWorkloads(ctx context.Context, q sqlx.QueryerContext, accountId string) ([]map[string]any, error) {
	return querySpotRecommendations(ctx, q, spotEligibleWorkloadsQuery, accountId)
}

func getSpotEligibleCronJobs(ctx context.Context, q sqlx.QueryerContext, accountId string) ([]map[string]any, error) {
	return querySpotRecommendations(ctx, q, spotEligibleCronJobQuery, accountId)
}

func processSpotInstanceRecommendations(ctx *security.RequestContext, accountId string, dbms *database.DatabaseManager) error {
	runningAccountJobsKey := fmt.Sprintf("spot_instance_recommendation:%s", accountId)
	if !tryStartAccountJob(runningAccountJobsKey, "spot_instance_recommendation") {
		ctx.GetLogger().Info("job already running for account", "account_id", accountId)
		return nil
	}

	t0 := time.Now()
	defer func() {
		finishAccountJob(runningAccountJobsKey)
		ctx.GetLogger().Info("processSpotInstanceRecommendations", "time", time.Since(t0))
	}()

	ctx.GetLogger().Info("Processing spot recommendations", "account_id", accountId)

	eligiblePods, err := getSpotEligibleWorkloads(ctx.GetContext(), dbms.Db, accountId)
	if err != nil {
		ctx.GetLogger().Error("error getting spot instance recommendations for pods", "error", err)
		return err
	}

	eligibleJobs, err := getSpotEligibleCronJobs(ctx.GetContext(), dbms.Db, accountId)
	if err != nil {
		ctx.GetLogger().Error("error getting spot instance recommendations for jobs", "error", err)
		return err
	}

	recommendations := make([]map[string]any, 0)

	acc, err := account.GetAccount(ctx, accountId)
	if err != nil {
		ctx.GetLogger().Error("error getting account details", "error", err)
		return err
	}

	for _, resource := range eligiblePods {
		resourceJson, err := common.MarshalJson(resource)
		if err != nil {
			ctx.GetLogger().Error("error marshalling spot instance recommendations", "error", err)
			return err
		}
		recommendation := map[string]any{
			"tenant_id":             acc.Tenant,
			"recommendation":        string(resourceJson),
			"cloud_account_id":      accountId,
			"resource_id":           resource["cloud_resource_id"],
			"category":              "K8sSpotRecommendation",
			"rule_name":             "Spot instance recommendation",
			"severity":              "Medium",
			"estimated_savings":     resource["estimated_saving"],
			"account_object_id":     resource["cloud_resource_id"],
			"status":                models.RecommendationStatusOpen,
			"recommendation_action": "Modify",
			"updated_at":            time.Now().UTC(),
		}
		recommendations = append(recommendations, recommendation)
	}

	for _, job := range eligibleJobs {
		jobJson, err := common.MarshalJson(job)
		if err != nil {
			ctx.GetLogger().Error("error marshalling spot instance recommendations for jobs", "error", err)
			return err
		}
		recommendation := map[string]any{
			"tenant_id":             acc.Tenant,
			"recommendation":        string(jobJson),
			"cloud_account_id":      accountId,
			"category":              "K8sSpotRecommendation",
			"rule_name":             "Spot instance recommendation",
			"severity":              "Medium",
			"estimated_savings":     job["estimated_saving"],
			"account_object_id":     job["resource_id"],
			"resource_id":           job["resource_id"],
			"status":                models.RecommendationStatusOpen,
			"recommendation_action": "Modify",
			"updated_at":            time.Now().UTC(),
		}
		recommendations = append(recommendations, recommendation)
	}

	err = replaceRecommendationData(ctx, dbms, accountId, "K8sSpotRecommendation", "Spot instance recommendation", recommendations, nil)
	if err != nil {
		ctx.GetLogger().Error("error refreshing spot instance recommendations", "error", err)
		return err
	}

	return nil
}

func processHpaRecommendations(ctx *security.RequestContext, accountId string, dbms *database.DatabaseManager) error {
	return nil
}

// imageScanMaxConcurrent bounds how many per-image Trivy Jobs we run in
// parallel for one account. Image-scan Jobs are CPU-light but heavy on
// registry-pull bandwidth; 2 is a conservative default that mirrors the
// other in-cluster scanner concurrency profile.
const imageScanMaxConcurrent = 2

// imageScanBatchLimit caps how many pending images one discovery pass schedules.
// Raised from the original 5: because scanned images now leave the candidate
// pool (they get an image_scan_summary row), the backlog actually drains, so a
// larger batch just drains it faster across cron passes. Actual in-flight Jobs
// stay bounded by imageScanMaxConcurrent (and the agent's own cap).
const imageScanBatchLimit = 25

// imageScanFreshDays / imageScanFailedRetryDays / imageScanUnscannableRetryDays
// define the incremental re-scan windows keyed off the image_scan_summary row's
// updated_at: a successfully scanned image (clean or vulnerable) is re-scanned
// after imageScanFreshDays to catch newly-disclosed CVEs; a failed scan retries
// sooner so a transient failure isn't hidden for a full week, but not so soon it
// hot-loops; an unscannable scan (the image couldn't be pulled — see
// imageScanStatusUnscannable) backs off to the long window because a missing
// node-local image or absent registry credential rarely resolves within a day,
// so retrying daily just re-wedges the same doomed Job every cycle.
const (
	imageScanFreshDays            = 7
	imageScanFailedRetryDays      = 1
	imageScanUnscannableRetryDays = 7
)

// runImageScannerServerOrchestrated picks a prioritized batch of images that are
// due for a scan and schedules a Trivy fs Job per image via scan_orchestrator.
// Each RunOne call: schedule → poll → fetch logs → ParseImageScan → UPSERT
// recommendation rows (+ an image_scan_summary bookkeeping row). Errors per-image
// are logged and don't block the rest.
//
// "Due for a scan" is driven by the per-image image_scan_summary row's
// updated_at, NOT by whether the image currently has an open CVE row. That is
// the fix for the starvation the CVE-only anti-join caused: a clean OR failed
// scan used to write no non-Archive row, so the image was re-selected every
// cycle forever and recycled through the tiny per-cycle budget, starving the
// backlog. Now an image is a candidate only if it has never been scanned or its
// last scan is older than the staleness window (imageScanFreshDays for a
// success, imageScanFailedRetryDays for a failure) — which also gives us
// incremental re-scans so newly-disclosed CVEs on already-scanned images get
// picked up. Never-scanned images sort first, then oldest-scanned.
//
// tenant_id is an explicit parameter on every clause — per the repo's
// multi-tenant rule, every cross-tenant query filters on tenant_id even though
// cloud_account_id is already globally unique.
func runImageScannerServerOrchestrated(ctx *security.RequestContext, accountId, tenantId string, dbms *database.DatabaseManager) error {
	if tenantId == "" || accountId == "" {
		return fmt.Errorf("image_scanner: tenantId and accountId are required for scoping")
	}
	// Per-account configuration (Kubernetes account → Settings): the whole scan
	// can be turned off, and individual namespaces excluded. Defaults to scanning
	// everything, so an account that never touched the setting is unaffected.
	settings := getImageScanSettings(ctx, dbms, accountId)
	if !settings.IsEnabled() {
		ctx.GetLogger().Info("image_scanner: image scanning disabled for account, skipping", "account_id", accountId)
		return nil
	}
	// Overlap guard: image scan rides both the daily "K8s Recommendation refresh"
	// and the 2-hourly "Security recommendation refresh" crons — both fire-and-forget
	// goroutines. Without this, two passes for the same account can run concurrently
	// and double-dispatch the same images before their summary rows land, wasting the
	// agent's bounded Job slots. If a pass is already in flight, skip; the next cron
	// picks up where it left off (the freshness anti-join makes it resumable).
	jobKey := fmt.Sprintf("imagescan:%s", accountId)
	if !tryStartAccountJob(jobKey, "image_scanner") {
		ctx.GetLogger().Info("image_scanner: scan already running for account, skipping", "account_id", accountId)
		return nil
	}
	defer finishAccountJob(jobKey)

	// MATERIALIZED running_images collapses candidates to a small distinct set;
	// scan_state maps each image_scan_summary row to its last scan time. There is
	// at most one summary row per image (account_object_id holds the image name and
	// is unique per account), so no aggregation is needed. The fs-scan path needs
	// the node each image is pulled on (it pins the Job there to reuse the
	// node-local image — see buildImageScanSpec), so we carry cr.meta->>'node'.
	// Staleness windows (days) and the batch size are passed as bind parameters.
	rows, err := dbms.Db.Queryx(`
		WITH running_images AS MATERIALIZED (
			SELECT DISTINCT ON (container->>'image')
				container->>'image' as image,
				cr.cloud_account_id,
				cr.tenant_id,
				cr.name,
				cr.meta->>'namespace' as namespace,
				cr.meta->>'node' as node,
				cr.workload_type as kind
			FROM k8s_pods cr
			CROSS JOIN LATERAL jsonb_array_elements(cr.meta->'config'->'containers') as container
			WHERE cr.is_active IS NOT FALSE
				AND cr.cloud_account_id = $1
				AND cr.tenant_id = $2
				AND cr.status = 'Running'
				AND NOT (cr.meta->>'namespace' = ANY($7))
				AND cr.workload_type != 'Job'
		),
		scan_state AS (
			-- scanned_at comes from the summary payload, which only the scanner
			-- writes. updated_at cannot be used here: a BEFORE UPDATE trigger
			-- bumps it on every write to the row, and the daily FinOps score
			-- recompute rewrites every Open recommendation, so it reports every
			-- image as scanned hours ago however long ago it was really scanned.
			-- Reading it made the freshness test below permanently true, so no
			-- image with a summary row was ever re-scanned again. Measured on
			-- dev: median updated_at age 0.22 days against a median real scan
			-- age of 21.8 days, oldest 70 days.
			-- A missing or unparseable value reads as never scanned, which
			-- re-scans the image rather than hiding it.
			SELECT account_object_id AS image,
				CASE WHEN recommendation->>'scanned_at' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T'
					THEN (recommendation->>'scanned_at')::timestamptz
				END AS last_scanned,
				recommendation->>'status' AS last_status,
				recommendation->>'credential_key' AS ckey,
				recommendation ? 'skipped_by' AS skipped,
				recommendation->>'pull_failure' AS pull_failure
			FROM recommendation
			WHERE cloud_account_id = $1
				AND tenant_id = $2
				AND category = 'Security'
				AND rule_name = 'image_scan_summary'
				AND status != 'Archive'
		),
		key_state AS (
			-- Per credential key: last successful scan and last real failed pull
			-- that pauses the key (skipped rows and a missing tag never count).
			-- Must match loadImageScanKeyHistory. See registryGate.
			SELECT ckey,
				max(last_scanned) FILTER (WHERE last_status IN ('clean', 'vulnerable')) AS last_ok,
				max(last_scanned) FILTER (WHERE last_status = 'unscannable' AND NOT skipped
				                            AND pull_failure IN ('auth', 'unknown')) AS last_fail
			FROM scan_state
			WHERE ckey IS NOT NULL
			GROUP BY ckey
		)
		SELECT ri.image, ri.cloud_account_id, ri.tenant_id, ri.name, ri.namespace, ri.node, ri.kind,
			coalesce(s.last_status, '') AS last_status
		FROM running_images ri
		LEFT JOIN scan_state s ON s.image = ri.image
		LEFT JOIN key_state k ON k.ckey = s.ckey
		WHERE s.last_scanned IS NULL
			OR s.last_scanned < now() - (CASE
			                                  WHEN s.last_status = 'unscannable' THEN make_interval(days => $3)
			                                  WHEN s.last_status = 'failed'      THEN make_interval(days => $4)
			                                  ELSE make_interval(days => $5) END)
			-- A skipped image (no Job ran) is due again as soon as its key
			-- scanned successfully since, or its pause has run out, instead of
			-- waiting out the unscannable window above.
			OR (s.skipped AND (k.last_ok > s.last_scanned
			                   OR k.last_fail IS NULL
			                   OR k.last_fail < now() - make_interval(hours => $8)))
		ORDER BY (s.last_scanned IS NULL) DESC, s.last_scanned ASC
		LIMIT $6
	`, accountId, tenantId, imageScanUnscannableRetryDays, imageScanFailedRetryDays, imageScanFreshDays, imageScanBatchLimit,
		pq.Array(settings.namespaceExclusions()), int(imageScanRegistryProbeInterval.Hours()))
	if err != nil {
		return fmt.Errorf("image_scanner: query pending images: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// namespace + podName identify a pod running the image: the node to pin to and
	// the source of the registry pull secret (when the agent's auto-copy is on).
	// lastStatus is the image's own last scan outcome ('' when never scanned).
	type pendingImage struct{ image, node, namespace, podName, lastStatus string }
	pending := []pendingImage{}
	for rows.Next() {
		row := make(map[string]any)
		if err := rows.MapScan(row); err != nil {
			return fmt.Errorf("image_scanner: scan row: %w", err)
		}
		img, _ := row["image"].(string)
		if img == "" {
			continue
		}
		node, _ := row["node"].(string)
		if node == "" {
			// The fs-scan pins the Job to this node to reuse the node-local image.
			// Without it the Job schedules anywhere and the pull-policy-Never
			// container can never start. Skip; a later cycle picks it up once
			// discovery has populated the node.
			ctx.GetLogger().Warn("image_scanner: skipping image with no node", "image", img, "account_id", accountId)
			continue
		}
		namespace, _ := row["namespace"].(string)
		podName, _ := row["name"].(string)
		lastStatus, _ := row["last_status"].(string)
		pending = append(pending, pendingImage{image: img, node: node, namespace: namespace, podName: podName, lastStatus: lastStatus})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("image_scanner: iterate pending images: %w", err)
	}
	ctx.GetLogger().Info("image_scanner: pending images for server-orchestrated scan",
		"account_id", accountId, "count", len(pending))
	if len(pending) == 0 {
		return nil
	}

	// A history read failure must not stop scanning: with no history the gate
	// pauses nothing, which is how scans ran before it existed.
	history, err := loadImageScanKeyHistory(dbms, accountId, tenantId)
	if err != nil {
		ctx.GetLogger().Warn("image_scanner: credential key history unavailable, scanning without pausing registries", "account_id", accountId, "error", err)
	}
	gate := newRegistryGate(history, time.Now())

	sem := make(chan struct{}, imageScanMaxConcurrent)
	var wg sync.WaitGroup
	for _, p := range pending {
		p := p
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					ctx.GetLogger().Error("image_scanner: panic in per-image scan", "image", p.image, "panic", r)
				}
			}()
			// TargetImage/TargetNode drive buildImageScanSpec; per-image so each
			// goroutine gets its own value (ScanAccount is a value type).
			// TargetNamespace/TargetPodName let the agent source the image's pull
			// secret (opt-in, agent-gated) so private images can be pulled.
			scanAccount := scan_orchestrator.ScanAccount{
				AccountID:       accountId,
				TenantID:        tenantId,
				TargetImage:     p.image,
				TargetNode:      p.node,
				TargetNamespace: p.namespace,
				TargetPodName:   p.podName,
			}
			// Admission is checked here, after a slot frees up, so a failure from
			// a scan that just finished already pauses its key for this image.
			// Only images without a successful scan of their own are held back.
			// One that scanned before may scan again from the node's copy without
			// any registry pull, which a paused key says nothing about; it keeps
			// its normal re-scan window.
			key := scan_orchestrator.ImageCredentialKey(p.image, p.namespace)
			scannedBefore := p.lastStatus == "clean" || p.lastStatus == "vulnerable"
			if !scannedBefore {
				if ok, blockedBy := gate.admit(key); !ok {
					if err := scan_orchestrator.RecordSkippedImageScan(ctx, scanAccount, blockedBy); err != nil {
						ctx.GetLogger().Error("image_scanner: skipped-scan summary persist error", "image", p.image, "error", err)
					}
					return
				}
			}
			err := scan_orchestrator.RunOne(ctx, scanAccount, "image_scanner", nil)
			if err != nil && !errors.Is(err, scan_orchestrator.ErrScanInProgress) {
				ctx.GetLogger().Error("image_scanner: per-image scan failed", "image", p.image, "node", p.node, "error", err)
			}
			// A pull failure pauses the key whichever image hit it. Only a gated
			// image's outcome releases the key's test: an image that scanned
			// before may have scanned from the node's copy, which proves
			// nothing about the registry's credentials.
			if scan_orchestrator.PullFailureBlocksRegistry(err) {
				gate.trip(key, p.image)
			} else if !scannedBefore {
				gate.release(key, err == nil)
			}
		}()
	}
	wg.Wait()
	return nil
}

// healthCheckWorkloadsQuery returns one row per active workload with its recent
// probe-failure count. Events are grouped by name and namespace only, the keys
// the join uses: grouping by anything more returns a workload once per extra
// value, and two rows for one workload abort the batch upsert with
// "ON CONFLICT DO UPDATE command cannot affect row a second time".
func healthCheckWorkloadsQuery(eventsTable, workloadsTable string) string {
	return fmt.Sprintf(`
WITH workload_events AS (
    SELECT
        e.subject_name,
        e.subject_namespace,
        COUNT(*) FILTER (WHERE e.finding_type IN ('Unhealthy', 'CrashLoopBackOff', 'LivenessProbeFailure', 'ReadinessProbeFailure')) AS unhealthy_events
    FROM %[1]s e
    WHERE e.cloud_account_id = $1
      AND e.starts_at >= NOW() - INTERVAL '7 days'
    GROUP BY e.subject_name, e.subject_namespace
)
SELECT
    ksw.tenant_id::varchar,
    ksw.cloud_resource_id::varchar,
    ksw.cloud_account_id::varchar,
    ksw.name,
    ksw.namespace,
    ksw.kind,
    ksw.meta,
    ksw.labels,
    we.unhealthy_events
FROM %[2]s ksw
LEFT JOIN workload_events we
ON ksw.name = we.subject_name AND ksw.namespace = we.subject_namespace
WHERE ksw.is_active IS TRUE
  AND ksw.cloud_account_id = $1
  AND ksw.namespace NOT IN ('kube-system', 'nudgebee-agent')
`, eventsTable, workloadsTable)
}

func processHealthCheckRecommendations(ctx *security.RequestContext, accountId string, dbms *database.DatabaseManager) error {
	runningAccountJobsKey := fmt.Sprintf("healthcheck:%s", accountId)
	if !tryStartAccountJob(runningAccountJobsKey, "healthcheck") {
		ctx.GetLogger().Info("job already running for account", "account_id", accountId)
		return nil
	}
	t0 := time.Now()
	defer func() {
		finishAccountJob(runningAccountJobsKey)
		ctx.GetLogger().Info("processHealthCheckRecommendations", "time", time.Since(t0))
	}()

	recommendationName := "health_check"

	ctx.GetLogger().Info("Processing health check recommendations", "account_id", accountId)

	rows, err := dbms.Db.Queryx(healthCheckWorkloadsQuery("events", "k8s_workloads"), accountId)
	if err != nil {
		ctx.GetLogger().Error("error querying workloads for health check recommendations", "error", err)
		return err
	}
	defer func() {
		err := rows.Close()
		if err != nil {
			slog.Error("Failed to close rows", "error", err)
		}
	}()

	workloads := make([]map[string]any, 0)
	for rows.Next() {
		d := make(map[string]any)
		err = rows.MapScan(d)
		if err != nil {
			ctx.GetLogger().Error("error scanning workload data", "error", err)
			return err
		}
		workloads = append(workloads, d)
	}
	// A truncated read would archive the recommendations of every workload it missed.
	if err := rows.Err(); err != nil {
		ctx.GetLogger().Error("error iterating workloads for health check recommendations", "error", err)
		return err
	}

	recommendations := make([]map[string]any, 0)
	unread := make([]string, 0)
	for _, row := range workloads {
		cloudResourceId := row["cloud_resource_id"].(string)
		workloadName := row["name"].(string)
		namespace := row["namespace"].(string)
		kind := row["kind"].(string)
		meta := row["meta"].([]byte)
		unhealthyEvents := int64(0)
		if row["unhealthy_events"] != nil {
			unhealthyEvents = row["unhealthy_events"].(int64)
		}

		var metaMap map[string]interface{}
		if err := common.UnmarshalJson(meta, &metaMap); err != nil {
			ctx.GetLogger().Error("error unmarshalling meta", "error", err)
			unread = append(unread, cloudResourceId)
			continue
		}

		livenessProbeConfigured := false
		readinessProbeConfigured := false

		if config, ok := metaMap["config"].(map[string]interface{}); ok {
			if containers, ok := config["containers"].([]interface{}); ok {
				for _, c := range containers {
					if containerMap, ok := c.(map[string]interface{}); ok {
						if _, ok := containerMap["liveness_probe"]; ok {
							livenessProbeConfigured = true
						}
						if _, ok := containerMap["readiness_probe"]; ok {
							readinessProbeConfigured = true
						}
					}
				}
			}
		}

		messages := []string{}
		if !livenessProbeConfigured {
			messages = append(messages, "Liveness probe not configured")
		}
		if !readinessProbeConfigured {
			messages = append(messages, "Readiness probe not configured")
		}

		if (livenessProbeConfigured || readinessProbeConfigured) && unhealthyEvents > 3 {
			messages = append(messages, "High number of health check failures detected, consider adjusting probe timings (initialDelaySeconds, timeoutSeconds, periodSeconds)")
		}

		if len(messages) == 0 {
			continue
		}

		recommendationDetail := map[string]any{
			"messages":        messages,
			"unhealthyEvents": unhealthyEvents,
			"workload": map[string]string{
				"name":      workloadName,
				"namespace": namespace,
				"kind":      kind,
			},
		}

		jsonStr, err := common.MarshalJson(recommendationDetail)
		if err != nil {
			ctx.GetLogger().Error("error marshalling health check recommendation", "error", err)
			unread = append(unread, cloudResourceId)
			continue
		}

		recommendation := map[string]any{
			"tenant_id":             row["tenant_id"].(string),
			"recommendation":        string(jsonStr),
			"cloud_account_id":      accountId,
			"resource_id":           cloudResourceId,
			"category":              "Configuration",
			"rule_name":             recommendationName,
			"severity":              "Medium",
			"estimated_savings":     0,
			"account_object_id":     cloudResourceId,
			"status":                models.RecommendationStatusOpen,
			"recommendation_action": "Modify",
			"updated_at":            time.Now().UTC(),
		}
		recommendations = append(recommendations, recommendation)
	}

	if len(recommendations) == 0 {
		ctx.GetLogger().Info("No health check recommendations to insert")
	}

	err = replaceRecommendationData(ctx, dbms, accountId, "Configuration", recommendationName, recommendations, unread)
	if err != nil {
		ctx.GetLogger().Error("error refreshing health check recommendations", "error", err)
		return err
	}

	return nil
}

// countActiveAgentsForAccount counts the agents that reported in for an account
// within the last day.
//
// The cursor lives and dies inside this function on purpose. Its callers run
// multi-minute per-account work (agent poll, log fetch, image scan, an HTTP call
// to ml-k8s-server) inside a loop over every account, so a defer placed there
// would only fire when the whole loop is done — pinning one pooled Metastore
// connection per account for the rest of the run.
func countActiveAgentsForAccount(ctx *security.RequestContext, dbms *database.DatabaseManager, accountID string) (int, error) {
	response, err := dbms.Db.Queryx("select a.id from agent a where "+database.AgentAliveWithinDay+" and a.cloud_account_id = $1", accountID)
	if err != nil {
		return 0, err
	}
	defer func() {
		if cerr := response.Close(); cerr != nil {
			ctx.GetLogger().Error("error closing response", "error", cerr)
		}
	}()

	count := 0
	for response.Next() {
		count++
	}
	return count, nil
}

// imageScanInventoryFreshHours bounds how stale an account's Kubernetes
// inventory may be before the departed-image sweep refuses to touch it. An agent
// that stops reporting leaves the inventory frozen, and a frozen inventory lists
// no current images — indistinguishable from an account that really has nothing
// deployed. Archiving on that reading would retire every finding a tenant has.
const imageScanInventoryFreshHours = 24

// imageScanDepartedBatchLimit caps rows archived per sweep. The backlog is
// millions of rows on a large estate; archiving it in one statement would leave
// that many dead tuples on a table this size in a single pass, and hand the same
// number to the retention job at once.
const imageScanDepartedBatchLimit = 20000

// archiveImageScanFindingsForDepartedImages retires vulnerability findings whose
// image is no longer anywhere in the account's inventory.
//
// Findings are normally retired by re-scanning their image: the scan archives
// everything Open for that image and re-opens whatever it still finds. Scan
// candidates come only from running pods, so an image that has left the cluster
// can never be re-scanned, and its findings stay Open forever. Every superseded
// build tag leaves its vulnerabilities behind, and they are shown to users
// alongside the ones that still apply.
//
// An image counts as present if a pod carrying it is still in the cluster, if
// any workload declares it, or if the scanner itself confirmed it within the
// re-scan window. Pod rows outlive the pod by weeks, until retention deletes
// them, so a row alone is not a sighting. A pod counts while it is active, or
// if its row changed within the re-scan window, which covers a pod that just
// finished or restarted. last_seen is when the agent last reported a change,
// not when it last saw the pod, so it cannot stand in for is_active on a
// long-running pod. The workload side covers a Deployment scaled to zero, which
// declares an image but has no pods, and a CronJob between runs for as long as
// its row is active: Jobs and CronJobs carry their containers under job_data
// rather than config. The scanner side covers an image the inventory does not
// model, such as one that only ever runs as an init container.
//
// Only Open rows are touched, and only into Archive. Dismissed, InProgress and
// Closed are set by people and must survive, and Closed in particular means a
// resolution the user started has settled, which this has no business claiming.
// If an image comes back the next scan re-opens its rows.
// departedImageArchiveQuery builds the sweep statement over the given tables.
// The table names are parameters so the statement can be exercised verbatim
// against throwaway tables in a real Postgres: it is a destructive UPDATE
// driven by a three-way UNION, a jsonb text extraction and a guarded timestamp
// cast, none of which Go can check.
//
// The container lists are type-checked rather than coalesced. A JSON null is not
// a SQL NULL, so coalesce lets it through and expanding it aborts the whole
// statement: one malformed row anywhere would stop the sweep for every account.
//
// The row cap needs no ordering to make progress. An archived row leaves the
// Open set it is selected from, so each pass takes a different batch and the
// backlog drains whatever order the planner chooses. Sorting millions of rows
// to pick a batch would cost more than it settles.
func departedImageArchiveQuery(recommendationTable, podTable, workloadTable string) string {
	return fmt.Sprintf(`
		WITH fresh_accounts AS (
			SELECT cloud_account_id, tenant_id
			FROM %[2]s
			GROUP BY cloud_account_id, tenant_id
			HAVING max(last_seen) > now() - make_interval(hours => $1)
		),
		known_images AS (
			SELECT p.cloud_account_id, p.tenant_id, c->>'image' AS image
			FROM %[2]s p
			JOIN fresh_accounts f
			  ON f.cloud_account_id = p.cloud_account_id AND f.tenant_id = p.tenant_id
			CROSS JOIN LATERAL jsonb_array_elements(
				CASE WHEN jsonb_typeof(p.meta->'config'->'containers') = 'array'
					THEN p.meta->'config'->'containers' ELSE '[]'::jsonb END) c
			WHERE c->>'image' IS NOT NULL
			  AND (p.is_active OR p.last_seen > now() - make_interval(days => $2))
		UNION
			SELECT w.cloud_account_id, w.tenant_id, c->>'image'
			FROM %[3]s w
			JOIN fresh_accounts f
			  ON f.cloud_account_id = w.cloud_account_id AND f.tenant_id = w.tenant_id
			CROSS JOIN LATERAL jsonb_array_elements(
				CASE WHEN jsonb_typeof(w.meta->'config'->'containers') = 'array'
					THEN w.meta->'config'->'containers' ELSE '[]'::jsonb END
				|| CASE WHEN jsonb_typeof(w.meta->'job_data'->'containers') = 'array'
					THEN w.meta->'job_data'->'containers' ELSE '[]'::jsonb END) c
			WHERE w.is_active IS NOT FALSE AND c->>'image' IS NOT NULL
		UNION
			SELECT s.cloud_account_id, s.tenant_id, s.account_object_id
			FROM %[1]s s
			JOIN fresh_accounts f
			  ON f.cloud_account_id = s.cloud_account_id AND f.tenant_id = s.tenant_id
			WHERE s.category = 'Security'
			  AND s.rule_name = 'image_scan_summary'
			  AND s.status <> 'Archive'
			  AND s.account_object_id IS NOT NULL
			  AND s.recommendation->>'scanned_at' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T'
			  AND (s.recommendation->>'scanned_at')::timestamptz > now() - make_interval(days => $2)
		),
		departed AS (
			SELECT r.id
			FROM %[1]s r
			JOIN fresh_accounts f
			  ON f.cloud_account_id = r.cloud_account_id AND f.tenant_id = r.tenant_id
			WHERE r.category = 'Security'
			  AND r.rule_name = 'image_scan'
			  AND r.status = 'Open'
			  AND r.recommendation->>'image_name' IS NOT NULL
			  AND NOT EXISTS (
				SELECT 1 FROM known_images k
				WHERE k.cloud_account_id = r.cloud_account_id
				  AND k.tenant_id = r.tenant_id
				  AND k.image = r.recommendation->>'image_name'
			  )
			LIMIT $3
		)
		UPDATE %[1]s r
		SET status = $4
		FROM departed d
		WHERE r.id = d.id AND r.status = $5`, recommendationTable, podTable, workloadTable)
}

func archiveImageScanFindingsForDepartedImages(ctx *security.RequestContext, dbms *database.DatabaseManager) error {
	res, err := dbms.Db.Exec(
		departedImageArchiveQuery("recommendation", "k8s_pods", "k8s_workloads"),
		imageScanInventoryFreshHours, imageScanFreshDays, imageScanDepartedBatchLimit,
		models.RecommendationStatusArchive, models.RecommendationStatusOpen)
	if err != nil {
		return fmt.Errorf("image_scanner: archive departed images: %w", err)
	}
	if count, err := res.RowsAffected(); err == nil && count > 0 {
		ctx.GetLogger().Info("archived image scan findings for departed images", "count", count)
	}
	return nil
}

func GenerateRecommendation(ctx *security.RequestContext, request GenerateRecommendationRequest) (GenerateRecommendationResponse, error) {
	t0 := time.Now()
	defer func() {
		ctx.GetLogger().Info("GenerateRecommendation", "time", time.Since(t0))
	}()
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return GenerateRecommendationResponse{}, err
	}

	// Runs before the per-account loop on purpose: the loop skips accounts with
	// no recently-connected agent, and those are exactly the accounts whose
	// stale recommendations nothing else will ever retire. Restricted to the
	// global (cron) invocation so a tenant-scoped single-account refresh never
	// writes outside its own scope.
	if len(request.AccountId) == 0 {
		if err := archiveRecommendationsForInactiveResources(ctx, dbms); err != nil {
			ctx.GetLogger().Error("error archiving recommendations for inactive resources", "error", err)
		}
		if err := archiveRecommendationsForDisabledAccounts(ctx, dbms); err != nil {
			ctx.GetLogger().Error("error archiving recommendations for disabled accounts", "error", err)
		}
		if err := archiveRecommendationsForDeadAgentAccounts(ctx, dbms); err != nil {
			ctx.GetLogger().Error("error archiving recommendations for accounts with a dead agent", "error", err)
		}
		if err := archiveImageScanFindingsForDepartedImages(ctx, dbms); err != nil {
			ctx.GetLogger().Error("error archiving image scan findings for departed images", "error", err)
		}
	}

	type accountInfo struct {
		Id       string
		TenantId string
	}
	var accountList []accountInfo

	if len(request.AccountId) == 0 {
		rows, err := dbms.Db.Queryx(`select ca.id::varchar, ca.tenant::varchar
			from cloud_accounts ca
			where ca.status = 'active' and account_type = 'kubernetes'
		`)
		if err != nil {
			ctx.GetLogger().Error("error getting account ids", "error", err)
			return GenerateRecommendationResponse{}, err
		}
		defer func() {
			err := rows.Close()
			if err != nil {
				slog.Error("Failed to close rows", "error", err)
			}
		}()

		for rows.Next() {
			var acc accountInfo
			err = rows.Scan(&acc.Id, &acc.TenantId)
			if err != nil {
				ctx.GetLogger().Error("error scanning account ids", "error", err)
				return GenerateRecommendationResponse{}, err
			}
			accountList = append(accountList, acc)
		}
	} else {
		for _, id := range request.AccountId {
			var tenantId string
			// Named accounts are held to the same 'active' bar as the sweep
			// above. Without it an explicit request — a cron payload, a manual
			// trigger — schedules scans against a disabled account forever, and
			// the swallowed error meant an id that matched nothing was still
			// queued, with an empty tenant.
			if err := dbms.Db.Get(&tenantId,
				`SELECT tenant::varchar FROM cloud_accounts WHERE id::varchar = $1 AND status = 'active' AND account_type = 'kubernetes'`,
				id); err != nil {
				ctx.GetLogger().Info("skipping account that is not an active kubernetes account", "account_id", id, "error", err)
				continue
			}
			accountList = append(accountList, accountInfo{Id: id, TenantId: tenantId})
		}
	}

	for _, acc := range accountList {
		accountId := acc.Id

		// Create a tenant-scoped context for each account so that downstream
		// queries (e.g. GetIntegrationByConfigNameValues) have a valid tenant ID.
		accountCtx := ctx
		if acc.TenantId != "" && ctx.GetSecurityContext().GetTenantId() == "" {
			accountCtx = security.NewRequestContext(
				ctx.GetContext(),
				security.NewSecurityContextForTenantAdmin(acc.TenantId),
				ctx.GetLogger(),
				ctx.GetTracer(),
				ctx.GetMeter(),
			)
		}

		count, err := countActiveAgentsForAccount(ctx, dbms, accountId)

		if err != nil {
			if err == sql.ErrNoRows {
				ctx.GetLogger().Info("No active agent found for account", "account_id", accountId)
			}
			return GenerateRecommendationResponse{}, err
		}
		if count == 0 {
			ctx.GetLogger().Info("No active agent found for account", "account_id", accountId)
			continue
		}

		ctx.GetLogger().Info("Processing recommendations for account", "account_id", accountId)

		// Determine metrics provider for this account
		metricsProvider, _, _ := observability.GetLogsMetricsTracesProvider(accountCtx, accountId, "", "metrics", "")

		err = processAbandonedRecommendations(accountCtx, accountId, dbms)
		if err != nil {
			accountCtx.GetLogger().Error("error processing abandoned recommendations", "error", err)
		}
		err = processSpotInstanceRecommendations(accountCtx, accountId, dbms)
		if err != nil {
			accountCtx.GetLogger().Error("error processing spot instance recommendations", "error", err)
		}
		err = processHpaRecommendations(accountCtx, accountId, dbms)
		if err != nil {
			accountCtx.GetLogger().Error("error processing hpa recommendations", "error", err)
		}
		// Server-orchestrated scanners (popeye, trivy_cis, kube_bench, helm_chart_upgrade)
		// run via scan_orchestrator: api-server schedules a generic schedule_k8s_job
		// task on the agent, polls for completion, fetches logs, parses, and UPSERTs
		// recommendation rows.
		scanAccount := scan_orchestrator.ScanAccount{
			AccountID: accountId,
			TenantID:  acc.TenantId,
		}
		scan_orchestrator.RunAllForAccount(accountCtx, scanAccount)

		// Image scanner is per-image: picks the same N pending images and
		// schedules a Job per image via scan_orchestrator.RunOne.
		if err := runImageScannerServerOrchestrated(accountCtx, accountId, acc.TenantId, dbms); err != nil {
			accountCtx.GetLogger().Error("error processing image scanner recommendations (server-orchestrated)", "error", err)
		}
		err = processHealthCheckRecommendations(accountCtx, accountId, dbms)
		if err != nil {
			accountCtx.GetLogger().Error("error processing health check recommendations", "error", err)
		}

		// Trigger PV rightsizing via ml-k8s-server. ml-k8s-server's
		// volume_rightsizing.py default-routes to Prometheus (line 174)
		// and only special-cases datadog when MetricsProvider == "datadog".
		// The Robusta `volume_analyzer` action that previously handled this
		// for Prometheus-backed clusters is gone with the Robusta agent
		// deprecation, so before this change non-Datadog accounts produced
		// zero pv_rightsize recommendations even with the agent connected.
		request := ml.VolumeRightsizingRequest{
			AccountId:             accountId,
			TenantId:              acc.TenantId,
			PersistRecommendation: true,
			MetricsProvider:       metricsProvider,
		}
		if refuseErr := observability.RightsizingUnsupported(metricsProvider); refuseErr != nil {
			accountCtx.GetLogger().Info("volume rightsizing skipped", "account_id", accountId, "reason", refuseErr.Error())
		} else if metricsProvider == "datadog" {
			if _, _, _, ddErr := integrations.GetDatadogConfigs(accountCtx, accountId); ddErr != nil {
				accountCtx.GetLogger().Error("error getting datadog configs for volume rightsizing", "error", ddErr, "account_id", accountId)
			} else if _, err := ml.TriggerVolumeRightsizing(accountCtx, request); err != nil {
				accountCtx.GetLogger().Error("error triggering volume rightsizing", "error", err, "account_id", accountId, "metrics_provider", metricsProvider)
			}
		} else {
			if metricsProvider == "ES" {
				if esErr := observability.CheckElasticsearchRightsizing(accountCtx, accountId); esErr != nil {
					accountCtx.GetLogger().Error("error getting elasticsearch config for volume rightsizing", "error", esErr, "account_id", accountId)
				}
			}
			if _, err := ml.TriggerVolumeRightsizing(accountCtx, request); err != nil {
				accountCtx.GetLogger().Error("error triggering volume rightsizing", "error", err, "account_id", accountId, "metrics_provider", metricsProvider)
			}
		}
	}
	return GenerateRecommendationResponse{}, err
}

func GenerateSecurityRecommendation(ctx *security.RequestContext, request GenerateRecommendationRequest) (GenerateRecommendationResponse, error) {
	t0 := time.Now()
	defer func() {
		ctx.GetLogger().Info("GenerateRecommendation", "time", time.Since(t0))
	}()
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return GenerateRecommendationResponse{}, err
	}
	if len(request.AccountId) == 0 {
		accounts := make([]string, 0)
		rows, err := dbms.Db.Queryx(`select ca.id::varchar, ca.account_name
			from cloud_accounts ca 
			where ca.status = 'active' and account_type = 'kubernetes'
		`)
		if err != nil {
			ctx.GetLogger().Error("error getting account ids", "error", err)
			return GenerateRecommendationResponse{}, err
		}
		defer func() {
			err := rows.Close()
			if err != nil {
				slog.Error("Failed to close rows", "error", err)
			}
		}()

		for rows.Next() {
			var id string
			var name string
			err = rows.Scan(&id, &name)
			if err != nil {
				ctx.GetLogger().Error("error scanning account ids", "error", err)
				return GenerateRecommendationResponse{}, err
			}
			accounts = append(accounts, id)
		}
		request.AccountId = accounts
	}

	for _, accountId := range request.AccountId {
		count, err := countActiveAgentsForAccount(ctx, dbms, accountId)

		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				ctx.GetLogger().Debug("No active agent found for account", "account_id", accountId)
			}
			return GenerateRecommendationResponse{}, err
		}
		if count == 0 {
			ctx.GetLogger().Info("No active agent found for account", "account_id", accountId)
			continue
		}

		ctx.GetLogger().Info("Processing Security recommendations for account", "account_id", accountId)

		if accountId == "" {
			continue
		}
		// Prefer the tenant on the request context; fall back to a DB lookup
		// (system crons run with an empty tenant in the context).
		tenantId := ctx.GetSecurityContext().GetTenantId()
		if tenantId == "" {
			if err := dbms.Db.Get(&tenantId, `SELECT tenant::varchar FROM cloud_accounts WHERE id::varchar = $1`, accountId); err != nil {
				ctx.GetLogger().Error("image_scanner: cannot resolve tenant for account", "account_id", accountId, "error", err)
				continue
			}
		}
		if tenantId == "" {
			ctx.GetLogger().Error("image_scanner: empty tenant for account", "account_id", accountId)
			continue
		}
		// Tenant-scoped context so downstream tenant-aware operations are isolated
		// (mirrors GenerateRecommendation). Server-orchestrated (was the dead
		// processImageScanner agent_task path). Note GenerateRecommendation also
		// runs this; the pending-images query is idempotent (skips images with an
		// Open recommendation), so the overlap is harmless.
		accountCtx := ctx
		if ctx.GetSecurityContext().GetTenantId() == "" {
			accountCtx = security.NewRequestContext(
				ctx.GetContext(),
				security.NewSecurityContextForTenantAdmin(tenantId),
				ctx.GetLogger(),
				ctx.GetTracer(),
				ctx.GetMeter(),
			)
		}
		if err := runImageScannerServerOrchestrated(accountCtx, accountId, tenantId, dbms); err != nil {
			ctx.GetLogger().Error("error processing image scanner recommendations (server-orchestrated)", "account_id", accountId, "error", err)
		}
	}
	return GenerateRecommendationResponse{}, err
}
