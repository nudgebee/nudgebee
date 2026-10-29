package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"nudgebee/code-analysis-agent/internal/gitprovider"
)

func hasRecord(records []AddressedComment, source string, id int64, action string) bool {
	return slices.ContainsFunc(records, func(c AddressedComment) bool {
		return c.Source == source && c.CommentID == id && c.Action == action
	})
}

// api-server reads the agent's response into map[string]any, so a comment_id
// comes back through float64. A name key has to survive that exactly.
func TestCheckNameKeySurvivesAFloat64RoundTrip(t *testing.T) {
	for _, name := range []string{"label-prs", "build", "lint", "", "a very long check name / with (parts)"} {
		k := checkNameKey(15368, 0, name)
		if k <= 0 || k > 1<<53-1 {
			t.Fatalf("checkNameKey(%q) = %d, want 1..2^53-1", name, k)
		}
		b, _ := json.Marshal(AddressedComment{Source: addressedSourceCheck, CommentID: k})
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if got := int64(m["comment_id"].(float64)); got != k {
			t.Fatalf("checkNameKey(%q) = %d came back as %d", name, k, got)
		}
	}
	if checkNameKey(1, 0, "build") == checkNameKey(2, 0, "build") {
		t.Fatal("the app is part of a check's identity")
	}
}

func TestHeldCheckKeys(t *testing.T) {
	human := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	before, after := human.Add(-time.Minute), human.Add(time.Minute)
	rec := func(id int64, action string, at time.Time) AddressedComment {
		return AddressedComment{Source: addressedSourceCheck, CommentID: id, Action: action, AddressedAt: at}
	}
	held := heldCheckKeys([]AddressedComment{
		rec(1, "acknowledged", after),  // settled with nobody acting since: held
		rec(2, "acknowledged", before), // a person acted since: not held
		rec(3, "acknowledged", after),  // ... but it passed later: not held
		rec(3, actionCleared, after.Add(time.Minute)),
		rec(4, actionCleared, after), // failed again after passing, settled again: held
		rec(4, "wont_fix", after.Add(time.Minute)),
		rec(5, "fixed", after), // never written for a check today; does not hold
		{Source: addressedSourceCheckRun, CommentID: 6, Action: "acknowledged", AddressedAt: after},
	}, human)
	want := map[int64]bool{1: true, 4: true}
	if len(held) != len(want) || !held[1] || !held[4] {
		t.Fatalf("held = %v, want %v", held, want)
	}
	// A name record must not leak into the run-id / comment skip set.
	if keys := addressedCommentKeys([]AddressedComment{rec(7, "acknowledged", after)}); keys[answeredCommentKey(addressedSourceCheck, 7)] {
		t.Fatal("a check-by-name record is in the comment skip set")
	}
}

