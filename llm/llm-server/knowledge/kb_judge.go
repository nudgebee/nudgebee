package knowledge

import (
	"strings"
	"time"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
)

// JudgeKBResults keeps the knowledge-base results that answer the question, best
// first, or none.
//
// It pairs with rag-server's ranked mode. That side stops filtering and returns
// its best documents ranked, because the score it ranks on is normalised per
// query and so cannot carry an absolute relevance decision — its top candidate
// scores highest whether or not anything relevant was found. This side makes
// that decision, with the question in front of it.
//
// It keeps few, and each on its own merit: on 300 production questions, 177 had
// no answer anywhere in the corpus, so the common correct outcome is nothing at
// all, and the second-best of a bad set is noise. More than one is kept only
// when each answers the question by itself — two runbooks for the same alert —
// because keeping only the best silently hid the other from the agent (#42824).
//
// Fail-open in every direction except a deliberate verdict: disabled, no
// candidates, or a judge that could not run all return the input untouched. A
// deliberate keep-none verdict returns nothing, because "none of these are
// relevant" is an answer.
// traceIDs name the llm_retrieval_trace rows the candidates came from, so the
// verdict can be recorded against them. Variadic because several callers make a
// single un-traced search; those still judge, they just record nothing.
func JudgeKBResults(
	rc *security.RequestContext,
	accountID, userID, conversationID, messageID, query string,
	results RAGSearchResults,
	traceIDs ...string,
) RAGSearchResults {
	if !config.Config.KBRerankEnabled || KBRerankFn == nil || len(results) == 0 {
		return results
	}
	if rc == nil || strings.TrimSpace(query) == "" {
		return results
	}

	// Judge the chunk that earned each document its place, not the document.
	// The chunk is what the retrieval score refers to, and whole documents run
	// to tens of thousands of characters — putting ten of them into a call whose
	// job is to pick one would cost more than the search it is filtering.
	chunks := make([]string, len(results))
	for i, r := range results {
		chunk := r.Chunk
		if chunk == "" {
			// Threshold mode, or a collection indexed before chunk and document
			// were separate fields. The document is the only text there is.
			chunk = r.Document
		}
		chunks[i] = chunk
	}

	started := time.Now()
	verdict, ok := KBRerankFn(rc, accountID, userID, conversationID, messageID, query, chunks)
	elapsed := time.Since(started)
	if !ok {
		rc.GetLogger().Debug("kb judge: no verdict, keeping retrieval order", "candidates", len(results))
		recordJudgeVerdict(rc, traceIDs, judgeVerdictUnavailable, nil, 0, elapsed)
		return results
	}
	// Each pick clears the cutoff on its own score. The extras are where a
	// judge asked for a list is most likely to pad it with merely related text.
	kept := make(RAGSearchResults, 0, len(verdict.Keep))
	refs := make([]string, 0, len(verdict.Keep))
	var bestScore float64
	valid := 0
	for _, pick := range verdict.Keep {
		if pick.Index < 0 || pick.Index >= len(results) {
			// Defended in the parser too; a bad index here would panic rather
			// than degrade, so it is skipped instead.
			continue
		}
		valid++
		if pick.Score < config.Config.KBRerankMinScore {
			continue
		}
		if len(kept) == 0 {
			bestScore = pick.Score
		}
		kept = append(kept, results[pick.Index])
		refs = append(refs, parentRef(results[pick.Index]))
	}
	if len(verdict.Keep) > 0 && valid == 0 {
		// Every pick pointed outside the candidates: not a verdict about them,
		// so fail open as for a judge that could not run.
		return results
	}
	if len(kept) == 0 {
		// A keep-none verdict, or picks that were all below the cutoff: both are
		// a rejection, not an outage.
		rc.GetLogger().Info("kb judge: nothing relevant, dropping all candidates",
			"picks", len(verdict.Keep), "cutoff", config.Config.KBRerankMinScore, "candidates", len(results))
		recordJudgeVerdict(rc, traceIDs, judgeVerdictNone, nil, 0, elapsed)
		return RAGSearchResults{}
	}
	rc.GetLogger().Info("kb judge: kept candidates",
		"kept", len(kept), "best_score", bestScore, "candidates", len(results))
	recordJudgeVerdict(rc, traceIDs, judgeVerdictKept, refs, bestScore, elapsed)
	return kept
}

// parentRef is the identity rag-server records as a candidate's “ref“: the
// parent document id written by ingest, falling back to a prefix of the chunk
// for documents indexed before that existed. Kept in step with
// rag/core/llm/ranking.py::parent_key, so each of judge_kept_refs matches exactly one
// candidate in the trace.
func parentRef(r RAGSearchResult) string {
	if id, ok := r.Metadata["parent_id"].(string); ok && id != "" {
		return id
	}
	text := r.Chunk
	if text == "" {
		text = r.Document
	}
	if len(text) > 200 {
		return text[:200]
	}
	return text
}
