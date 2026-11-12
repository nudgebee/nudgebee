package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/events"
)

func TestPlaybookArmIsStableAndSplits(t *testing.T) {
	seen := map[string]int{}
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		assert.Equal(t, playbookArm(id), playbookArm(id))
		seen[playbookArm(id)]++
	}
	assert.Greater(t, seen[playbookArmInject], 60)
	assert.Greater(t, seen[playbookArmControl], 60)
}

func TestPlaybookWorkloadKey(t *testing.T) {
	cases := []struct {
		name     string
		ev       events.Event
		ns, wl   string
		expected string
	}{
		{"deployment from the resolver", events.Event{SubjectOwner: "services-server", SubjectOwnerKind: "deployment"}, "nudgebee", "services-server", "nudgebee/services-server"},
		{"name ending in a short suffix is kept", events.Event{SubjectOwner: "payments-api-r0007", SubjectOwnerKind: "deployment"}, "qa", "payments-api-r0007", "qa/payments-api-r0007"},
		{"replicaset owner loses its hash", events.Event{SubjectOwner: "vmsingle-victoria-7db8df9755", SubjectOwnerKind: "ReplicaSet"}, "victoria", "vmsingle-victoria-7db8df9755", "victoria/vmsingle-victoria"},
		{"owner of unknown kind with a hash", events.Event{SubjectOwner: "checkout-6bfb896c5f"}, "shop", "checkout-6bfb896c5f", "shop/checkout"},
		{"cronjob run loses its schedule suffix", events.Event{SubjectOwnerKind: "job"}, "ops", "nightly-backup-29371920", "ops/nightly-backup"},
		{"deployment pod without owner", events.Event{SubjectType: "pod", SubjectNamespace: "demo", SubjectName: "doc-preview-6bcf69fd57-fzt9s"}, "", "", "demo/doc-preview"},
		{"statefulset pod without owner", events.Event{SubjectType: "pod", SubjectNamespace: "db", SubjectName: "postgres-2"}, "", "", "db/postgres"},
		{"daemonset pod without owner", events.Event{SubjectType: "pod", SubjectNamespace: "monitoring", SubjectName: "node-agent-plzf9"}, "", "", "monitoring/node-agent"},
		{"cloud resource", events.Event{SubjectType: "ec2", SubjectName: "i-0abc"}, "", "", "subject:ec2/i-0abc"},
		{"cloud resource with its service", events.Event{SubjectType: "db", SubjectNamespace: "AmazonRDS", SubjectName: "orders-db"}, "", "", "subject:db/AmazonRDS/orders-db"},
		{"cluster object in a namespace", events.Event{SubjectType: "service", SubjectNamespace: "shop", SubjectName: "checkout"}, "", "", "subject:service/shop/checkout"},
		{"no subject at all", events.Event{SubjectName: "nudgebee"}, "", "", playbookAlertWorkload},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.expected, playbookWorkloadKey(c.ev, c.ns, c.wl))
		})
	}
}

func testItem(run int, workload, arm, source, eventID string, own, all []string) foldItem {
	it := foldItem{EventId: eventID, Workload: workload, Arm: arm, Source: source, OwnCalls: map[string]bool{}, AllCalls: map[string]bool{}}
	for _, id := range own {
		it.OwnCalls[id] = true
		it.AllCalls[id] = true
	}
	for _, id := range all {
		it.AllCalls[id] = true
	}
	_ = run
	return it
}

var t0 = time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)

