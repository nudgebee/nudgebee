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
// trimmed to a few one-line links, each keeping its call only when the run made it; a chain the run cannot show any
// link of is not stored; a finding that was not re-checked takes neither.
func TestApplyWriterOutputVerifyAndChain(t *testing.T) {
	doc := &playbookDoc{Key: "k"}
	run := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev1", []string{"own1"}, []string{"other"})
	links := []writerChainLink{{Text: "5xx on POST /rpc/user (logs)", Call: "OWN1"}, {Text: "## session check fails: column key missing (logs)", Call: "other"},
		{Text: ""}, {Text: "table is a legacy schema (db)"}, {Text: "migration used CREATE TABLE IF NOT EXISTS (repo)"}, {Text: "fifth"}, {Text: "sixth is dropped"}}
	res := applyWriterOutput(doc, []foldItem{run}, writerOutput{Findings: []writerFinding{
		{Run: 0, Id: "new-1", Scope: "workload", Kind: "standing", Cause: "legacy table lacks the key column", Status: "confirmed", CitedTaskIds: []string{"own1"},
			Verify: writerVerify{Call: "own1", Text: "query the columns of the session table; confirmed if `key` is missing"}, Chain: links},
		{Run: 0, Id: "new-2", Scope: "workload", Kind: "standing", Cause: "pool exhausted", Status: "confirmed", CitedTaskIds: []string{"own1"},
			Verify: writerVerify{Call: "other", Text: "a call the run did not cite"}, Chain: []writerChainLink{{Text: "no link the run can show", Call: "other"}}},
		{Run: 0, Id: "new-3", Scope: "workload", Kind: "trigger", Cause: "a deploy", Status: "not_rechecked",
			Verify: writerVerify{Call: "own1", Text: "not kept"}, Chain: []writerChainLink{{Text: "not kept", Call: "own1"}}},
	}}, map[string]map[string]bool{}, t0)
	require.Len(t, doc.Findings, 3)
	assert.Equal(t, "own1", doc.Findings[0].VerifyCall)
	assert.Contains(t, doc.Findings[0].Verify, "column")
	assert.Equal(t, []string{"5xx on POST /rpc/user (logs)", "session check fails: column key missing (logs)", "table is a legacy schema (db)",
		"migration used CREATE TABLE IF NOT EXISTS (repo)", "fifth"}, doc.Findings[0].Chain)
	assert.Equal(t, []string{"own1", "", "", "", ""}, doc.Findings[0].ChainCalls, "a link keeps only a call the run made")
	assert.Empty(t, doc.Findings[1].Chain, "a chain none of whose links the run made is not stored")
	assert.Contains(t, res.Changes[1].Op, "chain-uncited")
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
	doc.Findings = append(doc.Findings, playbookFinding{Id: "f99", Scope: "workload", Workload: "ns/a", Kind: "standing", Cause: strings.Repeat("ö", 440)})
	block := renderPlaybookBlock(doc, "ns/a")
	assert.NotEmpty(t, block)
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

// A workload's first firing gets no block: the alert-wide parts alone saved nothing in the trial.
func TestRenderPlaybookBlockNeedsAFindingOfTheWorkload(t *testing.T) {
	doc := &playbookDoc{
		Definition: "what the alert measures",
		DataGuide:  []playbookItem{{Id: "g1", Text: "metrics: `nbctl metrics query`"}},
		Checks:     []playbookItem{{Id: "c1", Text: "read the Error label"}},
		Findings: []playbookFinding{
			{Id: "f1", Scope: "workload", Workload: "ns/b", Kind: "trigger", Cause: "another workload's cause"},
			{Id: "f2", Scope: "alert", Workload: playbookAlertWorkload, Kind: "standing", Cause: "rule alerts on errors"},
			{Id: "f3", Scope: "workload", Workload: "ns/c", Kind: "standing", Cause: "ruled out", Person: &playbookPerson{State: playbookPersonWrong}},
		},
	}
	assert.Empty(t, renderPlaybookBlock(doc, "ns/a"), "nothing for this workload")
	assert.Empty(t, renderPlaybookBlock(doc, "ns/c"), "only a finding a person ruled out")

	block := renderPlaybookBlock(doc, "ns/b")
	assert.Contains(t, block, "another workload's cause")
	assert.Contains(t, block, "rule alerts on errors", "alert-wide findings still go with a block that has one")
	assert.Contains(t, block, "what the alert measures")

	assert.Contains(t, renderPlaybookBlock(doc, playbookAlertWorkload), "rule alerts on errors", "an alert with no workload matches its own findings")
}

func TestExpireOneOffFindings(t *testing.T) {
	now := t0.Add(30 * 24 * time.Hour)
	old, recent := now.Add(-playbookOneOffExpiry-time.Hour), now.Add(-playbookOneOffExpiry+time.Hour)
	doc := &playbookDoc{Findings: []playbookFinding{
		{Id: "f1", Workload: "ns/a", FirstSeenAt: old, ConfirmedControl: 1},                                           // one-off, old: expires
		{Id: "f2", Workload: "ns/a", FirstSeenAt: recent, ConfirmedInject: 1},                                         // one-off, recent: kept
		{Id: "f3", Workload: "ns/b", FirstSeenAt: old, ConfirmedControl: 1, ConfirmedInject: 1, Reconfirmed: 1},       // found again: kept
		{Id: "f4", Workload: "ns/c", FirstSeenAt: old, ConfirmedControl: 1, User: playbookUserConfirmed},              // a person's chat stance: kept
		{Id: "f5", Workload: "ns/d", FirstSeenAt: old, Person: &playbookPerson{State: playbookPersonWrong}},           // reviewed: kept
		{Id: "f6", Workload: "ns/e", FirstSeenAt: old, User: playbookUserRejected, UserSource: events.FoldSourceVote}, // a vote does not keep it
		{Id: "f7", Workload: "ns/f"}, // no first-seen date: kept
	}}
	expired := expireOneOffFindings(doc, now)
	ids := []string{}
	for _, f := range doc.Findings {
		ids = append(ids, f.Id)
	}
	assert.Equal(t, []string{"f2", "f3", "f4", "f5", "f7"}, ids)
	assert.Len(t, expired, 2)
	assert.Contains(t, expired[0], "never found again")
}

// Over a cap, findings no other event confirmed go before ones that were found again, however recently seen.
func TestEvictFindingsDropsOneOffsFirst(t *testing.T) {
	doc := &playbookDoc{}
	for i := 0; i < playbookMaxPerWorkload+1; i++ {
		f := playbookFinding{Id: fmt.Sprintf("f%d", i+1), Workload: "ns/a", Scope: "workload", LastSeenAt: t0.Add(time.Duration(i) * time.Hour)}
		if i == 0 {
			f.ConfirmedInject, f.ConfirmedControl, f.Reconfirmed = 1, 1, 1 // the oldest, but found again
		} else {
			f.ConfirmedControl = 1
		}
		doc.Findings = append(doc.Findings, f)
	}
	evicted := evictFindings(doc)
	assert.Len(t, evicted, 1)
	assert.Equal(t, "f1", doc.Findings[0].Id, "the re-found finding stays")
	assert.Contains(t, evicted[0], "f2", "the oldest one-off goes")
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
		it.Text = strings.Repeat("x", playbookWriterInputBudget/3)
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

func TestPlaybookWorkloadKeyCI(t *testing.T) {
	labels := `{"workflow_name": "build", "job_name": "unit tests #123456789"}`
	a := events.Event{SubjectType: "repository", SubjectNamespace: "org/repo", SubjectName: "ci-set-ab12c-runner-2r5rv", Labels: labels}
	b := events.Event{SubjectType: "repository", SubjectNamespace: "org/repo", SubjectName: "ci-set-ab12c-runner-x2p6l", Labels: labels}
	assert.Equal(t, "subject:repository/org/repo/build/unit tests", playbookWorkloadKey(a, "", ""))
	assert.Equal(t, playbookWorkloadKey(a, "", ""), playbookWorkloadKey(b, "", ""), "two runner pods of one job share a key")

	noLabels := func(name string) string {
		return playbookWorkloadKey(events.Event{SubjectType: "repository", SubjectNamespace: "org/repo", SubjectName: name}, "", "")
	}
	assert.Equal(t, "subject:repository/org/repo/ci-set-ab12c-runner", noLabels("ci-set-ab12c-runner-2r5rv"))
	assert.Equal(t, noLabels("ci-set-ab12c-runner-2r5rv"), noLabels("ci-set-ab12c-runner-6hzzf"))
	assert.Equal(t, "subject:repository/org/repo/release-notes (2.x)", noLabels("release-notes (2.x) #123456789"))
	assert.Equal(t, "subject:repository/release-notes (2.x)",
		playbookWorkloadKey(events.Event{SubjectType: "repository", SubjectName: "release-notes (2.x) #123456789"}, "", ""), "no namespace: still no run id")
}

// A run that re-finds a cause counts as a confirmation although its writer also cited the earlier run's call stored in
// the chain; the run that created a finding does not count as re-confirming it.
func TestApplyWriterOutputReconfirmation(t *testing.T) {
	const old = "0f1e2d3c-4b5a-4968-8776-655443322110"
	doc := &playbookDoc{Key: "k"}
	first := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev1", []string{"aaaaaaaa-0000-0000-0000-000000000001"}, nil)
	applyWriterOutput(doc, []foldItem{first}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "new-1", Scope: "workload", Kind: "standing",
		Cause: "env var missing", Status: "confirmed", CitedTaskIds: []string{"aaaaaaaa-0000-0000-0000-000000000001"}}}}, map[string]map[string]bool{}, t0)
	require.Len(t, doc.Findings, 1)
	f := &doc.Findings[0]
	assert.Equal(t, "ev1", f.CreatedEvent)
	assert.Equal(t, 0, f.Reconfirmed, "the creating run does not re-confirm")
	assert.Equal(t, 1, f.ConfirmedControl, "the arm counters are unchanged")

	legacy := playbookFinding{Id: "f9", Scope: "workload", Workload: "ns/a", Cause: "stored before created_event"}
	ldoc := &playbookDoc{Key: "k", Findings: []playbookFinding{legacy}}
	lrun := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev0", []string{"dddddddd-0000-0000-0000-000000000004"}, nil)
	applyWriterOutput(ldoc, []foldItem{lrun}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f9", Status: "confirmed",
		CitedTaskIds: []string{"dddddddd-0000-0000-0000-000000000004"}}}}, map[string]map[string]bool{}, t0)
	assert.Equal(t, 0, ldoc.Findings[0].Reconfirmed, "a finding with no known creator does not count re-confirmations")
	f.Chain = []string{"pod crashes (E7: " + old + ")", "env is null (E7: " + old + ")"}

	second := testItem(0, "ns/a", playbookArmInject, events.FoldSourceRun, "ev2", []string{"bbbbbbbb-0000-0000-0000-000000000002"}, nil)
	res := applyWriterOutput(doc, []foldItem{second}, writerOutput{Findings: []writerFinding{{Run: 0, Id: f.Id, Status: "confirmed",
		CitedTaskIds: []string{old, "BBBBBBBB-0000-0000-0000-000000000002"}, Chain: []writerChainLink{{Text: "pod crashes"}, {Text: "env is null"}}}}},
		map[string]map[string]bool{}, t0.Add(time.Hour))
	assert.NotContains(t, res.Changes[0].Op, "downgraded")
	assert.Equal(t, playbookStatusConfirmed, f.LastStatus)
	assert.Equal(t, 1, f.ConfirmedInject)
	assert.Equal(t, 1, f.Reconfirmed)
	assert.Equal(t, []string{"pod crashes (E7: " + old + ")", "env is null (E7: " + old + ")"}, f.Chain, "an echoed chain without the run's calls does not overwrite")

	// only ids the playbook already holds, or an id from nowhere: not this run's evidence
	for _, cited := range [][]string{{old}, {"bbbbbbbb-0000-0000-0000-000000000002", "cccccccc-0000-0000-0000-000000000003"}} {
		third := testItem(0, "ns/a", playbookArmInject, events.FoldSourceRun, "ev3", []string{"bbbbbbbb-0000-0000-0000-000000000002"}, nil)
		res = applyWriterOutput(doc, []foldItem{third}, writerOutput{Findings: []writerFinding{{Run: 0, Id: f.Id, Status: "confirmed", CitedTaskIds: cited}}},
			map[string]map[string]bool{}, t0.Add(2*time.Hour))
		assert.Contains(t, res.Changes[0].Op, "downgraded", cited)
		assert.Equal(t, 1, f.Reconfirmed, cited)
	}
}

