package knowledge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nudgebee/llm/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// A synthetic severity policy of the kind a managed-service provider writes (#44040).
const testPolicyText = `## Critical
- A core switch, distribution switch, firewall or WAN link that is down or unreachable is Critical, at any site and for any client.
- A database server (hostname starting with db-) that is down or unreachable is Critical.

## High
- A domain controller (hostname starting with dc-) that is unreachable is High.

## Low
- Camera / CCTV servers (hostname starting with cam-srv-) are best-effort. Down or unreachable is Low.`

func testPolicy() TriagePolicy {
	return buildTriagePolicy([]TriagePolicyDoc{{ID: "kb-1", Name: "NOC severity policy", Data: testPolicyText}})
}

func TestBuildTriagePolicy_TextAndVersion(t *testing.T) {
	p := testPolicy()
	assert.False(t, p.Empty())
	assert.True(t, strings.HasPrefix(p.Text, "### NOC severity policy\n## Critical"))
	assert.Len(t, p.Version, 16)

	edited := buildTriagePolicy([]TriagePolicyDoc{{ID: "kb-1", Name: "NOC severity policy", Data: testPolicyText + "\n- Printers are Low."}})
	renamed := buildTriagePolicy([]TriagePolicyDoc{{ID: "kb-1", Name: "NOC policy v2", Data: testPolicyText}})
	assert.NotEqual(t, p.Version, edited.Version, "an edit must change the version")
	assert.NotEqual(t, p.Version, renamed.Version, "a rename must change the version")
	assert.Equal(t, p.Version, testPolicy().Version, "the same policy must keep its version")

	assert.True(t, buildTriagePolicy(nil).Empty())
	assert.Empty(t, buildTriagePolicy(nil).Version)
}

func TestTriagePolicy_DocContaining(t *testing.T) {
	p := testPolicy()
	for _, quote := range []string{
		"A database server (hostname starting with db-) that is down or unreachable is Critical.",
		"- A database server (hostname starting with db-) that is down or unreachable is Critical.",
		`"A database server (hostname starting with db-) that is down or unreachable is Critical."`,
		"Camera / CCTV servers (hostname starting with cam-srv-) are best-effort.  Down or unreachable is Low.",
	} {
		doc, ok := p.DocContaining(quote)
		assert.True(t, ok, quote)
		assert.Equal(t, "kb-1", doc.ID)
	}
	for _, quote := range []string{"", "Any server down is Critical.", "A database server is Low."} {
		_, ok := p.DocContaining(quote)
		assert.False(t, ok, quote)
	}
}

func TestTriagePolicyEligible(t *testing.T) {
	assert.NoError(t, triagePolicyEligible(KBTypeManual, "text"))
	assert.NoError(t, triagePolicyEligible(KBTypeManual, "markdown"))
	assert.ErrorIs(t, triagePolicyEligible(KBTypeManual, string(KBFormatPDF)), errTriagePolicyKind)
	assert.ErrorIs(t, triagePolicyEligible("integration", "text"), errTriagePolicyKind)
	assert.True(t, IsTriagePolicyRuleError(errTriagePolicyTooLong))
	assert.False(t, IsTriagePolicyRuleError(errors.New("db down")))
}

func TestTriagePolicyQuery_MappedToTheTriagePolicyAgent(t *testing.T) {
	q, args := triagePolicyQuery([]string{"org-kb"})
	assert.Contains(t, q, "m.account_id = $1 AND m.agent_id = $2", "policy = mapped to the triage policy agent for this account")
	assert.NotContains(t, q, "'*'", "an All-agents mapping alone never makes a KB policy")
	assert.Contains(t, q, "kb.enabled")
	assert.Contains(t, q, "<> 'pdf'")
	assert.Contains(t, q, "ANY($3", "organisation KBs the account can see")
	assert.Len(t, args, 1)

	q, args = triagePolicyQuery(nil)
	assert.NotContains(t, q, "ANY(")
	assert.Empty(t, args)
}