func TestApplyWriterOutputItems(t *testing.T) {
	doc := &playbookDoc{Key: "k"}
	batch := []foldItem{testItem(0, "ns/a", playbookArmInject, events.FoldSourceRun, "ev1", []string{"c1"}, []string{"c2"})}
	out := writerOutput{
		Definition: "Fires when the datasource fails.", DefinitionRun: 0, DefinitionSourceCall: "c1",
		DataGuideOps: []writerOp{
			{Run: 0, Op: "add", Text: "metrics: use cAdvisor working set", SourceCall: "c2"}, // a failed or uncited call may teach the guide
			{Run: 0, Op: "add", Text: "made up", SourceCall: "not-a-call"},
			{Run: 0, Op: "edit", Id: "g9", Text: "x", SourceCall: "c1"},
		},
		CheckOps: []writerOp{{Run: 0, Op: "add", Text: "read the Error label", SourceCall: "c1"}, {Run: 3, Op: "add", Text: "x", SourceCall: "c1"}},
	}
	res := applyWriterOutput(doc, batch, out, map[string]map[string]bool{}, t0)
	assert.Equal(t, "Fires when the datasource fails.", doc.Definition)
	require.Len(t, doc.DataGuide, 1)
	assert.Equal(t, "g1", doc.DataGuide[0].Id)
	assert.Equal(t, "ev1", doc.DataGuide[0].SourceEvent)
	require.Len(t, doc.Checks, 1)
	refused := 0
	for _, c := range res.Changes {
		if strings.HasPrefix(c.Result, "refused") {
			refused++
		}
	}
	assert.Equal(t, 3, refused, "unknown call, unknown id and unknown run are refused")

	// edit and remove; more than the per-run limit is refused
	out2 := writerOutput{DataGuideOps: []writerOp{
		{Run: 0, Op: "edit", Id: "g1", Text: "metrics: use container_memory_working_set_bytes", SourceCall: "c1"},
		{Run: 0, Op: "add", Text: "a", SourceCall: "c1"}, {Run: 0, Op: "add", Text: "b", SourceCall: "c1"},
		{Run: 0, Op: "remove", Id: "g2"}, {Run: 0, Op: "add", Text: "over the limit", SourceCall: "c1"},
	}}
	applyWriterOutput(doc, batch, out2, map[string]map[string]bool{}, t0.Add(time.Minute))
	texts := []string{}
	for _, g := range doc.DataGuide {
		texts = append(texts, g.Text)
	}
	assert.Contains(t, texts, "metrics: use container_memory_working_set_bytes")
	assert.NotContains(t, texts, "a")
	assert.NotContains(t, texts, "over the limit")
}

// A confirmed finding keeps the run's verify step only when it is one of the run's own cited calls; its chain is
// trimmed to a few one-line links; a finding that was not re-checked takes neither.
func TestApplyWriterOutputVerifyAndChain(t *testing.T) {
	doc := &playbookDoc{Key: "k"}
	run := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev1", []string{"own1"}, []string{"other"})
	links := []string{"5xx on POST /rpc/user (logs)", "## session check fails: column key missing (logs)", "", "table is a legacy schema (db)",
		"migration used CREATE TABLE IF NOT EXISTS (repo)", "fifth", "sixth is dropped"}
	res := applyWriterOutput(doc, []foldItem{run}, writerOutput{Findings: []writerFinding{
		{Run: 0, Id: "new-1", Scope: "workload", Kind: "standing", Cause: "legacy table lacks the key column", Status: "confirmed", CitedTaskIds: []string{"own1"},
			Verify: writerVerify{Call: "own1", Text: "query the columns of the session table; confirmed if `key` is missing"}, Chain: links},
		{Run: 0, Id: "new-2", Scope: "workload", Kind: "standing", Cause: "pool exhausted", Status: "confirmed", CitedTaskIds: []string{"own1"},
			Verify: writerVerify{Call: "other", Text: "a call the run did not cite"}},
		{Run: 0, Id: "new-3", Scope: "workload", Kind: "trigger", Cause: "a deploy", Status: "not_rechecked",
			Verify: writerVerify{Call: "own1", Text: "not kept"}, Chain: []string{"not kept"}},
	}}, map[string]map[string]bool{}, t0)
	require.Len(t, doc.Findings, 3)
	assert.Equal(t, "own1", doc.Findings[0].VerifyCall)
	assert.Contains(t, doc.Findings[0].Verify, "column")
	assert.Equal(t, []string{"5xx on POST /rpc/user (logs)", "session check fails: column key missing (logs)", "table is a legacy schema (db)",
		"migration used CREATE TABLE IF NOT EXISTS (repo)", "fifth"}, doc.Findings[0].Chain)
	assert.Empty(t, doc.Findings[1].Verify, "a verify step must be one of the run's own cited calls")
	assert.Contains(t, res.Changes[1].Op, "verify-refused")
	assert.Empty(t, doc.Findings[2].Verify)
	assert.Empty(t, doc.Findings[2].Chain)
}

