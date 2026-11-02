package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	llmruntime "nudgebee/llm/llms/runtime"

	"nudgebee/llm/config"
	"nudgebee/llm/security"

	"github.com/tmc/langchaingo/llms"
)

// Wire the knowledge-base judge into the retrieval paths through KBRerankFn.
func init() {
	KBRerankFn = llmJudgeKBChunks
}

// kbJudgeSystemPrompt is the STATIC (cacheable) instruction prefix, so it must
// stay byte-stable across calls for CacheScopeGlobal to serve it from cache. The
// only variable part is the number of extras, which comes from config and so
// does not change between calls.
//
// The reply is one number and one score, and candidates are numbered from 1 so
// that 0 is free to mean "none of these". That shape was chosen over asking for
// an empty JSON array: "none" is the correct answer to most production questions
// (177 of 300 measured had no answer anywhere in the corpus), so it is the
// answer the contract has to make easiest to emit, and every model can emit a
// digit. An empty container is not reliably produced — a model that has decided
// nothing is relevant tends to say so in prose, which is indistinguishable from
// having failed to answer, and the two mean opposite things here.
//
// "Being about the same topic is not enough" earns its place: without it, the
// retrieved runbook for "get me recent log errors in namespace X" scores highly,
// since the passage genuinely is about log errors. What makes it unhelpful is
// that the question wanted live data, which no document can supply.
const kbJudgeSystemPromptTemplate = `You decide which passages from an internal knowledge base answer the user's question.
You are given the question and a list of candidate passages, numbered from 1.

Reply with one line of JSON and nothing else:
%s

"best" is the number of the single passage that best answers the question.
"best" is 0 when no passage answers it. Answer 0 whenever you are unsure — most questions have no answer in the knowledge base, so 0 is the expected reply.
Being about the same topic is NOT enough to pick a passage. A passage that is merely related is a 0.
If the question asks for the current state of a running system (live pod counts, today's logs, current spend), no stored passage can answer it. Answer 0.
"score" is how well the chosen passage answers the question: 1 means it contains the answer or the exact procedure needed, 0 means no help. With "best": 0, send "score": 0.
%s
Examples of valid replies:
{"best": 3, "score": 0.9}
%s{"best": 0, "score": 0}`

// kbJudgeDefaultMaxKept is used when llm_kb_rerank_max_kept is unset or not
// positive.
const kbJudgeDefaultMaxKept = 3

// kbJudgeMaxKept is how many candidates one verdict may keep: the best plus its
// "also" entries. Enforced in the parser too, so a model that lists more cannot
// split the prompt's knowledge budget into slivers. 1 is the single-document
// judge this replaced.
func kbJudgeMaxKept() int {
	if n := config.Config.KBRerankMaxKept; n > 0 {
		return n
	}
	return kbJudgeDefaultMaxKept
}

// kbJudgeSystemPrompt builds the judge's instructions for a verdict that keeps
// at most maxKept candidates. With maxKept 1 the reply has no "also" at all.
func kbJudgeSystemPrompt(maxKept int) string {
	if maxKept <= 1 {
		return fmt.Sprintf(kbJudgeSystemPromptTemplate, `{"best": <number>, "score": <number between 0 and 1>}`, "", "")
	}
	also := fmt.Sprintf(`"also" lists other passages that answer the question on their own just as directly, at most %d — for example a second runbook or SOP for the same alert, even when its steps differ from the best one. Omit "also" when there are none, which is the usual case. A passage that only adds related detail does not belong in "also".`+"\n", maxKept-1)
	return fmt.Sprintf(kbJudgeSystemPromptTemplate,
		`{"best": <number>, "score": <number between 0 and 1>, "also": [{"n": <number>, "score": <number between 0 and 1>}]}`,
		also, `{"best": 2, "score": 0.9, "also": [{"n": 5, "score": 0.8}]}`+"\n")
}

