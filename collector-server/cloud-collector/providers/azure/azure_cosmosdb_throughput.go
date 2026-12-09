package azure

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/config"
	"nudgebee/collector/cloud/providers"
	"nudgebee/collector/cloud/providers/constants"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/advisor/armadvisor"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cosmos/armcosmos"
)

// Throughput sizing for Cosmos DB NoSQL accounts (docs/ee/azure-cosmosdb-throughput-sizing-spec.md).
// The account carries no RU settings: throughput is reserved on a database (shared
// by its containers) or a container (dedicated), so the rules read both at
// recommendation time and size each throughput owner against 14 days of usage.
// Advice only: these rules have no apply command.

const (
	cosmosSizingWindow        = 14 * 24 * time.Hour
	cosmosSizingMinDays       = 7    // less history than this gives no sizing advice
	cosmosOversizedPeakRatio  = 0.5  // peak usage below this share of reserved RU/s is oversized
	cosmosSizingHeadroom      = 1.3  // recommended = peak × headroom
	cosmosMinSavingsRatio     = 0.10 // smaller savings are not worth the change
	cosmosMinMonthlySavings   = 1.0  // dollars: below this nothing is recommended (the disk performance rule's floor)
	cosmosMinManualRU         = 400  // the smallest manual throughput Azure accepts
	cosmosMinAutoscaleMaxRU   = 1000 // the smallest autoscale max Azure accepts
	cosmosAutoscaleFloorRatio = 0.10 // autoscale bills at least 10% of max every hour
	cosmosThrottledMinPerHour = 10   // fewer 429s in an hour are noise, whatever their share
	cosmosThrottledRate       = 0.05 // share of an hour's requests answered 429; Azure treats 1–5% as healthy
	cosmosThrottledDays       = 3
	cosmosMaxOwnersPerAccount = 200
	cosmosHoursPerMonth       = 730

	cosmosMetricNamespace = "Microsoft.DocumentDB/databaseAccounts"

	// Azure Advisor recommendation types that already cover a throughput owner;
	// one of them on an owner or its account means no Nudgebee sizing rule for it.
	advisorCosmosEnableAutoscale = "cdf51428-a41b-4735-ba23-39f3b7cde20c"
	advisorCosmosIdleContainers  = "a4255ba5-b07e-45ae-99ca-25e6c2079e3c"

	ruleCosmosManualOversized    = constants.AzureCosmosDBManualThroughputOversized
	ruleCosmosAutoscaleOversized = constants.AzureCosmosDBAutoscaleMaxOversized
	ruleCosmosThrottled          = constants.AzureCosmosDBThroughputThrottled
)

// cosmosThroughputRules are the rules a throughput owner can raise, each with its
// category: a placeholder for an owner that could not be evaluated names them all.
var cosmosThroughputRules = []struct {
	name     string
	category providers.RecommendationCategory
}{
	{ruleCosmosManualOversized, providers.RecommendationCategoryRightSizing},
	{ruleCosmosAutoscaleOversized, providers.RecommendationCategoryRightSizing},
	{ruleCosmosThrottled, providers.RecommendationCategoryConfiguration},
}

// cosmosThroughputOwner is a database with shared throughput or a container with
// dedicated throughput.
type cosmosThroughputOwner struct {
	ID           string // ARM id of the database or container
	Database     string
	Container    string // empty for a database's shared throughput
	Manual       int32  // RU/s, 0 when autoscale
	AutoscaleMax int32  // RU/s, 0 when manual
	Minimum      int32  // the lowest RU/s (or max) Azure will accept, 0 when unknown
	// MixedThroughput is set on a database with shared throughput that also has
	// containers with their own. Its metrics, filtered by database only, then include
	// those containers too, so they cannot be read as the shared throughput's usage.
	MixedThroughput bool
}