func TestApplyWriterOutputFindingRules(t *testing.T) {
	doc := &playbookDoc{Key: "k"}
	counted := map[string]map[string]bool{}
	inject := testItem(0, "ns/a", playbookArmInject, events.FoldSourceRun, "ev1", []string{"own1"}, []string{"other"})
	// a cause confirmed by the run's own cited call counts; one cited to a call it did not make is downgraded
	res := applyWriterOutput(doc, []foldItem{inject}, writerOutput{Findings: []writerFinding{
		{Run: 0, Id: "new-1", Scope: "workload", Kind: "standing", Cause: "limit 10Gi too small", Status: "confirmed", CitedTaskIds: []string{"own1"}},
		{Run: 0, Id: "new-2", Scope: "workload", Kind: "trigger", Cause: "heavy queries", Status: "confirmed", CitedTaskIds: []string{"other"}},
	}}, counted, t0)
	require.Len(t, doc.Findings, 2)
	assert.Equal(t, 1, doc.Findings[0].ConfirmedInject)
	assert.Equal(t, playbookStatusNotRechecked, doc.Findings[1].LastStatus)
	assert.Equal(t, 0, doc.Findings[1].confirmed())
	assert.Equal(t, []string{"f1:confirm"}, res.Counted[0])

	// the same event again (a regenerate) does not count twice; another event in the control arm does
	again := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev1", []string{"own2"}, nil)
	applyWriterOutput(doc, []foldItem{again}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Status: "confirmed", Kind: "standing", Cause: "limit 10Gi too small", CitedTaskIds: []string{"own2"}}}}, counted, t0)
	assert.Equal(t, 1, doc.Findings[0].confirmed())
	other := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev2", []string{"own3"}, nil)
	applyWriterOutput(doc, []foldItem{other}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Status: "confirmed", Kind: "standing", Cause: "limit 10Gi too small", CitedTaskIds: []string{"own3"}}}}, counted, t0)
	assert.Equal(t, 1, doc.Findings[0].ConfirmedInject)
	assert.Equal(t, 1, doc.Findings[0].ConfirmedControl)

	// a run of another workload cannot touch f1: its proposal becomes a new finding of its own workload
	b := testItem(0, "ns/b", playbookArmInject, events.FoldSourceRun, "ev3", []string{"own4"}, nil)
	applyWriterOutput(doc, []foldItem{b}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Status: "contradicted", Kind: "standing", Cause: "b's own cause", CitedTaskIds: []string{"own4"}}}}, counted, t0)
	assert.Equal(t, 0, doc.Findings[0].Contradicted)
	assert.Equal(t, "ns/b", doc.Findings[len(doc.Findings)-1].Workload)

	// alert scope only for a standing cause
	applyWriterOutput(doc, []foldItem{b}, writerOutput{Findings: []writerFinding{
		{Run: 0, Id: "new-1", Scope: "alert", Kind: "trigger", Cause: "a load spike", Status: "not_rechecked"},
		{Run: 0, Id: "new-2", Scope: "alert", Kind: "standing", Cause: "rule alerts on datasource errors", Status: "not_rechecked"},
	}}, counted, t0)
	n := len(doc.Findings)
	assert.Equal(t, playbookScopeWorkload, doc.Findings[n-2].Scope)
	assert.Equal(t, playbookScopeAlert, doc.Findings[n-1].Scope)
	assert.Equal(t, playbookAlertWorkload, doc.Findings[n-1].Workload)
}

