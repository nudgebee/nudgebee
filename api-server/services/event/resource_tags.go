package event

import (
	"database/sql"

	"nudgebee/services/triage"

	"github.com/lib/pq"
)

// resource_tags.go puts the tags of the cloud resource an alert is about on the
// alert itself, as labels "tag.<key as the customer wrote it>". People filter
// alerts by them (all Citrix alerts, all alerts of one cost centre), and triage
// rules match labels already, so a rule can be written on a tag.
//
// Copying at store time rather than joining at read time is deliberate: every
// reader of labels — the list filters, the rule matcher, investigations,
// exports — gets the tags without knowing where they come from, and an alert
// keeps the tags its resource had when it fired.
//
// The copy is kept in step with the alert's resource link, not with the moment
// of insert. The link is written in three places — the insert upsert (both
// branches), a repeat delivery, and enrichment — and can be set late, changed
// or cleared. Each of them calls syncResourceTagLabels afterwards. The label
// nb_tags_resource records which resource the tags were copied from; the sync
// is a no-op while that still matches, and otherwise drops every tag.* label
// and copies the current resource's. nb_* labels are internal and shown apart.
//
// Limits live here and only here, in the statement below: at most 50 tags (by
// key order), keys and values cut to 256 characters, empty values skipped. Tag
// values are stored by the collector as a list ({"Name": ["web"]}); a plain
// string is accepted too. Values stay strings: labels are map[string]string
// throughout.

// syncResourceTagLabelsSQL rewrites one event's tag labels from the resource it
// is linked to. $1 event id, $2 the sources whose alerts are about their linked
// resource.
const syncResourceTagLabelsSQL = `UPDATE events e
	SET labels = (
		SELECT coalesce(jsonb_object_agg(l.key, l.value), '{}'::jsonb)
		FROM jsonb_each(CASE WHEN jsonb_typeof(e.labels) = 'object' THEN e.labels ELSE '{}'::jsonb END) l
		WHERE l.key NOT LIKE 'tag.%' AND l.key <> 'nb_tags_resource'
	) || coalesce((
		SELECT jsonb_object_agg('tag.' || left(t.key, 256), to_jsonb(left(t.value, 256)))
		FROM (
			SELECT kv.key, v.value
			FROM cloud_resourses r,
			     jsonb_each(CASE WHEN jsonb_typeof(r.tags) = 'object' THEN r.tags ELSE '{}'::jsonb END) kv,
			     LATERAL (SELECT btrim(CASE jsonb_typeof(kv.value) WHEN 'array' THEN kv.value->>0 ELSE kv.value#>>'{}' END) AS value) v
			WHERE r.id = e.cloud_resource_id AND v.value <> ''
			ORDER BY kv.key
			LIMIT 50
		) t
	), '{}'::jsonb) || CASE
		WHEN e.cloud_resource_id IS NULL THEN '{}'::jsonb
		ELSE jsonb_build_object('nb_tags_resource', e.cloud_resource_id::text)
	END
	WHERE e.id = $1
	  AND e.source = ANY($2)
	  AND (CASE WHEN jsonb_typeof(e.labels) = 'object' THEN e.labels->>'nb_tags_resource' END)
	      IS DISTINCT FROM e.cloud_resource_id::text`

// execer is the part of a database handle the sync needs.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// syncResourceTagLabels brings one event's tag labels in line with the resource
// it is linked to. A failure is returned for logging; the caller must not fail
// the store over it — an alert without its tags is still an alert.
func syncResourceTagLabels(db execer, eventID string) error {
	if eventID == "" {
		return nil
	}
	_, err := db.Exec(syncResourceTagLabelsSQL, eventID, pq.Array(triage.CloudResourceAlarmSources))
	return err
}
