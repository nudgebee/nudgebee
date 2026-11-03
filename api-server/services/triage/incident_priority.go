package triage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"nudgebee/services/internal/database/models"

	"github.com/jmoiron/sqlx"
)

// Incident priority (#43220). Each member points at its highest-scored firing, and an
// incident's priority is the highest of its non-chronic members. The score is read from
// the event when the list is read, so triage-rule re-scores and human corrections show
// without any copy to keep in step.
//
// The peak, not the newest firing: repeats carry a duplicate penalty, so the newest
// firing of a worsening alert can score lower than the first.

// effectiveIncidentScore is a firing's score as its incident sees it. A group child
// carries a penalty that keeps it under its leader in the inbox; inside the incident the
// group is the unit, so the penalty is added back and the verdict's band applied again.
// A score a person set is taken as it is.
func effectiveIncidentScore(score int, factors map[string]interface{}) int {
	if factors == nil {
		return score
	}
	if a, _ := factors["authority"].(string); strings.HasPrefix(a, "human:") {
		return score
	}
	if path, _ := factors["scoring_path"].(string); path == "human_override" {
		return score
	}
	if t, _ := factors["correlation_type"].(string); t != SameIncidentCorrelationType {
		return score
	}
	adj, ok := factorInt(factors["correlation_adjustment"])
	if !ok || adj >= 0 {
		return score
	}
	return clampToBand(clamp(score-adj, 0, 100), factors)
}

// storedIncidentScore is effectiveIncidentScore for a score read back from events.
func storedIncidentScore(score int, factorsJSON []byte) int {
	var factors map[string]interface{}
	if len(factorsJSON) > 0 {
		_ = json.Unmarshal(factorsJSON, &factors)
	}
	return effectiveIncidentScore(score, factors)
}

func factorInt(v interface{}) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case float64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

// raiseIncidentMemberPeak points the event's open member at this firing when it scores
// at least as high as the firing the member points at now. It runs after the score is
// written, for group children too, since grouping runs before scoring. The update only
// lands if the pointer has not moved since it was read; if it moved, the new pointer is
// read and compared again, so of two firings scored at once the higher one stays.
func raiseIncidentMemberPeak(ctx context.Context, db sqlx.ExtContext, event *models.Event, result *ScoreResult) error {
	if result == nil || event == nil || event.CloudAccountId == nil || !incidentRecordEnabled(event) {
		return nil
	}
	key := incidentMemberKey(event)
	if key == "" {
		return nil
	}
	score := effectiveIncidentScore(result.Score, result.Factors)
	for attempt := 0; attempt < 3; attempt++ {
		var cur struct {
			Peak    *string `db:"peak_event_id"`
			Score   *int    `db:"computed_score"`
			Factors []byte  `db:"score_factors"`
		}
		err := sqlx.GetContext(ctx, db, &cur, `
			SELECT m.peak_event_id, e.computed_score, e.score_factors
			FROM incident_members m LEFT JOIN events e ON e.id = m.peak_event_id
			WHERE m.cloud_account_id = $1 AND m.member_key = $2 AND m.is_open`,
			*event.CloudAccountId, key)
		if isNoRows(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read incident member peak: %w", err)
		}
		if cur.Peak != nil && *cur.Peak == event.Id {
			return nil
		}
		if cur.Peak != nil && cur.Score != nil && storedIncidentScore(*cur.Score, cur.Factors) > score {
			return nil
		}
		res, err := db.ExecContext(ctx, `
			UPDATE incident_members SET peak_event_id = $3
			WHERE cloud_account_id = $1 AND member_key = $2 AND is_open
			  AND peak_event_id IS NOT DISTINCT FROM $4::uuid`,
			*event.CloudAccountId, key, event.Id, cur.Peak)
		if err != nil {
			return fmt.Errorf("failed to raise incident member peak: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to check incident member peak update: %w", err)
		}
		if n > 0 {
			return nil
		}
	}
	return nil
}

// priorityRank orders P0 first; a missing priority sorts last.
func priorityRank(p string) int {
	switch p {
	case "P0":
		return 0
	case "P1":
		return 1
	case "P2":
		return 2
	case "P3":
		return 3
	}
	return 4
}