// cosmosUnevaluated names what a run could not evaluate: one resource, or, when
// Children is set, every throughput owner under it.
type cosmosUnevaluated struct {
	ID       string
	Children bool
}

func (o cosmosThroughputOwner) autoscale() bool { return o.AutoscaleMax > 0 }

func (o cosmosThroughputOwner) reserved() float64 {
	if o.autoscale() {
		return float64(o.AutoscaleMax)
	}
	return float64(o.Manual)
}

// cosmosOwnerUsage is a throughput owner's hourly usage over the window.
type cosmosOwnerUsage struct {
	NormalizedMax   []float64 // hourly Maximum of NormalizedRUConsumption, percent of reserved RU/s
	NormalizedTimes []time.Time
	Throttled       []float64 // hourly count of requests answered 429
	ThrottledTimes  []time.Time
	Total           []float64 // hourly count of all requests
	TotalTimes      []time.Time
}

// cosmosPricing is the retail price of 100 RU/s for one hour in the account's region.
type cosmosPricing struct {
	Manual    float64
	Autoscale float64
	Err       error
}

// cosmosSizing is what one owner's usage concludes.
type cosmosSizing struct {
	Rule          string
	RecommendedRU int32
	PeakRU        float64
	PeakPercent   float64
	DaysObserved  int
	Savings       float64
	Reason        string
	// Unpriced: the owner looks oversized but the price could not be read, so the
	// saving and the dollar floor are unknown. Reported as not evaluated, not as a
	// card without a saving.
	Unpriced bool
}

// evaluateCosmosThroughput sizes one owner. A throttled owner is never also told
// to lower its throughput.
func evaluateCosmosThroughput(owner cosmosThroughputOwner, usage cosmosOwnerUsage, price cosmosPricing, regions int, sizingAllowed bool) *cosmosSizing {
	if regions < 1 {
		regions = 1
	}
	peakPercent := maxOf(usage.NormalizedMax)
	sizing := &cosmosSizing{
		PeakPercent:  peakPercent,
		PeakRU:       peakPercent / 100 * owner.reserved(),
		DaysObserved: distinctDays(usage.NormalizedTimes),
	}

	if throttledDays(usage) >= cosmosThrottledDays {
		sizing.Rule = ruleCosmosThrottled
		sizing.Reason = fmt.Sprintf("More than %.0f%% of requests were rate-limited (HTTP 429) in some hours on %d or more of the last %d days. Raise the throughput, or spread the load if one partition key is hot.", cosmosThrottledRate*100, cosmosThrottledDays, int(cosmosSizingWindow.Hours()/24))
		return sizing
	}

	if !sizingAllowed || sizing.DaysObserved < cosmosSizingMinDays || owner.reserved() <= 0 {
		return nil
	}
	if sizing.PeakRU >= cosmosOversizedPeakRatio*owner.reserved() {
		return nil
	}

	if owner.autoscale() {
		newMax := max(roundUp(sizing.PeakRU*cosmosSizingHeadroom, 1000), owner.Minimum, cosmosMinAutoscaleMaxRU)
		if newMax >= owner.AutoscaleMax {
			return nil
		}
		hourly := make([]float64, len(usage.NormalizedMax))
		for i, p := range usage.NormalizedMax {
			hourly[i] = p / 100 * float64(owner.AutoscaleMax)
		}
		current, after := autoscaleBilledRU(hourly, float64(owner.AutoscaleMax)), autoscaleBilledRU(hourly, float64(newMax))
		if current <= 0 || (current-after)/current < cosmosMinSavingsRatio {
			return nil
		}
		sizing.Rule = ruleCosmosAutoscaleOversized
		sizing.RecommendedRU = newMax
		if price.Err != nil {
			sizing.Unpriced = true
			return sizing
		}
		// Billed RU/s per hour, averaged over the observed hours and scaled to a month.
		sizing.Savings = (current - after) / float64(len(hourly)) / 100 * price.Autoscale * cosmosHoursPerMonth * float64(regions)
		if sizing.Savings < cosmosMinMonthlySavings {
			return nil
		}
		sizing.Reason = fmt.Sprintf("Autoscale max is %d RU/s but peak usage over the last %d days was %.0f RU/s. Autoscale bills at least 10%% of the max every hour, so a lower max lowers the bill in quiet hours.", owner.AutoscaleMax, sizing.DaysObserved, sizing.PeakRU)
		return sizing
	}

	recommended := max(roundUp(sizing.PeakRU*cosmosSizingHeadroom, 100), owner.Minimum, cosmosMinManualRU)
	if float64(recommended) > (1-cosmosMinSavingsRatio)*float64(owner.Manual) {
		return nil
	}
	sizing.Rule = ruleCosmosManualOversized
	sizing.RecommendedRU = recommended
	if price.Err != nil {
		sizing.Unpriced = true
		return sizing
	}
	sizing.Savings = float64(owner.Manual-recommended) / 100 * price.Manual * cosmosHoursPerMonth * float64(regions)
	if sizing.Savings < cosmosMinMonthlySavings {
		return nil
	}
	sizing.Reason = fmt.Sprintf("Provisioned %d RU/s but peak usage over the last %d days was %.0f RU/s. %d RU/s keeps %.0f%% headroom over that peak.", owner.Manual, sizing.DaysObserved, sizing.PeakRU, recommended, (cosmosSizingHeadroom-1)*100)
	return sizing
}

