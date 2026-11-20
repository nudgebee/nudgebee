package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/tmc/langchaingo/llms"

	"nudgebee/llm/events"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
)

// The writer is one LLM call per batch of runs of one alert: it reads the playbook and the runs and proposes
// changes; applyWriterOutput decides what lands.

const (
	playbookWriterAgent        = "alert_playbook_writer"
	playbookWriterInputBudget  = 100000
	playbookReportChars        = 6000
	playbookChatMessageChars   = 2000
	playbookChatAnswerChars    = 4000
	playbookCallParamChars     = 400
	playbookCallResponseChars  = 300
	playbookMaxCallsPerItem    = 40
	playbookLabelsChars        = 2000
	playbookLabelValueMaxChars = 300
	// playbookWriterOtherCauses is how many other workloads' causes the writer sees, as one line each, so it can
	// still tell when one cause holds for the alert whichever workload fires it.
	playbookWriterOtherCauses = 15
)

// playbookCitedCallResponseChars is how much of a call's response the writer sees when the run's report cites the
// call: the writer checks a finding's cause and chain against those calls, and the line that shows a value is usually
// past the first few hundred characters.
const playbookCitedCallResponseChars = 2000

var errPlaybookWriterOutput = errors.New("alert playbook writer: reply is not the expected JSON")

type writerInputPlaybook struct {
	Definition string               `json:"definition"`
	DataGuide  []writerInputItem    `json:"data_guide"`
	Checks     []writerInputItem    `json:"checks"`
	Findings   []writerInputFinding `json:"findings"`
	// OtherWorkloadCauses are causes kept for workloads none of the runs is about: read-only context.
	OtherWorkloadCauses []writerOtherCause `json:"other_workload_causes,omitempty"`
}

type writerOtherCause struct {
	Workload  string `json:"workload"`
	Kind      string `json:"kind"`
	Cause     string `json:"cause"`
	Confirmed int    `json:"confirmed"`
}

type writerInputItem struct {
	Id     string `json:"id"`
	Text   string `json:"text"`
	Person string `json:"person,omitempty"`
}

type writerInputFinding struct {
	Id           string   `json:"id"`
	Scope        string   `json:"scope"`
	Workload     string   `json:"workload"`
	Kind         string   `json:"kind"`
	Cause        string   `json:"cause"`
	Confirmed    int      `json:"confirmed"`
	Contradicted int      `json:"contradicted"`
	User         string   `json:"user,omitempty"`
	Person       string   `json:"person,omitempty"`
	Verify       string   `json:"verify,omitempty"`
	Chain        []string `json:"chain,omitempty"`
}

type writerInputRun struct {
	Run           int            `json:"run"`
	Source        string         `json:"source"`
	Workload      string         `json:"workload"`
	Fired         string         `json:"fired,omitempty"`
	Labels        map[string]any `json:"labels,omitempty"`
	Calls         []foldCall     `json:"calls"`
	Report        string         `json:"report,omitempty"`
	PersonMessage string         `json:"person_message,omitempty"`
	PersonReasons string         `json:"person_ticked,omitempty"`
	Answer        string         `json:"answer,omitempty"`
}

// batchWorkloads is the set of workloads the items are about.
func batchWorkloads(items []foldItem) map[string]bool {
	set := make(map[string]bool, len(items))
	for _, it := range items {
		set[it.Workload] = true
	}
	return set
}

// writerPlaybookView is the playbook as the writer sees it: in full for the alert-scope findings and the findings of
// the batch's workloads (the only ones a run may change), and as one line each for up to playbookWriterOtherCauses
// other workloads' causes, so the writer's input does not grow with the number of workloads the alert has fired on.
// A nil workloads set gives every finding in full.
func writerPlaybookView(doc *playbookDoc, workloads map[string]bool) writerInputPlaybook {
	v := writerInputPlaybook{Definition: doc.Definition, DataGuide: []writerInputItem{}, Checks: []writerInputItem{}, Findings: []writerInputFinding{}}
	for _, g := range doc.DataGuide {
		v.DataGuide = append(v.DataGuide, writerInputItem{Id: g.Id, Text: g.Text, Person: itemPersonNote(g)})
	}
	for _, c := range doc.Checks {
		v.Checks = append(v.Checks, writerInputItem{Id: c.Id, Text: c.Text, Person: itemPersonNote(c)})
	}
	var others []playbookFinding
	for _, f := range doc.Findings {
		if workloads != nil && f.Scope != playbookScopeAlert && !workloads[f.Workload] {
			if f.Person == nil || f.Person.State != playbookPersonWrong { // a person ruled it out: not offered as a pattern
				others = append(others, f)
			}
			continue
		}
		v.Findings = append(v.Findings, writerInputFinding{Id: f.Id, Scope: f.Scope, Workload: f.Workload, Kind: f.Kind, Cause: f.Cause,
			Confirmed: f.confirmed(), Contradicted: f.Contradicted, User: f.User, Person: personNote(f), Verify: f.Verify, Chain: chainTextOnly(f.Chain)})
	}
	// Most confirmed first, then most recently seen: the causes most likely to hold beyond one workload.
	sort.SliceStable(others, func(a, b int) bool {
		if ca, cb := others[a].confirmed(), others[b].confirmed(); ca != cb {
			return ca > cb
		}
		return others[a].LastSeenAt.After(others[b].LastSeenAt)
	})
	for _, f := range others[:min(len(others), playbookWriterOtherCauses)] {
		v.OtherWorkloadCauses = append(v.OtherWorkloadCauses, writerOtherCause{Workload: f.Workload, Kind: f.Kind,
			Cause: truncateRunesTo(f.Cause, 200), Confirmed: f.confirmed()})
	}
	return v
}

