package knowledge

import (
	"nudgebee/llm/security"
)

// KBRerankPick is one candidate the judge kept: its index into the slice that
// was handed to the judge, and how well it answers the question.
type KBRerankPick struct {
	Index int
	Score float64
}

// KBRerankVerdict is the judge's decision about a set of knowledge-base
// candidates: every one that answers the question, best first.
//
// An empty Keep is a deliberate "none of these are relevant".
type KBRerankVerdict struct {
	Keep []KBRerankPick
}

// KBRerankFn judges which knowledge-base candidates answer the query, and is
// set to llmJudgeKBChunks (kb_rerank.go) in init. Tests replace it.
//
// Candidates are the matched chunks rather than whole documents: the chunk is
// what the retrieval score refers to, and scoring whole documents would put tens
// of thousands of characters into a call whose only job is to pick among them.
//
// Returns (verdict, true) when the judge decided, including an empty Keep,
// which is a deliberate "none of these are relevant". (_, false) means the
// judge could not run, and the caller must fall back to the order it already
// had rather than treating the absence of a verdict as a verdict.
var KBRerankFn func(
	rc *security.RequestContext,
	accountID, userID, conversationID, messageID, query string,
	chunks []string,
) (KBRerankVerdict, bool)
