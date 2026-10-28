package account

import (
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	"nudgebee/collector/cloud/security"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

type storeRecommendationsDeps struct {
	getDB  func(common.DatabaseManagerType) (*common.DatabaseManager, error)
	fetch  func(*security.RequestContext, string, providers.ListRecommendationsRequest) (providers.ListRecommendationsResponse, providers.Account, error)
	update func(*security.RequestContext, string, AgentStatus, string, bool, map[string]any) error
}

func StoreRecommendationsAll(ctx *security.RequestContext, accountId string) (StoreRecommendationResponse, error) {
	t0 := time.Now()
	availableServices, err := getAllServices(ctx, accountId)
	if err != nil {
		ctx.GetLogger().Error("unable to fetch available services", "error", err)
	}
	ctx.GetLogger().Info("fetched available services", "count", len(availableServices), "time", time.Since(t0).String())
	cnt := 0
	errs := []string{}
	for _, serviceName := range availableServices {
		d, err := StoreRecommendations(ctx, accountId, providers.ListRecommendationsRequest{
			ServiceName: serviceName,
		})
		if err != nil {
			if !errors.Is(err, errors.ErrUnsupported) {
				ctx.GetLogger().Error("unable to store recommendations", "error", err, "serviceName", serviceName)
				errs = append(errs, err.Error())
			}
			continue
		}
		cnt += d.Count
		ctx.GetLogger().Info("stored recommendations", "count", d.Count, "time", time.Since(t0).String())
	}
	// Collect native cloud provider recommendations (account-level services not in cloud_resourses)
	// AWS: costoptimizationhub, costexplorer, commitments, computeoptimizer, trustedadvisor
	// GCP: recommender
	// Azure: advisor
	// Services not found for a given cloud provider are silently skipped (return empty).
	nativeServices := []string{"costoptimizationhub", "costexplorer", "commitments", "computeoptimizer", "trustedadvisor", "recommender", "advisor"}
	for _, svc := range nativeServices {
		d, err := StoreRecommendations(ctx, accountId, providers.ListRecommendationsRequest{
			ServiceName: svc,
		})
		if err != nil {
			ctx.GetLogger().Error("unable to store native recommendations", "service", svc, "error", err)
			errs = append(errs, err.Error())
			continue
		}
		cnt += d.Count
		ctx.GetLogger().Info("stored native recommendations", "service", svc, "count", d.Count, "time", time.Since(t0).String())
	}

	// Final reconciliation: archive any Open rec whose target resource is
	// deleted. The per-service archive in StoreRecommendations only runs
	// when getRecommendationsInternal succeeds, so a transient provider error
	// (or a service whose live resources are all deleted) leaves orphans behind.
	if swept, sweepErr := sweepOrphanedRecommendations(ctx, accountId); sweepErr != nil {
		ctx.GetLogger().Error("orphan recommendation sweep failed", "error", sweepErr)
		errs = append(errs, sweepErr.Error())
	} else if swept > 0 {
		ctx.GetLogger().Info("orphan recommendations archived", "count", swept, "time", time.Since(t0).String())
	}

	return StoreRecommendationResponse{
		Count:    cnt,
		Duration: time.Since(t0),
		Errors:   errs,
	}, nil

}

// sweepOrphanedRecommendations archives Open recommendations whose target
// cloud_resourses row is gone for the given account. Uses NOT EXISTS so it
// catches both soft-deleted rows (status = 'deleted') and hard-deleted rows
// (no cloud_resourses row at all). Inactive is NOT orphaned: an unattached
// disk or stopped VM is a present resource, and idle-resource recommendations
// deliberately link to exactly those rows — an active-only predicate here
// would archive them at the end of every sync and flap them Open/Archive
// (the same non-deleted predicate the recommender's match set uses in
// getRecommendationsInternal). Recommendations with NULL resource_id
// (account-level / native) are left alone.
func sweepOrphanedRecommendations(ctx *security.RequestContext, accountId string) (int64, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return 0, err
	}
	query := `update recommendation
			   set status = 'Archive', updated_at = now()
			 where cloud_account_id = $1
			   and status = 'Open'
			   and is_dismissed = false
			   and resource_id is not null
			   and not exists (
			       select 1 from cloud_resourses
			        where id = recommendation.resource_id
			          and account = $1
			          and lower(status) != 'deleted'
			   )`
	r, err := dbms.Exec(query, accountId)
	if err != nil {
		return 0, err
	}
	count, _ := r.RowsAffected()
	return count, nil
}