func TestApplyWriterOutputUserStance(t *testing.T) {
	doc := &playbookDoc{Key: "k", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "x"}}}
	chat := testItem(0, "ns/a", playbookArmControl, events.FoldSourceChat, "ev1", nil, nil)
	chat.UserMessage = "No, this is a test workload, the 500s are expected"
	applyWriterOutput(doc, []foldItem{chat}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Status: "not_rechecked", Kind: "standing", UserStance: "confirmed", UserQuote: "this is a test workload"}}}, map[string]map[string]bool{}, t0)
	assert.Equal(t, playbookUserConfirmed, doc.Findings[0].User)
	assert.Equal(t, "this is a test workload", doc.Findings[0].UserQuote)

	// words the person did not write are refused; a run (not chat) never sets a user stance
	doc2 := &playbookDoc{Key: "k", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "x"}}}
	applyWriterOutput(doc2, []foldItem{chat}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", UserStance: "rejected", UserQuote: "the database is fine"}}}, map[string]map[string]bool{}, t0)
	assert.Empty(t, doc2.Findings[0].User)
	run := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev1", nil, nil)
	run.UserMessage = chat.UserMessage
	applyWriterOutput(doc2, []foldItem{run}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", UserStance: "confirmed", UserQuote: "this is a test workload"}}}, map[string]map[string]bool{}, t0)
	assert.Empty(t, doc2.Findings[0].User)
}

// A person's stance is dropped once investigations of two other events find the opposite with their own evidence,
// so a wrong claim made in chat does not stay in every later run; a regenerate of the same event counts once.
func TestApplyWriterOutputUserStanceOverruled(t *testing.T) {
	at := t0
	doc := &playbookDoc{Key: "k", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "the database is slow",
		User: playbookUserConfirmed, UserQuote: "it is the database", UserAt: &at}}}
	counted := map[string]map[string]bool{}
	contradict := func(eventID, call string) applyResult {
		run := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, eventID, []string{call}, nil)
		return applyWriterOutput(doc, []foldItem{run}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", Status: "contradicted", CitedTaskIds: []string{call}}}}, counted, t0)
	}
	res := contradict("ev1", "c1")
	assert.Contains(t, res.Changes[0].Op, "user-disputed")
	assert.Equal(t, playbookUserConfirmed, doc.Findings[0].User)
	assert.Contains(t, renderPlaybookBlock(doc, "ns/a"), "A later investigation found the opposite")
	contradict("ev1", "c2") // the same event again
	assert.Equal(t, playbookUserConfirmed, doc.Findings[0].User)
	res = contradict("ev2", "c3")
	assert.Contains(t, res.Changes[0].Op, "user-overruled")
	assert.Empty(t, doc.Findings[0].User)
	assert.Empty(t, doc.Findings[0].UserQuote)
	assert.Zero(t, doc.Findings[0].UserOverruled)

	// a rejected cause that runs keep confirming loses the rejection the same way
	doc.Findings[0].User, doc.Findings[0].UserQuote, doc.Findings[0].UserAt = playbookUserRejected, "not the database", &at
	for i, ev := range []string{"ev3", "ev4"} {
		run := testItem(0, "ns/a", playbookArmInject, events.FoldSourceRun, ev, []string{fmt.Sprintf("k%d", i)}, nil)
		applyWriterOutput(doc, []foldItem{run}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", Status: "confirmed", CitedTaskIds: []string{fmt.Sprintf("k%d", i)}}}}, counted, t0)
	}
	assert.Empty(t, doc.Findings[0].User)
}

// The definition changes only on an investigation's own cited call; never on a chat follow-up.
func TestApplyWriterOutputDefinitionNeedsEvidence(t *testing.T) {
	run := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev1", []string{"own"}, []string{"failed"})
	chat := testItem(0, "ns/a", "", events.FoldSourceChat, "ev2", []string{"chatcall"}, nil)
	for _, c := range []struct {
		name  string
		batch []foldItem
		out   writerOutput
		want  string
	}{
		{"the run's own cited call", []foldItem{run}, writerOutput{Definition: "new", DefinitionSourceCall: "own"}, "new"},
		{"a call that is not the run's own evidence", []foldItem{run}, writerOutput{Definition: "new", DefinitionSourceCall: "failed"}, "old"},
		{"no call", []foldItem{run}, writerOutput{Definition: "new"}, "old"},
		{"a chat follow-up", []foldItem{chat}, writerOutput{Definition: "new", DefinitionSourceCall: "chatcall"}, "old"},
		{"an unknown run", []foldItem{run}, writerOutput{Definition: "new", DefinitionRun: 4, DefinitionSourceCall: "own"}, "old"},
	} {
		doc := &playbookDoc{Key: "k", Definition: "old"}
		applyWriterOutput(doc, c.batch, c.out, map[string]map[string]bool{}, t0)
		assert.Equal(t, c.want, doc.Definition, c.name)
	}
}