func TestWriterViewHidesChainCalls(t *testing.T) {
	doc := &playbookDoc{Findings: []playbookFinding{{Id: "f1", Chain: []string{"logs show FATAL (E7: 0f1e2d3c-4b5a-4968-8776-655443322110)",
		"env null #task-0f1e2d3c-4b5a-4968-8776-655443322110", "bare 0f1e2d3c-4b5a-4968-8776-655443322110 id"}}}}
	assert.Equal(t, []string{"logs show FATAL", "env null", "bare id"}, writerPlaybookView(doc, nil).Findings[0].Chain)
	doc.Findings[0].Chain = []string{"pods crashed (see 0f1e2d3c-4b5a-4968-8776-655443322110) then oom"}
	assert.Equal(t, []string{"pods crashed then oom"}, writerPlaybookView(doc, nil).Findings[0].Chain)
}

func TestChatStanceFromQuestionIsRefused(t *testing.T) {
	cases := []struct {
		message, quote string
		stance         bool
	}{
		{"The real problem here is the Grafana rule. Can you confirm whether the rule error state setting is the cause?", "the rule error state setting is the cause", false},
		{"The real problem here is the Grafana rule: it alerts on every datasource error. Can you check?", "the real problem here is the Grafana rule", true},
		{"It's the missing env var, I fixed it", "it's the missing env var", true},
		{"The cause is the db pool. Why did you say that?", "The cause is the db pool.", true},
		{"Is it the db pool?", "Is it the db pool?", false},
	}
	for _, c := range cases {
		doc := &playbookDoc{Key: "k", Findings: []playbookFinding{{Id: "f1", Scope: "workload", Workload: "ns/a", Cause: "x"}}}
		chat := testItem(0, "ns/a", "", events.FoldSourceChat, "ev1", nil, nil)
		chat.UserMessage = c.message
		applyWriterOutput(doc, []foldItem{chat}, writerOutput{Findings: []writerFinding{{Run: 0, Id: "f1", Status: "not_rechecked",
			UserStance: "confirmed", UserQuote: c.quote}}}, map[string]map[string]bool{}, t0)
		assert.Equal(t, c.stance, doc.Findings[0].User == "confirmed", c.message)
	}
}

