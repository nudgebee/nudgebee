package triage

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Applying a scoring rule to existing events rewrites computed_score in SQL. The breakdown
// must move with it, or the score shown and the breakdown under it disagree (#44723).
// Real Postgres (jsonb operators); skipped locally unless a database is configured.
func TestApplyScoringRuleKeepsBreakdownInStep_DB(t *testing.T) {
	db := muteTestDB(t)
	ctx := context.Background()
	_, err := db.Exec(`
		ALTER TABLE event_triage_rules
			ADD COLUMN match_count int NOT NULL DEFAULT 0, ADD COLUMN last_matched_at timestamptz;
		CREATE TABLE events (
			id uuid PRIMARY KEY, tenant uuid, cloud_account_id uuid, title text, starts_at timestamp,
			fingerprint text, aggregation_key text, subject_namespace text, subject_owner text,
			source text, priority text, finding_type text, labels jsonb,
			nb_status text, nb_status_changed_at timestamp, nb_status_changed_by uuid,
			computed_score int, computed_priority text, score_factors jsonb,
			score_confidence numeric(3, 2), updated_at timestamp
		);
		CREATE TABLE event_classification (event_id uuid, corrected_priority text, classified_by uuid);
		CREATE TABLE event_triage_rule_matches (
			event_id uuid NOT NULL, rule_id uuid NOT NULL, cloud_account_id uuid NOT NULL,
			tenant_id uuid NOT NULL, rule_type text NOT NULL, action text NOT NULL,
			UNIQUE (event_id, rule_id, cloud_account_id)
		)`)
	require.NoError(t, err)

	account := uuid.New().String()
	withFactors, noFactors := uuid.New().String(), uuid.New().String()
	_, err = db.Exec(`
		INSERT INTO events (id, tenant, cloud_account_id, title, starts_at, subject_namespace, nb_status, computed_score, computed_priority, score_factors)
		VALUES ($1, $3, $4, 'a', now(), 'prod', 'OPEN', 40, 'P2', '{"scoring_path": "llm_verdict", "final_score": 40, "rule_adjustment": 5}'),
		       ($2, $3, $4, 'b', now(), 'prod', 'OPEN', NULL, NULL, NULL)`,
		withFactors, noFactors, muteTenant, account)
	require.NoError(t, err)

	ns := "prod"
	_, err = ApplyRuleToExistingEvents(ctx, db, &TriageRule{
		ID: uuid.New().String(), RuleType: RuleTypeScoring, Action: ActionAdjustScore,
		ActionValue: strPtr(`{"adjustment": 10}`), MatchNamespace: &ns,
	}, account, muteUser)
	require.NoError(t, err)

	type row struct {
		Score int    `db:"computed_score"`
		Final int    `db:"final"`
		Rule  int    `db:"rule"`
		Path  string `db:"path"`
	}
	read := func(id string) row {
		var r row
		require.NoError(t, db.Get(&r, `SELECT computed_score, (score_factors->>'final_score')::int AS final,
			(score_factors->>'rule_adjustment')::int AS rule, COALESCE(score_factors->>'scoring_path', '') AS path
			FROM events WHERE id = $1`, id))
		return r
	}
	require.Equal(t, row{Score: 50, Final: 50, Rule: 15, Path: "llm_verdict"}, read(withFactors), "existing factors kept, totals moved")
	// An unscored event starts from the default 50, like the score itself.
	require.Equal(t, row{Score: 60, Final: 60, Rule: 10}, read(noFactors))
}
