package forecast

import (
	"strings"
	"testing"
	"time"

	"nudgebee/services/observability"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// diskSeries is a 100 GiB volume whose use climbs from 50% to ~68% over three days.
func diskSeries(capacityGiB float64) func(observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
	return func(observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		ratio := func(h int) float64 { return 0.50 + 0.06*float64(h)/24 }
		return observability.OutputMetricQuery{Results: []observability.QueryResult{
			promResult(string(observability.KeyPVCUsedCapacityRatio), testEnd, ratio),
			promResult(string(observability.KeyPVCCapacityGiB), testEnd, func(int) float64 { return capacityGiB }),
			promResult(string(observability.KeyPVCUsedGiB), testEnd, func(h int) float64 { return ratio(h) * capacityGiB }),
		}}, nil
	}
}

// diskFakes is fakes for a claim: neither the pod nor the kind lookup may run.
func diskFakes(t *testing.T, fetch func(observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error)) {
	t.Helper()
	fakes(t, "prometheus", nil, fetch)
	workloadPods = func(string, string, string, string, time.Time) ([]string, error) {
		t.Fatal("a claim has no pods to look up")
		return nil, nil
	}
	inventoryKind = func(string, string, string) string {
		t.Fatal("a claim's kind is fixed, never looked up as a workload")
		return ""
	}
}

func TestEvaluate_DiskMeasuresOneClaimWithNoPods(t *testing.T) {
	var asked observability.GetUtilisationTrendRequest
	fetch := diskSeries(100)
	diskFakes(t, func(req observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		asked = req
		return fetch(req)
	})
	// The caller's kind is ignored: a disk SLO always measures a claim.
	res := Evaluate(nil, Request{AccountId: "acc", Namespace: "kafka", Name: "data-kafka-0", Kind: "Deployment",
		Condition: ConditionDiskSaturation, ThresholdPct: 80, EndTime: testEnd})

	require.Equal(t, StatusProjected, res.Status, res.Reason)
	assert.Equal(t, KindPVC, res.Kind, "the kind survives, so the alert names the claim, not a Deployment")
	assert.Equal(t, "data-kafka-0", asked.Request["pvc_name"])
	assert.Empty(t, asked.PodNames)
	assert.NotContains(t, asked.Request["metrics"], string(observability.KeyPodCount))
	assert.Equal(t, 100.0, res.PerPodLimit)
	assert.Equal(t, UnitGiB, res.LimitUnit)
	assert.InDelta(t, 67.6, res.CurrentPct, 1)
}

func TestEvaluate_DiskDefaultsTo85(t *testing.T) {
	diskFakes(t, diskSeries(100))
	res := Evaluate(nil, Request{AccountId: "acc", Namespace: "kafka", Name: "data-kafka-0", Condition: ConditionDiskSaturation, EndTime: testEnd})
	assert.Equal(t, 85.0, res.ThresholdPct)
}

// A volume kubelet does not report has no capacity series, which is refused at save.
func TestEvaluate_DiskWithNoVolumeStatsSaysWhy(t *testing.T) {
	diskFakes(t, func(observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		return observability.OutputMetricQuery{}, nil
	})
	res := Evaluate(nil, Request{AccountId: "acc", Namespace: "kafka", Name: "data-kafka-0", Condition: ConditionDiskSaturation, EndTime: testEnd})
	assert.Equal(t, StatusNoLimit, res.Status)
	assert.Contains(t, res.Reason, "no volume stats")
}

// kubelet stops reporting a volume once it is unmounted.
func TestEvaluate_DiskUnmountedForADaySaysWhy(t *testing.T) {
	stale := testEnd.Add(-30 * time.Hour)
	diskFakes(t, func(observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		return observability.OutputMetricQuery{Results: []observability.QueryResult{
			promResult(string(observability.KeyPVCUsedCapacityRatio), stale, func(int) float64 { return 0.5 }),
			promResult(string(observability.KeyPVCCapacityGiB), testEnd, func(int) float64 { return 100 }),
			promResult(string(observability.KeyPVCUsedGiB), stale, func(int) float64 { return 50 }),
		}}, nil
	})
	res := Evaluate(nil, Request{AccountId: "acc", Namespace: "kafka", Name: "data-kafka-0", Condition: ConditionDiskSaturation, EndTime: testEnd})
	assert.Equal(t, StatusInsufficientHistory, res.Status)
	assert.Contains(t, res.Reason, "not mounted")
}

func TestEvaluate_WorkloadPresetRefusesAClaim(t *testing.T) {
	fakes(t, "prometheus", []string{"p"}, func(observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error) {
		t.Fatal("must not fetch a CPU forecast for a claim")
		return observability.OutputMetricQuery{}, nil
	})
	res := Evaluate(nil, Request{AccountId: "acc", Namespace: "kafka", Name: "data-kafka-0", Kind: KindPVC,
		Condition: ConditionSaturation, EndTime: testEnd})
	assert.Equal(t, StatusError, res.Status)
	assert.Contains(t, res.Reason, "disk_saturation")
}

// A PVC resize cannot be undone, so the suggestion follows the projection with no CPU
// floor of 125% of the current capacity.
func TestSuggestLimit_DiskHasNoMarginOverCapacity(t *testing.T) {
	var usage []Point
	for h := 0; h < 72; h++ {
		usage = append(usage, Point{T: testEnd.Add(time.Duration(h-72) * time.Hour), V: 80 + 0.01*float64(h)})
	}
	disk := suggestLimit(usage, time.Time{}, 100, 24, 1, 1)
	cpu := suggestLimit(usage, time.Time{}, 100, 24, 1, defaultSuggestFloor)
	assert.Equal(t, 125.0, cpu, "the CPU floor wins on a slow climb")
	assert.Less(t, disk, cpu, "disk sizes for the projected use, not a fixed margin")
	assert.GreaterOrEqual(t, disk, 100.0, "never below the current capacity")
}

func TestFit_DiskReasonsSayCapacity(t *testing.T) {
	short := []Point{{T: testEnd, V: 50}}
	limit := []Point{{T: testEnd, V: 100}}
	res := Fit(FitInput{Condition: ConditionDiskSaturation, ThresholdPct: 85, Value: short, PerPodLimit: limit,
		Resource: "disk", LimitNoun: "capacity", Now: testEnd, Params: Params{MinHours: 48}})
	assert.Contains(t, res.Reason, "disk capacity")
}

func diskResult() Result {
	r := projected(LevelMedium, 70)
	r.Condition, r.Workload, r.Kind, r.Namespace = ConditionDiskSaturation, "data-kafka-0", KindPVC, "kafka"
	r.LimitUnit, r.PerPodLimit, r.SuggestedLimit = UnitGiB, 100, 112
	return r
}

func TestFingerprint_DiskNamesTheClaim(t *testing.T) {
	assert.Equal(t, "cpuforecast|acc|kafka|persistentvolumeclaim|data-kafka-0|disk_saturation|MEDIUM",
		fingerprint(target, diskResult(), LevelMedium))
}

// CloseAll rebuilds the fingerprint from the kind it is given; it must not turn a claim
// into a Deployment, or a disabled disk SLO never closes its alerts.
func TestCloseAll_KeepsTheClaimKind(t *testing.T) {
	s := fakeStore(t)
	require.NoError(t, CloseAll(target, "kafka", KindPVC, "data-kafka-0", "", ConditionDiskSaturation))
	require.NotEmpty(t, s.closes)
	for _, c := range s.closes {
		assert.Contains(t, c.fp, "|persistentvolumeclaim|data-kafka-0|disk_saturation|")
	}
}

func TestSync_DiskAlertIsAboutTheClaim(t *testing.T) {
	s := fakeStore(t)
	require.NoError(t, Sync(target, diskResult(), nil))
	require.Len(t, s.upserted, 1)
	e := s.upserted[0]
	assert.Equal(t, "DiskSaturationPredicted", e.AggregationKey)
	assert.Equal(t, KindPVC, e.SubjectType, "the kind the Alertmanager webhook gives KubePersistentVolumeFillingUp")
	assert.Equal(t, "data-kafka-0", e.SubjectName)
	assert.Equal(t, "data-kafka-0", e.Labels[KindPVC], "the resize fix reads the claim from this label")
	assert.Empty(t, e.Labels["container"], "a workload's CPU-limited container is not the claim's")
	assert.True(t, strings.HasPrefix(e.Title, "data-kafka-0: Disk usage projected to reach 25% of its capacity"), e.Title)
	body := summaryEvidence(diskResult()).Data.(map[string]any)["data"].(string)
	assert.NotContains(t, body, "per pod")
	assert.Contains(t, body, "disk capacity: 100 GiB; suggested: 112 GiB")
	assert.Equal(t, []string{"day", "disk_saturation", "disk used", "disk capacity", ""}, tableHeaders(ConditionDiskSaturation))
}