// llmJudgeKBChunks picks the candidates that answer the question with a fast
// retrieval-tier call.
//
// One call judges every candidate. Per-candidate calls measured better at
// separating answers from noise (AUC 0.79 against 0.68 on the same 300 questions)
// but cost one call each and roughly twice the wall time; this starts from the
// cheaper shape, and the hook's signature is unchanged if that trade is revisited.
func llmJudgeKBChunks(
	rc *security.RequestContext,
	accountID, userID, conversationID, messageID, query string,
	chunks []string,
) (KBRerankVerdict, bool) {
	none := KBRerankVerdict{}
	if !config.Config.KBRerankEnabled || rc == nil || len(chunks) == 0 {
		return none, false
	}
	if strings.TrimSpace(query) == "" {
		// Nothing to judge against. Judging an empty question would return an
		// arbitrary survivor with a confident-looking score.
		return none, false
	}

	var human strings.Builder
	fmt.Fprintf(&human, "Question: %s\n\nCandidates:\n", strings.TrimSpace(query))
	for i, chunk := range chunks {
		// Numbered from 1, matching the prompt's contract.
		fmt.Fprintf(&human, "[%d] %s\n", i+1, strings.TrimSpace(chunk))
	}

	messages := []llms.MessageContent{
		{Role: llms.ChatMessageTypeSystem, Parts: []llms.ContentPart{llms.TextContent{Text: kbJudgeSystemPrompt(kbJudgeMaxKept())}}},
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: human.String()}}},
	}

	// Retrieval tier + fast-task thinking + global cache scope, matching the
	// memory reranker: this is a ranking decision on a latency-sensitive path,
	// and the static system prompt above is what the global scope caches.
	judgeCtx := security.NewRequestContext(
		context.WithValue(
			context.WithValue(rc.GetContext(), llmruntime.ContextKeyModelTier, llmruntime.ModelTierRetrieval),
			llmruntime.ContextKeyCacheScope, llmruntime.CacheScopeGlobal,
		),
		rc.GetSecurityContext(),
		rc.GetLogger(),
		rc.GetTracer(),
		rc.GetMeter(),
	)

	result, err := llmruntime.GenerateAndTrackLLMContent(
		judgeCtx, userID, accountID, conversationID, messageID,
		"kb_rerank", false, messages, true,
		llms.WithTemperature(0.0), llmruntime.WithThinkingLevel(llmruntime.ThinkingLevelFastTask),
	)
	if err != nil || result == nil || len(result.Choices) == 0 {
		// Fail open: the caller keeps the order rag-server gave it. A judge
		// outage must not look like "nothing was relevant".
		rc.GetLogger().Warn("kb judge: scoring unavailable, keeping retrieval order", "error", err)
		return none, false
	}
	return parseKBJudgeVerdict(result.Choices[0].Content, len(chunks), kbJudgeMaxKept())
}

// parseKBJudgeVerdict extracts the verdict from the model's reply.
//
// A "best" of 0 is a real keep-none and must be distinguished from unparseable
// output, because the two mean opposite things to the caller: one is "nothing
// here is relevant", the other is "I have no verdict, keep what you had". The
// last usable object wins, so a model that reasons in JSON before concluding is
// read by its conclusion.
//
// Objects are found by decoding from each "{" backwards rather than by pattern,
// because the verdict nests "also" objects: an innermost-object match would only
// ever see those, which carry no "best" and would be skipped.
func parseKBJudgeVerdict(content string, n, maxKept int) (KBRerankVerdict, bool) {
	none := KBRerankVerdict{}
	for i := strings.LastIndexByte(content, '{'); i >= 0; i = strings.LastIndexByte(content[:i], '{') {
		var raw struct {
			// Pointer, so a missing "best" is detectable rather than defaulting
			// to 0 — which is a meaningful value here, not a zero value.
			// json.Number so a quoted number or "3.0" still parses.
			Best  *json.Number `json:"best"`
			Score *json.Number `json:"score"`
			// Raw, so a malformed "also" costs only the extras: decoded as a
			// typed list it would fail the whole object, and a valid "best"
			// would be lost to a fail-open that passes every candidate.
			Also json.RawMessage `json:"also"`
		}
		if err := json.NewDecoder(strings.NewReader(content[i:])).Decode(&raw); err != nil || raw.Best == nil {
			continue
		}
		best, ok := kbJudgeInt(*raw.Best)
		if !ok {
			continue
		}
		if best == 0 {
			return none, true
		}
		if best < 1 || best > n {
			// More likely a hallucinated number than a deliberate verdict, and
			// dropping every candidate on it would be the expensive mistake.
			continue
		}
		verdict := KBRerankVerdict{Keep: []KBRerankPick{{Index: best - 1, Score: kbJudgeScore(raw.Score)}}}
		var extras []struct {
			N     *json.Number `json:"n"`
			Score *json.Number `json:"score"`
		}
		_ = json.Unmarshal(raw.Also, &extras)
		for _, also := range extras {
			if len(verdict.Keep) >= maxKept {
				break
			}
			if also.N == nil {
				continue
			}
			// An extra that is out of range or repeats a pick is dropped on its
			// own; it does not cast doubt on the rest of the verdict.
			idx, ok := kbJudgeInt(*also.N)
			if !ok || idx < 1 || idx > n || slices.ContainsFunc(verdict.Keep, func(p KBRerankPick) bool { return p.Index == idx-1 }) {
				continue
			}
			verdict.Keep = append(verdict.Keep, KBRerankPick{Index: idx - 1, Score: kbJudgeScore(also.Score)})
		}
		return verdict, true
	}
	return none, false
}

// kbJudgeScore reads a 0-1 score, clamping out-of-range values; a missing or
// unreadable score is 0.
func kbJudgeScore(num *json.Number) float64 {
	if num == nil {
		return 0
	}
	f, err := num.Float64()
	if err != nil {
		return 0
	}
	return math.Max(0, math.Min(1, f))
}

// kbJudgeInt reads a candidate number that may arrive as 3, "3" or 3.0.
func kbJudgeInt(num json.Number) (int, bool) {
	f, err := num.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, false
	}
	return int(f), true
}
