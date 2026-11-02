package knowledge

import (
	"slices"
	"strings"
	"testing"
)

// parseKBJudgeVerdict decides, from free-form model output, whether the judge
// gave a verdict at all. Getting that wrong in either direction is costly: a
// missed verdict leaves noise in the prompt, and a fabricated one blanks the
// knowledge base.

func keeps(v KBRerankVerdict, want ...KBRerankPick) bool { return slices.Equal(v.Keep, want) }

func TestParseKBJudgeVerdictReadsTheChoice(t *testing.T) {
	// Candidates are numbered from 1 in the prompt; a pick is a slice index.
	v, ok := parseKBJudgeVerdict(`{"best": 3, "score": 0.9}`, 3, kbJudgeDefaultMaxKept)
	if !ok {
		t.Fatal("want a verdict")
	}
	if !keeps(v, KBRerankPick{Index: 2, Score: 0.9}) {
		t.Fatalf("want keep 2 score 0.9, got %+v", v)
	}
}

func TestParseKBJudgeVerdictZeroIsAKeepNoneVerdict(t *testing.T) {
	// "Nothing here is relevant" — the caller must suppress, not fall back.
	v, ok := parseKBJudgeVerdict(`{"best": 0, "score": 0}`, 3, kbJudgeDefaultMaxKept)
	if !ok {
		t.Fatal("zero is a keep-none verdict, not a parse failure")
	}
	if len(v.Keep) != 0 {
		t.Fatalf("want keep none, got %+v", v)
	}
}

func TestParseKBJudgeVerdictUnparseableIsNotAVerdict(t *testing.T) {
	// The opposite: no usable output must leave the caller's order alone.
	if _, ok := parseKBJudgeVerdict("None of them are relevant, I'm afraid.", 3, kbJudgeDefaultMaxKept); ok {
		t.Fatal("prose with no verdict object must not be read as a verdict")
	}
	if _, ok := parseKBJudgeVerdict("", 3, kbJudgeDefaultMaxKept); ok {
		t.Fatal("an empty reply is not a verdict")
	}
}

func TestParseKBJudgeVerdictReadsThroughFencesAndProse(t *testing.T) {
	reply := "Looking at the candidates, [2] is closest.\n```json\n{\"best\": 2, \"score\": 0.75}\n```\n"
	v, ok := parseKBJudgeVerdict(reply, 4, kbJudgeDefaultMaxKept)
	if !ok || len(v.Keep) != 1 || v.Keep[0].Index != 1 {
		t.Fatalf("want keep 1 from the fenced object, got %+v ok=%v", v, ok)
	}
}

func TestParseKBJudgeVerdictTakesTheLastObject(t *testing.T) {
	// Models that reason in JSON before concluding must be read by the
	// conclusion, not the draft.
	v, ok := parseKBJudgeVerdict(`First {"best": 2, "score": 0.4} on reflection {"best": 0, "score": 0}`, 3, kbJudgeDefaultMaxKept)
	if !ok || len(v.Keep) != 0 {
		t.Fatalf("want the last object to win, got %+v ok=%v", v, ok)
	}
}

func TestParseKBJudgeVerdictAcceptsQuotedAndFloatNumbers(t *testing.T) {
	for _, reply := range []string{`{"best": "2", "score": "0.5"}`, `{"best": 2.0, "score": 0.5}`} {
		v, ok := parseKBJudgeVerdict(reply, 3, kbJudgeDefaultMaxKept)
		if !ok || !keeps(v, KBRerankPick{Index: 1, Score: 0.5}) {
			t.Fatalf("want keep 1 score 0.5 from %s, got %+v ok=%v", reply, v, ok)
		}
	}
}

func TestParseKBJudgeVerdictRejectsAMissingChoice(t *testing.T) {
	// A pointer field exists so a missing "best" is detectable; without that
	// this would become a confident keep-none.
	if _, ok := parseKBJudgeVerdict(`{"score": 0.9}`, 3, kbJudgeDefaultMaxKept); ok {
		t.Fatal("an object with no choice is not a usable verdict")
	}
}

func TestParseKBJudgeVerdictToleratesAMissingScore(t *testing.T) {
	// The choice is the decision; the score only feeds the optional cutoff, so
	// its absence must not throw the verdict away.
	v, ok := parseKBJudgeVerdict(`{"best": 1}`, 2, kbJudgeDefaultMaxKept)
	if !ok || !keeps(v, KBRerankPick{Index: 0, Score: 0}) {
		t.Fatalf("want keep 0 score 0, got %+v ok=%v", v, ok)
	}
}

func TestParseKBJudgeVerdictClampsScores(t *testing.T) {
	high, _ := parseKBJudgeVerdict(`{"best": 1, "score": 4.2}`, 2, kbJudgeDefaultMaxKept)
	low, _ := parseKBJudgeVerdict(`{"best": 1, "score": -3}`, 2, kbJudgeDefaultMaxKept)
	if high.Keep[0].Score != 1 || low.Keep[0].Score != 0 {
		t.Fatalf("want scores clamped into 0-1, got %+v and %+v", high, low)
	}
}