func TestWriterChainLinkAcceptsBareStrings(t *testing.T) {
	var out writerOutput
	require.NoError(t, json.Unmarshal([]byte(`{"findings":[{"chain":["a",{"text":"b","call":"c1"}]}]}`), &out))
	assert.Equal(t, []writerChainLink{{Text: "a"}, {Text: "b", Call: "c1"}}, out.Findings[0].Chain)
}

func TestWorkspaceFileRead(t *testing.T) {
	cases := []struct {
		command string
		read    bool
	}{
		{`cat /workspace/evidence/logs.txt | jq '.items[0]'`, true},
		{"grep -c ERROR out.log && wc -l out.log", true},
		{"echo \"=== POD STATUS ===\"\nkubectl -n demo get pod web-1 -o wide\necho done", false},
		{"kubectl -n demo get deploy web -o json | jq '.spec'", false},
		{"aws ec2 describe-instances; echo ok", false},
		{"   ", false},
	}
	for _, c := range cases {
		params, _ := json.Marshal(map[string]string{"command": c.command})
		assert.Equal(t, c.read, workspaceFileRead(string(params)), c.command)
	}
	assert.False(t, workspaceFileRead(`not json`))
}

// A run's own failed or non-data call cited beside its live evidence is set aside, not held against the claim.
func TestApplyWriterOutputSetsAsideOwnNonLiveCalls(t *testing.T) {
	doc := &playbookDoc{Key: "k"}
	run := testItem(0, "ns/a", playbookArmControl, events.FoldSourceRun, "ev1", []string{"live1"}, []string{"failed1"})
	res := applyWriterOutput(doc, []foldItem{run}, writerOutput{Findings: []writerFinding{
		{Run: 0, Id: "new-1", Scope: "workload", Kind: "standing", Cause: "x", Status: "confirmed", CitedTaskIds: []string{"live1", "failed1"}},
		{Run: 0, Id: "new-2", Scope: "workload", Kind: "standing", Cause: "y", Status: "confirmed", CitedTaskIds: []string{"failed1"}},
	}}, map[string]map[string]bool{}, t0)
	assert.Equal(t, playbookStatusConfirmed, doc.Findings[0].LastStatus)
	assert.Contains(t, res.Changes[1].Op, "downgraded", "no live call of its own")
}