func StoreRecommendations(ctx *security.RequestContext, accountId string, filter providers.ListRecommendationsRequest) (StoreRecommendationResponse, error) {
	return storeRecommendations(ctx, accountId, filter, storeRecommendationsDeps{
		getDB:  common.GetDatabaseManager,
		fetch:  getRecommendationsInternal,
		update: updateOrCreateAgentStatus,
	})
}

func storeRecommendations(ctx *security.RequestContext, accountId string, filter providers.ListRecommendationsRequest, deps storeRecommendationsDeps) (StoreRecommendationResponse, error) {
	t0 := time.Now()

	dbms, err := deps.getDB(common.Metastore)
	if err != nil {
		ctx.GetLogger().Error("unable to get dbms", "error", err)
		return StoreRecommendationResponse{
			Count:    0,
			Duration: time.Since(t0),
		}, err
	}

	recommendations, account, err := deps.fetch(ctx, accountId, filter)
	defer func() {
		if errors.Is(err, errors.ErrUnsupported) {
			return
		}
		ctx.GetLogger().Info("stored recommendation sync completed", "time", time.Since(t0).String(), "data", slog.AnyValue(filter))
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		err := deps.update(ctx, accountId, AgentStatusConnected, msg, true, map[string]any{
			"account_number": account.AccountNumber,
			"recommendations": map[string]any{
				"updated_at": time.Now().UTC().Format(time.RFC3339),
				"last_job":   filter,
				"err":        msg,
			},
		})
		if err != nil {
			ctx.GetLogger().Error("Failed to update agent status", "error", err.Error())
		}
	}()
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			ctx.GetLogger().Debug("service does not support recommendations", "serviceName", filter.ServiceName)
		} else {
			ctx.GetLogger().Error("unable to fetch recommendations", "error", err)
		}
		return StoreRecommendationResponse{
			Duration: time.Since(t0),
		}, err
	}

	// A rule that could not be evaluated for a resource reports a placeholder
	// instead of a recommendation. Take those out before anything is stored, and
	// keep the rows they stand for out of this sync's archive step below.
	var protectedKeys, protectedPrefixes []string
	recommendations.Items, protectedKeys, protectedPrefixes = splitUnevaluatedRecommendations(account, recommendations.Items)
	archiveQuery, archiveArgs := archiveOpenRecommendationsQuery(accountId, filter.ServiceName, protectedKeys, protectedPrefixes)

	if len(recommendations.Items) == 0 {
		// Only Open recommendations are this sync's to archive. Anything a user
		// or agent has touched (InProgress, Assigned, Closed, Dismissed — and any
		// future status) is not reset by a provider run.
		r, err := dbms.Exec(archiveQuery, archiveArgs...)
		if err != nil {
			ctx.GetLogger().Error("unable to archive recommendations", "error", err)
		}
		if c, err := r.RowsAffected(); err == nil {
			ctx.GetLogger().Info("archieved recommendations", "count", c)
		}

		return StoreRecommendationResponse{
			Duration: time.Since(t0),
		}, nil
	}

	// validate and get objects
	externalResourceIds := []string{}
	for _, r := range recommendations.Items {
		err := common.ValidateStruct(r)
		if err != nil {
			ctx.GetLogger().Error("recommendation: validation error", "error", err, "data", slog.AnyValue(r))
			return StoreRecommendationResponse{
				Duration: time.Since(t0),
			}, err
		}
		accountObjectId := buildExternalResourceId(account.CloudProvider, account.AccountNumber, r.ResourceRegion, r.ResourceServiceName, r.ResourceType, r.ResourceId, "")
		externalResourceIds = append(externalResourceIds, accountObjectId)
		if r.ExternalResourceId != "" {
			externalResourceIds = append(externalResourceIds, r.ExternalResourceId)
		}
	}

	externalResourceIdMap, err := getExternalIdAndResourceIdMap(ctx, dbms, accountId, externalResourceIds)
	if err != nil {
		ctx.GetLogger().Error("unable to fetch resources", "error", err)
		return StoreRecommendationResponse{
			Duration: time.Since(t0),
		}, err
	}

	// build data to store
	recommendationsToStore := []map[string]any{}
	currentTime := time.Now().UTC().Format(time.RFC3339)
	onConflictKeys := map[string]bool{}
	for _, r := range recommendations.Items {
		dbData := map[string]any{}
		dbData["id"] = uuid.New().String()
		dbData["created_at"] = currentTime
		dbData["updated_at"] = currentTime
		dbData["tenant_id"] = ctx.GetSecurityContext().GetTenantId()
		dbData["cloud_account_id"] = accountId

		if r.Data == nil {
			r.Data = map[string]any{}
		}
		r.Data["cloud_provider"] = strings.ToLower(account.CloudProvider)

		accountObjectId := buildExternalResourceId(account.CloudProvider, account.AccountNumber, r.ResourceRegion, r.ResourceServiceName, r.ResourceType, r.ResourceId, "")

		var resourceId *string
		// Prefer ExternalResourceId (actual resource reference) over accountObjectId for resource linking
		if r.ExternalResourceId != "" {
			if rId, ok := externalResourceIdMap[r.ExternalResourceId]; ok && rId != "" {
				resourceId = &rId
			}
		}
		if resourceId == nil {
			if rId, ok := externalResourceIdMap[accountObjectId]; ok && rId != "" {
				resourceId = &rId
			}
		}
		dbData["resource_id"] = resourceId

		dbData["recommendation"] = "{}"
		r.Data["service_name"] = r.ResourceServiceName
		if len(r.Data) > 0 {
			byetData, err := common.MarshalJson(r.Data)
			if err != nil {
				ctx.GetLogger().Error("unable to marshal recommendation data", "error", err)
				return StoreRecommendationResponse{}, err
			}
			dbData["recommendation"] = string(byetData)
		}

		dbData["recommendation_action"] = providers.RecommendationActionModify
		if r.Action != "" {
			dbData["recommendation_action"] = r.Action
		}

		dbData["severity"] = providers.RecommendationSeverityMedium
		if r.Severity != "" {
			dbData["severity"] = r.Severity
		}

		dbData["estimated_savings"] = r.Savings
		dbData["status"] = "Open"
		dbData["category"] = r.CategoryName
		dbData["rule_name"] = r.RuleName
		dbData["account_object_id"] = accountObjectId

		var dedupeGroup *string
		if r.DedupeGroup != "" {
			dg := r.DedupeGroup
			dedupeGroup = &dg
		}
		dbData["dedupe_group"] = dedupeGroup

		resourceIdStr := ""
		if resourceId != nil {
			resourceIdStr = *resourceId
		}

		key := fmt.Sprintf("%v::%v::%v::%v::%v", accountId, r.RuleName, resourceIdStr, r.CategoryName, accountObjectId)
		if _, ok := onConflictKeys[key]; ok {
			ctx.GetLogger().Warn("recommendation: skipping duplicate recommendation", "key", key, "data", slog.AnyValue(r))
			continue
		}
		recommendationsToStore = append(recommendationsToStore, dbData)
		onConflictKeys[key] = true
	}
	// Archive existing recommendations, touching only Open rows: anything a user
	// or agent has claimed or settled must survive the sync with its status
	// intact, while its payload, savings and severity keep refreshing below.
	_, err = dbms.DoInTransaction(func(dmt common.DatabaseManagerTx) (any, error) {
		_, err := dmt.Exec(archiveQuery, archiveArgs...)
		if err != nil {
			ctx.GetLogger().Error("unable to archive recommendations", "error", err)
			return nil, err
		}

		insertQuery := `insert into recommendation(id, created_at, updated_at, tenant_id, cloud_account_id, resource_id, recommendation, recommendation_action, severity, estimated_savings, status, category, rule_name, account_object_id, dedupe_group)
						values(:id, :created_at, :updated_at, :tenant_id, :cloud_account_id, :resource_id, :recommendation, :recommendation_action, :severity, :estimated_savings, :status, :category, :rule_name, :account_object_id, :dedupe_group)
						on conflict (cloud_account_id, rule_name, resource_id, category, account_object_id)
						do update set
							recommendation = EXCLUDED.recommendation,
							recommendation_action = EXCLUDED.recommendation_action,
							severity = EXCLUDED.severity,
							estimated_savings = EXCLUDED.estimated_savings,
							status = CASE WHEN recommendation.status NOT IN ('Open', 'Archive') THEN recommendation.status ELSE EXCLUDED.status END,
							updated_at = EXCLUDED.updated_at,
							dedupe_group = EXCLUDED.dedupe_group
						`
		_, err = dmt.NamedExec(insertQuery, recommendationsToStore)
		return nil, err
	})

	return StoreRecommendationResponse{
		Duration: time.Since(t0),
		Count:    len(recommendations.Items),
	}, err
}

