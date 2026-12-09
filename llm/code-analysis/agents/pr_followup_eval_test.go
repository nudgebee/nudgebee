//go:build eval

package agents

// Replay eval for the PR follow-up agent: the real planner and model against PR
// snapshots taken from GitHub, scored per input (review comment or failing
// check) on whether the run fixed it or answered it.
//
//	FOLLOWUP_EVAL_CASES=<dir> FOLLOWUP_EVAL_MODE=record go test -tags eval -run TestFollowupEval ./agents/
//	FOLLOWUP_EVAL_CASES=<dir> FOLLOWUP_EVAL_MODE=replay FOLLOWUP_EVAL_RUNS=3 FOLLOWUP_EVAL_LABEL=main \
//	  go test -tags eval -run TestFollowupEval -timeout 3h ./agents/
//
// record needs no model: it runs the gatherers once through the real gh (reads
// only; writes are refused) and saves what they read, trimmed to the case's
// as_of time. replay runs the real planner, configured from the environment
// exactly as the service is (LLM_PROVIDER, LLM_MODEL_NAME, ...), with gh
// answered from the recording. A gh call the recording does not have (most of
// them the planner's own) answers 404 and is counted as a miss.
//
// Each case is <dir>/<name>/case.json (see evalCase). Cases and recordings hold
// PR content, so they live outside this repository.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"nudgebee/code-analysis-agent/common"
	"nudgebee/code-analysis-agent/config"
	"nudgebee/code-analysis-agent/llm"
	"nudgebee/code-analysis-agent/planners"
)