func TestNormalizePlaybookWorkload(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"gke node keeps its pool", "subject:node/gke-cluster-a-spot-pool-02132c6e-gl25", "subject:node/gke-cluster-a-spot-pool"},
		{"gke node of another pool", "subject:node/gke-cluster-a-std-pool-fdda4ae6-maoo", "subject:node/gke-cluster-a-std-pool"},
		{"aks node keeps its pool", "subject:node/aks-nodepool1-12345678-vmss00000a", "subject:node/aks-nodepool1"},
		{"eks node has no pool in its name", "subject:node/ip-192-0-2-10.ec2.internal", "subject:node/ip-192-0-2-10.ec2.internal"},
		{"uuid-named pod", "ns/session-0d9c2b1e-5a7f-4c3d-9e8b-1f2a3b4c5d6e", "ns/session"},
		{"hex suffix of a workload of unknown kind is kept", "ns/api-9fceff12", "ns/api-9fceff12"},
		{"plain workload untouched", "victoria/vmsingle-victoria-victoria-metrics-k8s-stack", "victoria/vmsingle-victoria-victoria-metrics-k8s-stack"},
		{"dependabot package list", "subject:repository/org/repo/uv in /llm/rag-server for fastapi, qdrant-client, lxml - Update/Dependabot", "subject:repository/org/repo/uv in /llm/rag-server - Update/Dependabot"},
		{"dependabot single package", "subject:repository/org/repo/pip in /ml-k8s-server for opentelemetry-api - Update/Dependabot", "subject:repository/org/repo/pip in /ml-k8s-server - Update/Dependabot"},
		{"ci job untouched", "subject:repository/org/repo/OSS / EE Boundary/oss-snapshot", "subject:repository/org/repo/OSS / EE Boundary/oss-snapshot"},
		{"cloud subject untouched", "subject:db/AmazonRDS/db-01", "subject:db/AmazonRDS/db-01"},
		{"alert as a whole", playbookAlertWorkload, playbookAlertWorkload},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := normalizePlaybookWorkload(c.in)
			assert.Equal(t, c.want, got)
			assert.Equal(t, got, normalizePlaybookWorkload(got), "idempotent")
		})
	}
	ev := events.Event{SubjectType: "node", SubjectName: "gke-cluster-a-spot-pool-02132c6e-gplm"}
	assert.Equal(t, "subject:node/gke-cluster-a-spot-pool", playbookWorkloadKey(ev, "", ""), "the key an event gets is normalized")
	assert.Equal(t, "ns/trivy-image-scan", playbookWorkloadKey(events.Event{SubjectOwnerKind: "Job"}, "ns", "trivy-image-scan-30d37ab6"), "a Job's per-run hash")
	assert.Equal(t, "ns/trivy-image-scan", playbookWorkloadKey(events.Event{SubjectType: "pod", SubjectNamespace: "ns", SubjectName: "trivy-image-scan-30d37ab6"}, "", ""), "an ownerless pod's per-run hash")
	assert.Equal(t, "ns/build-20261118", playbookWorkloadKey(events.Event{SubjectOwnerKind: "Deployment"}, "ns", "build-20261118"), "a Deployment's name is kept")
	assert.Equal(t, "ns/postgres-abcdefab", playbookWorkloadKey(events.Event{SubjectOwnerKind: "Job"}, "ns", "postgres-abcdefab"), "letters only: not a hash")
}