// unevaluatedKeySeparator joins a rule name and an account object id into one key.
// It is the ASCII unit separator, which appears in neither.
const unevaluatedKeySeparator = "\x1f"

// splitUnevaluatedRecommendations separates real recommendations from the
// placeholders a rule reports for resources it could not evaluate in this run (see
// providers.Recommendation.Unevaluated). It returns the recommendations to store, and
// for each placeholder a key naming the row it stands for: the rule name joined to the
// same account object id the row was stored under. A placeholder that covers a
// resource's children (UnevaluatedChildren) yields a prefix instead: the key of the
// resource followed by "/", which every child's account object id starts with.
func splitUnevaluatedRecommendations(account providers.Account, items []providers.Recommendation) (toStore []providers.Recommendation, protectedKeys, protectedPrefixes []string) {
	if !slices.ContainsFunc(items, func(r providers.Recommendation) bool { return r.Unevaluated }) {
		return items, nil, nil
	}
	toStore = make([]providers.Recommendation, 0, len(items))
	for _, r := range items {
		if !r.Unevaluated {
			toStore = append(toStore, r)
			continue
		}
		accountObjectId := buildExternalResourceId(account.CloudProvider, account.AccountNumber, r.ResourceRegion, r.ResourceServiceName, r.ResourceType, r.ResourceId, "")
		if r.UnevaluatedChildren {
			protectedPrefixes = append(protectedPrefixes, r.RuleName+unevaluatedKeySeparator+accountObjectId+"/")
			continue
		}
		protectedKeys = append(protectedKeys, r.RuleName+unevaluatedKeySeparator+accountObjectId)
	}
	return toStore, protectedKeys, protectedPrefixes
}

