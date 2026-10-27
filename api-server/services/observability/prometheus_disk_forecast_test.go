package observability

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diskForecastMeta is a claim-scoped request, as the disk forecast sends: no pods.
func diskForecastMeta(claim string) RequestMetadata {
	return RequestMetadata{
		Kind: "persistentvolumeclaim", Namespace: "kafka", Name: claim, PVCName: claim,
		RangeWindow: "3d", Step: "300s", RateWindow: "300s",
	}
}

func diskForecastQuery(t *testing.T, key UtilisationKey) string {
	t.Helper()
	q := buildPrometheusWorkloadQueries(diskForecastMeta("data-kafka-0"), []string{string(key)})[string(key)]
	require.NotEmpty(t, q)
	_, err := promQLParser.ParseExpr(stripClusterPlaceholder(q))
	require.NoError(t, err, "must be valid PromQL:\n%s", q)
	assert.Contains(t, q, `persistentvolumeclaim="data-kafka-0"`, "every disk forecast key answers for one exact claim")
	assert.NotContains(t, q, "=~", "never a prefix match: data-kafka-0 must not read data-kafka-01")
	assert.NotContains(t, q, "sum(", "a volume moving nodes has two kubelet series; a sum doubles it")
	return q
}

func TestPVCUsedCapacityRatio_IsUsedOverCapacityOfOneClaim(t *testing.T) {
	q := diskForecastQuery(t, KeyPVCUsedCapacityRatio)
	assert.Contains(t, q, "max(kubelet_volume_stats_used_bytes")
	assert.Contains(t, q, "max(kubelet_volume_stats_capacity_bytes")
	assert.Contains(t, q, "> 0)", "a claim with no reported capacity has no series")
}

func TestPVCCapacityAndUsed_AreInGiB(t *testing.T) {
	assert.Contains(t, diskForecastQuery(t, KeyPVCCapacityGiB), "kubelet_volume_stats_capacity_bytes")
	assert.Contains(t, diskForecastQuery(t, KeyPVCCapacityGiB), "/ 1073741824")
	assert.Contains(t, diskForecastQuery(t, KeyPVCUsedGiB), "kubelet_volume_stats_used_bytes")
	assert.Contains(t, diskForecastQuery(t, KeyPVCUsedGiB), "/ 1073741824")
}

// Without a claim name the other PVC keys match a prefix of the workload name; the disk
// keys answer nothing instead.
func TestDiskForecastKeys_NeedAnExactClaim(t *testing.T) {
	meta := diskForecastMeta("")
	meta.Name = "kafka"
	queries := buildPrometheusWorkloadQueries(meta, []string{
		string(KeyPVCUsedCapacityRatio), string(KeyPVCCapacityGiB), string(KeyPVCUsedGiB),
	})
	assert.Empty(t, queries)
}
