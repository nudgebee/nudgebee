package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A check the planner says only a person can fix is recorded by name even when
// the same run pushed a fix for something else: the push will not fix it.
func TestCheckAnswerIsRecordedByNameEvenAfterAPush(t *testing.T) {
	a := &PRFollowupAgent{}
	pending := []reviewComment{{ID: 5, Source: "inline", AuthorType: "User", Body: "Rename this."}}
	checks := []shownCheck{{RunID: 900, Name: "label-prs", NameKey: 42}, {RunID: 901, Name: "lint", NameKey: 43}}
	all := []commentResponse{
		{CommentID: 5, Action: "fixed", ShouldReply: true, Reply: "Renamed."},
		{CommentID: 900, Action: "needs_human", ShouldReply: false},
		{CommentID: 901, Action: "fixed"},
	}
	responses, answers := splitCheckAnswers(all, pending, checks)
	if len(responses) != 1 || responses[0].CommentID != 5 {
		t.Fatalf("comment answers = %+v, want only the comment's", responses)
	}
	got := a.settledWithoutReply(pending, responses, nil, checks, answers, true)
	if !hasRecord(got, addressedSourceCheck, 42, "needs_human") {
		t.Fatalf("label-prs not recorded needs_human by name: %+v", got)
	}
	// A check the run says it fixed is left to CI on the change.
	if !hasRecord(got, addressedSourceCheckRun, 901, "fixed") {
		t.Fatalf("lint not recorded by run id as fixed: %+v", got)
	}

	// An id that names both a pending comment and a check stays a comment answer.
	clash := []reviewComment{{ID: 900, Source: "issue_comment"}}
	if responses, answers := splitCheckAnswers([]commentResponse{{CommentID: 900, Action: "wont_fix"}}, clash, checks); len(responses) != 1 || len(answers) != 0 {
		t.Fatalf("an ambiguous id was taken as a check answer: %+v / %v", responses, answers)
	}
}

func TestDropUnshownCheckFailures(t *testing.T) {
	details := `{"title":"t","statusCheckRollup":[
	{"__typename":"CheckRun","name":"label-prs","conclusion":"FAILURE"},
	{"__typename":"CheckRun","name":"lint","conclusion":"FAILURE"},
	{"__typename":"CheckRun","name":"build","conclusion":"SUCCESS"},
	{"__typename":"StatusContext","context":"ext/ci","state":"ERROR"}]}`
	got := dropUnshownCheckFailures(details, []shownCheck{{RunID: 1, Name: "lint"}})
	for _, gone := range []string{"label-prs", "ext/ci"} {
		if strings.Contains(got, gone) {
			t.Errorf("a failing check the CI section left out is still in the details: %s\n%s", gone, got)
		}
	}
	for _, kept := range []string{`"lint"`, `"build"`, `"title":"t"`} {
		if !strings.Contains(got, kept) {
			t.Errorf("%s was dropped:\n%s", kept, got)
		}
	}
	if text := "title: t\nstate: open"; dropUnshownCheckFailures(text, nil) != text {
		t.Error("details that are not JSON must be left alone")
	}
}

func TestPromptOffersNeedsHumanAndListsChecks(t *testing.T) {
	a := &PRFollowupAgent{}
	prompt := a.buildSystemPrompt("o/r", "12", "details", "", "", "logs", nil,
		[]shownCheck{{RunID: 122752009168, Name: "label-prs"}}, "main", baseSyncResult{}, "")
	for _, want := range []string{`"comment_id": 122752009168`, `failing CI check "label-prs"`, `"needs_human"`, "Do not search issues"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt is missing %q", want)
		}
	}
	if strings.Contains(prompt, "read the labeler config") {
		t.Error("the prompt still sends the planner to the labeler config")
	}
}

