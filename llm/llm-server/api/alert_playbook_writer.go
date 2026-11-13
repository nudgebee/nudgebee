package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tmc/langchaingo/llms"

	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
)

// The writer is one LLM call per batch of runs of one alert: it reads the playbook and the runs and proposes
// changes; applyWriterOutput decides what lands.

const (
	playbookWriterAgent        = "alert_playbook_writer"
	playbookWriterInputBudget  = 60000
	playbookReportChars        = 6000
	playbookChatMessageChars   = 2000
	playbookChatAnswerChars    = 4000
	playbookCallParamChars     = 400
	playbookCallResponseChars  = 300
	playbookMaxCallsPerItem    = 40
	playbookLabelsChars        = 2000
	playbookLabelValueMaxChars = 300
)

var errPlaybookWriterOutput = errors.New("alert playbook writer: reply is not the expected JSON")

type writerInputPlaybook struct {
	Definition string               `json:"definition"`
	DataGuide  []writerInputItem    `json:"data_guide"`
	Checks     []writerInputItem    `json:"checks"`
	Findings   []writerInputFinding `json:"findings"`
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
	Answer        string         `json:"answer,omitempty"`
}

func writerPlaybookView(doc *playbookDoc) writerInputPlaybook {
	v := writerInputPlaybook{Definition: doc.Definition, DataGuide: []writerInputItem{}, Checks: []writerInputItem{}, Findings: []writerInputFinding{}}
	for _, g := range doc.DataGuide {
		v.DataGuide = append(v.DataGuide, writerInputItem{Id: g.Id, Text: g.Text, Person: itemPersonNote(g)})
	}
	for _, c := range doc.Checks {
		v.Checks = append(v.Checks, writerInputItem{Id: c.Id, Text: c.Text, Person: itemPersonNote(c)})
	}
	for _, f := range doc.Findings {
		v.Findings = append(v.Findings, writerInputFinding{Id: f.Id, Scope: f.Scope, Workload: f.Workload, Kind: f.Kind, Cause: f.Cause,
			Confirmed: f.confirmed(), Contradicted: f.Contradicted, User: f.User, Person: personNote(f), Verify: f.Verify, Chain: chainTextOnly(f.Chain)})
	}
	return v
}

func writerRun(idx int, it foldItem) writerInputRun {
	r := writerInputRun{Run: idx, Workload: it.Workload, Labels: it.Labels, Calls: it.Calls}
	if !it.FiredAt.IsZero() {
		r.Fired = it.FiredAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	if it.Source == "chat" {
		r.Source = playbookFoldSourceChatLabel
		r.PersonMessage, r.Answer = it.UserMessage, it.Text
	} else {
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
	b, err := json.Marshal(map[string]any{"alert_key": doc.Key, "current_playbook": writerPlaybookView(doc), "runs": runs})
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