// autoscaleBilledRU sums the RU/s autoscale bills over the given hours at one max:
// each hour the usage, but never less than 10% of the max.
func autoscaleBilledRU(hourlyRU []float64, max float64) float64 {
	floor := cosmosAutoscaleFloorRatio * max
	var total float64
	for _, u := range hourlyRU {
		total += math.Max(u, floor)
	}
	return total
}

// throttledDays counts the days with an hour where more than cosmosThrottledRate of
// requests were answered 429 (and at least cosmosThrottledMinPerHour of them). A raw
// count would flag a busy container whose 429s are a sliver of its traffic.
func throttledDays(usage cosmosOwnerUsage) int {
	totals := make(map[time.Time]float64, len(usage.Total))
	for i, v := range usage.Total {
		if i < len(usage.TotalTimes) {
			totals[usage.TotalTimes[i].UTC()] = v
		}
	}
	days := map[string]bool{}
	for i, c := range usage.Throttled {
		if i >= len(usage.ThrottledTimes) || c < cosmosThrottledMinPerHour {
			continue
		}
		hour := usage.ThrottledTimes[i].UTC()
		if total := totals[hour]; total > 0 && c/total > cosmosThrottledRate {
			days[hour.Format("2006-01-02")] = true
		}
	}
	return len(days)
}

func distinctDays(times []time.Time) int {
	days := map[string]bool{}
	for _, t := range times {
		days[t.UTC().Format("2006-01-02")] = true
	}
	return len(days)
}

// maxOf is the largest value, or 0 for none: an owner with no metric points
// has no peak.
func maxOf(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	m := values[0]
	for _, v := range values[1:] {
		m = math.Max(m, v)
	}
	return m
}

func roundUp(v float64, step int32) int32 {
	return int32(math.Ceil(v/float64(step))) * step
}

// isCosmosNoSQLProvisioned reports whether an account is on the NoSQL API and not
// serverless, the only accounts v1 sizes. Kind GlobalDocumentDB is NoSQL unless a
// capability switches it to Cassandra, Table or Gremlin; MongoDB accounts have
// their own kind.
func isCosmosNoSQLProvisioned(meta map[string]any) bool {
	if kind, _ := meta["kind"].(string); !strings.EqualFold(kind, "GlobalDocumentDB") {
		return false
	}
	props, _ := meta["properties"].(map[string]any)
	caps, _ := props["capabilities"].([]any)
	for _, c := range caps {
		capMap, _ := c.(map[string]any)
		name, _ := capMap["name"].(string)
		switch strings.ToLower(name) {
		case "enableserverless", "enablecassandra", "enabletable", "enablegremlin":
			return false
		}
	}
	return true
}