// archiveOpenRecommendationsQuery builds the statement that archives a service's Open
// recommendations at the start of a sync, before the ones still reported are stored
// again as Open. Rows named by protectedKeys are left out: their rule could not be
// evaluated this run, so their not being reported again says nothing about whether
// they still apply. With no protected keys the statement is exactly what it has
// always been.
//
// A row on one of the service's resources is only the service's to archive when the
// service wrote it (its stored service_name matches, or is absent on legacy rows).
// Cross-service sources such as Azure Advisor and Defender link rows to resources of
// other services; archiving those here left them archived until their own next sync.
func archiveOpenRecommendationsQuery(accountId, serviceName string, protectedKeys, protectedPrefixes []string) (string, []any) {
	query := `update recommendation set status = 'Archive' where cloud_account_id = $1 and status = 'Open' and ((resource_id in (select id from cloud_resourses where lower(service_name) = $2 and account = $1) and (recommendation ->> 'service_name') is null) or lower(recommendation ->> 'service_name') = $2)`
	args := []any{accountId, strings.ToLower(serviceName)}
	if len(protectedKeys) > 0 {
		args = append(args, pq.Array(protectedKeys))
		query += fmt.Sprintf(` and not ((rule_name || chr(31) || coalesce(account_object_id, '')) = ANY($%d::text[]))`, len(args))
	}
	if len(protectedPrefixes) > 0 {
		// LIKE patterns: the prefix matched literally, then anything.
		patterns := make([]string, len(protectedPrefixes))
		for i, p := range protectedPrefixes {
			patterns[i] = likeEscaper.Replace(p) + "%"
		}
		args = append(args, pq.Array(patterns))
		query += fmt.Sprintf(` and not ((rule_name || chr(31) || coalesce(account_object_id, '')) LIKE ANY($%d::text[]))`, len(args))
	}
	return query, args
}