func TestParseKBJudgeVerdictIgnoresAnOutOfRangeChoice(t *testing.T) {
	// A number nothing was offered at is a hallucination, not a decision, and
	// must not suppress the candidates.
	if _, ok := parseKBJudgeVerdict(`{"best": 50, "score": 0.9}`, 2, kbJudgeDefaultMaxKept); ok {
		t.Fatal("a choice outside the candidate range must not count as a verdict")
	}
	if _, ok := parseKBJudgeVerdict(`{"best": -1, "score": 0.9}`, 2, kbJudgeDefaultMaxKept); ok {
		t.Fatal("a negative choice must not count as a verdict")
	}
}

func TestParseKBJudgeVerdictReadsTheExtras(t *testing.T) {
	// Two runbooks for one alert both answer it (#42824). The extras nest
	// objects inside the verdict, which an innermost-object match never sees.
	v, ok := parseKBJudgeVerdict("```json\n{\"best\": 2, \"score\": 0.9, \"also\": [{\"n\": 4, \"score\": 0.8}]}\n```", 4, kbJudgeDefaultMaxKept)
	if !ok || !keeps(v, KBRerankPick{Index: 1, Score: 0.9}, KBRerankPick{Index: 3, Score: 0.8}) {
		t.Fatalf("want picks 1 then 3, got %+v ok=%v", v, ok)
	}
}

func TestParseKBJudgeVerdictDropsBadExtrasOnly(t *testing.T) {
	// An extra that repeats the best, points nowhere, or exceeds the cap is
	// dropped by itself; the rest of the verdict stands.
	v, ok := parseKBJudgeVerdict(`{"best": 1, "score": 0.9, "also": [{"n": 1, "score": 0.9}, {"n": 9, "score": 0.9}, {"score": 0.9}, {"n": 2, "score": 0.7}, {"n": 3, "score": 0.6}, {"n": 4, "score": 0.5}]}`, 4, kbJudgeDefaultMaxKept)
	if !ok || !keeps(v, KBRerankPick{Index: 0, Score: 0.9}, KBRerankPick{Index: 1, Score: 0.7}, KBRerankPick{Index: 2, Score: 0.6}) {
		t.Fatalf("want picks 0, 1, 2, got %+v ok=%v", v, ok)
	}
}

func TestParseKBJudgeVerdictSurvivesAMalformedExtrasList(t *testing.T) {
	// A bad "also" must cost only the extras. Failing the whole object would
	// read as no verdict, and the caller would pass every candidate through.
	for _, reply := range []string{
		`{"best": 2, "score": 0.9, "also": [5]}`,
		`{"best": 2, "score": 0.9, "also": "none"}`,
		`{"best": 2, "score": 0.9, "also": null}`,
	} {
		v, ok := parseKBJudgeVerdict(reply, 3, kbJudgeDefaultMaxKept)
		if !ok || !keeps(v, KBRerankPick{Index: 1, Score: 0.9}) {
			t.Fatalf("want pick 1 alone from %s, got %+v ok=%v", reply, v, ok)
		}
	}
}

func TestParseKBJudgeVerdictKeepNoneIgnoresExtras(t *testing.T) {
	// "best": 0 is the keep-none verdict; extras beside it are contradictory
	// and must not turn it into a keep.
	v, ok := parseKBJudgeVerdict(`{"best": 0, "score": 0, "also": [{"n": 2, "score": 0.8}]}`, 3, kbJudgeDefaultMaxKept)
	if !ok || len(v.Keep) != 0 {
		t.Fatalf("want keep none, got %+v ok=%v", v, ok)
	}
}

func TestParseKBJudgeVerdictHonoursTheConfiguredCap(t *testing.T) {
	// llm_kb_rerank_max_kept bounds the verdict; 1 is the single-document judge.
	reply := `{"best": 1, "score": 0.9, "also": [{"n": 2, "score": 0.8}, {"n": 3, "score": 0.7}]}`
	if v, _ := parseKBJudgeVerdict(reply, 3, 1); !keeps(v, KBRerankPick{Index: 0, Score: 0.9}) {
		t.Fatalf("want only the best with a cap of 1, got %+v", v)
	}
	if v, _ := parseKBJudgeVerdict(reply, 3, 2); len(v.Keep) != 2 {
		t.Fatalf("want two with a cap of 2, got %+v", v)
	}
}

func TestKBJudgeSystemPromptFollowsTheCap(t *testing.T) {
	// With a cap of 1 the model is never asked for "also"; above it, the number
	// of extras it may list is the cap minus the best.
	if p := kbJudgeSystemPrompt(1); strings.Contains(p, `"also"`) {
		t.Fatalf("cap 1 must not mention also:\n%s", p)
	}
	if p := kbJudgeSystemPrompt(4); !strings.Contains(p, "at most 3") || strings.Contains(p, "%!") {
		t.Fatalf("cap 4 must allow 3 extras:\n%s", p)
	}
}
