package account

import (
	"errors"
	"fmt"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	awsProvider "nudgebee/collector/cloud/providers/aws"
	"nudgebee/collector/cloud/security"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/samber/lo"
	"golang.org/x/exp/maps"
)

// notYetArchived keeps the archive UPDATEs off rows already at their target: an
// UPDATE writes a new row version and fires the updated_at trigger even when
// nothing changed. It selects the rows that are still live; is_active is
// nullable and NULL counts as live, so `is_active = true` would skip those.
//
// It must stay the same expression as the predicate of
// idx_cloud_resourses_live_account_service (migration V1002): Postgres uses a
// partial index only when the query implies its predicate. Most of an
// account's rows are already archived, and without that index every archive
// UPDATE reads all of them to find the few still live. A row that is already
// inactive keeps whatever status it has.
const notYetArchived = `(is_active IS NOT FALSE)`

// notRolledUp keeps the billing archive off the cost sync's roll-up rows
// (usage_report_derive.go runLines): no API lists an "EBS snapshots" or
// "<cluster> tasks" resource, so without it every resource sync would mark
// them Deleted and the next cost sync would set them active again.
const notRolledUp = `(meta->>'nb_rollup' IS DISTINCT FROM 'true')`

// gcpRegionShape matches a real GCP regional value (geo-direction-number, e.g.
// us-central1, asia-south1). It deliberately rejects "global" and multi-region
// codes ("us", "eu", "asia") that also appear in cloud_resourses.region for
// global/storage/billing rows — GCP's per-region crawl is not graceful and can
// fail a whole service on such a value.
var gcpRegionShape = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)

// resolveGCPCrawlRegions unions the per-service, cross-service footprint, and
// billing-derived region sets, then keeps only real regional values. The
// per-service and billing inputs are unfiltered and can carry "global", a
// multi-region code ("us"), or a zone ("us-central1-c"); GCP's per-region crawl
// is not graceful, so those are dropped before they reach the provider.
func resolveGCPCrawlRegions(perService, footprint, billing []string) []string {
	return lo.Filter(lo.Union(perService, footprint, billing), func(r string, _ int) bool {
		return gcpRegionShape.MatchString(r)
	})
}

