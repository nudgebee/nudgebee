package event

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMarkInvestigationSkipped_RejectsUnknownReason(t *testing.T) {
	err := MarkInvestigationSkipped(context.Background(), "a1", "e1", "something_else")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown investigation skip reason")
}

func TestMarkInvestigationSkippedSQL_MergesIntoCurrentLabels(t *testing.T) {
	// Merged into the row as it is now, so a label written meanwhile is kept.
	assert.Contains(t, markInvestigationSkippedSQL, "THEN labels ELSE '{}'::jsonb END) || jsonb_build_object($1::text, $2::text)")
	assert.Contains(t, markInvestigationSkippedSQL, "WHERE id = $3::uuid AND cloud_account_id = $4::uuid")
}
