package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/events"
)

func TestSplitVoteNotes(t *testing.T) {
	for _, tc := range []struct{ notes, reasons, words string }{
		{"Agent/Plan Incorrect | it was the stuck partition, not the broker", "Agent/Plan Incorrect", "it was the stuck partition, not the broker"},
		{"Agent/Plan Incorrect, Poorly formatted response", "Agent/Plan Incorrect, Poorly formatted response", ""},
		{"it was the stuck partition", "", "it was the stuck partition"},
		{"Partially correct response, but missing some details | the pod hit its 512Mi limit", "Partially correct response, but missing some details", "the pod hit its 512Mi limit"},
		{"Agent/Plan Incorrect and also wrong pod | x", "Agent/Plan Incorrect", "and also wrong pod | x"},
		{"100% incorrect response unable to identify queue name", "100% incorrect response", "unable to identify queue name"},
		{"Poorly formatted response", "Poorly formatted response", ""},
		{"", "", ""},
	} {
		reasons, words := splitVoteNotes(tc.notes)
		assert.Equal(t, tc.reasons, reasons, tc.notes)
		assert.Equal(t, tc.words, words, tc.notes)
	}
}

// A vote is not evidence: it only sets a person's stance, quoted from their own words, on a finding the playbook has.
func TestApplyWriterOutputVote(t *testing.T) {
	doc := &playbookDoc{Key: "k", Definition: "d", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "broker is slow"}}}
	vote := testItem(0, "ns/a", "", events.FoldSourceVote, "ev1", nil, nil)
	vote.UserMessage, vote.PersonReasons = "it was the stuck partition, not the broker", "Poorly formatted response"
	res := applyWriterOutput(doc, []foldItem{vote}, writerOutput{
		Definition: "new definition", DefinitionRun: 0,
		Findings: []writerFinding{
			{Run: 0, Id: "f1", Status: "confirmed", Kind: "standing", UserStance: "rejected", UserQuote: "not the broker"},
			{Run: 0, Id: "new-1", Status: "confirmed", Kind: "standing", Cause: "stuck partition", UserStance: "confirmed", UserQuote: "it was the stuck partition"},
		},
	}, map[string]map[string]bool{}, t0)
	assert.Equal(t, "d", doc.Definition, "a vote never changes the definition")
	require.Len(t, doc.Findings, 1, "a vote never adds a finding")
	f := doc.Findings[0]
	assert.Equal(t, playbookUserRejected, f.User)
	assert.Equal(t, "not the broker", f.UserQuote)
	assert.Equal(t, events.FoldSourceVote, f.UserSource)
	assert.Zero(t, f.confirmed(), "a vote moves no counter")
	assert.Zero(t, f.Contradicted)
	assert.Empty(t, res.Counted)

	// A vote never removes, adds or edits a note or a check, and a refused quote is not counted as applied.
	withItems := &playbookDoc{Key: "k", Checks: []playbookItem{{Id: "c1", Text: "check"}}, DataGuide: []playbookItem{{Id: "g1", Text: "note"}},
		Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "x"}}}
	res2 := applyWriterOutput(withItems, []foldItem{vote}, writerOutput{
		CheckOps: []writerOp{{Run: 0, Op: "remove", Id: "c1"}}, DataGuideOps: []writerOp{{Run: 0, Op: "remove", Id: "g1"}},
		Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", UserStance: "rejected", UserQuote: "words nobody wrote here"}},
	}, map[string]map[string]bool{}, t0)
	assert.Len(t, withItems.Checks, 1)
	assert.Len(t, withItems.DataGuide, 1)
	for _, ch := range res2.Changes {
		assert.True(t, strings.HasPrefix(ch.Result, "refused"), "%+v", ch)
	}

	// A vote never replaces a stance a person gave in chat.
	chatDoc := &playbookDoc{Key: "k", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "x",
		User: playbookUserConfirmed, UserQuote: "it is the broker", UserSource: events.FoldSourceChat}}}
	applyWriterOutput(chatDoc, []foldItem{vote}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", UserStance: "rejected", UserQuote: "not the broker"}}}, map[string]map[string]bool{}, t0)
	assert.Equal(t, playbookUserConfirmed, chatDoc.Findings[0].User)
	assert.Equal(t, events.FoldSourceChat, chatDoc.Findings[0].UserSource)

	// A ticked reason is not the person's words, so it cannot be quoted.
	doc2 := &playbookDoc{Key: "k", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "x"}}}
	applyWriterOutput(doc2, []foldItem{vote}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", UserStance: "rejected", UserQuote: "Poorly formatted response"}}}, map[string]map[string]bool{}, t0)
	assert.Empty(t, doc2.Findings[0].User)

	// A vote's stance does not keep a finding from eviction; a chat stance does.
	full := &playbookDoc{Key: "k"}
	for i := 0; i < playbookMaxPerWorkload+1; i++ {
		full.Findings = append(full.Findings, playbookFinding{Id: nextFindingId(full), Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "c"})
		full.LastFindingSeq++
	}
	full.Findings[0].User, full.Findings[0].UserSource = playbookUserRejected, events.FoldSourceVote
	first := full.Findings[0].Id
	evicted := evictFindings(full)
	require.Len(t, evicted, 1)
	assert.True(t, strings.HasPrefix(evicted[0], first+":"), "the oldest finding, with only a vote's stance, was evicted: %v", evicted)
}

