package account

import (
	"testing"
	"time"

	"nudgebee/collector/cloud/config"
	"nudgebee/collector/cloud/providers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Roll-up of short-lived billed resources (#45144): with the flag on, EBS
// snapshots become one resource per (region, tag set) and ECS/GuardDuty tasks
// one per (region, cluster, tag set), and their spends rows are replaced for
// the run's days instead of upserted.

func withRollup(t *testing.T, on bool) {
	t.Helper()
	prev := config.Config.CloudCollectorBillingRollup
	config.Config.CloudCollectorBillingRollup = on
	t.Cleanup(func() { config.Config.CloudCollectorBillingRollup = prev })
}

func tagged(item providers.UsageReportItem, tags map[string][]string) providers.UsageReportItem {
	item.ResourceTags = tags
	return item
}

type rollupResourceRow struct {
	ExternalResourceId string  `db:"external_resource_id"`
	ResourseId         string  `db:"resourse_id"`
	Name               string  `db:"name"`
	Type               string  `db:"type"`
	ServiceName        string  `db:"service_name"`
	Arn                *string `db:"arn"`
	Status             string  `db:"status"`
	Rollup             bool    `db:"rollup"`
}

func (r *deriveRun) rollupResources(t *testing.T) []rollupResourceRow {
	t.Helper()
	rows := []rollupResourceRow{}
	require.NoError(t, r.dbms.QueryAndScan(&rows, `SELECT external_resource_id, resourse_id, name, type, service_name, arn, status,
			COALESCE(meta->>'nb_rollup', '') = 'true' AS rollup
		FROM cloud_resourses WHERE account = $1 ORDER BY external_resource_id`, r.accountId))
	return rows
}

// spendTotals sums the account's spends by exclude_aggregate.
func (r *deriveRun) spendTotals(t *testing.T) (usage, credits float64) {
	t.Helper()
	for _, row := range r.spends(t) {
		if row.ExcludeAggregate {
			credits += row.Amount
		} else {
			usage += row.Amount
		}
	}
	return usage, credits
}

func rollupBill() []providers.UsageReportItem {
	daily := map[string][]string{"backup": {"daily"}}
	hourly := map[string][]string{"backup": {"hourly"}}
	web := map[string][]string{"app": {"web"}}
	credit := usageItem("AmazonEC2", "snapshot", "", "us-east-1", "Credit", -4)
	credit.ResourceTags = map[string][]string{"nb_credit_source_resource": {"snap-1"}}
	return []providers.UsageReportItem{
		tagged(usageItem("AmazonEC2", "snapshot", "snap-1", "us-east-1", providers.UsageReportItemTypeUsage, 1), daily),
		tagged(usageItem("AmazonEC2", "snapshot", "snap-2", "us-east-1", providers.UsageReportItemTypeUsage, 2), daily),
		tagged(usageItem("AmazonEC2", "snapshot", "snap-3", "us-east-1", providers.UsageReportItemTypeUsage, 3), daily),
		tagged(usageItem("AmazonEC2", "snapshot", "snap-4", "us-east-1", providers.UsageReportItemTypeUsage, 10), hourly),
		tagged(usageItem("AmazonEC2", "snapshot", "snap-5", "eu-west-1", providers.UsageReportItemTypeUsage, 20), daily),
		tagged(usageItem("AmazonECS", "task", "Prod-Cluster/aaa111", "us-east-1", providers.UsageReportItemTypeUsage, 5), web),
		tagged(usageItem("AmazonECS", "task", "Prod-Cluster/bbb222", "us-east-1", providers.UsageReportItemTypeUsage, 6), web),
		tagged(usageItem("AmazonECS", "task", "batch/ccc333", "us-east-1", providers.UsageReportItemTypeUsage, 7), web),
		tagged(usageItem("AmazonGuardDuty", "task", "Prod-Cluster/aaa111", "us-east-1", providers.UsageReportItemTypeUsage, 0.5), web),
		usageItem("AmazonEC2", "instance", "i-0abc", "us-east-1", providers.UsageReportItemTypeUsage, 100),
		credit,
	}
}

const rollupBillUsage = 1 + 2 + 3 + 10 + 20 + 5 + 6 + 7 + 0.5 + 100

func TestRollup_GroupsSnapshotsAndTasks(t *testing.T) {
	withRollup(t, true)
	r := newDeriveRun(t, "AWS", "123456789012")
	r.sync(t, rollupBill(), true)

	byName := map[string][]rollupResourceRow{}
	for _, row := range r.rollupResources(t) {
		byName[row.Name] = append(byName[row.Name], row)
	}
	require.Len(t, byName["EBS snapshots"], 3, "us-east-1 daily, us-east-1 hourly, eu-west-1 daily")
	require.Len(t, byName["Prod-Cluster tasks"], 1)
	require.Len(t, byName["batch tasks"], 1)
	require.Len(t, byName["Prod-Cluster GuardDuty runtime monitoring"], 1)
	require.Len(t, byName["i-0abc"], 1, "other types keep one row per id")
	for name, rows := range byName {
		for _, row := range rows {
			if name == "i-0abc" {
				assert.False(t, row.Rollup)
				continue
			}
			assert.True(t, row.Rollup, name)
			assert.Nil(t, row.Arn, name)
			assert.Equal(t, string(providers.ResourceStatusActive), row.Status)
		}
	}
	snap := byName["EBS snapshots"][0]
	assert.Regexp(t, `^arn:aws:ec2:(us-east-1|eu-west-1):123456789012:snapshot:snapshots/[0-9a-f]{16}$`, snap.ExternalResourceId)
	assert.Regexp(t, `^snapshots/[0-9a-f]{16}$`, snap.ResourseId)
	assert.Regexp(t, `^arn:aws:ecs:us-east-1:123456789012:task:prod-cluster/tasks/[0-9a-f]{16}$`, byName["Prod-Cluster tasks"][0].ExternalResourceId)

	rows := r.spends(t)
	amounts := map[string]float64{}
	names := map[string]string{}
	for _, res := range r.rollupResources(t) {
		names[res.ExternalResourceId] = res.Name
	}
	ids := map[string]string{}
	idRows := []struct {
		Id  string `db:"id"`
		Eid string `db:"external_resource_id"`
	}{}
	require.NoError(t, r.dbms.QueryAndScan(&idRows, `SELECT id::text AS id, external_resource_id FROM cloud_resourses WHERE account = $1`, r.accountId))
	for _, row := range idRows {
		ids[row.Id] = names[row.Eid]
	}
	for _, row := range rows {
		if row.ExcludeAggregate {
			assert.Nil(t, row.CloudResourceID, "credits stay one NULL-resource row per service")
			assert.Equal(t, -4.0, row.Amount)
			continue
		}
		require.NotNil(t, row.CloudResourceID)
		amounts[ids[*row.CloudResourceID]] += row.Amount
	}
	assert.Equal(t, 1.0+2+3+10+20, amounts["EBS snapshots"])
	assert.Equal(t, 11.0, amounts["Prod-Cluster tasks"])
	assert.Equal(t, 7.0, amounts["batch tasks"])
	assert.Equal(t, 0.5, amounts["Prod-Cluster GuardDuty runtime monitoring"])
	assert.Len(t, rows, 3+1+1+1+1+1, "one row per roll-up resource and day, the instance, and the credit row")

	usage, credits := r.spendTotals(t)
	assert.InDelta(t, rollupBillUsage, usage, 1e-9)
	assert.Equal(t, -4.0, credits)
}

// Turning the flag on replaces the per-id rows an earlier run wrote for the
// same days, and the bill's total is unchanged.
func TestRollup_ReplacesPerIdRowsOfEarlierRun(t *testing.T) {
	r := newDeriveRun(t, "AWS", "123456789012")
	withRollup(t, false)
	r.sync(t, rollupBill(), true)
	require.Len(t, r.spends(t), 11, "flag off: one row per billed id plus the credit row")

	withRollup(t, true)
	r.sync(t, rollupBill(), true)

	rows := r.spends(t)
	assert.Len(t, rows, 8)
	usage, credits := r.spendTotals(t)
	assert.InDelta(t, rollupBillUsage, usage, 1e-9)
	assert.Equal(t, -4.0, credits)
	for _, res := range r.rollupResources(t) {
		if res.Rollup || res.Name == "i-0abc" {
			assert.Equal(t, string(providers.ResourceStatusActive), res.Status, res.Name)
		} else {
			assert.Equal(t, string(providers.ResourceStatusDeleted), res.Status, "per-id row %s is retired", res.Name)
		}
	}
}

// A tag change between runs moves the cost to the new group; the old group's
// row for the same day does not stay behind.
func TestRollup_TagChangeLeavesNoStaleRow(t *testing.T) {
	withRollup(t, true)
	r := newDeriveRun(t, "AWS", "123456789012")
	bill := rollupBill()
	r.sync(t, bill, true)

	bill[3].ResourceTags = map[string][]string{"backup": {"daily"}} // snap-4 joins the daily group
	r.sync(t, bill, true)

	rows := r.spends(t)
	assert.Len(t, rows, 7, "the hourly group is gone")
	usage, _ := r.spendTotals(t)
	assert.InDelta(t, rollupBillUsage, usage, 1e-9)
}

// Turning the flag off and re-running the month gives back per-id rows and
// leaves no roll-up rows for its days.
func TestRollup_FlagOffRestoresPerIdRows(t *testing.T) {
	r := newDeriveRun(t, "AWS", "123456789012")
	withRollup(t, true)
	r.sync(t, rollupBill(), true)

	withRollup(t, false)
	r.sync(t, rollupBill(), true)

	rows := r.spends(t)
	assert.Len(t, rows, 11)
	usage, credits := r.spendTotals(t)
	assert.InDelta(t, rollupBillUsage, usage, 1e-9)
	assert.Equal(t, -4.0, credits)
}

// A previous-month run derives no resources: a roll-up line without a resource
// row is one NULL-resource row per group, and a re-run does not duplicate it.
func TestRollup_PreviousMonthRunWithoutResources(t *testing.T) {
	withRollup(t, true)
	r := newDeriveRun(t, "AWS", "123456789012")
	r.sync(t, rollupBill(), false)
	r.sync(t, rollupBill(), false)

	rows := r.spends(t)
	assert.Len(t, rows, 8)
	for _, row := range rows {
		assert.Nil(t, row.CloudResourceID)
	}
	usage, _ := r.spendTotals(t)
	assert.InDelta(t, rollupBillUsage, usage, 1e-9)
}

// A task id without a cluster prefix keeps its own id.
func TestRollup_TaskWithoutClusterKeepsId(t *testing.T) {
	withRollup(t, true)
	r := newDeriveRun(t, "AWS", "123456789012")
	r.sync(t, []providers.UsageReportItem{
		usageItem("AmazonECS", "task", "aaa111", "us-east-1", providers.UsageReportItemTypeUsage, 5),
	}, true)
	res := r.rollupResources(t)
	require.Len(t, res, 1)
	assert.False(t, res[0].Rollup)
	assert.Equal(t, "aaa111", res[0].ResourseId)
}

// An older run never deletes a newer run's lines, so after two runs of one
// month overlap (a lost Redis lock), the newer run's bill is what is stored and
// derived, in either finish order.
func TestReplacePreviousRuns_KeepsNewerRun(t *testing.T) {
	withRollup(t, true)
	for _, olderFinishesLast := range []bool{false, true} {
		r := newDeriveRun(t, "AWS", "123456789012")
		older := newUsageReportSink(r.ctx, r.dbms, r.accountId, r.account, time.April, 2026)
		time.Sleep(time.Millisecond)
		newer := newUsageReportSink(r.ctx, r.dbms, r.accountId, r.account, time.April, 2026)

		olderBill := []providers.UsageReportItem{usageItem("AmazonEC2", "snapshot", "snap-old", "us-east-1", providers.UsageReportItemTypeUsage, 1)}
		newerBill := []providers.UsageReportItem{
			usageItem("AmazonEC2", "snapshot", "snap-1", "us-east-1", providers.UsageReportItemTypeUsage, 2),
			usageItem("AmazonEC2", "snapshot", "snap-2", "us-east-1", providers.UsageReportItemTypeUsage, 3),
		}
		require.NoError(t, older.write(olderBill))
		require.NoError(t, newer.write(newerBill))

		finish := func(s *usageReportSink) {
			require.NoError(t, s.replacePreviousRuns())
			_, err := deriveBillingResources(r.ctx, r.dbms, r.accountId, r.account, s)
			require.NoError(t, err)
			_, err = deriveSpends(r.ctx, r.dbms, r.accountId, s)
			require.NoError(t, err)
		}
		if olderFinishesLast {
			finish(newer)
			finish(older)
		} else {
			finish(older)
			finish(newer)
		}

		var stored int
		require.NoError(t, r.dbms.QueryRowAndScan(&stored, `SELECT count(*) FROM cloud_account_usage_report WHERE account_id = $1`, r.accountId))
		assert.Equal(t, 2, stored, "only the newer run's lines remain (older finishes last: %v)", olderFinishesLast)
		usage, _ := r.spendTotals(t)
		assert.InDelta(t, 5.0, usage, 1e-9, "spends are the newer run's bill (older finishes last: %v)", olderFinishesLast)
	}
}

// The older run was still streaming when the newer one replaced it: the rest
// of its lines land after the delete, so its stored bill is partial. It must
// not derive over the newer run's spends.
func TestReplacePreviousRuns_PartialOlderRunDoesNotDerive(t *testing.T) {
	withRollup(t, true)
	r := newDeriveRun(t, "AWS", "123456789012")
	older := newUsageReportSink(r.ctx, r.dbms, r.accountId, r.account, time.April, 2026)
	time.Sleep(time.Millisecond)
	newer := newUsageReportSink(r.ctx, r.dbms, r.accountId, r.account, time.April, 2026)

	require.NoError(t, older.write([]providers.UsageReportItem{usageItem("AmazonEC2", "snapshot", "snap-1", "us-east-1", providers.UsageReportItemTypeUsage, 2)}))
	require.NoError(t, newer.write([]providers.UsageReportItem{
		usageItem("AmazonEC2", "snapshot", "snap-1", "us-east-1", providers.UsageReportItemTypeUsage, 2),
		usageItem("AmazonEC2", "snapshot", "snap-2", "us-east-1", providers.UsageReportItemTypeUsage, 3),
	}))
	require.NoError(t, newer.replacePreviousRuns())
	_, err := deriveBillingResources(r.ctx, r.dbms, r.accountId, r.account, newer)
	require.NoError(t, err)
	_, err = deriveSpends(r.ctx, r.dbms, r.accountId, newer)
	require.NoError(t, err)

	// The older run streams its last line after the newer run deleted its rows.
	require.NoError(t, older.write([]providers.UsageReportItem{usageItem("AmazonEC2", "snapshot", "snap-9", "us-east-1", providers.UsageReportItemTypeUsage, 9)}))
	require.NoError(t, older.replacePreviousRuns())
	n, err := deriveBillingResources(r.ctx, r.dbms, r.accountId, r.account, older)
	require.NoError(t, err)
	assert.Zero(t, n)
	n, err = deriveSpends(r.ctx, r.dbms, r.accountId, older)
	require.NoError(t, err)
	assert.Zero(t, n)

	usage, _ := r.spendTotals(t)
	assert.InDelta(t, 5.0, usage, 1e-9, "spends stay the newer run's bill")
}