// A chat answer never saw the playbook: its confirmation is counted apart from the trial's arms. One event counts
// once per finding and one way only, so a regenerated run cannot both confirm and contradict it.
func TestApplyWriterOutputCounting(t *testing.T) {
	doc := &playbookDoc{Key: "k", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "x"}}}
	counted := map[string]map[string]bool{}
	confirm := func(it foldItem, call string) {
		applyWriterOutput(doc, []foldItem{it}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", Status: "confirmed", CitedTaskIds: []string{call}}}}, counted, t0)
	}
	confirm(testItem(0, "ns/a", "", events.FoldSourceChat, "ev1", []string{"a"}, nil), "a")
	assert.Equal(t, 1, doc.Findings[0].ConfirmedChat)
	assert.Zero(t, doc.Findings[0].ConfirmedInject+doc.Findings[0].ConfirmedControl)

	confirm(testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev2", []string{"b"}, nil), "b")
	again := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev2", []string{"c"}, nil)
	applyWriterOutput(doc, []foldItem{again}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Kind: "standing", Status: "contradicted", CitedTaskIds: []string{"c"}}}}, counted, t0)
	assert.Equal(t, 1, doc.Findings[0].ConfirmedControl)
	assert.Zero(t, doc.Findings[0].Contradicted, "the same event already counted one way")
	assert.Equal(t, 2, doc.Findings[0].confirmed())
}

// A finding id is never given twice, even after the finding with the highest id was evicted.
func TestNextFindingIdIsNotReused(t *testing.T) {
	doc := &playbookDoc{Findings: []playbookFinding{{Id: "f1"}, {Id: "f2"}}}
	assert.Equal(t, "f3", nextFindingId(doc))
	doc.Findings = doc.Findings[:1] // f3 was never kept, f2 evicted
	assert.Equal(t, "f4", nextFindingId(doc))
}

// The block never exceeds its byte bound, whatever characters its text holds, and a long line does not push the
// shorter lines after it out of their section.
func TestRenderPlaybookBlockBounds(t *testing.T) {
	doc := &playbookDoc{Definition: strings.Repeat("é", 400)}
	for i := 0; i < 40; i++ {
		doc.DataGuide = append(doc.DataGuide, playbookItem{Id: fmt.Sprintf("g%d", i), Text: strings.Repeat("→ ", 170)})
		doc.Checks = append(doc.Checks, playbookItem{Id: fmt.Sprintf("c%d", i), Text: strings.Repeat("— ", 170)})
	}
	for i := 0; i < 30; i++ {
		at := t0.Add(time.Duration(i) * time.Minute)
		doc.Findings = append(doc.Findings, playbookFinding{Id: fmt.Sprintf("f%d", i), Scope: "alert", Workload: playbookAlertWorkload, Kind: "standing",
			Cause: strings.Repeat("ü", 440), Verify: strings.Repeat("·", 400), Chain: []string{strings.Repeat("ß", 220), strings.Repeat("ß", 220)}, LastConfirmedAt: &at})
	}
	block := renderPlaybookBlock(doc, "ns/a")
	assert.LessOrEqual(t, len(block), playbookBlockMaxBytes)
	assert.True(t, utf8.ValidString(block), "the cut does not split a character")

	assert.Equal(t, []string{"short", "also short"}, appendWithin([]string{"short", strings.Repeat("x", 100), "also short"}, 20))
	assert.Equal(t, "ab", truncateUTF8Bytes("abé", 3), "a two-byte character is not split")
}