func TestRenderPlaybookBlockNamesFeedback(t *testing.T) {
	at := t0
	doc := &playbookDoc{Key: "k", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "broker is slow",
		User: playbookUserRejected, UserQuote: "not the broker", UserAt: &at, UserSource: events.FoldSourceVote}}}
	assert.Contains(t, renderPlaybookBlock(doc, "ns/a"), "A person rejected this in feedback on an investigation")
}

// End to end on a database: an investigation is folded, a person votes it down with a reason, the next tick queues the
// vote once (and never again, whatever its fold's end), and the writer's stance lands on the finding.
func TestVoteFoldEndToEnd(t *testing.T) {
	w := newPlaybookWorld(t)
	_, err := w.db.Exec(`CREATE TABLE llm_conversation_feedback (id serial PRIMARY KEY, created_at timestamp NOT NULL DEFAULT now(),
		updated_at timestamp NOT NULL DEFAULT now(), session_id text NOT NULL, module text NOT NULL, useful boolean, additional_notes text,
		cloud_account_id uuid NOT NULL)`)
	require.NoError(t, err)
	eventID, _ := w.run("first run")
	stubWriter(t, func(input string) (writerOutput, error) {
		var in struct {
			Runs []writerInputRun `json:"runs"`
		}
		_ = json.Unmarshal([]byte(input), &in)
		out := confirmEveryRun(input)
		for _, r := range in.Runs {
			if r.Source == playbookFoldSourceVoteLabel {
				assert.Equal(t, "the limit was raised yesterday, it is not OOM", r.PersonMessage)
				assert.Equal(t, "Agent/Plan Incorrect", r.PersonReasons)
				assert.Contains(t, r.Report, "vmsingle was OOMKilled")
				assert.Empty(t, r.Calls)
				out.Findings = append(out.Findings, writerFinding{Run: r.Run, Id: "f1", Kind: "standing", Status: "not_rechecked",
					UserStance: "rejected", UserQuote: "it is not OOM"})
			}
		}
		return out, nil
	})
	prevFb := isAlertPlaybookFeedbackEnabled
	feedbackOn := false
	isAlertPlaybookFeedbackEnabled = func(string) bool { return feedbackOn }
	t.Cleanup(func() { isAlertPlaybookFeedbackEnabled = prevFb })

	foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref)
	require.Len(t, w.doc().Findings, 1)

	_, err = w.db.Exec(`INSERT INTO llm_conversation_feedback (session_id, module, useful, additional_notes, cloud_account_id)
		VALUES ($1, 'investigate', false, 'Agent/Plan Incorrect | the limit was raised yesterday, it is not OOM', $2),
		       ($1, 'investigate', false, 'Poorly formatted response', $2),
		       ($1, 'investigate', true, 'User liked the Response', $2)`, eventID, w.account)
	require.NoError(t, err)

	ctx := context.Background()
	queueVoteFolds(ctx, w.db)
	assert.Equal(t, map[string]int{"done": 1}, w.states(), "flag off: nothing is queued")

	feedbackOn = true
	queueVoteFolds(ctx, w.db)
	queueVoteFolds(ctx, w.db)
	assert.Equal(t, map[string]int{"done": 1, "queued": 1}, w.states(), "one vote with words, queued once")

	foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref)
	queueVoteFolds(ctx, w.db)
	assert.Equal(t, map[string]int{"done": 2}, w.states(), "a folded vote is not queued again")
	f := w.doc().Findings[0]
	assert.Equal(t, playbookUserRejected, f.User)
	assert.Equal(t, "it is not OOM", f.UserQuote)
	assert.Equal(t, events.FoldSourceVote, f.UserSource)
	assert.Equal(t, 1, f.confirmed(), "the vote moved no counter")

	// A changed vote is a new source.
	_, err = w.db.Exec(`UPDATE llm_conversation_feedback SET additional_notes = 'actually it was OOM after all, sorry', updated_at = now() + interval '2 seconds'
		WHERE additional_notes LIKE 'Agent%'`)
	require.NoError(t, err)
	queueVoteFolds(ctx, w.db)
	assert.Equal(t, map[string]int{"done": 2, "queued": 1}, w.states())
}
