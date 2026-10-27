package slo

import (
	"testing"

	"nudgebee/services/forecast"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var diskConfig = DBSLOConfig{
	Id: "cfg-disk", Name: "disk_saturation", Method: forecastMethod, ThresholdBucket: 85,
	TenantId: "ten", CloudAccountId: "acc", WorkloadName: "data-kafka-0", Namespace: "kafka", Enabled: true,
}

// A claim is never looked up as a workload: a Deployment sharing its name would lend
// it its kind.
func TestExecuteForecastConfig_DiskIsEvaluatedAsAClaim(t *testing.T) {
	f := installForecastFakes(t)
	require.NoError(t, executeForecastConfig(diskConfig, "acc", nil))
	require.Len(t, f.evaluated, 1)
	assert.Equal(t, forecast.KindPVC, f.evaluated[0].Kind)
	assert.Equal(t, "data-kafka-0", f.evaluated[0].Name)
	assert.Equal(t, forecast.ConditionDiskSaturation, f.evaluated[0].Condition)
}

func TestValidateForecastConfig_DiskWithNoVolumeStatsIsRefused(t *testing.T) {
	f := installForecastFakes(t)
	f.result = forecast.Result{Status: forecast.StatusNoLimit, Reason: "no volume stats for this claim"}
	err := validateForecastConfig(tenantCtx(), SLORequest{AccountId: "acc", WorkloadName: "data-kafka-0", Namespace: "kafka"},
		SLOConfigRequest{Name: "disk_saturation", Threshold: 85, Enabled: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no volume stats")
	assert.Equal(t, forecast.KindPVC, f.evaluated[0].Kind)
}

func TestCheckOneSubjectKind_RefusesAMixedSave(t *testing.T) {
	assert.NoError(t, checkOneSubjectKind([]SLOConfigRequest{{Name: "cpu_throttling"}, {Name: "memory_saturation"}}))
	assert.NoError(t, checkOneSubjectKind([]SLOConfigRequest{{Name: "disk_saturation"}}))
	assert.Error(t, checkOneSubjectKind([]SLOConfigRequest{{Name: "availability"}, {Name: "Disk_Saturation"}}),
		"a workload's dialog must not save a same-named claim's disk SLO")
}

func TestConfigListFilters_ScopeSeparatesClaimsFromWorkloads(t *testing.T) {
	where := func(scope string) (string, []any) {
		w, args, err := configListFiltersToWhereClause("ten", SLOListRequest{AccountId: "acc", WorkloadName: []string{"grafana"}, Scope: scope})
		require.NoError(t, err)
		return w, args
	}
	w, args := where("")
	assert.Contains(t, w, `lower("name") not in (?)`, "the default is workloads, so older callers never see a claim's row")
	assert.Contains(t, args, []string{"disk_saturation"})
	w, _ = where(ScopePVC)
	assert.Contains(t, w, `lower("name") in (?)`)
	w, _ = where(ScopeAll)
	assert.NotContains(t, w, `"name"`)
	_, _, err := configListFiltersToWhereClause("ten", SLOListRequest{Scope: "bogus"})
	assert.Error(t, err)
}

func TestSubjectKindOf(t *testing.T) {
	assert.Equal(t, ScopePVC, subjectKindOf("disk_saturation"))
	assert.Equal(t, ScopeWorkload, subjectKindOf("memory_saturation"))
	assert.Equal(t, ScopeWorkload, subjectKindOf("availability"))
}