// cosmosSQLThroughputReader is the part of the Cosmos SQL API the sizing rules read.
type cosmosSQLThroughputReader interface {
	listDatabases() ([]*armcosmos.SQLDatabaseGetResults, error)
	databaseThroughput(database string) (*armcosmos.ThroughputSettingsGetPropertiesResource, error)
	listContainers(database string) ([]*armcosmos.SQLContainerGetResults, error)
	containerThroughput(database, container string) (*armcosmos.ThroughputSettingsGetPropertiesResource, error)
}

// errNoThroughput means the resource has no throughput of its own: a database
// whose containers each have dedicated throughput, or a container that uses its
// database's shared throughput. Azure answers both with 404.
var errNoThroughput = errors.New("no throughput of its own")

// listCosmosThroughputOwners lists the databases with shared throughput and the
// containers with dedicated throughput, up to the per-account cap, and what it could
// not read: those owners' rows must not read as "no longer applies" this run.
func listCosmosThroughputOwners(ctx providers.CloudProviderContext, reader cosmosSQLThroughputReader, accountID string) ([]cosmosThroughputOwner, []cosmosUnevaluated, error) {
	databases, err := reader.listDatabases()
	if err != nil {
		return nil, nil, err
	}
	var owners []cosmosThroughputOwner
	var unevaluated []cosmosUnevaluated
	for _, db := range databases {
		if db == nil || db.Name == nil || db.ID == nil {
			continue
		}
		if len(owners) >= cosmosMaxOwnersPerAccount {
			// The owners not listed are unknown, so cover everything under the account.
			ctx.GetLogger().Info("azure cosmosdb: throughput owner cap reached, sizing the first ones only", "cap", cosmosMaxOwnersPerAccount)
			unevaluated = append(unevaluated, cosmosUnevaluated{ID: accountID, Children: true})
			break
		}
		sharedAt := -1
		if settings, err := reader.databaseThroughput(*db.Name); err == nil {
			owners = append(owners, throughputOwner(*db.ID, *db.Name, "", settings))
			sharedAt = len(owners) - 1
		} else if !errors.Is(err, errNoThroughput) {
			ctx.GetLogger().Warn("azure cosmosdb: database throughput unreadable, skipping it", "database", *db.ID, "error", err)
			unevaluated = append(unevaluated, cosmosUnevaluated{ID: *db.ID})
		}

		containers, err := reader.listContainers(*db.Name)
		if err != nil {
			ctx.GetLogger().Warn("azure cosmosdb: containers unreadable, skipping them", "database", *db.ID, "error", err)
			unevaluated = append(unevaluated, cosmosUnevaluated{ID: *db.ID, Children: true})
			continue
		}
		for _, c := range containers {
			if c == nil || c.Name == nil || c.ID == nil {
				continue
			}
			if len(owners) >= cosmosMaxOwnersPerAccount {
				unevaluated = append(unevaluated, cosmosUnevaluated{ID: accountID, Children: true})
				break
			}
			settings, err := reader.containerThroughput(*db.Name, *c.Name)
			if err != nil {
				if !errors.Is(err, errNoThroughput) {
					ctx.GetLogger().Warn("azure cosmosdb: container throughput unreadable, skipping it", "container", *c.ID, "error", err)
					unevaluated = append(unevaluated, cosmosUnevaluated{ID: *c.ID})
				}
				continue
			}
			owners = append(owners, throughputOwner(*c.ID, *db.Name, *c.Name, settings))
			if sharedAt >= 0 {
				owners[sharedAt].MixedThroughput = true
			}
		}
	}
	return owners, unevaluated, nil
}