func getResourcesInternal(ctx *security.RequestContext, accountId string, request providers.ListResourceRequest) (providers.ListResourcesResponse, providers.Account, error) {
	if request.ServiceName == "" || accountId == "" {
		return providers.ListResourcesResponse{}, providers.Account{}, fmt.Errorf("invalid request")
	}
	account, provider, err := getAccount(ctx, accountId)
	if err != nil {
		ctx.GetLogger().Error("unable to fetch account", "error", err, "accountId", accountId)
		return providers.ListResourcesResponse{}, providers.Account{}, err
	}
	cloudProvider, ok := providers.GetProvider(provider)
	if !ok {
		return providers.ListResourcesResponse{}, providers.Account{}, fmt.Errorf("provider not found")
	}
	// Providers mark the tracker where they turn a failed list call into a shorter
	// list; the result then says it is incomplete so archival can be skipped.
	trackedCtx, tracker := providers.WithCrawlTracker(ctx.GetContext())
	trackedRC := security.NewRequestContext(trackedCtx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
	resources, err := cloudProvider.ListResources(trackedRC, account, request)
	// A cancelled or expired context (the post-report time budget) turns every
	// remaining list call into a swallowed error, so whatever the providers did or
	// did not mark, nothing can be concluded from what was missing.
	if cerr := ctx.GetContext().Err(); cerr != nil {
		providers.MarkCrawlIncomplete(trackedCtx, "crawl context ended: "+cerr.Error())
	}
	if incomplete, reasons := tracker.Incomplete(); incomplete {
		resources.Incomplete = true
		resources.IncompleteReasons = reasons
	}
	return resources, account, err
}

// storeResourcesLocks serialises storeResourcesInsert per account. Cost
// discovery and event discovery both store resources for the same account, and
// their archive + upsert transactions deadlock if they overlap. Every row that
// transaction reads or writes is scoped to one account (all unique keys on
// cloud_resourses lead with account, and id is a random UUID), so different
// accounts never contend and need not wait on each other. The lock stays
// account-wide rather than per service because reconcileExternalResourceIds and
// the (account, external_resource_id) key span services within an account.
//
// Entries are never removed: one small mutex per account the pod has synced.
var storeResourcesLocks sync.Map // accountId -> *sync.Mutex

func lockStoreResources(accountId string) func() {
	mu, _ := storeResourcesLocks.LoadOrStore(accountId, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

var providerDefaultServices = map[string][]string{
	"aws": {
		"AmazonEC2",
		"AmazonRDS",
		"AmazonS3",
		"AWSLambda",
		"AmazonECR",
		"AmazonSNS",
		"AmazonSES",
		"AWSCloudTrail",
		"AWSQueueService",
		"AmazonECRPublic",
		"AmazonVPC",
		"AWSELB",
		"AWSKMS",
		"AWSSecretsManager",
		"AmazonCloudWatch",
		"AmazonEKS",
		"AWSCodeArtifact",
		"AmazonElastiCache",
		"AWSSecurityHub",
		"AmazonMSK",
		"AmazonSageMaker",
		"AmazonRedshift",
		"AmazonES",
		"AmazonEFS",
		"AmazonBedrock",
		"AWSCloudFormation",
		"AWSXRay",
		"AWSBackup",
		"AWSCloudShell",
		"AmazonCloudFront",
		"AmazonECS",
		"AmazonDynamoDB",
		"AmazonGuardDuty",
		"AWSIAM",
		"AWSElasticBeanstalk",
		"AWSStepFunctions",
		"AWSDirectConnect",
		"AWSWAF",
		"AmazonInspector",
		"AWSConfig",
		"AWSSystemsManager",
		"AWSFargate",
	},
	"azure": {
		"microsoft.compute/virtualmachines",
		"microsoft.sql/servers",
		"microsoft.compute/disks",
		"microsoft.storage/storageaccounts",
		"microsoft.compute/virtualmachinescalesets",
		"microsoft.app/containerapps",
		"microsoft.machinelearningservices/workspaces",
		"microsoft.network/publicipaddresses",
		"microsoft.botservice/botservices",
		"microsoft.containerregistry/registries",
		"microsoft.network/loadbalancers",
		"microsoft.operationalinsights/workspaces",
		"microsoft.insights/metricalerts",
		"microsoft.web/sites",
		"microsoft.keyvault/vaults",
		"microsoft.documentdb/databaseaccounts",
		"microsoft.network/virtualnetworks",
		"microsoft.containerservice/managedclusters",
		"microsoft.network/applicationgateways",
		"microsoft.authorization/roleassignments",
		"microsoft.cache/redis",
		"microsoft.dbformariadb/servers",
		"microsoft.dbformysql/flexibleservers",
		"microsoft.dbforpostgresql/flexibleservers",
		"microsoft.network/azurefirewalls",
		"microsoft.network/dnszones",
		"microsoft.network/expressroutecircuits",
		"microsoft.network/frontdoors",
		"microsoft.web/sites/functions",
		"microsoft.storage/storageaccounts/fileservices",
		"microsoft.network/ddosprotectionplans",
		"microsoft.security/pricings",
		"microsoft.securityinsights",
		"microsoft.hybridcompute/machines",
		"microsoft.insights",
		"microsoft.authorization/policyassignments",
		"microsoft.devops/projects",
		"microsoft.logic/workflows",
		"microsoft.devops/pipelines",
		"microsoft.eventgrid/topics",
		"microsoft.cdn/profiles",
		"microsoft.network/networksecuritygroups",
		"microsoft.network/networkinterfaces",
		// Private endpoints place a PaaS resource's private callers on a subnet:
		// the KG's private-endpoint edges and the data-plane caller sources need
		// them as nodes (#43472).
		"microsoft.network/privateendpoints",
		"microsoft.recoveryservices/vaults",
		"microsoft.web/serverfarms",
		"microsoft.network/networkwatchers",
		"microsoft.compute/sshpublickeys",
		"microsoft.managedidentity/userassignedidentities",
		// Monitoring inventory, gated by azure_monitoring_inventory_enabled (off:
		// the services report ErrUnsupported and nothing is stored or archived).
		"microsoft.network/networkwatchers/flowlogs",
		"microsoft.insights/datacollectionrules",
		"microsoft.insights/components",
		"microsoft.monitor/accounts",
	},
	"gcp":          {"Compute Engine", "Cloud Storage", "BigQuery", "Cloud SQL", "Kubernetes Engine", "Cloud Pub/Sub", "Cloud Functions", "Cloud Run", "Cloud Monitoring", "Networking", "VM Manager", "Vertex AI", "Gemini API", "Cloud Load Balancing", "compute.googleapis.com/Disk", "compute.googleapis.com/NetworkInterface"},
	"cloudfoundry": {"apps", "spaces", "organizations", "routes", "service_instances", "builds", "deployments", "tasks", "service_credential_bindings"},
}

func discoverAndStoreResources(ctx *security.RequestContext, account providers.Account, accountId string) {
	for _, serviceName := range providerDefaultServices[strings.ToLower(account.CloudProvider)] {
		_, err := StoreResources(ctx, accountId, serviceName)
		if errors.Is(err, errors.ErrUnsupported) {
			ctx.GetLogger().Debug("service resources not collected", "error", err, "service", serviceName)
		} else if err != nil {
			ctx.GetLogger().Error("unable to discover service resources", "error", err, "service", serviceName)
		}
	}
}

func StoreResourcesAll(ctx *security.RequestContext, accountId string) (StoreResourcesResponse, error) {
	t0 := time.Now()
	availableServices, err := getAllServices(ctx, accountId)
	if err != nil {
		ctx.GetLogger().Error("unable to fetch available services", "error", err)
	}
	ctx.GetLogger().Info("fetched available services", "count", len(availableServices), "time", time.Since(t0).String())
	cnt := 0
	errs := []string{}
	for _, serviceName := range availableServices {
		d, err := StoreResources(ctx, accountId, serviceName)
		if err != nil {
			if !errors.Is(err, errors.ErrUnsupported) {
				ctx.GetLogger().Error("unable to store resources", "error", err, "serviceName", serviceName)
				errs = append(errs, err.Error())
			}
			continue
		}
		cnt += d.Count
		ctx.GetLogger().Info("stored resources", "count", d.Count, "time", time.Since(t0).String())
	}
	return StoreResourcesResponse{
		Count:    cnt,
		Duration: time.Since(t0),
		Errors:   errs,
	}, nil

}

// regionlessProviders are cloud providers whose APIs don't use regions for resource listing.
// These providers use alternative groupings (e.g., CloudFoundry uses org names stored in the
// "region" column, but the CF API itself doesn't filter by region). Skipping region-bootstrap
// logic for these prevents bootstrap deadlocks on fresh accounts.
var regionlessProviders = map[string]bool{
	"cloudfoundry": true,
}

// alwaysSelfDiscoverRegionsServices are services that must always defer region
// discovery to the provider (via the provider's own listAllRegions API). The
// usual flow constrains region scans to whatever regions are already represented
// in cloud_resourses for this account+service — which silently locks future
// refreshes to a subset when the FIRST scan was partial. Per-region resources
// like GCP subnets (one default subnet auto-created per region) hit this lock-in
// pathologically. See issue #31101 gap #5: only 1 of 44 GCP subnets emitted
// because the first refresh recorded only us-central1, then every subsequent
// refresh re-derived `regions = ['us-central1']` from that single row.
var alwaysSelfDiscoverRegionsServices = map[string]bool{
	"networking": true, // GCP networking (subnets are per-region)
}

// Global services that don't have region-specific resources (legitimate empty region case)
var globalServices = map[string]bool{
	"awsiam":           true,
	"amazons3":         true, // S3 buckets are global (though they have a region attribute)
	"amazonroute53":    true,
	"amazoncloudfront": true, // the provider lists distributions once, account-wide
	"awswaf":           true,
	"awsorganizations": true,
	"awsconfig":        true, // AWS Config is account-level, not region-scoped
}

// isGlobalAwsService checks if a service name corresponds to a global AWS service
// by normalizing the service name (lowercase, no spaces) and checking against the globalServices map
func isGlobalAwsService(serviceName string) bool {
	normalizedName := strings.ToLower(strings.ReplaceAll(serviceName, " ", ""))
	return globalServices[normalizedName]
}

// archivableRegions returns the queried regions minus the ones the provider
// reports it skipped this run (unreachable, throttled, or disabled for the
// account). A skipped region was not observed, so the absence of its resources
// from the fetch result says nothing — archiving them would flap rows to
// 'Deleted' until the next successful sync resurrects them.
func archivableRegions(queried, skipped []string) []string {
	if len(queried) == 0 || len(skipped) == 0 {
		return queried
	}
	return lo.Without(queried, skipped...)
}

// resolveArchiveRegions picks the region set archival reconciles against:
// archive when it was widened beyond the crawl set (an AWS allowlist that lost a
// region), otherwise the crawl set itself.
func resolveArchiveRegions(crawled, archive []string) []string {
	if len(archive) > 0 {
		return archive
	}
	return crawled
}

// boundRequestedRegions splits regions a caller asked to sync on an account with
// a region allowlist: crawl is the part the allowlist permits, and archive is
// every requested region, so rows in a requested region that left the list are
// retired rather than left active with nothing to refresh them.
func boundRequestedRegions(requested, allowed []string) (crawl, archive []string) {
	return lo.Intersect(requested, allowed), append([]string(nil), requested...)
}

func StoreResources(ctx *security.RequestContext, accountId string, serviceName string, regions ...string) (StoreResourcesResponse, error) {
	t0 := time.Now()

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		ctx.GetLogger().Error("unable to get dbms", "error", err)
		return StoreResourcesResponse{
			Count:    0,
			Duration: time.Since(t0),
		}, err
	}

	// Fetch account early to determine provider type for region logic.
	// Regionless providers (e.g., CloudFoundry) don't use AWS-style regions;
	// their APIs return all resources regardless of region parameter.
	accountInfo, _, accErr := getAccount(ctx, accountId)
	isRegionless := accErr == nil && regionlessProviders[strings.ToLower(accountInfo.CloudProvider)]

	// Services in alwaysSelfDiscoverRegionsServices skip the DB-history derivation
	// and let the provider list every region itself, breaking the partial-first-scan
	// lock-in described above.
	selfDiscoverRegions := alwaysSelfDiscoverRegionsServices[strings.ToLower(serviceName)]

	// archiveRegions is the region set the archival pass reconciles against. It
	// is normally just the crawl set, and stays nil until something needs the
	// two to differ — see the AWS allowlist branch below.
	var archiveRegions []string

	if len(regions) == 0 && !isRegionless && !selfDiscoverRegions {
		query := `select distinct region from cloud_resourses where account = $1 and lower(service_name) = lower($2) and region is not null and region != ''`
		err := dbms.QueryAndScan(&regions, query, accountId, serviceName)
		if err != nil {
			ctx.GetLogger().Error("unable to fetch regions from database", "error", err, "service", serviceName)
			return StoreResourcesResponse{
				Count:    0,
				Duration: time.Since(t0),
			}, err
		}

		// The regions this service has actually been seen in, captured before any
		// widening or override below. Archival reconciles against these too, so a
		// region that drops out of the crawl set still gets its rows retired.
		observedRegions := append([]string(nil), regions...)

		// GCP: widen to the account's full cross-service region footprint so a
		// service locked to a partial first scan is still crawled everywhere the
		// account operates — breaks the #31101 partial-first-scan lock-in beyond
		// the networking escape-hatch, using only already-collected, valid
		// regions (no new dependency). AWS/Azure keep the existing empty-only
		// fallback below to avoid widening their throttle-sensitive per-region
		// fan-out (#34455).
		if strings.EqualFold(accountInfo.CloudProvider, "gcp") && !isGlobalAwsService(serviceName) {
			var footprint []string
			// cloud_resourses also holds "global"/multi-region ("us")/zone codes
			// from global/storage/billing rows; those are dropped by the Go-side
			// shape filter in resolveGCPCrawlRegions, so no regex here — keeping it
			// out of SQL lets the query use the account index.
			footprintQuery := `select distinct region from cloud_resourses
							   where account = $1 and is_active = true
							   and region is not null and region != ''
							   order by region limit 50`
			if ferr := dbms.QueryAndScan(&footprint, footprintQuery, accountId); ferr != nil {
				// Non-fatal: widening is best-effort. The per-service regions
				// derived above are still usable, so log and fall through with an
				// empty footprint rather than skipping the whole service crawl.
				ctx.GetLogger().Warn("unable to fetch cross-service regions, proceeding with per-service regions", "error", ferr, "service", serviceName)
			}

			// Also seed from the billing export: Google reports spend per region
			// regardless of whether we have crawled it, so a resource in a region
			// no service has been crawled in yet is still reachable the day billing
			// shows spend there. Best-effort. Scoped to the last 30 days —
			// cloud_account_usage_report grows daily and this runs once per
			// service, so a full-history DISTINCT scan is wasteful; and the
			// shape filter lives in resolveGCPCrawlRegions (Go), not in SQL, so
			// the query stays index-friendly.
			var billingRegions []string
			billingQuery := `select distinct resource_region_code from cloud_account_usage_report
							 where account_id = $1
							 and start_date >= now() - interval '30 days'
							 and resource_region_code is not null and resource_region_code != ''
							 limit 50`
			if berr := dbms.QueryAndScan(&billingRegions, billingQuery, accountId); berr != nil {
				ctx.GetLogger().Warn("unable to fetch billing regions, proceeding without them", "error", berr, "service", serviceName)
			}

			// Union per-service + footprint + billing, keeping only real regional
			// values (see resolveGCPCrawlRegions).
			widened := resolveGCPCrawlRegions(regions, footprint, billingRegions)
			if len(widened) != len(regions) {
				ctx.GetLogger().Info("resolved GCP crawl regions from account footprint",
					"service", serviceName, "account", accountId,
					"per_service_regions", len(regions), "resolved_regions", len(widened))
			}
			regions = widened
		}

		// If no regions found for this service, try regions from other services in the account.
		// This helps when a new service is added but other services already have region data.
		if len(regions) == 0 {
			if !isGlobalAwsService(serviceName) {
				ctx.GetLogger().Warn("no existing regions found for service, attempting fallback region discovery",
					"service", serviceName,
					"account", accountId)

				fallbackQuery := `select distinct region from cloud_resourses
								   where account = $1
								   and region is not null
								   and region != ''
								   and is_active = true
								   order by region
								   limit 50`
				err := dbms.QueryAndScan(&regions, fallbackQuery, accountId)
				if err != nil {
					ctx.GetLogger().Error("unable to fetch fallback regions", "error", err, "service", serviceName)
					return StoreResourcesResponse{
						Count:    0,
						Duration: time.Since(t0),
					}, fmt.Errorf("unable to fetch fallback regions: %w", err)
				}

				if len(regions) > 0 {
					ctx.GetLogger().Info("using fallback regions from other active services",
						"service", serviceName,
						"account", accountId,
						"region_count", len(regions),
						"regions", regions)
				} else {
					// Fresh account bootstrap: no regions in DB at all.
					// All providers (AWS, Azure, GCP) can discover regions via their own API
					// when ListResources receives empty regions, so let them handle it.
					ctx.GetLogger().Info("no DB regions found - letting provider handle region discovery",
						"service", serviceName,
						"account", accountId)
				}
			}
		}

		// An AWS account with an operator-configured region allowlist crawls
		// exactly that list, overriding whatever history says. Deriving the crawl
		// set from cloud_resourses alone would lock the account to the regions
		// its first scan happened to cover, so adding a region to the list would
		// never take effect (the #31101 partial-first-scan lock-in).
		//
		// Archival keeps covering the regions we have rows for even after they
		// leave the list. Without that, de-listing a region would strand its
		// resources as is_active = true forever: they are never crawled again, so
		// they are never observed absent. Retiring them is reversible — re-adding
		// the region re-discovers them on the next sync.
		if strings.EqualFold(accountInfo.CloudProvider, "aws") {
			if allowed := awsProvider.ConfiguredRegions(accountInfo); len(allowed) > 0 {
				if dropped := lo.Without(observedRegions, allowed...); len(dropped) > 0 {
					ctx.GetLogger().Info("regions dropped from the account allowlist will be archived",
						"service", serviceName,
						"account", accountId,
						"dropped_regions", dropped)
				}
				archiveRegions = lo.Union(allowed, observedRegions)
				regions = allowed
			}
		}
	} else if isRegionless {
		ctx.GetLogger().Debug("regionless provider - skipping region bootstrap logic",
			"service", serviceName,
			"account", accountId,
			"provider", accountInfo.CloudProvider)
	} else if len(regions) > 0 && strings.EqualFold(accountInfo.CloudProvider, "aws") && !isGlobalAwsService(serviceName) {
		// Regions a caller passes in are bounded by the allowlist too. A region
		// outside it is one the account's policy forbids calling, and one denied
		// region fails the whole service, so crawling it would stop the service
		// from being stored at all. A requested region that left the list is not
		// crawled but is still archived, so its rows are retired just as on the
		// self-discovery path above.
		if allowed := awsProvider.ConfiguredRegions(accountInfo); len(allowed) > 0 {
			regions, archiveRegions = boundRequestedRegions(regions, allowed)
			if len(regions) == 0 {
				ctx.GetLogger().Info("skipping resource sync: no requested region is in the account allowlist",
					"service", serviceName,
					"account", accountId,
					"requested_regions", archiveRegions)
				return StoreResourcesResponse{Duration: time.Since(t0)}, nil
			}
		}
	}

	// For global AWS services, the regions list above is a stale cache of where
	// resources have been seen historically — using it as a filter would resurrect
	// the original bug (a bucket in a "new" region gets dropped because the region
	// isn't in the cached set). Strip it before passing to the provider; awsProvider
	// short-circuits global services to a single account-wide call regardless. The
	// archival path below uses isGlobalAwsService directly and is unaffected.
	providerRegions := regions
	if isGlobalAwsService(serviceName) {
		providerRegions = nil
	}

	resources, account, err := getResourcesInternal(ctx, accountId, providers.ListResourceRequest{
		ServiceName: serviceName,
		Regions:     providerRegions,
	})

	// Update agent status on every exit path so the UI always reflects the
	// latest sync attempt. Previously this defer lived after the error/empty
	// checks, so failed fetches (e.g. GCP SERVICE_DISABLED) never wrote a
	// "resources" entry to connection_status, leaving the UI stuck on
	// "Disconnected" with no last-sync time.
	defer func() {
		msg := ""
		if err != nil && !errors.Is(err, errors.ErrUnsupported) {
			msg = err.Error()
		}
		// Skip updating connection_status for unsupported services — they are
		// expected gaps (e.g. servicebus/namespaces with no provider impl) and
		// should not overwrite a previous successful sync entry.
		if errors.Is(err, errors.ErrUnsupported) {
			return
		}
		if uerr := updateOrCreateAgentStatus(ctx, accountId, AgentStatusConnected, msg, true, map[string]any{
			"account_number": account.AccountNumber,
			"resources": map[string]any{
				"updated_at": time.Now().UTC().Format(time.RFC3339),
				"last_job": map[string]any{
					"service_name": serviceName,
					"regions":      regions,
				},
				"err": msg,
			},
		}); uerr != nil {
			ctx.GetLogger().Error("Failed to update agent status", "error", uerr.Error())
		}
	}()

	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			ctx.GetLogger().Debug("service does not support resource listing", "serviceName", serviceName)
		} else {
			ctx.GetLogger().Error("unable to fetch resources", "error", err, "serviceName", serviceName, "regions", regions)
		}
		return StoreResourcesResponse{
			Count:    0,
			Duration: time.Since(t0),
		}, err
	}
	ctx.GetLogger().Info("pulled resources", "time", time.Since(t0).String(), "count", len(resources.Items), "regions_queried", len(regions))
	if resources.Incomplete {
		ctx.GetLogger().Warn("crawl incomplete: refreshing seen resources, skipping archival of unseen ones",
			"service", serviceName,
			"account", accountId,
			"reasons", resources.IncompleteReasons)
	}
	if len(resources.Items) == 0 && resources.Incomplete {
		return StoreResourcesResponse{
			Count:    0,
			Arns:     []string{},
			Duration: time.Since(t0),
		}, nil
	}
	if len(resources.Items) == 0 {
		// SAFEGUARD: Only archive if we actually queried specific regions OR it's a known global/regionless service.
		// When regions=[] and provider self-discovered regions but returned 0 items, a provider-level
		// failure (e.g., Azure getRegions timeout) could silently return 0 items without error,
		// causing unscoped archival of all existing resources for this service.
		if len(regions) == 0 && !isGlobalAwsService(serviceName) && !isRegionless {
			ctx.GetLogger().Warn("refusing to archive service data when zero regions were queried - possible bootstrap or provider failure",
				"service", serviceName,
				"account", accountId,
				"action", "skipping archival to prevent data loss")
			return StoreResourcesResponse{
				Count:    0,
				Arns:     []string{},
				Duration: time.Since(t0),
			}, nil
		}

		// Global services (S3, IAM, Route53, CloudFront, WAF, …) are account-wide,
		// so a region-scoped archive would leak rows whose region wasn't iterated.
		// Treat archival as unscoped for them — same logic as in storeResourcesInsert.
		archiveScopeRegions := archivableRegions(resolveArchiveRegions(regions, archiveRegions), resources.SkippedRegions)
		if isGlobalAwsService(serviceName) {
			archiveScopeRegions = nil
		} else if len(regions) > 0 && len(archiveScopeRegions) == 0 {
			// Every queried region was skipped (unreachable/throttled/disabled).
			// The provider's fail-open guard normally surfaces this as an error
			// before we get here; if it didn't, an empty scope must NOT fall
			// through to the unscoped-archival branch below — that would archive
			// the whole service off an unobserved result.
			ctx.GetLogger().Warn("refusing to archive: all queried regions were skipped this run",
				"service", serviceName,
				"account", accountId,
				"skipped_regions", resources.SkippedRegions)
			return StoreResourcesResponse{
				Count:    0,
				Arns:     []string{},
				Duration: time.Since(t0),
			}, nil
		}

		var archiveResourcesQuery string
		var args []any
		if len(archiveScopeRegions) > 0 {
			placeholders := make([]string, len(archiveScopeRegions))
			for i := range archiveScopeRegions {
				placeholders[i] = fmt.Sprintf("$%d", i+3)
			}
			archiveResourcesQuery = fmt.Sprintf(`update cloud_resourses set is_active = false, status = 'Deleted' where account = $1 and lower(service_name) = $2 and `+notYetArchived+` and (meta->>'nb_source' IS NULL OR meta->>'nb_source' != 'billing') and region in (%s)`, strings.Join(placeholders, ", "))
			args = append([]any{accountId, strings.ToLower(serviceName)}, lo.ToAnySlice(archiveScopeRegions)...)
		} else {
			archiveResourcesQuery = `update cloud_resourses set is_active = false, status = 'Deleted' where account = $1 and lower(service_name) = $2 and ` + notYetArchived + ` and (meta->>'nb_source' IS NULL OR meta->>'nb_source' != 'billing')`
			args = []any{accountId, strings.ToLower(serviceName)}
		}
		updatedResources, err := dbms.Exec(archiveResourcesQuery, args...)
		if err != nil {
			ctx.GetLogger().Error("unable to archive resources", "error", err, "service", serviceName)
			return StoreResourcesResponse{
				Count:    0,
				Arns:     []string{},
				Duration: time.Since(t0),
			}, err
		}
		if c, err := updatedResources.RowsAffected(); err == nil {
			ctx.GetLogger().Info("archived resources", "count", c, "service", serviceName, "regions_queried", archiveScopeRegions)
		}

		// Also deactivate billing-sourced resources for these regions.
		// When the API returns zero items, any billing resource in those regions no longer exists in AWS.
		var billingArchiveQuery string
		var billingArgs []any
		if len(archiveScopeRegions) > 0 {
			bPlaceholders := make([]string, len(archiveScopeRegions))
			for i := range archiveScopeRegions {
				bPlaceholders[i] = fmt.Sprintf("$%d", i+3)
			}
			billingArchiveQuery = fmt.Sprintf(`update cloud_resourses set is_active = false, status = 'Deleted' where account = $1 and lower(service_name) = $2 and `+notYetArchived+` and meta->>'nb_source' = 'billing' and `+notRolledUp+` and region in (%s)`, strings.Join(bPlaceholders, ", "))
			billingArgs = append([]any{accountId, strings.ToLower(serviceName)}, lo.ToAnySlice(archiveScopeRegions)...)
		} else {
			billingArchiveQuery = `update cloud_resourses set is_active = false, status = 'Deleted' where account = $1 and lower(service_name) = $2 and ` + notYetArchived + ` and meta->>'nb_source' = 'billing' and ` + notRolledUp
			billingArgs = []any{accountId, strings.ToLower(serviceName)}
		}
		if billingResult, billingErr := dbms.Exec(billingArchiveQuery, billingArgs...); billingErr != nil {
			ctx.GetLogger().Error("unable to archive billing resources", "error", billingErr, "service", serviceName)
		} else if c, billingErr := billingResult.RowsAffected(); billingErr == nil {
			ctx.GetLogger().Info("archived billing resources (zero-items path)", "count", c, "service", serviceName, "regions_queried", regions)
		}

		return StoreResourcesResponse{
			Count:    0,
			Arns:     []string{},
			Duration: time.Since(t0),
		}, nil
	}

	// AWS CloudFormation only: put each stack's managed-resource list on the
	// stack's own row, so the knowledge graph stops shelling out to
	// `aws cloudformation list-stack-resources` once per stack per build.
	//
	// Here and not inside the provider's GetResources on purpose: GetResources
	// runs inside main.go's per-region goroutine, where a returned throttle error
	// makes the collector skip that entire region for the cycle. Out here the
	// worst a failure can do is leave one stack's key absent, which the graph
	// reads as "never captured" and answers with its existing CLI path.
	//
	// Runs before the marshal below, so the keys ride the existing
	// `meta = EXCLUDED.meta` upsert with no SQL change.
	if strings.EqualFold(account.CloudProvider, "aws") && strings.EqualFold(serviceName, awsProvider.ServiceNameCloudFormation) {
		enrichCloudFormationStacks(ctx, dbms, accountId, account, resources.Items)
	}

	resourceMap := map[string]map[string]any{}
	t := time.Now().UTC().Format(time.RFC3339)
	var nilString *string
	isAzure := strings.EqualFold(account.CloudProvider, "azure")
	for _, item := range resources.Items {
		// Azure ARM resource IDs are case-insensitive. Normalize before storing
		// so this row collides with the realtime upsert (which also lowercases)
		// instead of creating a duplicate row with different casing.
		if isAzure {
			item.Id = strings.ToLower(item.Id)
			item.Arn = strings.ToLower(item.Arn)
		}
		resourceMapKey := buildExternalResourceId(account.CloudProvider, account.AccountNumber, item.Region, item.ServiceName, item.Type, item.Id, "")
		if _, ok := resourceMap[resourceMapKey]; ok {
			continue
		}
		tagsStr := []byte("{}")
		if len(item.Tags) > 0 {
			tagsStr, err = common.MarshalJson(item.Tags)
			if err != nil {
				ctx.GetLogger().Error("unable to marshal tags", "error", err)
				return StoreResourcesResponse{
					Count:    0,
					Duration: time.Since(t0),
				}, err
			}
		}

		if len(item.Meta) == 0 {
			ctx.GetLogger().Warn("resource has empty meta",
				"resource_id", item.Id, "service_name", item.ServiceName, "name", item.Name)
		}
		if item.Meta == nil {
			item.Meta = map[string]any{}
		}
		item.Meta["nb_source"] = "api"
		metaStr, err := common.MarshalJson(item.Meta)
		if err != nil {
			ctx.GetLogger().Error("unable to marshal meta", "error", err)
			return StoreResourcesResponse{
				Count:    0,
				Duration: time.Since(t0),
			}, err
		}
		resourceDbData := map[string]any{
			"id":                  uuid.New().String(),
			"created_at":          t,
			"created_by":          nilString,
			"updated_at":          t,
			"updated_by":          nilString,
			"resourse_id":         item.Id,
			"name":                item.Name,
			"type":                item.Type,
			"status":              lo.Ternary(item.Status != "", item.Status, providers.ResourceStatusActive),
			"resourse_created_on": item.CreatedAt.UTC(),
			"account":             accountId,
			"cloud_provider":      account.CloudProvider,
			"region":              item.Region,
			"arn":                 item.Arn,
			"tenant":              ctx.GetSecurityContext().GetTenantId(),
			"tags":                string(tagsStr),
			// Redacted on the serialized form: enrichment above runs after the
			// provider call, and JSON has no hand-built typed containers to miss.
			"meta":                 providers.RedactMetaJSON(string(metaStr)),
			"service_name":         item.ServiceName,
			"first_seen":           t,
			"last_seen":            t,
			"is_active":            true,
			"external_resource_id": resourceMapKey,
		}

		resourceMap[resourceMapKey] = resourceDbData
	}

	// Skipped regions are excluded from the archival scope; if that empties the
	// list, storeResourcesInsert falls back to the regions actually present in
	// resourceMap (never to unscoped archival for non-global services).
	err = storeResourcesInsert(ctx, dbms, accountId, serviceName, resourceMap, archivableRegions(resolveArchiveRegions(regions, archiveRegions), resources.SkippedRegions), !resources.Incomplete)
	if err != nil {
		ctx.GetLogger().Error("unable to insert resources", "error", err)
		return StoreResourcesResponse{
			Count:    len(resourceMap),
			Arns:     maps.Keys(resourceMap),
			Duration: time.Since(t0),
		}, err
	}

	return StoreResourcesResponse{
		Count:    len(resourceMap),
		Arns:     maps.Keys(resourceMap),
		Duration: time.Since(t0),
	}, nil
}