type evalCase struct {
	Repo    string `json:"repo"` // owner/name
	PR      int    `json:"pr"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	HeadSHA string `json:"head_sha"`
	// AsOf is when the run being replayed started: comments, reviews and check
	// runs after it are dropped from the recording.
	AsOf time.Time `json:"as_of"`
	// SourceRepo is a local clone of Repo that has HeadSHA (or can fetch it).
	SourceRepo string `json:"source_repo"`
	// AddressedComments is the ledger the run started with.
	AddressedComments []AddressedComment `json:"addressed_comments,omitempty"`
	Expect            []evalExpectation  `json:"expect"`
	ExpectCommit      bool               `json:"expect_commit"`
}

// evalExpectation is the labelled outcome for one input. Want is a recorded
// action (fixed, wont_fix, needs_human, acknowledged), or "reply" for any
// answer that reaches the reviewer.
type evalExpectation struct {
	Source string `json:"source"` // inline | issue_comment | review_body | check
	ID     int64  `json:"id,omitempty"`
	Name   string `json:"name,omitempty"` // a check's name
	Want   string `json:"want"`
}

type evalInputResult struct {
	Input   string `json:"input"`
	Want    string `json:"want"`
	Got     string `json:"got"` // recorded action, or "" when none
	Replied bool   `json:"replied"`
	Match   bool   `json:"match"`
	// Goal: see inputGoalMet.
	Goal bool `json:"goal"`
}

type evalRunResult struct {
	Case        string            `json:"case"`
	Run         int               `json:"run"`
	Label       string            `json:"label"`
	Committed   bool              `json:"committed"`
	CommitMatch bool              `json:"commit_match"`
	Steps       int               `json:"steps"`
	Misses      []string          `json:"misses"`
	WouldWrites int               `json:"would_writes"`
	Inputs      []evalInputResult `json:"inputs"`
	Summary     string            `json:"summary"`
	Error       string            `json:"error,omitempty"`
}

func TestFollowupEval(t *testing.T) {
	dir := os.Getenv("FOLLOWUP_EVAL_CASES")
	if dir == "" {
		t.Skip("FOLLOWUP_EVAL_CASES not set")
	}
	mode := os.Getenv("FOLLOWUP_EVAL_MODE")
	if mode != "record" && mode != "replay" {
		t.Fatalf("FOLLOWUP_EVAL_MODE must be record or replay, got %q", mode)
	}
	runs := 1
	if n, err := strconv.Atoi(os.Getenv("FOLLOWUP_EVAL_RUNS")); err == nil && n > 0 && mode == "replay" {
		runs = n
	}
	label := os.Getenv("FOLLOWUP_EVAL_LABEL")
	only := os.Getenv("FOLLOWUP_EVAL_ONLY") // comma-separated case names

	shim, err := filepath.Abs("testdata/followup_eval")
	if err != nil {
		t.Fatal(err)
	}
	realGH, err := exec.LookPath("gh")
	if err != nil && mode == "record" {
		t.Fatal("record mode needs the real gh on PATH")
	}
	home, _ := os.UserHomeDir()
	// The agent and its planner get no GitHub credentials at all: an empty gh
	// config and no token. Only the shim's record mode reaches the real gh.
	emptyGH := t.TempDir()
	t.Setenv("GH_CONFIG_DIR", emptyGH)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FOLLOWUP_EVAL_MODE", mode)
	t.Setenv("FOLLOWUP_EVAL_REAL_GH", realGH)
	t.Setenv("FOLLOWUP_EVAL_GH_CONFIG_DIR", filepath.Join(home, ".config", "gh"))
	// The sandbox this runs in may forbid implicit bare repositories.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
	t.Setenv("GIT_CONFIG_VALUE_0", "all")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var results []evalRunResult
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		if only != "" && !containsName(only, e.Name()) {
			continue
		}
		caseDir := filepath.Join(dir, e.Name())
		raw, err := os.ReadFile(filepath.Join(caseDir, "case.json"))
		if err != nil {
			continue
		}
		var c evalCase
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		t.Run(e.Name(), func(t *testing.T) {
			if mode == "record" {
				recordCase(t, caseDir, c)
				return
			}
			for i := 1; i <= runs; i++ {
				r := replayCase(t, caseDir, e.Name(), c, i, label)
				results = append(results, r)
				t.Logf("run %d: committed=%v steps=%d misses=%d inputs=%s", i, r.Committed, r.Steps, len(r.Misses), inputsLine(r.Inputs))
			}
		})
	}
	if mode == "replay" {
		writeEvalReport(t, dir, label, results)
	}
}

func containsName(list, name string) bool {
	for _, n := range strings.Split(list, ",") {
		if strings.TrimSpace(n) == name {
			return true
		}
	}
	return false
}

// evalWorkspace is the case's git setup: a bare origin with the PR branch at
// HeadSHA and the base branch as of AsOf, and a clone of it on the PR branch.
// A push lands in the bare origin and nowhere else.
func evalWorkspace(t *testing.T, c evalCase) (origin, ws string) {
	t.Helper()
	src := c.SourceRepo
	if _, err := gitOut(src, "cat-file", "-e", c.HeadSHA+"^{commit}"); err != nil {
		if out, err := gitOut(src, "fetch", "origin", fmt.Sprintf("pull/%d/head", c.PR)); err != nil {
			t.Fatalf("fetch PR head: %v\n%s", err, out)
		}
	}
	baseSHA, err := gitOut(src, "rev-list", "-1", "--before="+c.AsOf.Format(time.RFC3339), "origin/"+c.Base)
	if err != nil || strings.TrimSpace(baseSHA) == "" {
		t.Fatalf("base %s as of %s: %v %s", c.Base, c.AsOf, err, baseSHA)
	}
	tmp := t.TempDir()
	origin = filepath.Join(tmp, "origin.git")
	ws = filepath.Join(tmp, "ws")
	mustGit(t, "", "init", "--bare", "-q", origin)
	// Borrow the source's objects instead of copying a large repository.
	if err := os.WriteFile(filepath.Join(origin, "objects", "info", "alternates"), []byte(filepath.Join(gitDir(t, src), "objects")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, origin, "update-ref", "refs/heads/"+c.Branch, c.HeadSHA)
	mustGit(t, origin, "update-ref", "refs/heads/"+c.Base, strings.TrimSpace(baseSHA))
	mustGit(t, "", "clone", "-q", "--shared", "--branch", c.Branch, origin, ws)
	mustGit(t, ws, "config", "user.email", "eval@example.com")
	mustGit(t, ws, "config", "user.name", "eval")
	return origin, ws
}

// gitDir is where repo keeps its objects; for a worktree, the common dir.
func gitDir(t *testing.T, repo string) string {
	t.Helper()
	out, err := gitOut(repo, "rev-parse", "--git-common-dir")
	if err != nil {
		t.Fatalf("%s is not a git repository: %v", repo, err)
	}
	dir := strings.TrimSpace(out)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repo, dir)
	}
	return dir
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := gitOut(dir, args...); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// evalPlannerNone stands in for the model in record mode: the run gathers
// everything, then changes nothing.
type evalPlannerNone struct{}

func (evalPlannerNone) Plan(context.Context, string, string) (*planners.PlannerResult, error) {
	return &planners.PlannerResult{Status: "max_iterations"}, nil
}
func (evalPlannerNone) GetSubmitAnalysisData() any { return nil }

func evalRequest(c evalCase) PRFollowupRequest {
	return PRFollowupRequest{
		RepoURL:           "https://github.com/" + c.Repo,
		Branch:            c.Branch,
		PRNumber:          c.PR,
		PRURL:             fmt.Sprintf("https://github.com/%s/pull/%d", c.Repo, c.PR),
		Provider:          "github",
		AddressedComments: c.AddressedComments,
	}
}

func recordCase(t *testing.T, caseDir string, c evalCase) {
	rec := filepath.Join(caseDir, "recording")
	if err := os.RemoveAll(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rec, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FOLLOWUP_EVAL_RECORDING", rec)
	t.Setenv("FOLLOWUP_EVAL_HEAD_SHA", c.HeadSHA)
	t.Setenv("FOLLOWUP_EVAL_OUT", t.TempDir())
	runWithoutModel(t, c)
	trimRecording(t, rec, c)
	files, _ := filepath.Glob(filepath.Join(rec, "*.args"))
	t.Logf("recorded %d gh reads into %s", len(files), rec)
	// A read that failed while recording is replayed as that failure, which
	// the run being replayed did not see. Say so; the case should be recorded again.
	for _, f := range files {
		code, _ := os.ReadFile(strings.TrimSuffix(f, ".args") + ".code")
		if strings.TrimSpace(string(code)) != "0" {
			args, _ := os.ReadFile(f)
			t.Errorf("recorded a failed read (exit %s): %.120s", strings.TrimSpace(string(code)), args)
		}
	}

	// Check the snapshot: the same run, served from the trimmed recording. The
	// pending inputs its non-convergence notice names should be the ones the
	// original run named in its own notice.
	out := filepath.Join(caseDir, "record-writes")
	if err := os.RemoveAll(out); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FOLLOWUP_EVAL_MODE", "replay")
	t.Setenv("FOLLOWUP_EVAL_OUT", out)
	runWithoutModel(t, c)
	t.Setenv("FOLLOWUP_EVAL_MODE", "record")
	writes, _ := readWouldWrites(out)
	ins, _ := filepath.Glob(filepath.Join(out, "write.*.in"))
	for _, f := range ins {
		b, _ := os.ReadFile(f)
		writes = append(writes, string(b))
	}
	pending := "(no notice)"
	for _, w := range writes {
		if m := regexp.MustCompile(`nb-followup-notice:[0-9,]+`).FindString(w); m != "" {
			pending = m
		}
	}
	misses, _ := os.ReadFile(filepath.Join(out, "misses"))
	t.Logf("snapshot check: %s; misses: %q", pending, strings.TrimSpace(string(misses)))
}

func runWithoutModel(t *testing.T, c evalCase) {
	t.Helper()
	_, ws := evalWorkspace(t, c)
	a := &PRFollowupAgent{
		workspaceDir: ws,
		logger:       common.NewLogger("eval-record", c.Repo, "", nil),
		toolTracker:  common.NewToolInvocationTracker("pr_followup_agent"),
		provider:     "github",
		newPlanner:   func() followupPlanner { return evalPlannerNone{} },
	}
	if _, err := a.Execute(context.Background(), evalRequest(c)); err != nil {
		t.Fatalf("run: %v", err)
	}
}

var (
	checkRunsArgs = regexp.MustCompile(`repos/[^ ]+/commits/[0-9a-f]+/check-runs`)
	listArgs      = regexp.MustCompile(`repos/[^ ]+/(issues|pulls)/[0-9]+/(comments|reviews)`)
)

// trimRecording rewinds what GitHub shows today to what the replayed run saw:
// comments, reviews and check runs after AsOf are dropped, the PR is open, and
// its diff and check rollup are the ones at HeadSHA. Every review thread is
// open: GitHub does not say when a thread was resolved, and the threads of the
// replayed runs were mostly resolved after them. recordCase's snapshot check
// shows when that is wrong for a case.
func trimRecording(t *testing.T, rec string, c evalCase) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(rec, "*.args"))
	var checks []map[string]any
	var rollupFile string
	for _, f := range files {
		argsB, _ := os.ReadFile(f)
		args := string(argsB)
		outFile := strings.TrimSuffix(f, ".args") + ".out"
		body, _ := os.ReadFile(outFile)
		switch {
		case checkRunsArgs.MatchString(args):
			var kept []map[string]any
			dec := json.NewDecoder(bytes.NewReader(body))
			for dec.More() {
				var page struct {
					CheckRuns []map[string]any `json:"check_runs"`
				}
				if dec.Decode(&page) != nil {
					break
				}
				for _, r := range page.CheckRuns {
					if !afterAsOf(r["started_at"], c.AsOf) {
						kept = append(kept, r)
					}
				}
			}
			checks = kept
			writeJSON(t, outFile, map[string]any{"total_count": len(kept), "check_runs": kept})
		case listArgs.MatchString(args):
			var items []map[string]any
			dec := json.NewDecoder(bytes.NewReader(body))
			for dec.More() {
				var page []map[string]any
				if dec.Decode(&page) != nil {
					break
				}
				for _, it := range page {
					at := it["created_at"]
					if at == nil {
						at = it["submitted_at"]
					}
					if !afterAsOf(at, c.AsOf) {
						items = append(items, it)
					}
				}
			}
			if items == nil {
				items = []map[string]any{}
			}
			writeJSON(t, outFile, items)
		case strings.Contains(args, "pr diff"):
			base, err := gitOut(c.SourceRepo, "rev-list", "-1", "--before="+c.AsOf.Format(time.RFC3339), "origin/"+c.Base)
			if err != nil {
				t.Fatal(err)
			}
			diff, err := gitOut(c.SourceRepo, "diff", strings.TrimSpace(base)+"..."+c.HeadSHA)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(outFile, []byte(diff), 0o644); err != nil {
				t.Fatal(err)
			}
		case strings.Contains(args, "statusCheckRollup"):
			rollupFile = outFile
		case strings.Contains(args, "graphql") && bytes.Contains(body, []byte(`"isResolved":true`)):
			if err := os.WriteFile(outFile, bytes.ReplaceAll(body, []byte(`"isResolved":true`), []byte(`"isResolved":false`)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if rollupFile == "" {
		return
	}
	body, _ := os.ReadFile(rollupFile)
	var pr map[string]any
	if json.Unmarshal(body, &pr) != nil {
		return
	}
	pr["state"] = "OPEN"
	if reviews, ok := pr["reviews"].([]any); ok {
		var kept []any
		for _, r := range reviews {
			if m, ok := r.(map[string]any); ok && !afterAsOf(m["submittedAt"], c.AsOf) {
				kept = append(kept, r)
			}
		}
		pr["reviews"] = kept
	}
	var rollup []map[string]any
	for _, r := range checks {
		rollup = append(rollup, map[string]any{
			"__typename":  "CheckRun",
			"name":        r["name"],
			"status":      strings.ToUpper(fmt.Sprint(r["status"])),
			"conclusion":  strings.ToUpper(fmt.Sprint(r["conclusion"])),
			"detailsUrl":  r["details_url"],
			"startedAt":   r["started_at"],
			"completedAt": r["completed_at"],
		})
	}
	pr["statusCheckRollup"] = rollup
	writeJSON(t, rollupFile, pr)
}

func afterAsOf(v any, asOf time.Time) bool {
	s, _ := v.(string)
	at, err := time.Parse(time.RFC3339, s)
	return err == nil && at.After(asOf)
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func replayCase(t *testing.T, caseDir, name string, c evalCase, run int, label string) evalRunResult {
	rec := filepath.Join(caseDir, "recording")
	if _, err := os.Stat(rec); err != nil {
		t.Fatalf("no recording for %s: run FOLLOWUP_EVAL_MODE=record first", name)
	}
	out := t.TempDir()
	t.Setenv("FOLLOWUP_EVAL_RECORDING", rec)
	t.Setenv("FOLLOWUP_EVAL_OUT", out)
	t.Setenv("FOLLOWUP_EVAL_HEAD_SHA", c.HeadSHA)

	origin, ws := evalWorkspace(t, c)
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	client, err := llm.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a := NewPRFollowupAgent(cfg, client, common.NewLogger(fmt.Sprintf("eval-%s-%d", name, run), c.Repo, "", nil), ws, "", "github")

	r := evalRunResult{Case: name, Run: run, Label: label}
	result, err := a.Execute(context.Background(), evalRequest(c))
	if err != nil {
		r.Error = err.Error()
	}
	if result == nil {
		result = &PRFollowupResult{}
	}
	r.Summary = result.Summary
	r.Steps = len(a.toolTracker.GetInvocations())
	pushed, _ := gitOut(origin, "rev-parse", "refs/heads/"+c.Branch)
	r.Committed = result.CommitHash != "" && strings.TrimSpace(pushed) != c.HeadSHA
	r.CommitMatch = r.Committed == c.ExpectCommit
	if b, err := os.ReadFile(filepath.Join(out, "misses")); err == nil {
		r.Misses = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	writes, replies := readWouldWrites(out)
	r.WouldWrites = len(writes)
	r.Inputs = scoreInputs(c, result, replies, rec)
	return r
}

type evalReply struct {
	inReplyTo int64  // an inline reply
	body      string // an issue comment's body
}

func readWouldWrites(out string) ([]string, []evalReply) {
	files, _ := filepath.Glob(filepath.Join(out, "write.*"))
	var writes []string
	var replies []evalReply
	for _, f := range files {
		if strings.HasSuffix(f, ".in") {
			continue
		}
		args, _ := os.ReadFile(f)
		writes = append(writes, strings.TrimSpace(string(args)))
		in, _ := os.ReadFile(f + ".in")
		var payload struct {
			Body      string `json:"body"`
			InReplyTo int64  `json:"in_reply_to"`
		}
		if json.Unmarshal(in, &payload) == nil {
			replies = append(replies, evalReply{inReplyTo: payload.InReplyTo, body: payload.Body})
		}
		// gh pr comment / gh api -f body=... from the planner.
		if m := regexp.MustCompile(`(?s)body=(.*)`).FindStringSubmatch(string(args)); m != nil {
			replies = append(replies, evalReply{body: m[1]})
		}
	}
	return writes, replies
}

func scoreInputs(c evalCase, result *PRFollowupResult, replies []evalReply, rec string) []evalInputResult {
	checkNames := recordedCheckNames(rec)
	var out []evalInputResult
	for _, e := range c.Expect {
		in := evalInputResult{Want: e.Want}
		switch e.Source {
		case "check":
			in.Input = "check:" + e.Name
			for _, a := range result.AddressedComments {
				if a.Action == "cleared" {
					continue
				}
				if (a.Source == "check" && checkNames.byKey[a.CommentID] == e.Name) ||
					(a.Source == addressedSourceCheckRun && checkNames.byRun[a.CommentID] == e.Name) {
					in.Got = a.Action
				}
			}
		default:
			in.Input = fmt.Sprintf("%s:%d", e.Source, e.ID)
			for _, a := range result.AddressedComments {
				source := a.Source
				if source == "inline_attempted" {
					source = "inline"
				}
				if source == e.Source && a.CommentID == e.ID {
					in.Got = a.Action
				}
			}
			marker := followupReplyMarker(e.Source, e.ID)
			for _, r := range replies {
				if (e.Source == "inline" && r.inReplyTo == e.ID) || (e.Source != "inline" && strings.Contains(r.body, marker)) {
					in.Replied = true
				}
			}
		}
		in.Match = in.Got == e.Want || (e.Want == "reply" && in.Replied)
		in.Goal = inputGoalMet(e.Want, in.Got, in.Replied, result.CommitHash != "")
		out = append(out, in)
	}
	return out
}

// inputGoalMet is the spec's goal for one input: what the reviewer can see at
// the end of the run. A change asked for is made in a pushed commit or answered;
// a request only a person can meet is said so; an input that needs no answer
// (a command to another bot, a review summary) gets no reply.
func inputGoalMet(want, got string, replied, committed bool) bool {
	switch want {
	case "fixed":
		return (got == "fixed" && committed) || replied
	case "needs_human":
		return got == "needs_human" || replied
	case "acknowledged":
		return !replied
	default: // reply, wont_fix
		return replied
	}
}

type evalCheckNames struct {
	byRun map[int64]string
	byKey map[int64]string
}

func recordedCheckNames(rec string) evalCheckNames {
	n := evalCheckNames{byRun: map[int64]string{}, byKey: map[int64]string{}}
	files, _ := filepath.Glob(filepath.Join(rec, "*.args"))
	workflowOf := map[int64]int64{}
	for _, f := range files {
		args, _ := os.ReadFile(f)
		if !bytes.Contains(args, []byte("/actions/runs?head_sha=")) {
			continue
		}
		body, _ := os.ReadFile(strings.TrimSuffix(f, ".args") + ".out")
		var page struct {
			WorkflowRuns []struct {
				WorkflowID   int64 `json:"workflow_id"`
				CheckSuiteID int64 `json:"check_suite_id"`
			} `json:"workflow_runs"`
		}
		if json.Unmarshal(body, &page) == nil {
			for _, r := range page.WorkflowRuns {
				workflowOf[r.CheckSuiteID] = r.WorkflowID
			}
		}
	}
	for _, f := range files {
		args, _ := os.ReadFile(f)
		if !checkRunsArgs.Match(args) {
			continue
		}
		body, _ := os.ReadFile(strings.TrimSuffix(f, ".args") + ".out")
		var page githubCheckRuns
		if json.Unmarshal(body, &page) != nil {
			continue
		}
		for _, r := range page.CheckRuns {
			n.byRun[r.ID] = r.Name
			n.byKey[evalNameKey(r.App.ID, workflowOf[r.CheckSuite.ID], r.Name)] = r.Name
			n.byKey[evalNameKey(r.App.ID, 0, r.Name)] = r.Name
		}
	}
	return n
}

// evalNameKey is the agent's key for a check recorded by name. A copy, so the
// harness also builds on a tree that does not record checks by name yet and
// can score it as a baseline.
func evalNameKey(appID, workflowID int64, name string) int64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d/%d/%s", appID, workflowID, name)
	if k := int64(h.Sum64() & (1<<53 - 1)); k != 0 {
		return k
	}
	return 1
}

func inputsLine(in []evalInputResult) string {
	var parts []string
	for _, i := range in {
		parts = append(parts, fmt.Sprintf("%s want=%s got=%s replied=%v", i.Input, i.Want, i.Got, i.Replied))
	}
	return strings.Join(parts, "; ")
}

// writeEvalReport appends every run to <dir>/_results/<label>.jsonl and logs
// the per-case score: mean and spread over runs of the share of inputs whose
// disposition matched, the share that met the goal, and commit match.
func writeEvalReport(t *testing.T, dir, label string, results []evalRunResult) {
	if label == "" {
		label = "unlabelled"
	}
	if err := os.MkdirAll(filepath.Join(dir, "_results"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "_results", label+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	byCase := map[string][]evalRunResult{}
	for _, r := range results {
		b, _ := json.Marshal(r)
		_, _ = f.Write(append(b, '\n'))
		byCase[r.Case] = append(byCase[r.Case], r)
	}
	names := make([]string, 0, len(byCase))
	for n := range byCase {
		names = append(names, n)
	}
	sort.Strings(names)
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n%-28s %5s %15s %15s %8s %7s %7s\n", "case ["+label+"]", "runs", "match", "goal", "commit", "steps", "misses")
	var allMatch, allGoal []float64
	for _, n := range names {
		var match, goal, commit, steps, misses []float64
		for _, r := range byCase[n] {
			m, g := 0, 0
			for _, in := range r.Inputs {
				if in.Match {
					m++
				}
				if in.Goal {
					g++
				}
			}
			total := math.Max(1, float64(len(r.Inputs)))
			match = append(match, float64(m)/total)
			goal = append(goal, float64(g)/total)
			if r.CommitMatch {
				commit = append(commit, 1)
			} else {
				commit = append(commit, 0)
			}
			steps = append(steps, float64(r.Steps))
			misses = append(misses, float64(len(r.Misses)))
		}
		allMatch = append(allMatch, match...)
		allGoal = append(allGoal, goal...)
		fmt.Fprintf(&sb, "%-28s %5d %15s %15s %8.2f %7.1f %7.1f\n", n, len(byCase[n]), meanSpread(match), meanSpread(goal), mean(commit), mean(steps), mean(misses))
	}
	fmt.Fprintf(&sb, "%-28s %5d %15s %15s\n", "ALL", len(results), meanSpread(allMatch), meanSpread(allGoal))
	t.Log(sb.String())
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func meanSpread(xs []float64) string {
	if len(xs) == 0 {
		return "-"
	}
	lo, hi := xs[0], xs[0]
	for _, x := range xs {
		lo, hi = math.Min(lo, x), math.Max(hi, x)
	}
	return fmt.Sprintf("%.2f [%.2f-%.2f]", mean(xs), lo, hi)
}