func throughputOwner(id, database, container string, settings *armcosmos.ThroughputSettingsGetPropertiesResource) cosmosThroughputOwner {
	owner := cosmosThroughputOwner{ID: id, Database: database, Container: container}
	if settings == nil {
		return owner
	}
	if settings.AutoscaleSettings != nil && settings.AutoscaleSettings.MaxThroughput != nil {
		owner.AutoscaleMax = *settings.AutoscaleSettings.MaxThroughput
	} else if settings.Throughput != nil {
		owner.Manual = *settings.Throughput
	}
	if settings.MinimumThroughput != nil {
		if minimum, err := strconv.Atoi(*settings.MinimumThroughput); err == nil && minimum >= math.MinInt32 && minimum <= math.MaxInt32 {
			owner.Minimum = int32(minimum)
		}
	}
	return owner
}

// sdkCosmosSQLReader reads one account through armcosmos.
type sdkCosmosSQLReader struct {
	ctx           providers.CloudProviderContext
	client        *armcosmos.SQLResourcesClient
	resourceGroup string
	accountName   string
}

func (r sdkCosmosSQLReader) listDatabases() ([]*armcosmos.SQLDatabaseGetResults, error) {
	var out []*armcosmos.SQLDatabaseGetResults
	pager := r.client.NewListSQLDatabasesPager(r.resourceGroup, r.accountName, nil)
	for pager.More() {
		page, err := pager.NextPage(r.ctx.GetContext())
		if err != nil {
			return nil, err
		}
		out = append(out, page.Value...)
	}
	return out, nil
}

func (r sdkCosmosSQLReader) databaseThroughput(database string) (*armcosmos.ThroughputSettingsGetPropertiesResource, error) {
	resp, err := r.client.GetSQLDatabaseThroughput(r.ctx.GetContext(), r.resourceGroup, r.accountName, database, nil)
	return throughputResource(resp.ThroughputSettingsGetResults, err)
}

func (r sdkCosmosSQLReader) listContainers(database string) ([]*armcosmos.SQLContainerGetResults, error) {
	var out []*armcosmos.SQLContainerGetResults
	pager := r.client.NewListSQLContainersPager(r.resourceGroup, r.accountName, database, nil)
	for pager.More() {
		page, err := pager.NextPage(r.ctx.GetContext())
		if err != nil {
			return nil, err
		}
		out = append(out, page.Value...)
	}
	return out, nil
}

func (r sdkCosmosSQLReader) containerThroughput(database, container string) (*armcosmos.ThroughputSettingsGetPropertiesResource, error) {
	resp, err := r.client.GetSQLContainerThroughput(r.ctx.GetContext(), r.resourceGroup, r.accountName, database, container, nil)
	return throughputResource(resp.ThroughputSettingsGetResults, err)
}

func throughputResource(result armcosmos.ThroughputSettingsGetResults, err error) (*armcosmos.ThroughputSettingsGetPropertiesResource, error) {
	if err != nil {
		var respErr *azcore.ResponseError
		if errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound {
			return nil, errNoThroughput
		}
		return nil, err
	}
	if result.Properties == nil || result.Properties.Resource == nil {
		return nil, errNoThroughput
	}
	return result.Properties.Resource, nil
}

