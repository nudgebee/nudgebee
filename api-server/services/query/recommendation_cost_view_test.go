package query

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Cost scope is defined twice, here and in the app. If one side changes
// alone, the FinOps tab and the chat would count different savings.
func TestRecommendationCostViewMatchesApp(t *testing.T) {
	src, err := os.ReadFile("../../../app/src/components/optimise-new/utils.ts")
	require.NoError(t, err, "the app's Cost scope lists moved; point this test at them")
	appList := func(name string) []string {
		m := regexp.MustCompile(`export const ` + name + `\s*=\s*\[([^\]]*)\]`).FindSubmatch(src)
		require.NotNil(t, m, "export const %s = [...] not found in utils.ts", name)
		var out []string
		for _, v := range regexp.MustCompile(`'([^']+)'|"([^"]+)"`).FindAllSubmatch(m[1], -1) {
			out = append(out, string(v[1])+string(v[2]))
		}
		require.NotEmpty(t, out, "%s is empty or not a list of string literals", name)
		return out
	}
	assert.ElementsMatch(t, appList("RECOMMENDATION_CATEGORIES"), recommendationCostCategories)
	assert.ElementsMatch(t, appList("DEFAULT_STATUS"), recommendationCostStatuses)
	assert.ElementsMatch(t, appList("UPGRADE_PLANNER_RULES"), recommendationUpgradePlannerRules)
}

func TestRecommendationCostView(t *testing.T) {
	costView := func(v any) QueryWhereClause {
		return QueryWhereClause{Binary: BinaryWhereClause{"cost_view": {Eq: v}}}
	}

	t.Run("expands into the Cost scope's filters, and the caller's request keeps the flag", func(t *testing.T) {
		in := QueryRequest{Where: QueryWhereClause{And: []QueryWhereClause{
			{Binary: BinaryWhereClause{"account_id": {Eq: "a1"}}},
			costView(true),
		}}}
		out, err := recommendationCostView(in)
		require.NoError(t, err)
		_, holder := locateBinaryFilter(&out.Where, "cost_view")
		assert.Nil(t, holder)
		_, holder = locateBinaryFilter(&in.Where, "cost_view")
		assert.NotNil(t, holder)
		for name, op := range map[string]BinaryWhereClauseType{"category": In, "status": In, "rule_name": NotIn} {
			f, holder := locateBinaryFilter(&out.Where, name)
			require.NotNil(t, holder, name)
			assert.NotEmpty(t, f[op], name)
		}
	})

	t.Run("without the flag the request is unchanged", func(t *testing.T) {
		in := QueryRequest{Where: QueryWhereClause{Binary: BinaryWhereClause{"status": {Eq: "Open"}}}}
		out, err := recommendationCostView(in)
		require.NoError(t, err)
		assert.Equal(t, in, out)
	})

	t.Run("anything but a single _eq true is refused", func(t *testing.T) {
		for _, w := range []QueryWhereClause{
			costView(false),
			costView("true"),
			{Binary: BinaryWhereClause{"cost_view": {Eq: true, Nq: false}}},
		} {
			_, err := recommendationCostView(QueryRequest{Where: w})
			assert.Error(t, err)
		}
	})

	t.Run("the generated savings roll-up reads only the Cost scope", func(t *testing.T) {
		td, ok := GetTableMetadata("recommendation_groupings_v2")
		require.True(t, ok)
		sql, err := GenerateSqlQuery(superAdminCtx(), "", QueryRequest{
			Table:   "recommendation_groupings_v2",
			Columns: cols("account_id", "safety_band", "category", "severity", "count", "sum_estimated_savings"),
			GroupBy: []string{"account_id", "safety_band", "category", "severity"},
			Where:   QueryWhereClause{And: []QueryWhereClause{costView(true)}},
			Limit:   10,
		}, td)
		require.NoError(t, err)
		assert.NotContains(t, sql, "cost_view")
		for _, want := range []string{"'K8sSpotRecommendation'", "'InProgress'", "'post_flight'"} {
			assert.Contains(t, sql, want)
		}
	})
}