func TestCIHeldCheckByName(t *testing.T) {
	const listing = "gh api repos/o/r/commits/" + ciSHA + "/check-runs --paginate"
	run := func(id int64, suite int64, name, conclusion string) string {
		return fmt.Sprintf(`{"id":%d,"name":%q,"conclusion":%q,"completed_at":"2026-01-01T00:00:00Z","details_url":"https://github.com/o/r/actions/runs/1/job/%d","app":{"id":1},"check_suite":{"id":%d}}`, id, name, conclusion, id+1000, suite)
	}
	collect := func(t *testing.T, held map[int64]bool, checks ...string) (*fakeCIRunner, string, []shownCheck, []int64) {
		f := &fakeCIRunner{t: t, replies: map[string]ciReply{listing: {out: `{"check_runs":[` + strings.Join(checks, ",") + `]}`}}}
		for i := int64(1); i < 10; i++ {
			f.replies[fmt.Sprintf("gh api repos/o/r/actions/jobs/%d/logs", i+1000)] = ciReply{out: fmt.Sprintf("ERROR from %d\n", i)}
		}
		got, shown, cleared := collectCIFailures(f, gitprovider.GitProviderGitHub, "o/r", "12", ciHead{SHA: ciSHA}, ciLedger{held: held})
		return f, got, shown, cleared
	}
	labels := checkNameKey(1, 0, "label-prs")

	t.Run("a held check stays out under a new run id, and its log is not fetched", func(t *testing.T) {
		f, got, shown, _ := collect(t, map[int64]bool{labels: true}, run(1, 1, "label-prs", "failure"), run(2, 1, "lint", "failure"))
		if !slices.Equal(shown, []shownCheck{{RunID: 2, Name: "lint", NameKey: checkNameKey(1, 0, "lint")}}) {
			t.Fatalf("shown = %+v, want only lint; section:\n%s", shown, got)
		}
		if slices.Contains(f.calls, "gh api repos/o/r/actions/jobs/1001/logs") {
			t.Fatal("fetched the log of a held check")
		}
	})

	t.Run("a held check that passes is cleared", func(t *testing.T) {
		_, got, shown, cleared := collect(t, map[int64]bool{labels: true}, run(1, 1, "label-prs", "success"))
		if got != "" || shown != nil || !slices.Equal(cleared, []int64{labels}) {
			t.Fatalf("got %q / %+v / cleared %v, want only the clear", got, shown, cleared)
		}
	})

	// The same workflow run twice on one head (a labeler on "opened" and on
	// "edited") is one check: only its latest run counts, and it keeps its
	// name key.
	t.Run("one workflow run twice on a head is one check", func(t *testing.T) {
		f := &fakeCIRunner{t: t, replies: map[string]ciReply{
			listing: {out: `{"check_runs":[` + strings.Replace(run(1, 1, "label-prs", "failure"), `"2026-01-01T00:00:00Z"`, `"2026-01-01T00:00:00Z"`, 1) + `,` +
				strings.Replace(run(2, 2, "label-prs", "failure"), `"completed_at":"2026-01-01T00:00:00Z"`, `"completed_at":"2026-01-01T00:05:00Z"`, 1) + `]}`},
			"gh api repos/o/r/actions/runs?head_sha=" + ciSHA + "&per_page=100 --paginate": {out: `{"workflow_runs":[{"workflow_id":7,"check_suite_id":1},{"workflow_id":7,"check_suite_id":2}]}`},
			"gh api repos/o/r/actions/jobs/1002/logs":                                      {out: "ERROR attach an issue\n"},
		}}
		labeler := checkNameKey(1, 7, "label-prs")
		_, shown, _ := collectCIFailures(f, gitprovider.GitProviderGitHub, "o/r", "12", ciHead{SHA: ciSHA}, ciLedger{})
		if !slices.Equal(shown, []shownCheck{{RunID: 2, Name: "label-prs", NameKey: labeler}}) {
			t.Fatalf("shown = %+v, want only the latest run, keyed by workflow and name", shown)
		}
		_, shown, _ = collectCIFailures(f, gitprovider.GitProviderGitHub, "o/r", "12", ciHead{SHA: ciSHA}, ciLedger{held: map[int64]bool{labeler: true}})
		if shown != nil {
			t.Fatalf("a held check run twice on a head is still work: %+v", shown)
		}
	})

	// A record about one workflow's "lint" must not hold another workflow's
	// "lint" that fails later.
	t.Run("a held check does not hold another workflow's check of that name", func(t *testing.T) {
		f := &fakeCIRunner{t: t, replies: map[string]ciReply{
			listing: {out: `{"check_runs":[` + run(1, 1, "lint", "success") + `,` + run(2, 2, "lint", "failure") + `]}`},
			"gh api repos/o/r/actions/runs?head_sha=" + ciSHA + "&per_page=100 --paginate": {out: `{"workflow_runs":[{"workflow_id":7,"check_suite_id":1},{"workflow_id":8,"check_suite_id":2}]}`},
			"gh api repos/o/r/actions/jobs/1002/logs":                                      {out: "ERROR lint\n"},
		}}
		heldA := checkNameKey(1, 7, "lint")
		_, shown, cleared := collectCIFailures(f, gitprovider.GitProviderGitHub, "o/r", "12", ciHead{SHA: ciSHA}, ciLedger{held: map[int64]bool{heldA: true}})
		if !slices.Equal(shown, []shownCheck{{RunID: 2, Name: "lint", NameKey: checkNameKey(1, 8, "lint")}}) {
			t.Fatalf("shown = %+v, want workflow B's lint", shown)
		}
		if !slices.Equal(cleared, []int64{heldA}) {
			t.Fatalf("cleared = %v, want workflow A's lint, which passes", cleared)
		}
	})

	// Two workflows with a job of the same name: a record about one must not
	// hide the other, so neither gets a name key and both are work.
	t.Run("a shared name falls back to run ids", func(t *testing.T) {
		build := checkNameKey(1, 0, "build")
		_, _, shown, cleared := collect(t, map[int64]bool{build: true}, run(1, 1, "build", "failure"), run(2, 2, "build", "failure"))
		if !slices.Equal(shown, []shownCheck{{RunID: 1, Name: "build"}, {RunID: 2, Name: "build"}}) || cleared != nil {
			t.Fatalf("shown = %+v cleared = %v, want both by run id", shown, cleared)
		}
		// One of them passing does not clear the record while the other fails.
		_, _, _, cleared = collect(t, map[int64]bool{build: true}, run(1, 1, "build", "success"), run(2, 2, "build", "failure"))
		if cleared != nil {
			t.Fatalf("cleared %v while a check of that name still fails", cleared)
		}
	})
}