// Only an investigation of another event that fired after the stance weighs against it, and agreement clears earlier
// disagreement.
func TestWeighUserStance(t *testing.T) {
	at := t0
	stance := func() *playbookFinding {
		return &playbookFinding{Id: "f1", User: playbookUserConfirmed, UserAt: &at, UserEvent: "ev-chat"}
	}
	run := func(eventID string, fired time.Time) foldItem {
		it := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, eventID, nil, nil)
		it.FiredAt = fired
		return it
	}
	f := stance()
	assert.Empty(t, weighUserStance(f, run("ev-chat", t0.Add(time.Hour)), playbookUserRejected), "the stance's own event")
	assert.Empty(t, weighUserStance(f, run("ev-old", t0.Add(-time.Hour)), playbookUserRejected), "fired before the stance")
	chat := testItem(0, "ns/a", "", events.FoldSourceChat, "ev-new", nil, nil)
	assert.Empty(t, weighUserStance(f, chat, playbookUserRejected), "a chat answer")
	assert.Zero(t, f.UserOverruled)

	assert.Equal(t, " user-disputed", weighUserStance(f, run("ev-a", t0.Add(time.Hour)), playbookUserRejected))
	assert.Empty(t, weighUserStance(f, run("ev-b", t0.Add(2*time.Hour)), playbookUserConfirmed), "a run that agrees")
	assert.Zero(t, f.UserOverruled, "agreement clears the earlier disagreement")
	weighUserStance(f, run("ev-c", t0.Add(3*time.Hour)), playbookUserRejected)
	assert.Equal(t, " user-overruled", weighUserStance(f, run("ev-d", t0.Add(4*time.Hour)), playbookUserRejected))
	assert.Empty(t, f.User)
	assert.Empty(t, f.UserEvent)
}

func TestEvictFindings(t *testing.T) {
	doc := &playbookDoc{}
	for i := 0; i < 5; i++ {
		doc.Findings = append(doc.Findings, playbookFinding{Id: fmt.Sprintf("f%d", i+1), Workload: "ns/a", Scope: "workload", LastSeenAt: t0.Add(time.Duration(i) * time.Hour)})
	}
	doc.Findings[0].User = playbookUserConfirmed // oldest, but a person spoke to it: kept, and outside the limit
	evicted := evictFindings(doc)
	assert.Len(t, doc.Findings, playbookMaxPerWorkload+1)
	assert.Len(t, evicted, 1)
	ids := []string{}
	for _, f := range doc.Findings {
		ids = append(ids, f.Id)
	}
	assert.Equal(t, []string{"f1", "f3", "f4", "f5"}, ids, "the person's finding stays and leaves room for three others")

	// at most playbookMaxUserFindings keep a stance: the oldest stances are dropped first, and those findings then
	// compete like any other
	stances := &playbookDoc{}
	for i := 0; i < playbookMaxUserFindings+2; i++ {
		at := t0.Add(time.Duration(i) * time.Hour)
		stances.Findings = append(stances.Findings, playbookFinding{Id: fmt.Sprintf("f%d", i+1), Workload: fmt.Sprintf("ns/w%d", i), Scope: "workload",
			User: playbookUserConfirmed, UserAt: &at, LastSeenAt: at})
	}
	evicted = evictFindings(stances)
	assert.Len(t, stances.Findings, playbookMaxUserFindings+2, "a dropped stance does not evict a finding by itself")
	assert.Empty(t, stances.Findings[0].User)
	assert.Empty(t, stances.Findings[1].User)
	assert.Equal(t, playbookUserConfirmed, stances.Findings[2].User)
	assert.Len(t, evicted, 2)

	big := &playbookDoc{}
	for i := 0; i < playbookMaxFindings+6; i++ {
		big.Findings = append(big.Findings, playbookFinding{Id: fmt.Sprintf("f%d", i+1), Workload: fmt.Sprintf("ns/w%d", i), Scope: "workload", LastSeenAt: t0.Add(time.Duration(i) * time.Minute)})
	}
	evictFindings(big)
	assert.Len(t, big.Findings, playbookMaxFindings)
	assert.Equal(t, "f7", big.Findings[0].Id, "the least recently seen go first")
}