// likeEscaper makes a string match itself in a LIKE pattern (default escape: backslash).
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func getRecommendationsInternal(ctx *security.RequestContext, accountId string, filter providers.ListRecommendationsRequest) (providers.ListRecommendationsResponse, providers.Account, error) {
	ctx.GetLogger().Info("fetching recommendations", "accountId", accountId, "filter", slog.AnyValue(filter))
	account, provider, err := getAccount(ctx, accountId)
	if err != nil {
		ctx.GetLogger().Error("unable to fetch account", "error", err, "accountId", accountId)
		return providers.ListRecommendationsResponse{}, providers.Account{}, err
	}
	cloudProvider, ok := providers.GetProvider(provider)
	if !ok {
		return providers.ListRecommendationsResponse{}, providers.Account{}, fmt.Errorf("provider not found")
	}

	databaseManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		ctx.GetLogger().Error("unable to get dbms", "error", err)
		return providers.ListRecommendationsResponse{}, providers.Account{}, err
	}
	query, args := recommendationResourcesQuery(accountId, provider, filter.ServiceName)
	rows, err := databaseManager.Query(query, args...)
	if err != nil {
		ctx.GetLogger().Error("unable to fetch existing resources", "error", err)
		return providers.ListRecommendationsResponse{}, providers.Account{}, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("unable to close rows", "error", err)
		}
	}()

	existingResources := []providers.Resource{}
	for rows.Next() {
		var cloudCreatedOn, firstStored *time.Time
		var resourseId, name, resourceType, status, region, arn, tagsStr, serviceName, metaStr *string

		err := rows.Scan(&cloudCreatedOn, &firstStored, &resourseId, &name, &resourceType, &status, &region, &arn, &tagsStr, &metaStr, &serviceName)
		if err != nil {
			ctx.GetLogger().Error("unable to scan resources", "error", err)
			return providers.ListRecommendationsResponse{}, providers.Account{}, err
		}
		tags := map[string][]string{}
		if tagsStr != nil {
			err := common.UnmarshalJson([]byte(*tagsStr), &tags)
			if err != nil {
				ctx.GetLogger().Error("unable to parse tags", "error", err, "tags", *tagsStr)
			}
		}

		meta := map[string]any{}
		if metaStr != nil {
			err := common.UnmarshalJson([]byte(*metaStr), &meta)
			if err != nil {
				ctx.GetLogger().Error("unable to parse meta", "error", err, "meta", *metaStr)
			}
		}

		createdAt := resourceCreatedAt(cloudCreatedOn, firstStored)
		if resourseId == nil || name == nil || resourceType == nil || serviceName == nil || status == nil || createdAt == nil {
			ctx.GetLogger().Warn("skipping resource with missing required fields",
				"accountId", accountId,
				"service", filter.ServiceName)
			continue
		}

		resource := providers.Resource{
			Id:          *resourseId,
			Name:        *name,
			Type:        *resourceType,
			Arn:         derefString(arn),
			ServiceName: *serviceName,
			Status:      providers.ResourceStatus(*status),
			Region:      derefString(region),
			CreatedAt:   *createdAt,
			Tags:        tags,
			Meta:        meta,
		}
		existingResources = append(existingResources, resource)
	}

	err = rows.Close()
	if err != nil {
		ctx.GetLogger().Error("unable to close rows", "error", err)
		return providers.ListRecommendationsResponse{}, providers.Account{}, err
	}

	recommendations, err := cloudProvider.ListRecommendations(ctx, account, filter, existingResources)
	return recommendations, account, err

}

const azureDiskServiceName = "Microsoft.Compute/disks"

// recommendationResourcesQuery selects the stored resources a service's
// recommendation rules are evaluated against.
func recommendationResourcesQuery(accountId, provider, serviceName string) (string, []any) {
	query := `select resourse_created_on, created_at, resourse_id, name, type, status, region, arn, tags::text, meta::text, service_name
	from cloud_resourses
	where account = $1`
	args := []any{accountId}
	// The GCP "Recommender" pseudo-service owns no cloud_resourses rows of its
	// own — it needs the account's full resource set to derive which
	// regions/zones to query (see resolveRecommenderLocations in
	// providers/gcloud) and to resolve each recommendation's target resource
	// (buildRecommenderResourceIndex). Gate this on the GCP provider: the
	// account-level StoreRecommendationsAll runs the "recommender"
	// native-service sync for every provider, and dropping the filter for
	// AWS/Azure would hand their dispatchers the full active fleet — Azure's
	// ListRecommendations would then fall through to re-crawl every registered
	// service.
	if strings.EqualFold(serviceName, "recommender") && strings.EqualFold(provider, "gcp") {
		// Idle-resource recommendations point at exactly the rows the
		// active-only filter drops — an unattached disk or stopped VM is
		// stored Inactive — so the recommender keeps every non-deleted row.
		return query + ` and lower(status) != 'deleted'`, args
	}
	args = append(args, strings.ToLower(serviceName))
	// An unattached Azure disk is stored Inactive, and the disk rules that
	// recommend deleting it need to see it. Every other service keeps the
	// active-only filter, since its rules were never checked against stopped
	// or disabled resources.
	if strings.EqualFold(provider, "azure") && strings.EqualFold(serviceName, azureDiskServiceName) {
		return query + ` and lower(status) != 'deleted' and lower(service_name) = $2`, args
	}
	return query + ` and lower(status) = 'active' and lower(service_name) = $2`, args
}

// resourceCreatedAt is the time rules measure a resource's age from: when it
// was created in the cloud. created_at only records when this row was first
// stored, so on an account connected last week every resource would read as a
// week old. Collectors that cannot read a creation time store the zero time,
// and those fall back to the first-stored time rather than reading as ancient.
// A row with no usable time at all returns nil, so the caller skips it like
// any other row missing a required field instead of dating it to year one.
func resourceCreatedAt(cloudCreatedOn, firstStored *time.Time) *time.Time {
	for _, t := range []*time.Time{cloudCreatedOn, firstStored} {
		if t != nil && t.Year() > 1970 {
			return t
		}
	}
	return nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