// cosmosAdvisorCoverage returns the lowercased resource ids Azure Advisor already
// covers with an enable-autoscale or idle-container recommendation. A failure
// leaves the set empty: dedup is skipped, the rules are not.
func cosmosAdvisorCoverage(ctx providers.CloudProviderContext, account providers.Account) map[string]bool {
	covered := map[string]bool{}
	cred, session, err := getAzureCredsForAccount(ctx, account)
	if err != nil {
		return covered
	}
	for _, subID := range strings.Split(session.SubscriptionID, ",") {
		subID = strings.TrimSpace(subID)
		if subID == "" {
			continue
		}
		client, err := armadvisor.NewRecommendationsClient(subID, cred, getAzureAuditOpts(ctx))
		if err != nil {
			ctx.GetLogger().Warn("azure cosmosdb: advisor unavailable, sizing without dedup", "subscription", subID, "error", err)
			continue
		}
		pager := client.NewListPager(&armadvisor.RecommendationsClientListOptions{Filter: to.Ptr("Category eq 'Cost'")})
		for pager.More() {
			page, err := pager.NextPage(ctx.GetContext())
			if err != nil {
				ctx.GetLogger().Warn("azure cosmosdb: advisor list failed, sizing without dedup", "subscription", subID, "error", err)
				break
			}
			for _, item := range page.Value {
				if item == nil || item.Properties == nil || item.Properties.RecommendationTypeID == nil ||
					item.Properties.ResourceMetadata == nil || item.Properties.ResourceMetadata.ResourceID == nil {
					continue
				}
				switch strings.ToLower(*item.Properties.RecommendationTypeID) {
				case advisorCosmosEnableAutoscale, advisorCosmosIdleContainers:
					covered[strings.ToLower(*item.Properties.ResourceMetadata.ResourceID)] = true
				}
			}
		}
	}
	return covered
}

// throughputRecommendations sizes the throughput owners of one NoSQL account. What
// it cannot evaluate this run is reported as placeholders (see
// providers.Recommendation.Unevaluated), so a failed read leaves earlier rows alone
// rather than archiving them until the next good run. advisorCovered is filled on
// first use, so accounts that are skipped before any Azure call cost no Advisor read.
func (s *cosmosDBService) throughputRecommendations(ctx providers.CloudProviderContext, account providers.Account, filter providers.ListRecommendationsRequest, resource providers.Resource, advisorCovered func() map[string]bool) []providers.Recommendation {
	if !config.Config.CloudCollectorCosmosThroughputRuleEnabled || filter.SkipCosmosThroughput || !isCosmosNoSQLProvisioned(resource.Meta) {
		return nil
	}
	accountUnevaluated := cosmosPlaceholders(resource, []cosmosUnevaluated{{ID: resource.Id, Children: true}})

	cred, _, err := getAzureCredsForAccount(ctx, account)
	if err != nil {
		ctx.GetLogger().Debug("azure cosmosdb: no credentials, skipping throughput sizing", "resourceId", resource.Id, "error", err)
		return accountUnevaluated
	}
	segments := parseAzureResourceIDSegments(resource.Id)
	subID, rg, name := segments["subscriptions"], segments["resourcegroups"], segments["databaseaccounts"]
	if subID == "" || rg == "" || name == "" {
		return nil
	}
	client, err := armcosmos.NewSQLResourcesClient(subID, cred, getAzureAuditOpts(ctx))
	if err != nil {
		ctx.GetLogger().Warn("azure cosmosdb: sql resources client unavailable", "resourceId", resource.Id, "error", err)
		return accountUnevaluated
	}
	owners, unevaluated, err := listCosmosThroughputOwners(ctx, sdkCosmosSQLReader{ctx: ctx, client: client, resourceGroup: rg, accountName: name}, resource.Id)
	if err != nil {
		ctx.GetLogger().Warn("azure cosmosdb: databases unreadable, skipping throughput sizing", "resourceId", resource.Id, "error", err)
		return accountUnevaluated
	}

	props, _ := resource.Meta["properties"].(map[string]any)
	locations, _ := props["locations"].([]any)
	multiRegionWrites, _ := props["enableMultipleWriteLocations"].(bool)
	var pricing cosmosPricing
	var covered map[string]bool
	if len(owners) > 0 {
		pricing = s.cosmosPricing(ctx, resource.Region)
		covered = advisorCovered()
	}

	var recs []providers.Recommendation
	for _, owner := range owners {
		if owner.MixedThroughput {
			unevaluated = append(unevaluated, cosmosUnevaluated{ID: owner.ID})
			continue
		}
		usage, err := s.cosmosOwnerUsage(ctx, account, resource, owner)
		if err != nil {
			ctx.GetLogger().Warn("azure cosmosdb: usage unreadable, skipping owner", "owner", owner.ID, "error", err)
			unevaluated = append(unevaluated, cosmosUnevaluated{ID: owner.ID})
			continue
		}
		sizing := evaluateCosmosThroughput(owner, usage, pricing, len(locations), cosmosSizingAllowed(resource, owner, covered))
		if sizing == nil {
			continue
		}
		if sizing.Unpriced {
			unevaluated = append(unevaluated, cosmosUnevaluated{ID: owner.ID})
			continue
		}
		recs = append(recs, cosmosSizingRecommendation(account, resource, owner, sizing, pricing, len(locations), multiRegionWrites))
	}
	return append(recs, cosmosPlaceholders(resource, unevaluated)...)
}