func writerRun(idx int, it foldItem) writerInputRun {
	r := writerInputRun{Run: idx, Workload: it.Workload, Labels: it.Labels, Calls: it.Calls}
	if !it.FiredAt.IsZero() {
		r.Fired = it.FiredAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	switch it.Source {
	case events.FoldSourceChat:
		r.Source = playbookFoldSourceChatLabel
		r.PersonMessage, r.Answer = it.UserMessage, it.Text
	case events.FoldSourceVote:
		r.Source = playbookFoldSourceVoteLabel
		r.PersonMessage, r.PersonReasons, r.Report = it.UserMessage, it.PersonReasons, it.Text
	default:
		r.Source = playbookFoldSourceRunLabel
		r.Report = it.Text
	}
	return r
}

// writerRunSize is the bytes one run adds to the writer's input.
func writerRunSize(it foldItem) int {
	b, _ := json.Marshal(writerRun(0, it))
	return len(b)
}

// buildWriterInput is the writer's user message for doc and batch.
func buildWriterInput(doc *playbookDoc, batch []foldItem) (string, error) {
	runs := make([]writerInputRun, 0, len(batch))
	for i, it := range batch {
		runs = append(runs, writerRun(i, it))
	}
	b, err := json.Marshal(map[string]any{"alert_key": doc.Key, "current_playbook": writerPlaybookView(doc, batchWorkloads(batch)), "runs": runs})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// parseWriterOutput reads the writer's reply, tolerating a code fence around the JSON.
func parseWriterOutput(text string) (writerOutput, error) {
	// A NUL character, raw or escaped, cannot be stored in the queue's JSON column; it would fail the write every time.
	text = strings.TrimSpace(strings.NewReplacer("\x00", "", `\u0000`, "").Replace(text))
	if i := strings.Index(text, "{"); i > 0 {
		text = text[i:]
	}
	if j := strings.LastIndex(text, "}"); j >= 0 && j < len(text)-1 {
		text = text[:j+1]
	}
	var out writerOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return writerOutput{}, fmt.Errorf("%w: %v", errPlaybookWriterOutput, err)
	}
	return out, nil
}

// callPlaybookWriter asks the writer once, and once more when its reply is not valid JSON. A var so tests can stub
// it.
var callPlaybookWriter = func(ctx *security.RequestContext, accountID, input string) (writerOutput, error) {
	system, err := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptAlertPlaybookWriter, accountID)
	if err != nil {
		return writerOutput{}, fmt.Errorf("alert playbook writer prompt: %w", err)
	}
	callCtx := security.NewRequestContext(
		context.WithValue(context.WithValue(ctx.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierReasoning),
			llmruntime.ContextKeyCacheScope, llmruntime.CacheScopeGlobal),
		ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
	messages := []llms.MessageContent{
		{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.TextContent{Text: system}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: input}}},
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		result, err := llmruntime.GenerateAndTrackLLMContent(callCtx, security.GetSystemUserId(), accountID, "", "", playbookWriterAgent, false, messages, true,
			llms.WithTemperature(0.0))
		if err != nil {
			return writerOutput{}, fmt.Errorf("alert playbook writer: %w", err)
		}
		if result == nil || len(result.Choices) == 0 {
			lastErr = fmt.Errorf("%w: empty reply", errPlaybookWriterOutput)
			continue
		}
		out, err := parseWriterOutput(result.Choices[0].Content)
		if err == nil {
			return out, nil
		}
		lastErr = err
	}
	return writerOutput{}, lastErr
}