func storeResourcesInsert(ctx *security.RequestContext, dbms *common.DatabaseManager, accountId string, serviceName string, resourceMap map[string]map[string]any, regions []string, archive bool) error {
	if len(resourceMap) == 0 {
		return nil
	}
	unlock := lockStoreResources(accountId)
	defer unlock()

	// Collect all unique regions from the resourceMap to handle region-specific archiving.
	// For services flagged as global (IAM, S3, Route53, CloudFront, WAF, etc.) the API
	// is account-wide, so we deliberately archive without a region filter — region-scoped
	// archival would silently leak rows whose region wasn't in the iterated set
	// (e.g. an S3 bucket whose location moved out of the bootstrap regions list, or
	// "global"-tagged IAM/Route53 rows when the iteration only produced regional names).
	var allRegions []string
	if isGlobalAwsService(serviceName) {
		allRegions = nil
	} else if len(regions) > 0 {
		allRegions = regions
	} else {
		regionSet := make(map[string]struct{})
		for _, item := range resourceMap {
			if region, ok := item["region"].(string); ok && region != "" {
				regionSet[region] = struct{}{}
			}
		}
		allRegions = maps.Keys(regionSet)
	}

	_, err := dbms.DoInTransaction(func(tx common.DatabaseManagerTx) (any, error) {
		// archive is false when the crawl was incomplete: the upsert still refreshes what
		// was seen, but nothing is retired off a result that did not see everything.
		if archive {
			// Archive resources for this service and account (and regions if applicable)
			// This marks ALL resources for the service/account/region(s) as deleted
			// The subsequent UPSERT will reactivate only the resources that currently exist in AWS
			var archiveResourcesQuery string
			var archiveArgs []any

			if len(allRegions) > 0 {
				// Region-specific archiving: only archive resources in the regions being synced
				// This prevents marking resources in other regions as deleted
				placeholders := make([]string, len(allRegions))
				for i := range allRegions {
					placeholders[i] = fmt.Sprintf("$%d", i+3) // $3, $4, $5...
				}
				inClause := strings.Join(placeholders, ", ")
				archiveResourcesQuery = fmt.Sprintf(`update cloud_resourses set is_active = false, status = 'Deleted' where account = $1 and lower(service_name) = $2 and `+notYetArchived+` and (meta->>'nb_source' IS NULL OR meta->>'nb_source' != 'billing') and region in (%s)`, inClause)
				archiveArgs = []any{accountId, strings.ToLower(serviceName)}
				for _, region := range allRegions {
					archiveArgs = append(archiveArgs, region)
				}
			} else {
				// No regions in resourceMap (e.g., global services like IAM, S3)
				// Archive all resources for this service/account
				archiveResourcesQuery = `update cloud_resourses set is_active = false, status = 'Deleted' where account = $1 and lower(service_name) = $2 and ` + notYetArchived + ` and (meta->>'nb_source' IS NULL OR meta->>'nb_source' != 'billing')`
				archiveArgs = []any{accountId, strings.ToLower(serviceName)}
			}

			// Execute archiveResourcesQuery inside the transaction
			result, err := tx.Exec(archiveResourcesQuery, archiveArgs...)
			if err != nil {
				return nil, err
			}

			if rowsAffected, err := result.RowsAffected(); err == nil {
				// Note: This log will show the count of resources marked as deleted
				// Some of these will be reactivated by the subsequent UPSERT if they still exist
				ctx.GetLogger().Info("Archived resources before UPSERT",
					"service", serviceName,
					"account", accountId,
					"regions", allRegions,
					"archived_count", rowsAffected)
			}
		}

		batches := lo.Chunk(maps.Values(resourceMap), 100)

		// Determine cloud provider from first resource in map
		var cloudProvider string
		for _, resource := range resourceMap {
			if cp, ok := resource["cloud_provider"].(string); ok {
				cloudProvider = cp
				break
			}
		}

		// Fold legacy/case-divergent rows onto the canonical external_resource_id
		// before the (account, external_resource_id) upsert below. See
		// reconcileExternalResourceIds for why the two unique constraints on
		// cloud_resourses otherwise collide into a hard duplicate-key error.
		if !strings.EqualFold(cloudProvider, "azure") {
			if err := reconcileExternalResourceIds(tx, accountId, maps.Values(resourceMap)); err != nil {
				return nil, fmt.Errorf("reconcile external_resource_id: %w", err)
			}
		}

		for _, batch := range batches {
			batchMap := lo.SliceToMap(batch, func(item map[string]any) (string, map[string]any) {
				return item["external_resource_id"].(string), item
			})

			// Choose conflict strategy based on cloud provider
			// Azure: Use (account, external_resource_id) because Azure external_resource_id = resource_id (full path)
			// AWS/GCP: Use 5-column constraint to handle cases where external_resource_id varies (e.g., :data-transfer suffix)
			baseQuery := `INSERT INTO cloud_resourses (id, created_at, created_by, updated_at, updated_by, resourse_id, name, type, status, resourse_created_on, account, cloud_provider, region, arn, tenant, tags, meta, service_name, first_seen, last_seen, is_active, external_resource_id)
											values (:id, :created_at, :created_by, :updated_at, :updated_by, :resourse_id, :name, :type, :status, :resourse_created_on, :account, :cloud_provider, :region, :arn, :tenant, :tags, :meta, :service_name, :first_seen, :last_seen, :is_active, :external_resource_id)`
			var conflictClause string
			if strings.EqualFold(cloudProvider, "azure") {
				conflictClause = `
								 on conflict (account, external_resource_id)
								 	do update set
												last_seen = EXCLUDED.last_seen,
												status = EXCLUDED.status,
												meta = EXCLUDED.meta,
												is_active = EXCLUDED.is_active,
												tags = EXCLUDED.tags,
												arn = EXCLUDED.arn,
												resourse_created_on = EXCLUDED.resourse_created_on,
												resourse_id = EXCLUDED.resourse_id,
												name = EXCLUDED.name,
												type = EXCLUDED.type,
												region = EXCLUDED.region,
												service_name = EXCLUDED.service_name`
			} else {
				// AWS/GCP: arbiter on (account, external_resource_id) — the
				// canonical identity, referenced by spends and events — paired
				// with the reconcileExternalResourceIds pre-step before this
				// loop. Deliberately does NOT update the natural-key columns
				// (resourse_id/type/region/service_name): an external_resource_id
				// match can land on a row whose 5-column key differs, and
				// rewriting it could violate the 5-column unique index.
				conflictClause = `
								 on conflict (account, external_resource_id)
								 	do update set
												last_seen = EXCLUDED.last_seen,
												status = EXCLUDED.status,
												meta = EXCLUDED.meta,
												is_active = EXCLUDED.is_active,
												tags = EXCLUDED.tags,
												arn = EXCLUDED.arn,
												resourse_created_on = EXCLUDED.resourse_created_on,
												name = EXCLUDED.name`
			}
			query := baseQuery + conflictClause

			_, err := tx.NamedExec(query, maps.Values(batchMap))
			if err != nil {
				return nil, err
			}
		}

		// nb-40328: the AWS/GCP conflict clause above deliberately skips `region`,
		// so any provider's casing fix for region (not just the BigQuery one that
		// prompted this) never reaches pre-existing rows. Backfill here for every
		// AWS/GCP service, case-only, guarded against the 5-column unique index.
		if !strings.EqualFold(cloudProvider, "azure") {
			if _, normalizeErr := tx.Exec(`
				update cloud_resourses t
				set region = lower(t.region)
				where t.account = $1
				  and lower(t.service_name) = $2
				  and t.region <> lower(t.region)
				  and not exists (
				    select 1 from cloud_resourses d
				    where d.account = t.account
				      and d.resourse_id = t.resourse_id
				      and d.type = t.type
				      and d.service_name = t.service_name
				      and d.region = lower(t.region)
				      and d.id <> t.id
				  )`,
				accountId, strings.ToLower(serviceName)); normalizeErr != nil {
				return nil, fmt.Errorf("normalize stored region casing for %s: %w", serviceName, normalizeErr)
			}
		}

		// Reconcile billing-sourced resources: API discovery is source of truth.
		// Deactivate billing resources for this service/account/regions that were NOT returned by the API.
		fetchedIDs := make([]string, 0, len(resourceMap))
		for _, item := range resourceMap {
			if id, ok := item["resourse_id"].(string); ok && id != "" {
				fetchedIDs = append(fetchedIDs, id)
			}
		}
		if archive && len(fetchedIDs) > 0 {
			var billingReconcileQuery string
			var billingReconcileArgs []any
			if len(allRegions) > 0 {
				regionPlaceholders := make([]string, len(allRegions))
				for i := range allRegions {
					regionPlaceholders[i] = fmt.Sprintf("$%d", i+3)
				}
				idPlaceholders := make([]string, len(fetchedIDs))
				for i := range fetchedIDs {
					idPlaceholders[i] = fmt.Sprintf("$%d", len(allRegions)+3+i)
				}
				billingReconcileQuery = fmt.Sprintf(
					`update cloud_resourses set is_active = false, status = 'Deleted' where account = $1 and lower(service_name) = $2 and status != 'Deleted' and meta->>'nb_source' = 'billing' and `+notRolledUp+` and region in (%s) and resourse_id not in (%s)`,
					strings.Join(regionPlaceholders, ", "),
					strings.Join(idPlaceholders, ", "),
				)
				billingReconcileArgs = []any{accountId, strings.ToLower(serviceName)}
				for _, r := range allRegions {
					billingReconcileArgs = append(billingReconcileArgs, r)
				}
				for _, id := range fetchedIDs {
					billingReconcileArgs = append(billingReconcileArgs, id)
				}
			} else {
				idPlaceholders := make([]string, len(fetchedIDs))
				for i := range fetchedIDs {
					idPlaceholders[i] = fmt.Sprintf("$%d", i+3)
				}
				billingReconcileQuery = fmt.Sprintf(
					`update cloud_resourses set is_active = false, status = 'Deleted' where account = $1 and lower(service_name) = $2 and status != 'Deleted' and meta->>'nb_source' = 'billing' and `+notRolledUp+` and resourse_id not in (%s)`,
					strings.Join(idPlaceholders, ", "),
				)
				billingReconcileArgs = []any{accountId, strings.ToLower(serviceName)}
				for _, id := range fetchedIDs {
					billingReconcileArgs = append(billingReconcileArgs, id)
				}
			}
			if result, billingErr := tx.Exec(billingReconcileQuery, billingReconcileArgs...); billingErr != nil {
				ctx.GetLogger().Error("billing reconciliation failed", "error", billingErr, "service", serviceName)
			} else if c, billingErr := result.RowsAffected(); billingErr == nil && c > 0 {
				ctx.GetLogger().Info("deactivated stale billing resources", "count", c, "service", serviceName, "regions", allRegions)
			} else {
				ctx.GetLogger().Debug("billing reconciliation: no stale resources found", "service", serviceName, "regions", allRegions, "fetchedIDs_count", len(fetchedIDs))
			}
		}

		return nil, nil
	})

	if err != nil {
		return err
	}

	return nil
}