// An inline comment the run could not settle gets one reply in its thread, and
// its thread stays open. A new push does not bring the reply back.
func TestExecuteRepliesOnceToACommentItCouldNotApply(t *testing.T) {
	gh := routedGH(t)
	_, clone := baseSyncFixture(t)
	head := headOf(t, clone)
	gh.set(t, "head_sha", head)
	at := time.Now().Add(-time.Hour)
	gh.set(t, "inline_comments", "["+ghInlineComment(4001, 0, "This leaks the handle.", at)+"]")

	planner := &fakePlanner{status: "max_iterations", stopReason: "step_cap"}
	a, calls := executeAgent(clone, planner)

	first, err := a.Execute(context.Background(), executeRequest)
	if err != nil {
		t.Fatal(err)
	}
	posts := rawPosts(gh)
	if *calls != 1 || !strings.Contains(posts, "in_reply_to=4001 ") || !strings.Contains(posts, followupAttemptedMarkerPrefix+head) {
		t.Fatalf("expected one in-thread reply tagged with the head, planner ran %d times; posts:\n%s", *calls, posts)
	}
	if !strings.Contains(posts, attemptedReason("step_cap")) {
		t.Fatalf("the reply does not say the run ran out of steps:\n%s", posts)
	}
	if strings.Contains(posts, nonConvergenceNoticeMarkerPrefix) {
		t.Fatalf("an inline-only run also posted the top-level notice:\n%s", posts)
	}
	if !hasRecord(first.AddressedComments, addressedSourceInlineAttempted, 4001, actionAttempted) {
		t.Fatalf("the reply is not recorded as attempted: %+v", first.AddressedComments)
	}
	if calls, _ := os.ReadFile(filepath.Join(gh.dir, "calls")); strings.Contains(string(calls), "resolveReviewThread") {
		t.Fatal("the thread of a comment the run could not apply was resolved")
	}

	// GitHub now shows the reply. The same head: nothing to do, no second reply.
	reply := ghInlineComment(4002, 4001, "**Automated Followup**\n\nI couldn't apply this in this run: x\n\n"+followupAttemptedMarkerPrefix+head+" -->", time.Now())
	gh.set(t, "inline_comments", "["+ghInlineComment(4001, 0, "This leaks the handle.", at)+","+reply+"]")
	next := executeRequest
	next.AddressedComments = first.AddressedComments
	if _, err := a.Execute(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || strings.Count(rawPosts(gh), "in_reply_to=4001 ") != 1 {
		t.Fatalf("same head: planner ran %d times in total, replies %d; want 1 and 1", *calls, strings.Count(rawPosts(gh), "in_reply_to=4001 "))
	}

	// A new head leaves it alone too.
	gh.set(t, "head_sha", strings.Repeat("b", 40))
	if _, err := a.Execute(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || strings.Count(rawPosts(gh), "in_reply_to=4001 ") != 1 {
		t.Fatalf("new head: planner ran %d times in total, replies %d; want 1 and 1", *calls, strings.Count(rawPosts(gh), "in_reply_to=4001 "))
	}
}

// rawPosts is every POST body, decoded and re-rendered one per line.
// fakeGH.posts decodes string-valued bodies only, and an inline reply carries
// a numeric in_reply_to.
func rawPosts(g *fakeGH) string {
	b, _ := os.ReadFile(filepath.Join(g.dir, "posts"))
	dec := json.NewDecoder(bytes.NewReader(b))
	var out strings.Builder
	for {
		var m map[string]any
		if dec.Decode(&m) != nil {
			return out.String()
		}
		fmt.Fprintf(&out, "in_reply_to=%v %v\n", m["in_reply_to"], m["body"])
	}
}

func TestInputOutcomesCountAChangeOnce(t *testing.T) {
	at := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	rec := func(source string, id int64, action string, minute int) AddressedComment {
		return AddressedComment{Source: source, CommentID: id, Action: action, AddressedAt: at.Add(time.Duration(minute) * time.Minute)}
	}
	before := []AddressedComment{
		rec("inline", 1, actionAttempted, 0),
		rec("inline", 2, actionAttempted, 0),
		rec(addressedSourceCheck, 3, "acknowledged", 0),
	}
	now := []AddressedComment{
		rec("inline", 1, actionAttempted, 5),           // still stuck: not a change
		rec("inline", 2, "fixed", 5),                   // stuck, now fixed
		rec(addressedSourceCheck, 3, actionCleared, 5), // a clear is not an outcome
		rec(addressedSourceCheckRun, 4, "fixed", 5),    // new input
		rec("issue_comment", 5, "needs_human", 5),
	}
	got := inputOutcomes(before, now)
	want := []InputOutcome{{"inline", "fixed"}, {"check", "fixed"}, {"issue_comment", "needs_human"}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
}

// The result says how the planner ended, so a forced submit after the step cap
// or the stall detector is not counted as the model finishing.
func TestExecuteReportsHowThePlannerStopped(t *testing.T) {
	for _, tc := range []struct {
		stopReason string
		submit     any
		want       string
	}{
		{"stalled", map[string]any{"execution_status": "no_op", "execution_summary": "Forced."}, "stalled"},
		{"", map[string]any{"execution_status": "no_op", "execution_summary": "Nothing to change."}, "submitted"},
		{"", nil, "no_submit"},
	} {
		gh := routedGH(t)
		_, clone := baseSyncFixture(t)
		gh.set(t, "head_sha", headOf(t, clone))
		gh.set(t, "issue_comments", "["+ghIssueComment(501, "Please reword the line.", time.Now())+"]")
		a, _ := executeAgent(clone, &fakePlanner{status: "completed", submit: tc.submit, stopReason: tc.stopReason})
		result, err := a.Execute(context.Background(), executeRequest)
		if err != nil {
			t.Fatal(err)
		}
		if result.StopReason != tc.want {
			t.Errorf("stop reason %q from planner %q: got %q", tc.want, tc.stopReason, result.StopReason)
		}
	}
}

// With no known head there is no thread reply to write, so the comment goes in
// the top-level notice as before. (GitLab takes the same path.)
func TestExecuteWithoutAHeadStillPostsTheNotice(t *testing.T) {
	gh := routedGH(t)
	_, clone := baseSyncFixture(t)
	gh.set(t, "inline_comments", "["+ghInlineComment(4101, 0, "This leaks the handle.", time.Now().Add(-time.Hour))+"]")
	a, _ := executeAgent(clone, &fakePlanner{status: "max_iterations"})
	if _, err := a.Execute(context.Background(), executeRequest); err != nil {
		t.Fatal(err)
	}
	if posts := rawPosts(gh); !strings.Contains(posts, nonConvergenceNoticeMarkerPrefix+"4101") || strings.Contains(posts, "in_reply_to=4101") {
		t.Fatalf("want the top-level notice naming 4101 and no thread reply; posts:\n%s", posts)
	}
}

// A run that pushed may have fixed what it did not answer: no "couldn't apply"
// reply then. The next run, on the new head, looks again.
func TestExecuteThatPushedDoesNotSayItCouldNotApply(t *testing.T) {
	gh := routedGH(t)
	_, clone := baseSyncFixture(t)
	gh.set(t, "head_sha", headOf(t, clone))
	gh.set(t, "inline_comments", "["+ghInlineComment(4201, 0, "Reword the line.", time.Now().Add(-time.Hour))+"]")
	planner := &fakePlanner{status: "max_iterations"}
	planner.run = func() {
		baseSyncWrite(t, clone, "feature.txt", "pr work, reworded\n")
		baseSyncGit(t, clone, "commit", "-qam", "reword")
		baseSyncGit(t, clone, "push", "-q", "origin", "feature")
	}
	a, _ := executeAgent(clone, planner)
	result, err := a.Execute(context.Background(), executeRequest)
	if err != nil {
		t.Fatal(err)
	}
	if result.CommitHash == "" {
		t.Fatalf("the planner's push was not seen: %+v", result)
	}
	if posts := rawPosts(gh); strings.Contains(posts, followupAttemptedMarkerPrefix) {
		t.Fatalf("a run that pushed said it couldn't apply a comment:\n%s", posts)
	}
}

// A person replying in the thread after the "couldn't apply" reply makes the
// comment work again on the same head.
func TestPersonsThreadReplyReopensAnAttemptedComment(t *testing.T) {
	gh := routedGH(t)
	_, clone := baseSyncFixture(t)
	head := headOf(t, clone)
	gh.set(t, "head_sha", head)
	at := time.Now().Add(-time.Hour)
	ours := ghInlineComment(4302, 4301, "**Automated Followup**\n\nI couldn't apply this in this run: x\n\n"+followupAttemptedMarkerPrefix+head+" -->", at.Add(time.Minute))
	theirs := ghInlineComment(4303, 4301, "Please try again, the file moved.", at.Add(2*time.Minute))
	gh.set(t, "inline_comments", "["+ghInlineComment(4301, 0, "Reword the line.", at)+","+ours+","+theirs+"]")
	a, calls := executeAgent(clone, &fakePlanner{status: "max_iterations"})
	if _, err := a.Execute(context.Background(), executeRequest); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("the comment a person asked to retry was not looked at again (planner ran %d times)", *calls)
	}
}

// Answering an inline comment needs_human keeps its thread open for the person.
func TestNeedsHumanReplyLeavesTheThreadOpen(t *testing.T) {
	gh := routedGH(t)
	_, clone := baseSyncFixture(t)
	gh.set(t, "head_sha", headOf(t, clone))
	gh.set(t, "inline_comments", "["+ghInlineComment(4401, 0, "Which issue does this close?", time.Now().Add(-time.Hour))+"]")
	gh.set(t, "graphql_threads", `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"id":"T1","isResolved":false,"comments":{"nodes":[{"databaseId":4401}]}}]}}}}}`)
	planner := &fakePlanner{status: "completed", submit: map[string]any{"execution_status": "no_op", "execution_summary": "Needs the issue number.",
		"comment_responses": []any{map[string]any{"comment_id": 4401, "action": "needs_human", "should_reply": true, "reply": "A person needs to say which issue."}}}}
	a, _ := executeAgent(clone, planner)
	if _, err := a.Execute(context.Background(), executeRequest); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rawPosts(gh), "in_reply_to=4401") {
		t.Fatalf("the needs_human answer was not posted:\n%s", rawPosts(gh))
	}
	if calls, _ := os.ReadFile(filepath.Join(gh.dir, "calls")); strings.Contains(string(calls), "resolveReviewThread") {
		t.Fatal("a comment that needs a person had its thread resolved")
	}
}

func TestSummaryCountsNeedsHumanApart(t *testing.T) {
	a := &PRFollowupAgent{}
	got := a.buildSummaryComment(&PRFollowupResult{Summary: "Renamed it."}, []commentResponse{{Action: "fixed"}, {Action: "needs_human"}})
	if !strings.Contains(got, "1 fixed, 1 need a person") {
		t.Fatalf("summary:\n%s", got)
	}
}

func TestDropUnshownCheckFailuresKeepsTheBodyAsWritten(t *testing.T) {
	details := `{"body":"<!-- template --> a & b","statusCheckRollup":[{"name":"label-prs","conclusion":"FAILURE"}]}`
	got := dropUnshownCheckFailures(details, nil)
	if !strings.Contains(got, `"<!-- template --> a & b"`) || strings.Contains(got, "label-prs") {
		t.Fatalf("got %s", got)
	}
	unchanged := `{"body":"<b>","statusCheckRollup":[{"name":"build","conclusion":"SUCCESS"}]}`
	if dropUnshownCheckFailures(unchanged, nil) != unchanged {
		t.Fatal("details with nothing to drop were rewritten")
	}
}
