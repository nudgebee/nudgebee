package azure

import (
	"context"
	"errors"
	"net/http"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/config"
	"nudgebee/collector/cloud/providers"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/cosmos/armcosmos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var cosmosTestPrice = cosmosPricing{Manual: 0.008, Autoscale: 0.012} // eastus retail prices, per 100 RU/s per hour

// steadyUsage is days × 24 hourly points at one normalized percent, no throttling.
func steadyUsage(days int, percent float64) cosmosOwnerUsage {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	var u cosmosOwnerUsage
	for h := 0; h < days*24; h++ {
		ts := start.Add(time.Duration(h) * time.Hour)
		u.NormalizedMax = append(u.NormalizedMax, percent)
		u.NormalizedTimes = append(u.NormalizedTimes, ts)
		u.Throttled = append(u.Throttled, 0)
		u.ThrottledTimes = append(u.ThrottledTimes, ts)
		u.Total = append(u.Total, 1000)
		u.TotalTimes = append(u.TotalTimes, ts)
	}
	return u
}

func TestEvaluateCosmosThroughputManual(t *testing.T) {
	owner := cosmosThroughputOwner{ID: "c1", Database: "db", Container: "c1", Manual: 1000}

	t.Run("oversized: sized to peak with headroom, floored at 400", func(t *testing.T) {
		s := evaluateCosmosThroughput(owner, steadyUsage(14, 20), cosmosTestPrice, 1, true)
		require.NotNil(t, s)
		assert.Equal(t, ruleCosmosManualOversized, s.Rule)
		// peak 200 RU/s × 1.3 = 260 → 300, below the 400 minimum
		assert.Equal(t, int32(400), s.RecommendedRU)
		// (1000 − 400) / 100 × $0.008 × 730 h
		assert.InDelta(t, 35.04, s.Savings, 0.001)
		assert.Equal(t, 14, s.DaysObserved)
	})

	t.Run("Azure's minimum throughput wins over the computed size", func(t *testing.T) {
		withMin := owner
		withMin.Minimum = 600
		s := evaluateCosmosThroughput(withMin, steadyUsage(14, 20), cosmosTestPrice, 1, true)
		require.NotNil(t, s)
		assert.Equal(t, int32(600), s.RecommendedRU)
	})

	t.Run("each region is billed", func(t *testing.T) {
		s := evaluateCosmosThroughput(owner, steadyUsage(14, 20), cosmosTestPrice, 2, true)
		require.NotNil(t, s)
		assert.InDelta(t, 70.08, s.Savings, 0.001)
	})

	t.Run("peak at half the reserved RU/s or more is not oversized", func(t *testing.T) {
		assert.Nil(t, evaluateCosmosThroughput(owner, steadyUsage(14, 60), cosmosTestPrice, 1, true))
	})

	t.Run("a saving under 10% is not recommended", func(t *testing.T) {
		small := cosmosThroughputOwner{ID: "c", Database: "db", Container: "c", Manual: 440}
		assert.Nil(t, evaluateCosmosThroughput(small, steadyUsage(14, 10), cosmosTestPrice, 1, true))
	})

	t.Run("under 7 days of history gives no sizing", func(t *testing.T) {
		assert.Nil(t, evaluateCosmosThroughput(owner, steadyUsage(5, 20), cosmosTestPrice, 1, true))
	})

	t.Run("covered by Advisor: no sizing", func(t *testing.T) {
		assert.Nil(t, evaluateCosmosThroughput(owner, steadyUsage(14, 20), cosmosTestPrice, 1, false))
	})

	t.Run("price unavailable: reported as unpriced, not as a card without a saving", func(t *testing.T) {
		s := evaluateCosmosThroughput(owner, steadyUsage(14, 20), cosmosPricing{Err: errors.New("down")}, 1, true)
		require.NotNil(t, s)
		assert.True(t, s.Unpriced)
	})

	t.Run("a saving under $1/month is not recommended", func(t *testing.T) {
		// 500 → 400 RU/s is 20% but only (100 / 100) × $0.008 × 730 = $5.84...
		small := cosmosThroughputOwner{ID: "c", Database: "db", Container: "c", Manual: 500}
		require.NotNil(t, evaluateCosmosThroughput(small, steadyUsage(14, 20), cosmosTestPrice, 1, true))
		// ...and at a tenth of the price, $0.58: no card.
		cheap := cosmosPricing{Manual: 0.0008, Autoscale: 0.0012}
		assert.Nil(t, evaluateCosmosThroughput(small, steadyUsage(14, 20), cheap, 1, true))
	})
}

func TestEvaluateCosmosThroughputAutoscale(t *testing.T) {
	owner := cosmosThroughputOwner{ID: "c2", Database: "db", Container: "c2", AutoscaleMax: 4000}

	t.Run("saving comes from the 10% floor, not from old max minus new max", func(t *testing.T) {
		// Usage 5% of 4000 = 200 RU/s every hour. Billed today: max(200, 400) = 400.
		// New max 1000 (260 → 1000, the smallest autoscale max): max(200, 100) = 200.
		s := evaluateCosmosThroughput(owner, steadyUsage(14, 5), cosmosTestPrice, 1, true)
		require.NotNil(t, s)
		assert.Equal(t, ruleCosmosAutoscaleOversized, s.Rule)
		assert.Equal(t, int32(1000), s.RecommendedRU)
		// 200 RU/s saved per hour: 200 / 100 × $0.012 × 730 h. Pricing old − new
		// (3000 RU/s) would have claimed $262.80.
		assert.InDelta(t, 17.52, s.Savings, 0.001)
	})

	t.Run("autoscale saving under $1/month is not recommended", func(t *testing.T) {
		cheap := cosmosPricing{Manual: 0.0008, Autoscale: 0.0006} // $17.52 → $0.88
		assert.Nil(t, evaluateCosmosThroughput(owner, steadyUsage(14, 5), cheap, 1, true))
	})

	t.Run("usage above the old floor: a lower max saves nothing, so nothing is recommended", func(t *testing.T) {
		// 40% of 4000 = 1600 RU/s, above both floors; the bill does not change.
		assert.Nil(t, evaluateCosmosThroughput(owner, steadyUsage(14, 40), cosmosTestPrice, 1, true))
	})
}

func TestEvaluateCosmosThroughputThrottled(t *testing.T) {
	owner := cosmosThroughputOwner{ID: "c", Database: "db", Container: "c", Manual: 1000}

	t.Run("429s on 3 days: risk, and never also oversized", func(t *testing.T) {
		u := steadyUsage(14, 20) // would otherwise be oversized; 250 of 1000 requests is 25%
		for _, day := range []int{1, 4, 9} {
			u.Throttled[day*24+10] = 250
		}
		s := evaluateCosmosThroughput(owner, u, cosmosTestPrice, 1, true)
		require.NotNil(t, s)
		assert.Equal(t, ruleCosmosThrottled, s.Rule)
		assert.Zero(t, s.Savings)
	})

	t.Run("429s on only 2 days are not throttling", func(t *testing.T) {
		u := steadyUsage(14, 20)
		u.Throttled[30] = 250
		u.Throttled[100] = 250
		s := evaluateCosmosThroughput(owner, u, cosmosTestPrice, 1, true)
		require.NotNil(t, s)
		assert.Equal(t, ruleCosmosManualOversized, s.Rule)
	})

	t.Run("a busy container whose 429s are a sliver of its traffic is not throttled", func(t *testing.T) {
		u := steadyUsage(14, 30)
		for _, day := range []int{1, 4, 9} {
			u.Throttled[day*24+10] = 500   // 500 429s in the hour...
			u.Total[day*24+10] = 1_000_000 // ...of a million requests: 0.05%
		}
		s := evaluateCosmosThroughput(owner, u, cosmosTestPrice, 1, true)
		require.NotNil(t, s)
		assert.Equal(t, ruleCosmosManualOversized, s.Rule)
	})

	t.Run("a handful of 429s is noise, whatever their share", func(t *testing.T) {
		u := steadyUsage(14, 30)
		for _, day := range []int{1, 4, 9} {
			u.Throttled[day*24+10] = 5 // 5 of 6 requests
			u.Total[day*24+10] = 6
		}
		s := evaluateCosmosThroughput(owner, u, cosmosTestPrice, 1, true)
		require.NotNil(t, s)
		assert.Equal(t, ruleCosmosManualOversized, s.Rule)
	})

	t.Run("busiest partition at 100% without 429s is not a risk", func(t *testing.T) {
		// Autoscale and bulk loads run at 100% normalized RU by design.
		u := steadyUsage(14, 30)
		u.NormalizedMax[5], u.NormalizedMax[50], u.NormalizedMax[200] = 100, 100, 100
		assert.Nil(t, evaluateCosmosThroughput(owner, u, cosmosTestPrice, 1, true))
	})

	t.Run("still reported when Advisor covers the owner", func(t *testing.T) {
		u := steadyUsage(14, 20)
		for _, day := range []int{1, 4, 9} {
			u.Throttled[day*24] = 500
		}
		s := evaluateCosmosThroughput(owner, u, cosmosTestPrice, 1, false)
		require.NotNil(t, s)
		assert.Equal(t, ruleCosmosThrottled, s.Rule)
	})
}

// fakeCosmosReader answers like the Cosmos SQL API: 404 (errNoThroughput) for a
// database without shared throughput or a container on its database's.
type fakeCosmosReader struct {
	databases  []string
	dbTP       map[string]*armcosmos.ThroughputSettingsGetPropertiesResource
	dbErr      map[string]error
	containers map[string][]string
	cTP        map[string]*armcosmos.ThroughputSettingsGetPropertiesResource
}

const fakeAccountID = "/subscriptions/s/resourcegroups/rg/providers/microsoft.documentdb/databaseaccounts/acct"

func (f fakeCosmosReader) listDatabases() ([]*armcosmos.SQLDatabaseGetResults, error) {
	var out []*armcosmos.SQLDatabaseGetResults
	for _, d := range f.databases {
		out = append(out, &armcosmos.SQLDatabaseGetResults{Name: to.Ptr(d), ID: to.Ptr(fakeAccountID + "/sqldatabases/" + d)})
	}
	return out, nil
}

func (f fakeCosmosReader) databaseThroughput(db string) (*armcosmos.ThroughputSettingsGetPropertiesResource, error) {
	if err := f.dbErr[db]; err != nil {
		return nil, err
	}
	if tp, ok := f.dbTP[db]; ok {
		return tp, nil
	}
	return nil, errNoThroughput
}

func (f fakeCosmosReader) listContainers(db string) ([]*armcosmos.SQLContainerGetResults, error) {
	var out []*armcosmos.SQLContainerGetResults
	for _, c := range f.containers[db] {
		out = append(out, &armcosmos.SQLContainerGetResults{Name: to.Ptr(c), ID: to.Ptr(fakeAccountID + "/sqldatabases/" + db + "/containers/" + c)})
	}
	return out, nil
}

func (f fakeCosmosReader) containerThroughput(db, c string) (*armcosmos.ThroughputSettingsGetPropertiesResource, error) {
	if tp, ok := f.cTP[db+"/"+c]; ok {
		return tp, nil
	}
	return nil, errNoThroughput
}

func TestListCosmosThroughputOwners(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	reader := fakeCosmosReader{
		databases: []string{"shared", "dedicated", "broken"},
		dbTP: map[string]*armcosmos.ThroughputSettingsGetPropertiesResource{
			"shared": {Throughput: to.Ptr(int32(400)), MinimumThroughput: to.Ptr("400")},
		},
		dbErr: map[string]error{"broken": errors.New("500 internal")},
		containers: map[string][]string{
			"shared":    {"onshared", "ownauto"},
			"dedicated": {"orders"},
			"broken":    {"still"},
		},
		cTP: map[string]*armcosmos.ThroughputSettingsGetPropertiesResource{
			"shared/ownauto":   {AutoscaleSettings: &armcosmos.AutoscaleSettingsResource{MaxThroughput: to.Ptr(int32(4000))}, MinimumThroughput: to.Ptr("1000")},
			"dedicated/orders": {Throughput: to.Ptr(int32(1000))},
			"broken/still":     {Throughput: to.Ptr(int32(800))},
		},
	}

	owners, unevaluated, err := listCosmosThroughputOwners(ctx, reader, fakeAccountID)
	require.NoError(t, err)

	assert.Equal(t, []cosmosThroughputOwner{
		// shared throughput is sized at the database; "onshared" has none of its own.
		// "ownauto" has its own, so the database's metrics also carry it: mixed.
		{ID: fakeAccountID + "/sqldatabases/shared", Database: "shared", Manual: 400, Minimum: 400, MixedThroughput: true},
		{ID: fakeAccountID + "/sqldatabases/shared/containers/ownauto", Database: "shared", Container: "ownauto", AutoscaleMax: 4000, Minimum: 1000},
		{ID: fakeAccountID + "/sqldatabases/dedicated/containers/orders", Database: "dedicated", Container: "orders", Manual: 1000},
		// an unreadable database throughput skips only that read
		{ID: fakeAccountID + "/sqldatabases/broken/containers/still", Database: "broken", Container: "still", Manual: 800},
	}, owners)
	// ...and is reported, so its earlier rows are not archived
	assert.Equal(t, []cosmosUnevaluated{{ID: fakeAccountID + "/sqldatabases/broken"}}, unevaluated)
}

type failingContainersReader struct{ fakeCosmosReader }

func (failingContainersReader) listContainers(string) ([]*armcosmos.SQLContainerGetResults, error) {
	return nil, errors.New("503")
}

func TestListCosmosThroughputOwnersUnreadableContainers(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	_, unevaluated, err := listCosmosThroughputOwners(ctx, failingContainersReader{fakeCosmosReader{databases: []string{"db"}}}, fakeAccountID)
	require.NoError(t, err)
	// Its containers are unknown, so everything under the database is covered.
	assert.Equal(t, []cosmosUnevaluated{{ID: fakeAccountID + "/sqldatabases/db", Children: true}}, unevaluated)
}

func TestCosmosPlaceholders(t *testing.T) {
	resource := providers.Resource{Id: fakeAccountID, Region: "eastus", ServiceName: "microsoft.documentdb/databaseaccounts", Type: "databaseaccounts"}
	out := cosmosPlaceholders(resource, []cosmosUnevaluated{{ID: fakeAccountID + "/sqldatabases/db/containers/c"}, {ID: fakeAccountID, Children: true}})

	require.Len(t, out, 6, "one per rule for each")
	for i, p := range out {
		assert.True(t, p.Unevaluated)
		assert.Equal(t, i >= 3, p.UnevaluatedChildren)
		assert.Equal(t, "eastus", p.ResourceRegion)
	}
	assert.Equal(t, fakeAccountID+"/sqldatabases/db/containers/c", out[0].ResourceId, "keyed like the owner's rows")
	assert.Equal(t, []string{ruleCosmosManualOversized, ruleCosmosAutoscaleOversized, ruleCosmosThrottled},
		[]string{out[0].RuleName, out[1].RuleName, out[2].RuleName})
}

func TestThroughputResourceMaps404ToNoThroughput(t *testing.T) {
	_, err := throughputResource(armcosmos.ThroughputSettingsGetResults{}, &azcore.ResponseError{StatusCode: http.StatusNotFound})
	assert.ErrorIs(t, err, errNoThroughput)

	_, err = throughputResource(armcosmos.ThroughputSettingsGetResults{}, &azcore.ResponseError{StatusCode: http.StatusForbidden})
	assert.Error(t, err)
	assert.NotErrorIs(t, err, errNoThroughput)
}

func TestIsCosmosNoSQLProvisioned(t *testing.T) {
	account := func(kind string, caps ...string) map[string]any {
		var c []any
		for _, name := range caps {
			c = append(c, map[string]any{"name": name})
		}
		return map[string]any{"kind": kind, "properties": map[string]any{"capabilities": c}}
	}
	assert.True(t, isCosmosNoSQLProvisioned(account("GlobalDocumentDB")))
	assert.True(t, isCosmosNoSQLProvisioned(account("GlobalDocumentDB", "EnableNoSQLVectorSearch")))
	assert.False(t, isCosmosNoSQLProvisioned(account("GlobalDocumentDB", "EnableServerless")))
	assert.False(t, isCosmosNoSQLProvisioned(account("GlobalDocumentDB", "EnableCassandra")))
	assert.False(t, isCosmosNoSQLProvisioned(account("GlobalDocumentDB", "EnableTable")))
	assert.False(t, isCosmosNoSQLProvisioned(account("GlobalDocumentDB", "EnableGremlin")))
	assert.False(t, isCosmosNoSQLProvisioned(account("MongoDB")))
	assert.False(t, isCosmosNoSQLProvisioned(map[string]any{}))
}

// The meters a real region returns (eastus, Azure retail prices API).
func TestSelectCosmosThroughputPrice(t *testing.T) {
	items := []RetailPriceItem{
		{ProductName: "Azure Cosmos DB", MeterName: "Free 100 Multi-master RU/s", RetailPrice: 0},
		{ProductName: "Azure Cosmos DB autoscale", MeterName: "AP4 100 RUs", RetailPrice: 0.012},
		{ProductName: "Azure Cosmos DB", MeterName: "100 RU/s", RetailPrice: 0.008},
		{ProductName: "Azure Cosmos DB", MeterName: "100 Multi-master RU/s", RetailPrice: 0},
		{ProductName: "Azure Cosmos DB", MeterName: "1000 RU/m", RetailPrice: 0.002688},
		{ProductName: "Azure Cosmos DB serverless", MeterName: "1M RUs", RetailPrice: 0.25},
	}
	manual, ok := selectCosmosThroughputPrice(items, false)
	require.True(t, ok)
	assert.Equal(t, 0.008, manual)
	autoscale, ok := selectCosmosThroughputPrice(items, true)
	require.True(t, ok)
	assert.Equal(t, 0.012, autoscale)

	_, ok = selectCosmosThroughputPrice(items[:1], false)
	assert.False(t, ok)
}

// Two owners in one account get distinct recommendation ids, and both link to the
// account's inventory row.
func TestCosmosSizingRecommendationIdentity(t *testing.T) {
	account := providers.Account{CloudProvider: "Azure", AccountNumber: "s"}
	resource := providers.Resource{Id: fakeAccountID, Name: "acct", Region: "eastus", ServiceName: "microsoft.documentdb/databaseaccounts", Type: "databaseaccounts"}
	a := cosmosThroughputOwner{ID: fakeAccountID + "/sqldatabases/db/containers/a", Database: "db", Container: "a", Manual: 1000}
	b := cosmosThroughputOwner{ID: fakeAccountID + "/sqldatabases/db/containers/b", Database: "db", Container: "b", Manual: 1000}
	sizing := evaluateCosmosThroughput(a, steadyUsage(14, 20), cosmosTestPrice, 1, true)
	require.NotNil(t, sizing)

	ra := cosmosSizingRecommendation(account, resource, a, sizing, cosmosTestPrice, 1, false)
	rb := cosmosSizingRecommendation(account, resource, b, sizing, cosmosTestPrice, 1, false)

	assert.NotEqual(t, ra.ResourceId, rb.ResourceId)
	want := common.BuildExternalResourceId("Azure", "s", "eastus", "microsoft.documentdb/databaseaccounts", "databaseaccounts", fakeAccountID, "")
	assert.Equal(t, want, ra.ExternalResourceId)
	assert.Equal(t, want, rb.ExternalResourceId)
	assert.Equal(t, providers.RecommendationCategoryRightSizing, ra.CategoryName)
	assert.Equal(t, int32(400), ra.Data["recommended_ru"])
	assert.Equal(t, "azure_retail_prices", ra.Data["savings_source"])
	assert.InDelta(t, 35.04, ra.Savings, 0.001)
}

func withCosmosThroughputRule(t *testing.T, enabled bool) {
	t.Helper()
	prev := config.Config.CloudCollectorCosmosThroughputRuleEnabled
	config.Config.CloudCollectorCosmosThroughputRuleEnabled = enabled
	t.Cleanup(func() { config.Config.CloudCollectorCosmosThroughputRuleEnabled = prev })
}

func TestThroughputRecommendationsBeforeAnyCall(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	called := false
	advisor := func() map[string]bool { called = true; return nil }
	nosql := providers.Resource{Id: fakeAccountID, Meta: map[string]any{"kind": "GlobalDocumentDB"}}
	svc := &cosmosDBService{}

	t.Run("switched off: nothing, which archives earlier rows", func(t *testing.T) {
		withCosmosThroughputRule(t, false)
		assert.Empty(t, svc.throughputRecommendations(ctx, noCredsAccount(t), providers.ListRecommendationsRequest{}, nosql, advisor))
	})

	withCosmosThroughputRule(t, true)

	t.Run("read-only list path skips the rule", func(t *testing.T) {
		assert.Empty(t, svc.throughputRecommendations(ctx, noCredsAccount(t), providers.ListRecommendationsRequest{SkipCosmosThroughput: true}, nosql, advisor))
	})

	t.Run("not NoSQL: nothing", func(t *testing.T) {
		mongo := providers.Resource{Id: fakeAccountID, Meta: map[string]any{"kind": "MongoDB"}}
		assert.Empty(t, svc.throughputRecommendations(ctx, noCredsAccount(t), providers.ListRecommendationsRequest{}, mongo, advisor))
	})

	t.Run("cannot read the account: placeholders cover everything under it", func(t *testing.T) {
		out := svc.throughputRecommendations(ctx, noCredsAccount(t), providers.ListRecommendationsRequest{}, nosql, advisor)
		require.Len(t, out, 3)
		for _, p := range out {
			assert.True(t, p.Unevaluated)
			assert.True(t, p.UnevaluatedChildren)
			assert.Equal(t, fakeAccountID, p.ResourceId)
		}
	})

	assert.False(t, called, "Advisor is read only once an account reaches sizing")
}

func TestCosmosSizingAllowed(t *testing.T) {
	owner := cosmosThroughputOwner{ID: fakeAccountID + "/sqlDatabases/db/containers/Orders"}
	account := func(freeTier bool) providers.Resource {
		return providers.Resource{Id: fakeAccountID, Meta: map[string]any{"properties": map[string]any{"enableFreeTier": freeTier}}}
	}

	assert.True(t, cosmosSizingAllowed(account(false), owner, nil))
	assert.False(t, cosmosSizingAllowed(account(true), owner, nil), "free tier: the allowance makes the saving unpriceable")
	assert.False(t, cosmosSizingAllowed(account(false), owner, map[string]bool{strings.ToLower(owner.ID): true}), "Advisor names the owner")
	assert.False(t, cosmosSizingAllowed(account(false), owner, map[string]bool{fakeAccountID: true}), "Advisor names the account")
}
