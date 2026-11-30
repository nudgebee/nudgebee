package reports

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var attnNow = time.Date(2026, 11, 16, 11, 0, 0, 0, time.UTC)

const attnBase = "https://app.example.com"

func need(account, rank, key string, issues int) attentionCountRow {
	return attentionCountRow{Day: attentionDayToday, AccountID: account, Bucket: bucketNeed,
		Rank: sql.NullString{String: rank, Valid: true}, AggregationKey: key, Issues: issues, Events: issues * 3}
}

func bucket(account, b string, issues int) attentionCountRow {
	return attentionCountRow{Day: attentionDayToday, AccountID: account, Bucket: b, Issues: issues, Events: issues * 2}
}

func yday(account string, issues int) attentionCountRow {
	return attentionCountRow{Day: attentionDayYesterday, AccountID: account, Bucket: bucketNeed,
		Rank: sql.NullString{String: "P1", Valid: true}, Issues: issues}
}

// devAccounts mirror the dev tenant on 16 Nov 2026.
func devAccounts(prodLabelled bool) []attentionAccountInfo {
	env := "non_prod"
	if prodLabelled {
		env = envProd
	}
	return []attentionAccountInfo{
		{ID: "dc", Name: "datacenter-prod", Env: env, Provider: "SelfHosted"},
		{ID: "kp", Name: "k8s-prod", Env: env, Provider: "K8s"},
		{ID: "kd", Name: "k8s-dev", Env: "non_prod", Provider: "K8s"},
		{ID: "sz", Name: "signoz latest poc", Env: "non_prod", Provider: "K8s"},
		{ID: "silent", Name: "aws-demo", Env: "non_prod", Provider: "AWS"},
	}
}

func devRows() []attentionCountRow {
	return []attentionCountRow{
		need("dc", "P0", "Memory Utilization", 1),
		need("dc", "P0", "Server shutdown has been initiated on", 1),
		need("dc", "P1", "Unable to connect to", 1),
		yday("dc", 6),
		bucket("kp", bucketLow, 4),
		need("kd", "P1", "image_pull_backoff_reporter", 8),
		need("kd", "P1", "KubePodNotReady", 6),
		need("kd", "P1", "KubeDeploymentRolloutStuck", 2),
		need("kd", "P1", "KubeDeploymentReplicasMismatch", 2),
		need("kd", "P1", "report_crash_loop", 5),
		yday("kd", 22),
		bucket("kd", bucketLow, 400),
		bucket("kd", bucketClosed, 70),
		bucket("kd", bucketOwn, 2),
		bucket("kd", bucketConfig, 74),
		need("sz", "P1", "report_crash_loop", 1),
		yday("sz", 1),
		need("unlisted", "P0", "x", 9),
	}
}

func TestPlanAttention_SplitTenant(t *testing.T) {
	plan := planAttention(devRows(), devAccounts(true), attnNow, attnBase)
	p := plan.payload

	assert.True(t, p.Split)
	assert.Equal(t, 3, p.FocusTotal)
	assert.Equal(t, 24, p.OtherTotal)
	assert.Equal(t, 27, p.Total)
	assert.Equal(t, 2, p.P0Focus)
	assert.Equal(t, "both on datacenter-prod", p.P0Where)
	assert.Equal(t, 6, p.YesterdayFocus)
	assert.Equal(t, "Open production issues", p.CTALabel)
	assert.True(t, p.shouldSend())

	require.Len(t, p.Groups, 2)
	assert.Equal(t, "Production", p.Groups[0].Label)
	require.Len(t, p.Groups[0].Accounts, 1)
	assert.Equal(t, "datacenter-prod", p.Groups[0].Accounts[0].Name)
	assert.Equal(t, []string{"k8s-prod"}, p.Groups[0].Quiet, "an account with events but nothing needing attention")
	assert.Equal(t, "Non-prod", p.Groups[1].Label)
	assert.Equal(t, "k8s-dev", p.Groups[1].Accounts[0].Name)
	assert.True(t, p.MixedKinds)

	for _, g := range p.Groups {
		for _, a := range g.Accounts {
			assert.NotEqual(t, "aws-demo", a.Name, "an account that sent nothing is not listed")
		}
		assert.NotContains(t, g.Quiet, "aws-demo", "an account that sent nothing is not called quiet")
	}
	assert.Equal(t, []string{"dc"}, plan.detail, "issue lists only for production when it has issues")

	assert.Equal(t, 404, p.Funnel.P2P3)
	assert.Equal(t, 70, p.Funnel.Closed)
	assert.Equal(t, 2, p.Funnel.OwnAgent)
	require.NotNil(t, p.NoiseSource)
	assert.Equal(t, "k8s-dev", p.NoiseSource.Account)

	kd := p.Groups[1].Accounts[0]
	assert.Equal(t, "Image Pull BackOff", kd.TopTypes[0].Label)
	assert.Equal(t, 8, kd.TopTypes[0].Count)
	assert.Len(t, kd.TopTypes, 3)
	assert.Equal(t, 2, kd.MoreTypes)
}

