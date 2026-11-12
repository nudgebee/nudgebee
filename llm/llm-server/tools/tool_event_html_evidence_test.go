package tools

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An html evidence is an alert email as its sender formatted it (#44037), up to
// 1 MiB of markup. It is for people on the event page: no branch here maps the
// type, so it never reaches the RCA prompt, and the email's text gets there
// through the event description instead. This pins that, so a catch-all added
// later cannot start feeding whole emails to the model.
func TestProcessRowWithMessages_HtmlEvidenceStaysOutOfThePrompt(t *testing.T) {
	const marker = `<td class="email-marker">app-01</td>`
	row := buildEvidencesRow(t, []map[string]any{
		{
			"type":     "html",
			"title":    "Original email",
			"data":     `<html><head><style>td{color:red}</style></head><body><table><tr>` + marker + `</tr></table></body></html>`,
			"filename": "original-email.html",
			"additional_info": map[string]any{
				"actual_action_name": "workflow_evidence_html",
				"title":              "Original email",
				"severity":           "Info",
			},
		},
		{
			"type":            "markdown",
			"title":           "Runbook notes",
			"data":            "Restart the agent on app-01.",
			"additional_info": map[string]any{"actual_action_name": "workflow_evidence", "title": "Runbook notes", "severity": "Info"},
		},
	})

	ev := processedEvidence(t, EventsExecuteTool{}.processRowWithMessages(row, 0, 1, nil))

	raw, err := json.Marshal(ev)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "email-marker", "the html document must not reach the prompt")
	assert.Empty(t, ev.Others)
	require.Len(t, ev.Markdowns, 1, "the markdown card beside it is still mapped")
	assert.Equal(t, "Restart the agent on app-01.", ev.Markdowns[0].Data)
}