func TestParseTriagePolicyReply(t *testing.T) {
	d, ok := parseTriagePolicyReply(`{"applies": true, "level": "P0", "quoted_line": "x is Critical."}`)
	require.True(t, ok)
	assert.Equal(t, triagePolicyDecision{Applies: true, Level: "P0", QuotedLine: "x is Critical."}, d)

	d, ok = parseTriagePolicyReply("Thinking... {\"applies\": true} then\n```json\n{\"applies\": false, \"level\": \"\", \"quoted_line\": \"\"}\n```")
	require.True(t, ok, "the last object wins")
	assert.False(t, d.Applies)

	d, ok = parseTriagePolicyReply(`{"applies": true, "level": "Critical", "quoted_line": "x"}`)
	require.True(t, ok)
	assert.Equal(t, "P0", d.Level)

	for _, bad := range []string{
		``, `no json here`, `{"level": "P1"}`,
		`{"applies": true, "level": "urgent", "quoted_line": "x"}`,
		`{"applies": true, "level": "P1", "quoted_line": ""}`,
	} {
		_, ok := parseTriagePolicyReply(bad)
		assert.False(t, ok, bad)
	}
}

func stubTriagePolicy(t *testing.T, policy TriagePolicy, loadErr error, reply string, llmErr error) *int {
	t.Helper()
	calls := 0
	prevLoad, prevLLM := loadTriagePolicyFn, triagePolicyLLMFn
	loadTriagePolicyFn = func(context.Context, string) (TriagePolicy, error) { return policy, loadErr }
	triagePolicyLLMFn = func(_ *security.RequestContext, call TriagePolicyCall, _ string, messages []llms.MessageContent) (string, error) {
		calls++
		assert.Equal(t, testPolicyCall, call, "the model call is attributed to the agent turn")
		require.Len(t, messages, 2)
		system := messages[0].Parts[0].(llms.TextContent).Text
		assert.True(t, strings.HasSuffix(system, policy.Text), "the policy is the end of the stable system prefix")
		return reply, llmErr
	}
	t.Cleanup(func() { loadTriagePolicyFn, triagePolicyLLMFn = prevLoad, prevLLM })
	return &calls
}

// testPolicyCall is the agent turn a check runs in.
var testPolicyCall = TriagePolicyCall{UserId: "user", ConversationId: "conv", MessageId: "msg", AgentId: "agent"}

var dbAlert = TriageAlertFacts{
	Title: "Host unreachable on db-02", SubjectType: "host", SubjectName: "db-02",
	Client: "example-client", SourceTool: "SolarWinds Observability", Check: "Host unreachable", Severity: "critical",
}