func TestPlanAttention_NoProductionLabel(t *testing.T) {
	p := planAttention(devRows(), devAccounts(false), attnNow, attnBase).payload

	assert.False(t, p.Split)
	assert.Equal(t, 27, p.FocusTotal)
	assert.Equal(t, 0, p.OtherTotal)
	require.Len(t, p.Groups, 1)
	assert.Equal(t, "", p.Groups[0].Label)
	assert.Equal(t, "datacenter-prod", p.Groups[0].Accounts[0].Name, "P0s first")
	assert.Equal(t, "Open issues needing attention", p.CTALabel)
	assert.Equal(t, "on datacenter-prod", strings.Replace(p.P0Where, "both ", "", 1))
}

func TestPlanAttention_ProductionClear(t *testing.T) {
	rows := []attentionCountRow{bucket("dc", bucketLow, 3), need("kd", "P1", "KubePodNotReady", 4)}
	plan := planAttention(rows, devAccounts(true), attnNow, attnBase)
	p := plan.payload

	assert.Equal(t, 0, p.FocusTotal)
	assert.Equal(t, 4, p.Total)
	assert.True(t, p.shouldSend())
	assert.Equal(t, "Open non-prod issues", p.CTALabel)
	assert.Equal(t, []string{"kd"}, plan.detail, "non-prod issues are listed when production is clear")
	assert.Equal(t, "Production clear · 4 on non-prod", headline(p))
}

func TestPlanAttention_EmptyListsAreNotNull(t *testing.T) {
	for name, rows := range map[string][]attentionCountRow{
		"a section with only quiet accounts": {bucket("dc", bucketLow, 3), need("kd", "P1", "KubePodNotReady", 4)},
		"no account has rows":                nil,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := json.Marshal(planAttention(rows, devAccounts(true), attnNow, attnBase).payload)
			require.NoError(t, err)
			assert.NotContains(t, string(out), `"groups":null`)
			assert.NotContains(t, string(out), `"accounts":null`)
		})
	}
}

func TestPlanAttention_SendRule(t *testing.T) {
	clear := planAttention([]attentionCountRow{bucket("kd", bucketLow, 9), bucket("kd", bucketClosed, 2)},
		devAccounts(true), attnNow, attnBase).payload
	assert.False(t, clear.shouldSend(), "nothing needs attention and nothing unranked: skip")

	unranked := planAttention([]attentionCountRow{bucket("kd", bucketUnranked, 4), bucket("kd", bucketPending, 3)},
		devAccounts(true), attnNow, attnBase).payload
	assert.True(t, unranked.shouldSend(), "unranked issues are sent")
	assert.Equal(t, 4, unranked.UnrankedTotal, "issues still being triaged are not unranked")
	assert.Equal(t, "Open unranked issues", unranked.CTALabel)
	assert.Equal(t, "4 unranked issues", headline(unranked))

	ownOnly := planAttention([]attentionCountRow{bucket("kd", bucketOwn, 5), bucket("kd", bucketConfig, 50)},
		devAccounts(true), attnNow, attnBase).payload
	assert.False(t, ownOnly.shouldSend(), "own-agent and config-change records alone never send")
	assert.Empty(t, ownOnly.Groups)
}

func TestPlanAttention_Caps(t *testing.T) {
	var accounts []attentionAccountInfo
	var rows []attentionCountRow
	for i := 0; i < 14; i++ {
		id := fmt.Sprintf("p%02d", i)
		accounts = append(accounts, attentionAccountInfo{ID: id, Name: "prod-" + id, Env: envProd, Provider: "K8s"})
		rows = append(rows, need(id, "P1", "KubePodNotReady", 20-i))
	}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("q%02d", i)
		accounts = append(accounts, attentionAccountInfo{ID: id, Name: "quiet-" + id, Env: envProd, Provider: "K8s"})
		rows = append(rows, bucket(id, bucketLow, 1))
	}
	plan := planAttention(rows, accounts, attnNow, attnBase)
	g := plan.payload.Groups[0]

	assert.Len(t, g.Accounts, attentionFocusRows)
	assert.Equal(t, 4, g.MoreAccounts)
	assert.Equal(t, 10+9+8+7, g.MoreIssues)
	assert.Equal(t, 12, g.QuietCount)
	assert.Nil(t, g.Quiet, "past eight, quiet accounts are counted, not named")
	assert.Len(t, plan.detail, attentionDetailRows)
	assert.False(t, plan.payload.MixedKinds)
}