func TestDecodePlaybookDocRekeysStoredFindings(t *testing.T) {
	data := []byte(`{"key":"node_pressure","findings":[{"id":"f1","scope":"workload","workload":"subject:node/gke-c-pool-02132c6e-gl25"},{"id":"f2","scope":"alert","workload":"_alert"}]}`)
	doc, err := decodePlaybookDoc(data)
	require.NoError(t, err)
	assert.Equal(t, "subject:node/gke-c-pool", doc.Findings[0].Workload)
	assert.Equal(t, playbookAlertWorkload, doc.Findings[1].Workload)
	assert.Contains(t, renderPlaybookBlock(&playbookDoc{Findings: []playbookFinding{{Id: "f1", Scope: playbookScopeWorkload, Workload: doc.Findings[0].Workload, Cause: "trivy jobs without limits"}}},
		playbookWorkloadKey(events.Event{SubjectType: "node", SubjectName: "gke-c-pool-02132c6e-zz99"}, "", "")), "trivy jobs without limits",
		"a finding from one node of the pool is given to a firing on another")
}

func TestWriterViewScopesFindingsToTheBatch(t *testing.T) {
	now := time.Now().UTC()
	doc := &playbookDoc{Key: "k"}
	doc.Findings = append(doc.Findings,
		playbookFinding{Id: "f1", Scope: playbookScopeWorkload, Workload: "ns/a", Kind: playbookKindStanding, Cause: "a cause", Verify: "v", Chain: []string{"x"}},
		playbookFinding{Id: "f2", Scope: playbookScopeAlert, Workload: playbookAlertWorkload, Kind: playbookKindStanding, Cause: "alert cause"},
		playbookFinding{Id: "f3", Scope: playbookScopeWorkload, Workload: "ns/b", Kind: playbookKindTrigger, Cause: "b cause", ConfirmedControl: 1, LastSeenAt: now},
		playbookFinding{Id: "f4", Scope: playbookScopeWorkload, Workload: "ns/c", Kind: playbookKindStanding, Cause: "c cause", ConfirmedInject: 5, LastSeenAt: now.Add(-time.Hour)},
		playbookFinding{Id: "f5", Scope: playbookScopeWorkload, Workload: "ns/d", Kind: playbookKindStanding, Cause: "ruled out", ConfirmedInject: 9, Person: &playbookPerson{State: playbookPersonWrong}},
	)
	for i := 0; i < 30; i++ {
		doc.Findings = append(doc.Findings, playbookFinding{Id: fmt.Sprintf("x%d", i), Scope: playbookScopeWorkload, Workload: fmt.Sprintf("ns/x%d", i), Cause: "x"})
	}
	v := writerPlaybookView(doc, batchWorkloads([]foldItem{{Workload: "ns/a"}}))
	var ids []string
	for _, f := range v.Findings {
		ids = append(ids, f.Id)
	}
	assert.Equal(t, []string{"f1", "f2"}, ids, "in full: the batch's workload and the alert scope only")
	require.Len(t, v.OtherWorkloadCauses, playbookWriterOtherCauses)
	assert.Equal(t, "ns/c", v.OtherWorkloadCauses[0].Workload, "most confirmed first")
	assert.Equal(t, "ns/b", v.OtherWorkloadCauses[1].Workload)
	for _, o := range v.OtherWorkloadCauses {
		assert.NotEqual(t, "ns/d", o.Workload, "a cause a person ruled out is not offered")
	}
	assert.Len(t, writerPlaybookView(doc, nil).Findings, len(doc.Findings), "nil set: every finding in full")

	input, err := buildWriterInput(doc, []foldItem{{Workload: "ns/a", Source: events.FoldSourceRun}})
	require.NoError(t, err)
	assert.NotContains(t, input, `"id":"f3"`, "another workload's finding is not given with its id")
	assert.Contains(t, input, `"other_workload_causes"`)
}

func TestEvictFindingsKeepsUpToTheCap(t *testing.T) {
	now := time.Now().UTC()
	doc := &playbookDoc{}
	for i := 0; i < playbookMaxFindings+5; i++ {
		doc.Findings = append(doc.Findings, playbookFinding{Id: fmt.Sprintf("f%d", i), Scope: playbookScopeWorkload, Workload: fmt.Sprintf("ns/w%d", i), LastSeenAt: now.Add(time.Duration(i) * time.Minute)})
	}
	evicted := evictFindings(doc)
	assert.Len(t, doc.Findings, playbookMaxFindings)
	assert.Len(t, evicted, 5)
	assert.Equal(t, "f5", doc.Findings[0].Id, "the least recently seen go first")
}