func TestRenderPlaybookBlock(t *testing.T) {
	confirmed := t0
	doc := &playbookDoc{
		Definition: "## Grafana DatasourceError\nthe title is misleading",
		DataGuide:  []playbookItem{{Id: "g1", Text: "metrics: `nbctl metrics query`"}},
		Checks:     []playbookItem{{Id: "c1", Text: "read the Error label"}},
		Findings: []playbookFinding{
			{Id: "f1", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: "limit too small", ConfirmedInject: 3, LastConfirmedAt: &confirmed,
				Verify: "read the container's memory limit; confirmed if it is below the working set", Chain: []string{"OOMKilled (pod status)", "limit 10Gi (spec)"}},
			{Id: "f2", Scope: "workload", Workload: "ns/b", Kind: "trigger", Cause: "other workload's cause"},
			{Id: "f3", Scope: "alert", Workload: playbookAlertWorkload, Kind: "standing", Cause: "rule alerts on errors", User: "confirmed", UserQuote: "yes the rule is noisy", UserAt: &confirmed},
		},
	}
	block := renderPlaybookBlock(doc, "ns/a")
	assert.Contains(t, block, "limit too small")
	assert.Contains(t, block, "rule alerts on errors")
	assert.NotContains(t, block, "other workload's cause")
	assert.NotContains(t, block, "\n## Grafana", "writer text cannot add headings")
	assert.Less(t, strings.Index(block, "limit too small"), strings.Index(block, "rule alerts on errors"), "a confirmed finding comes before one only a person spoke to")
	assert.Contains(t, block, "\n  Verify: read the container's memory limit")
	assert.Contains(t, block, "\n  Earlier chain: OOMKilled (pod status) → limit 10Gi (spec)")
	assert.LessOrEqual(t, len(block), playbookBlockMaxBytes)

	// the findings section keeps its budget however long the guide is
	for i := 0; i < 50; i++ {
		doc.DataGuide = append(doc.DataGuide, playbookItem{Id: fmt.Sprintf("g%d", i+2), Text: strings.Repeat("long guide note ", 20)})
	}
	block = renderPlaybookBlock(doc, "ns/a")
	assert.Contains(t, block, "limit too small")
	assert.LessOrEqual(t, len(block), playbookBlockMaxBytes)
	assert.Empty(t, renderPlaybookBlock(&playbookDoc{}, "ns/a"))
	assert.Empty(t, renderPlaybookBlock(nil, "ns/a"))
}

// A NUL character in the writer's reply, escaped or raw, is dropped: the queue's JSON column cannot store it.
func TestParseWriterOutputDropsNUL(t *testing.T) {
	out, err := parseWriterOutput(`{"definition":"a\u0000b","findings":[{"run":0,"id":"new-1","cause":"x` + "\x00" + `y"}]}`)
	require.NoError(t, err)
	assert.Equal(t, "ab", out.Definition)
	assert.Equal(t, "xy", out.Findings[0].Cause)
}

// A private key cut off by the length limit is still redacted.
func TestRedactCallTextCutKey(t *testing.T) {
	got := redactCallText("token ok\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA1234")
	assert.NotContains(t, got, "MIIEowIBAAKCAQEA1234")
	assert.Contains(t, got, "token ok")
}

func TestParseWriterOutput(t *testing.T) {
	out, err := parseWriterOutput("```json\n{\"definition\":\"d\",\"findings\":[{\"run\":0,\"id\":\"new\",\"status\":\"confirmed\"}]}\n```")
	require.NoError(t, err)
	assert.Equal(t, "d", out.Definition)
	require.Len(t, out.Findings, 1)
	_, err = parseWriterOutput("I could not decide")
	assert.ErrorIs(t, err, errPlaybookWriterOutput)
}