// cosmosSizingAllowed reports whether an owner may get an oversized rule; throttling
// is reported either way. Not on a free-tier account: its first 1000 RU/s are free
// across all its databases and containers, so a per-owner saving cannot be priced
// (Advisor covers free-tier accounts above the allowance). Not when Advisor already
// names the owner or its account.
func cosmosSizingAllowed(resource providers.Resource, owner cosmosThroughputOwner, advisorCovered map[string]bool) bool {
	props, _ := resource.Meta["properties"].(map[string]any)
	if freeTier, _ := props["enableFreeTier"].(bool); freeTier {
		return false
	}
	return !advisorCovered[strings.ToLower(resource.Id)] && !advisorCovered[strings.ToLower(owner.ID)]
}

// cosmosPlaceholders turns what could not be evaluated into one placeholder per
// throughput rule, keyed the way those rules' rows are stored (the owner's id).
func cosmosPlaceholders(resource providers.Resource, unevaluated []cosmosUnevaluated) []providers.Recommendation {
	var out []providers.Recommendation
	for _, u := range unevaluated {
		target := resource
		target.Id = u.ID
		for _, rule := range cosmosThroughputRules {
			placeholder := providers.UnevaluatedRecommendation(rule.name, rule.category, target)
			placeholder.UnevaluatedChildren = u.Children
			out = append(out, placeholder)
		}
	}
	return out
}

func (s *cosmosDBService) cosmosPricing(ctx providers.CloudProviderContext, region string) cosmosPricing {
	pc := GetPricingCache()
	manual, err := pc.GetCosmosThroughputPrice(ctx, region, false)
	if err != nil {
		return cosmosPricing{Err: err}
	}
	autoscale, err := pc.GetCosmosThroughputPrice(ctx, region, true)
	if err != nil {
		return cosmosPricing{Err: err}
	}
	return cosmosPricing{Manual: manual, Autoscale: autoscale}
}

