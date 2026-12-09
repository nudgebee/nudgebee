package event

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"nudgebee/services/triage"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// The tag copy is one SQL statement, so it is checked against a real database:
// against the dev database in a transaction that is rolled back.
func TestSyncResourceTagLabels_DB(t *testing.T) {
	dbURL, account := os.Getenv("APP_DATABASE_URL"), os.Getenv("TEST_ACCOUNT_ID")
	if os.Getenv("TEST_LIVE_CORRELATION") != "1" || dbURL == "" || account == "" {
		t.Skip("set TEST_LIVE_CORRELATION=1, APP_DATABASE_URL and TEST_ACCOUNT_ID to run")
	}
	db, err := sqlx.Connect("postgres", dbURL)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	tx, err := db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	var tenant string
	require.NoError(t, tx.GetContext(ctx, &tenant, `SELECT tenant::text FROM cloud_accounts WHERE id = $1`, account))

	resource := func(tags string) string {
		var id string
		require.NoError(t, tx.GetContext(ctx, &id, `
			INSERT INTO cloud_resourses (tenant, account, cloud_provider, region, resourse_id, name, type, service_name, tags, is_active)
			VALUES ($1, $2, 'AWS', 'us-east-1', $3, $3, 'compute-instance', 'AmazonEC2', $4::jsonb, true)
			RETURNING id::text`, tenant, account, "tagtest-"+uuid.NewString(), tags))
		return id
	}
	event := func(source, labels string, resourceID *string) string {
		id := uuid.NewString()
		now := time.Now().UTC()
		_, err := tx.ExecContext(ctx, `
			INSERT INTO events (id, tenant, cloud_account_id, aggregation_key, subject_type, subject_namespace, subject_name,
				service_key, fingerprint, finding_id, finding_type, priority, cluster, starts_at, created_at, status, source,
				title, evidences, labels, cloud_resource_id)
			VALUES ($1, $2, $3, 'tagtest-alarm', 'compute-instance', 'AmazonEC2', 'tagtest-host', 'tagtest', $8, $8,
				'issue', 'HIGH', 'tagtest', $4, $4, 'FIRING', $5, 'tagtest', '[]'::jsonb, $6::jsonb, $7)`,
			id, tenant, account, now, source, labels, resourceID, "tagtest-"+id)
		require.NoError(t, err)
		return id
	}
	labelsOf := func(id string) map[string]string {
		var raw []byte
		require.NoError(t, tx.GetContext(ctx, &raw, `SELECT coalesce(labels, 'null'::jsonb) FROM events WHERE id = $1`, id))
		out := map[string]string{}
		_ = json.Unmarshal(raw, &out)
		return out
	}
	sync := func(id string) int64 {
		res, err := tx.Exec(syncResourceTagLabelsSQL, id, pq.Array(triage.CloudResourceAlarmSources))
		require.NoError(t, err)
		n, _ := res.RowsAffected()
		return n
	}

	citrix := resource(`{"application-name": ["Citrix"], "Environment": "prod", "Empty": [""], "Patch Group": ["group-3-sun"]}`)
	billing := resource(`{"application-name": ["Billing"]}`)

	ev := event("AWS_CloudWatch_Alarm", `{"alarm": "cpu-high", "nb_internal": "x"}`, &citrix)
	require.EqualValues(t, 1, sync(ev))
	require.Equal(t, map[string]string{
		"alarm": "cpu-high", "nb_internal": "x",
		"tag.application-name": "Citrix", "tag.Environment": "prod", "tag.Patch Group": "group-3-sun",
		"nb_tags_resource": citrix,
	}, labelsOf(ev), "tags copied as tag.<key> with the first value; empty values skipped; other labels kept")

	require.EqualValues(t, 0, sync(ev), "a second sync with the same resource changes nothing")

	_, err = tx.ExecContext(ctx, `UPDATE events SET cloud_resource_id = $2 WHERE id = $1`, ev, billing)
	require.NoError(t, err)
	require.EqualValues(t, 1, sync(ev))
	require.Equal(t, map[string]string{
		"alarm": "cpu-high", "nb_internal": "x",
		"tag.application-name": "Billing", "nb_tags_resource": billing,
	}, labelsOf(ev), "a new resource replaces every tag of the old one")

	_, err = tx.ExecContext(ctx, `UPDATE events SET cloud_resource_id = NULL WHERE id = $1`, ev)
	require.NoError(t, err)
	require.EqualValues(t, 1, sync(ev))
	require.Equal(t, map[string]string{"alarm": "cpu-high", "nb_internal": "x"}, labelsOf(ev),
		"an event no longer linked to a resource carries no tags")

	pushed := event("azure_monitor_webhook", `{"alertname": "appservice-5xx-high"}`, &billing)
	require.EqualValues(t, 1, sync(pushed), "an Azure alert pushed by webhook is about its linked resource")
	require.Equal(t, map[string]string{
		"alertname": "appservice-5xx-high", "tag.application-name": "Billing", "nb_tags_resource": billing,
	}, labelsOf(pushed))

	k8s := event("prometheus", `{"alertname": "KubePodCrashLooping"}`, &citrix)
	require.EqualValues(t, 0, sync(k8s), "only cloud alarms are about their linked resource")
	require.Equal(t, map[string]string{"alertname": "KubePodCrashLooping"}, labelsOf(k8s))

	// Empty values must not take places among the 50 kept: ten empty tags that
	// sort first, then 55 real ones.
	many := map[string][]string{}
	for i := 0; i < 10; i++ {
		many[fmt.Sprintf("a%02d", i)] = []string{""}
	}
	for i := 0; i < 55; i++ {
		many[fmt.Sprintf("k%02d", i)] = []string{"v"}
	}
	manyJSON, err := json.Marshal(many)
	require.NoError(t, err)
	crowded := event("AWS_CloudWatch_Alarm", `{}`, strPtrTag(resource(string(manyJSON))))
	require.EqualValues(t, 1, sync(crowded))
	tags := 0
	for k := range labelsOf(crowded) {
		if len(k) > 4 && k[:4] == "tag." {
			tags++
		}
	}
	require.Equal(t, 50, tags, "50 non-empty tags are kept, whatever empty ones sort before them")

	nullLabels := event("Azure_Monitor_Alert", `null`, &billing)
	require.EqualValues(t, 1, sync(nullLabels))
	require.Equal(t, map[string]string{"tag.application-name": "Billing", "nb_tags_resource": billing}, labelsOf(nullLabels),
		"labels stored as JSON null are treated as empty")
}

func strPtrTag(s string) *string { return &s }