func TestSettledCheckIsRecordedByNameOnlyWhenNothingChanged(t *testing.T) {
	a := &PRFollowupAgent{}
	shown := []shownCheck{{RunID: 900, NameKey: 42}, {RunID: 901}}
	got := a.settledWithoutReply(nil, nil, nil, shown, nil, false)
	if !hasRecord(got, addressedSourceCheck, 42, "acknowledged") || !hasRecord(got, addressedSourceCheckRun, 901, "acknowledged") || len(got) != 2 {
		t.Fatalf("nothing changed: got %+v", got)
	}
	// A run that changed the PR may have fixed the check; CI on the change decides.
	got = a.settledWithoutReply(nil, nil, nil, shown, nil, true)
	if !hasRecord(got, addressedSourceCheckRun, 900, "fixed") || !hasRecord(got, addressedSourceCheckRun, 901, "fixed") || len(got) != 2 {
		t.Fatalf("changed: got %+v", got)
	}
}

// The case the ledger exists for: a check the agent cannot fix (label-prs asks
// for an issue link) is looked at once, then not again after a push that gives
// it a new run id — until a person acts on the PR or the check passes.
func TestExecuteLabelerCheckIsNotChasedAfterAPush(t *testing.T) {
	checks := func(id int64, conclusion string) string {
		return fmt.Sprintf(`{"check_runs":[{"id":%d,"name":"label-prs","conclusion":%q,"completed_at":"2026-01-01T00:00:00Z","details_url":"https://github.com/o/r/actions/runs/1/job/%d","app":{"id":1},"check_suite":{"id":%d}}]}`, id, conclusion, id+1, id)
	}
	gh := routedGH(t)
	_, clone := baseSyncFixture(t)
	gh.set(t, "head_sha", headOf(t, clone))
	gh.set(t, "checks", checks(900, "failure"))

	planner := &fakePlanner{status: "completed", submit: map[string]any{"execution_status": "no_op", "execution_summary": "Needs an issue link from a person."}}
	a, calls := executeAgent(clone, planner)

	first, err := a.Execute(context.Background(), executeRequest)
	if err != nil {
		t.Fatal(err)
	}
	labels := checkNameKey(1, 0, "label-prs")
	if *calls != 1 || !hasRecord(first.AddressedComments, addressedSourceCheck, labels, "acknowledged") {
		t.Fatalf("first run: planner ran %d times, recorded %+v", *calls, first.AddressedComments)
	}

	// A push re-runs the check under a new id. Same failure, nobody acted.
	gh.set(t, "checks", checks(910, "failure"))
	next := executeRequest
	next.AddressedComments = first.AddressedComments
	second, err := a.Execute(context.Background(), next)
	if err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || !second.NoOp || second.Unresolved {
		t.Fatalf("second run: planner ran %d times, result %+v; want the nothing-to-do exit", *calls, second)
	}

	// The check passes: the record is cleared, so its next failure is work.
	gh.set(t, "checks", checks(920, "success"))
	third, err := a.Execute(context.Background(), next)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRecord(third.AddressedComments, addressedSourceCheck, labels, actionCleared) {
		t.Fatalf("third run did not clear the passing check: %+v", third.AddressedComments)
	}

	// A person comments after the record: the failing check is looked at again.
	gh.set(t, "checks", checks(930, "failure"))
	gh.set(t, "issue_comments", "["+ghIssueComment(950, "Linked the issue, please check again.", time.Now().Add(time.Hour))+"]")
	if _, err := a.Execute(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if *calls != 2 || !strings.Contains(planner.systemPrompt, "label-prs") {
		t.Fatalf("after a person commented: planner ran %d times in total (want 2), label-prs in its prompt = %v",
			*calls, strings.Contains(planner.systemPrompt, "label-prs"))
	}
}