func TestWriterInputAndBatchSizing(t *testing.T) {
	doc := &playbookDoc{Key: "datasourceerror", Definition: "d"}
	chat := testItem(0, "ns/a", playbookArmInject, events.FoldSourceChat, "ev1", nil, nil)
	chat.UserMessage, chat.Text = "is it the rule?", "yes"
	run := testItem(1, "ns/a", playbookArmInject, events.FoldSourceRun, "ev2", nil, nil)
	run.Text = "report"
	input, err := buildWriterInput(doc, []foldItem{chat, run})
	require.NoError(t, err)
	var parsed struct {
		Runs []writerInputRun `json:"runs"`
	}
	require.NoError(t, json.Unmarshal([]byte(input), &parsed))
	require.Len(t, parsed.Runs, 2)
	assert.Equal(t, "is it the rule?", parsed.Runs[0].PersonMessage)
	assert.Equal(t, "report", parsed.Runs[1].Report)
	assert.Equal(t, 1, parsed.Runs[1].Run)

	// runs are taken oldest first until the input budget; one oversized run is cut, not dropped
	var items []foldItem
	for i := 0; i < 5; i++ {
		it := testItem(i, "ns/a", playbookArmInject, events.FoldSourceRun, fmt.Sprintf("ev%d", i), nil, nil)
		it.Text = strings.Repeat("x", 20000)
		items = append(items, it)
	}
	batch, overflow := sizePlaybookBatch(doc, items)
	assert.Len(t, batch, 2)
	assert.Len(t, overflow, 3)
	huge := items[0]
	huge.Text = strings.Repeat("y", 200000)
	for i := 0; i < 40; i++ {
		huge.Calls = append(huge.Calls, foldCall{Id: fmt.Sprintf("c%d", i), Params: strings.Repeat("p", 400), Response: strings.Repeat("r", 300)})
		huge.AllCalls[fmt.Sprintf("c%d", i)] = true
	}
	batch, overflow = sizePlaybookBatch(doc, []foldItem{huge})
	require.Len(t, batch, 1)
	assert.Empty(t, overflow)
	assert.LessOrEqual(t, writerRunSize(batch[0]), playbookWriterInputBudget)
}

// Runs of one batch confirming the same new cause share one finding; the same placeholder on another workload is
// that workload's own finding.
func TestApplyWriterOutputNewCausePlaceholders(t *testing.T) {
	doc := &playbookDoc{Key: "k"}
	a1 := testItem(0, "ns/a", playbookArmInject, events.FoldSourceRun, "ev1", []string{"c1"}, nil)
	a2 := testItem(1, "ns/a", playbookArmControl, events.FoldSourceRun, "ev2", []string{"c2"}, nil)
	b1 := testItem(2, "ns/b", playbookArmControl, events.FoldSourceRun, "ev3", []string{"c3"}, nil)
	applyWriterOutput(doc, []foldItem{a1, a2, b1}, writerOutput{Findings: []writerFinding{
		{Run: 0, Id: "new-1", Kind: "standing", Cause: "limit too small", Status: "confirmed", CitedTaskIds: []string{"c1"}},
		{Run: 1, Id: "new-1", Kind: "standing", Cause: "limit too small", Status: "confirmed", CitedTaskIds: []string{"c2"}},
		{Run: 2, Id: "new-1", Kind: "standing", Cause: "limit too small", Status: "confirmed", CitedTaskIds: []string{"c3"}},
	}}, map[string]map[string]bool{}, t0)
	require.Len(t, doc.Findings, 2)
	assert.Equal(t, 2, doc.Findings[0].confirmed())
	assert.Equal(t, "ns/b", doc.Findings[1].Workload)
}

// Cutting an oversized run down never changes the run it was given.
func TestShrinkFoldItemLeavesTheOriginalAlone(t *testing.T) {
	it := testItem(0, "ns/a", playbookArmInject, events.FoldSourceRun, "ev1", []string{"c0"}, nil)
	it.Text = strings.Repeat("y", 50000)
	for i := 1; i < 40; i++ {
		id := fmt.Sprintf("c%d", i)
		it.Calls = append(it.Calls, foldCall{Id: id, Params: strings.Repeat("p", 400), Response: strings.Repeat("r", 300)})
		it.AllCalls[id] = true
	}
	shrunk := shrinkFoldItem(it, 20000)
	assert.Less(t, len(shrunk.AllCalls), len(it.AllCalls))
	assert.Len(t, it.AllCalls, 40)
	assert.Len(t, it.Calls, 39)
}