// cosmosOwnerUsage reads an owner's hourly peak usage, throttled and total requests over
// the window. Shared throughput is filtered by database, dedicated by container.
func (s *cosmosDBService) cosmosOwnerUsage(ctx providers.CloudProviderContext, account providers.Account, resource providers.Resource, owner cosmosThroughputOwner) (cosmosOwnerUsage, error) {
	end := time.Now().UTC()
	start := end.Add(-cosmosSizingWindow)
	dims := map[string]string{"DatabaseName": owner.Database}
	if owner.Container != "" {
		dims["CollectionName"] = owner.Container
	}
	query := func(metric, statistic string, extra map[string]string) (providers.MetricItem, error) {
		filter := map[string]string{}
		for k, v := range dims {
			filter[k] = v
		}
		for k, v := range extra {
			filter[k] = v
		}
		resp, err := s.QueryMetrices(ctx, account, providers.QueryMetricsRequest{
			ResourceIds:     []string{resource.Id},
			ServiceName:     resource.ServiceName,
			Region:          resource.Region,
			MetricNamespace: cosmosMetricNamespace,
			MetricNames:     []string{metric},
			StartDate:       &start,
			EndDate:         &end,
			Step:            time.Hour,
			Statistics:      []string{statistic},
			Dimensions:      []map[string]string{filter},
		})
		if err != nil || len(resp.Items) == 0 {
			return providers.MetricItem{}, err
		}
		return resp.Items[0], nil
	}

	normalized, err := query("NormalizedRUConsumption", "Maximum", nil)
	if err != nil {
		return cosmosOwnerUsage{}, err
	}
	throttled, err := query("TotalRequests", "Count", map[string]string{"StatusCode": "429"})
	if err != nil {
		return cosmosOwnerUsage{}, err
	}
	total, err := query("TotalRequests", "Count", nil)
	if err != nil {
		return cosmosOwnerUsage{}, err
	}
	return cosmosOwnerUsage{
		NormalizedMax:   normalized.Values,
		NormalizedTimes: normalized.Timestamps,
		Throttled:       throttled.Values,
		ThrottledTimes:  throttled.Timestamps,
		Total:           total.Values,
		TotalTimes:      total.Timestamps,
	}, nil
}

func cosmosSizingRecommendation(account providers.Account, resource providers.Resource, owner cosmosThroughputOwner, sizing *cosmosSizing, pricing cosmosPricing, regions int, multiRegionWrites bool) providers.Recommendation {
	mode := "manual"
	if owner.autoscale() {
		mode = "autoscale"
	}
	level := "container"
	if owner.Container == "" {
		level = "database"
	}
	data := map[string]any{
		"resource_id":             owner.ID,
		"account_id":              resource.Id,
		"resource_name":           resource.Name,
		"resource_region":         resource.Region,
		"service_name":            resource.ServiceName,
		"database":                owner.Database,
		"container":               owner.Container,
		"throughput_level":        level,
		"throughput_mode":         mode,
		"current_ru":              int32(owner.reserved()),
		"minimum_ru":              owner.Minimum,
		"peak_ru":                 math.Round(sizing.PeakRU),
		"peak_normalized_percent": math.Round(sizing.PeakPercent*10) / 10,
		"days_observed":           sizing.DaysObserved,
		"regions":                 regions,
		"multi_region_writes":     multiRegionWrites,
		"reason":                  sizing.Reason,
	}
	category := providers.RecommendationCategoryConfiguration
	severity := providers.RecommendationSeverityHigh
	if sizing.Rule != ruleCosmosThrottled {
		category = providers.RecommendationCategoryRightSizing
		severity = providers.RecommendationSeverityMedium
		data["recommended_ru"] = sizing.RecommendedRU
		data["estimated_savings_monthly"] = math.Round(sizing.Savings*100) / 100
		data["estimated_savings_type"] = "monthly"
		data["savings_source"] = "azure_retail_prices"
		if multiRegionWrites {
			data["savings_note"] = "estimate uses single-write-region pricing; accounts with multi-region writes are billed at a higher rate"
		}
	}
	return providers.Recommendation{
		CategoryName: category,
		RuleName:     sizing.Rule,
		Severity:     severity,
		Savings:      math.Round(sizing.Savings*100) / 100,
		Data:         data,
		Action:       providers.RecommendationActionModify,
		// One recommendation per throughput owner: its id is the owner's, so two
		// containers of one account never collide on the recommendation key, and
		// ExternalResourceId links it to the account's inventory row.
		ResourceServiceName: resource.ServiceName,
		ResourceId:          owner.ID,
		ResourceType:        resource.Type,
		ResourceRegion:      resource.Region,
		ExternalResourceId:  common.BuildExternalResourceId(account.CloudProvider, account.AccountNumber, resource.Region, resource.ServiceName, resource.Type, resource.Id, ""),
	}
}