func TestAttach_IssuesSubjectPreheader(t *testing.T) {
	plan := planAttention(devRows(), devAccounts(true), attnNow, attnBase)
	first := attnNow.Add(-36 * time.Hour)
	issues := []attentionIssueRow{
		{AccountID: "dc", EventID: "e1", Title: sql.NullString{String: "PRD-DB-CLAIMS01 is in Trouble", Valid: true}, Rank: "P0", Events: 3,
			FirstSeen: sql.NullTime{Time: first, Valid: true}, LastSeen: attnNow.Add(-10 * time.Hour)},
		{AccountID: "dc", EventID: "e2", Title: sql.NullString{String: "PRD-DB-CLAIMS01 is Down", Valid: true}, Rank: "P0", Events: 1,
			FirstSeen: sql.NullTime{Time: attnNow.Add(-2 * time.Hour), Valid: true}, LastSeen: attnNow.Add(-1 * time.Hour)},
		{AccountID: "kd", EventID: "x", Rank: "P1", Events: 1, LastSeen: attnNow},
	}
	p := plan.attach(issues, "Nudgebee", "Dev\r\n", attnNow)

	dc := p.Groups[0].Accounts[0]
	require.Len(t, dc.Issues, 2)
	assert.True(t, dc.ShowDetail)
	assert.Equal(t, 1, dc.More)
	assert.False(t, dc.Issues[0].IsNew)
	assert.Equal(t, "14 Nov", dc.Issues[0].Since)
	assert.True(t, dc.Issues[1].IsNew)
	assert.Equal(t, "Nov 16, 2026 01:00:00 UTC", dc.Issues[0].LastSeen)
	assert.Equal(t, attnBase+"/investigate?id=e1&utm=email", dc.Issues[0].Link)
	assert.False(t, p.Groups[1].Accounts[0].ShowDetail, "issues are only attached to the chosen accounts")

	assert.Equal(t, "Nudgebee · Dev · 3 production issues need attention · 24 on non-prod - 16 Nov", p.Subject)
	assert.Equal(t, "P0: PRD-DB-CLAIMS01 is in Trouble, PRD-DB-CLAIMS01 is Down. 1 more need attention.", p.Preheader)
}

func TestAttentionLinks(t *testing.T) {
	p := planAttention(devRows(), devAccounts(true), attnNow, attnBase).payload
	u, err := url.Parse(p.Groups[0].Accounts[0].ListLink)
	require.NoError(t, err)
	q := u.Query()
	assert.Equal(t, "/troubleshoot", u.Path)
	assert.Equal(t, "P0,P1", q.Get("eventComputedPriority"))
	assert.Equal(t, "OPEN,ACTION_REQUIRED,DUPLICATE", q.Get("nbStatus"))
	assert.Equal(t, "unique", q.Get("eventsView"))
	assert.Equal(t, "dc", q.Get("accountIds"))
	assert.Equal(t, fmt.Sprint(attnNow.Add(-24*time.Hour).UnixMilli()), q.Get("start_time"))
	assert.Equal(t, fmt.Sprint(attnNow.UnixMilli()), q.Get("end_time"))

	cta, err := url.Parse(p.CTALink)
	require.NoError(t, err)
	assert.Equal(t, "dc", cta.Query().Get("accountIds"), "the production button opens production accounts only")
}

func TestAlertTypeLabel(t *testing.T) {
	assert.Equal(t, "Replica Mismatch", alertTypeLabel("KubeDeploymentReplicasMismatch"))
	assert.Equal(t, "Image Pull BackOff", alertTypeLabel("image_pull_backoff_reporter"))
	assert.Equal(t, "Something New Here", alertTypeLabel("SomethingNewHere"))
	assert.Equal(t, "Server shutdown has been initiated on", alertTypeLabel("Server shutdown has been initiated on"))
	assert.Equal(t, "Some Alert Name", alertTypeLabel("some_alert_name"))
	assert.Equal(t, "Other", alertTypeLabel(""))
}

func TestPlanAttention_YesterdayIncludesQuietAccounts(t *testing.T) {
	rows := []attentionCountRow{need("dc", "P1", "x", 1), yday("dc", 2), yday("kp", 3)}
	p := planAttention(rows, devAccounts(true), attnNow, attnBase).payload
	assert.Equal(t, 5, p.YesterdayFocus, "k8s-prod had issues yesterday and none today")
}

func TestPreheader_ProductionClearNamesNoP0(t *testing.T) {
	rows := []attentionCountRow{need("kd", "P0", "x", 1)}
	plan := planAttention(rows, devAccounts(true), attnNow, attnBase)
	p := plan.attach([]attentionIssueRow{{AccountID: "kd", EventID: "e", Title: sql.NullString{String: "non-prod P0", Valid: true}, Rank: "P0", Events: 1, LastSeen: attnNow}},
		"Nudgebee", "Dev", attnNow)
	assert.Equal(t, "Production is clear. 1 issue needs attention on non-prod accounts.", p.Preheader)
	assert.NotContains(t, p.Preheader, "non-prod P0")
}