func TestCheckTriagePolicy_Outcomes(t *testing.T) {
	rc := newTestRequestContext(t)
	p := testPolicy()
	dbLine := "A database server (hostname starting with db-) that is down or unreachable is Critical."

	t.Run("applies", func(t *testing.T) {
		calls := stubTriagePolicy(t, p, nil, `{"applies": true, "level": "P0", "quoted_line": "- `+dbLine+`"}`, nil)
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, 1, *calls)
		assert.Equal(t, TriagePolicyStatusOK, r.Status)
		assert.True(t, r.Applies)
		assert.Equal(t, "P0", r.Level)
		assert.Equal(t, dbLine, r.QuotedLine, "stored without the list marker")
		require.NotNil(t, r.KBRef)
		assert.Equal(t, TriagePolicyKBRef{ID: "kb-1", Name: "NOC severity policy"}, *r.KBRef)
		assert.Equal(t, p.Version, r.PolicyVersion)
	})
	t.Run("no line applies", func(t *testing.T) {
		stubTriagePolicy(t, p, nil, `{"applies": false, "level": "", "quoted_line": ""}`, nil)
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, TriagePolicyStatusOK, r.Status)
		assert.False(t, r.Applies)
		assert.Equal(t, p.Version, r.PolicyVersion)
	})
	t.Run("no policy makes no call", func(t *testing.T) {
		calls := stubTriagePolicy(t, TriagePolicy{}, nil, "", nil)
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, TriagePolicyStatusNoPolicy, r.Status)
		assert.Zero(t, *calls)
	})
	t.Run("a quote the customer never wrote is a failure, not a decision", func(t *testing.T) {
		stubTriagePolicy(t, p, nil, `{"applies": true, "level": "P0", "quoted_line": "Any server down is Critical."}`, nil)
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, TriagePolicyStatusFailed, r.Status)
		assert.Equal(t, "quote_not_in_policy", r.Reason)
		assert.False(t, r.Applies)
	})
	t.Run("a level the quoted line does not state is a failure", func(t *testing.T) {
		camLine := "Camera / CCTV servers (hostname starting with cam-srv-) are best-effort. Down or unreachable is Low."
		stubTriagePolicy(t, p, nil, `{"applies": true, "level": "P0", "quoted_line": "`+camLine+`"}`, nil)
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, TriagePolicyStatusFailed, r.Status)
		assert.Equal(t, "level_mismatch", r.Reason)
	})
	t.Run("model unavailable is a failure, never 'no line applies'", func(t *testing.T) {
		stubTriagePolicy(t, p, nil, "", errors.New("timeout"))
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, TriagePolicyStatusFailed, r.Status)
		assert.Equal(t, "model_unavailable", r.Reason)
	})
	t.Run("unusable reply", func(t *testing.T) {
		stubTriagePolicy(t, p, nil, "I think it is critical.", nil)
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, TriagePolicyStatusFailed, r.Status)
		assert.Equal(t, "unusable_reply", r.Reason)
	})
	t.Run("unreadable policy", func(t *testing.T) {
		calls := stubTriagePolicy(t, TriagePolicy{}, errors.New("db down"), "", nil)
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, TriagePolicyStatusFailed, r.Status)
		assert.Zero(t, *calls)
	})
	t.Run("too long policy is refused before the call", func(t *testing.T) {
		long := buildTriagePolicy([]TriagePolicyDoc{{ID: "kb-1", Name: "big", Data: strings.Repeat("x", TriagePolicyMaxChars+1)}})
		calls := stubTriagePolicy(t, long, nil, "", nil)
		r := CheckTriagePolicy(rc, "acct", testPolicyCall, dbAlert)
		assert.Equal(t, "policy_too_long", r.Reason)
		assert.Zero(t, *calls)
	})
}

func TestRenderTriageAlertFacts_OnlyPresentFacts(t *testing.T) {
	out := renderTriageAlertFacts(TriageAlertFacts{Title: "x is Down", Client: "school-a", Description: strings.Repeat("d", 500)})
	assert.Contains(t, out, "- title: x is Down\n")
	assert.Contains(t, out, "- client: school-a\n")
	assert.NotContains(t, out, "site/group")
	assert.Contains(t, out, "- description: "+strings.Repeat("d", 300)+"\n")
}

func TestStatedPolicyLevel(t *testing.T) {
	doc := "Before any heading: printers are best-effort, Low or Medium.\n## High\n- For client school-b, the portal being down is High, not Critical.\n- Domain controllers that are unreachable.\n## Low\n- High-availability pairs (db-ha-*) that lose one node.\n- Critical: anything named core-*.\n- Test rigs (P3)."
	cases := []struct {
		quote, want string
		ok          bool
	}{
		{"A database server that is down is Critical.", "P0", true},
		{"Down or unreachable is Low.", "P3", true},
		{"For client school-b, the portal being down is High, not Critical.", "P1", true}, // two levels: the heading decides
		{"Domain controllers that are unreachable.", "P1", true},                          // none: the heading decides
		{"printers are best-effort, Low or Medium.", "", false},                           // no stated level, no heading
		{"High-availability pairs (db-ha-*) that lose one node.", "P3", true},             // an adjective, not a level: the heading decides
		{"Critical: anything named core-*.", "P0", true},                                  // a leading label states it
		{"Test rigs (P3).", "P3", true},
		{"A camera server that is down = P3", "P3", true},
	}
	for _, c := range cases {
		got, ok := statedPolicyLevel(doc, c.quote)
		assert.Equal(t, c.ok, ok, c.quote)
		assert.Equal(t, c.want, got, c.quote)
	}
}
