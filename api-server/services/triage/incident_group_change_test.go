package triage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A configuration change on another subject is related to an alert only when the
// alert's service depends on the changed one, or the changed one calls it
// directly (relateMembers). The case these pin was seen on dev: a P1
// temporal-history memory alert, climbing for hours, was filed as a duplicate
// under a services-server Helm rollout that started 71 seconds earlier, two
// undirected service-map hops away through pprof-mcp, which calls both.

// temporalGraph is services-server calling temporal-frontend, which calls
// temporal-history, and pprof-mcp calling both services-server and
// temporal-history (the dev sibling path).
func temporalGraph() *DependencyGraph {
	const server, frontend, history, pprof = "shop/services-server", "shop/temporal-frontend", "shop/temporal-history", "shop/pprof-mcp"
	return &DependencyGraph{
		Nodes:        map[string]*ServiceNode{server: {}, frontend: {}, history: {}, pprof: {}},
		Edges:        map[string][]string{server: {frontend}, frontend: {history}, pprof: {server, history}},
		ReverseEdges: map[string][]string{frontend: {server}, history: {frontend, pprof}, server: {pprof}},
	}
}

func changeMember(fp, subject string, start time.Time) *alertMember {
	m := member(fp, subject, start)
	m.IsChange, m.Open = true, false
	return &m
}

func TestCollapseActiveRows_MarksChanges(t *testing.T) {
	change := "configuration_change"
	_, members := collapseActiveRows([]activeRow{
		{ID: "deploy", Fingerprint: strp("fp-deploy"), FindingType: &change, SubjectName: strp("services-server"), SubjectNamespace: strp("shop"), StartsAt: decideNow, CreatedAt: decideNow, Status: "CLOSED"},
		{ID: "oom", Fingerprint: strp("fp-oom"), SubjectName: strp("temporal-history"), SubjectNamespace: strp("shop"), StartsAt: decideNow, CreatedAt: decideNow, Status: "FIRING"},
	}, decideNow, "fp-seed")
	require.Len(t, members, 2)
	assert.True(t, members[0].IsChange)
	assert.False(t, members[1].IsChange)
}

func TestRelateMembers_ChangeAlongADependencyOrFromADirectCaller(t *testing.T) {
	seed := member("memory", "temporal-history", decideNow)
	deploy := changeMember("deploy", "services-server", decideNow.Add(-71*time.Second))
	ownDeploy := changeMember("own-deploy", "temporal-history", decideNow.Add(-3*time.Minute))
	frontendDeploy := changeMember("frontend-deploy", "temporal-frontend", decideNow.Add(-2*time.Minute))
	frontend := member("frontend-5xx", "temporal-frontend", decideNow.Add(-time.Minute))

	related, _ := relateMembers(temporalGraph(), seed, []*alertMember{deploy, ownDeploy, frontendDeploy, &frontend})
	got := map[string]relation{}
	callers := map[string]bool{}
	for _, m := range related {
		got[m.Fingerprint] = m.Relation
		callers[m.Fingerprint] = m.FromCaller
	}
	assert.Equal(t, map[string]relation{"own-deploy": relSameSubject, "frontend-deploy": relChange, "frontend-5xx": relConnected}, got,
		"a direct caller's deploy is related; a sibling's (services-server, through pprof-mcp) and a two-hop caller's are not")
	assert.True(t, callers["frontend-deploy"])

	caller := member("server-5xx", "services-server", decideNow)
	related, _ = relateMembers(temporalGraph(), caller, []*alertMember{frontendDeploy, ownDeploy})
	got = map[string]relation{}
	for _, m := range related {
		got[m.Fingerprint] = m.Relation
		assert.False(t, m.FromCaller, m.Fingerprint)
	}
	assert.Equal(t, map[string]relation{"frontend-deploy": relChange, "own-deploy": relChange}, got,
		"a deploy of something the alert depends on, within two hops, is related")

	// Changes carry no service map in production (graph nil); the map here
	// stands in for a seed that has one, to pin the direction either way.
	change := *deploy
	other := member("server-5xx", "services-server", decideNow)
	far := member("history-oom", "temporal-history", decideNow)
	related, _ = relateMembers(temporalGraph(), change, []*alertMember{&other, &far})
	require.Len(t, related, 1, "with a map, a change being triaged reaches only its own subject and what depends on it")
	assert.Equal(t, "server-5xx", related[0].Fingerprint)
}

// In production a change carries no service map: being triaged first, it
// reaches only its own subject. The alert that fires later finds it.
func TestRelateMembers_ChangeSeedWithoutAMap(t *testing.T) {
	change := *changeMember("deploy", "temporal-history", decideNow)
	own := member("history-oom", "temporal-history", decideNow.Add(time.Minute))
	caller := member("frontend-5xx", "temporal-frontend", decideNow.Add(time.Minute))
	related, _ := relateMembers(nil, change, []*alertMember{&own, &caller})
	require.Len(t, related, 1)
	assert.Equal(t, "history-oom", related[0].Fingerprint)
}

func TestChangeLinkReason(t *testing.T) {
	in := decideInput{SeedKey: "shop|temporal-history"}
	deploy := *changeMember("deploy", "temporal-frontend", decideNow)

	reason, dist := in.linkReason(relatedMember{alertMember: deploy, Relation: relChange, Hops: 1, FromCaller: true})
	assert.Equal(t, "shop|temporal-frontend calls shop|temporal-history (1 hop(s)) and changed within the incident attach window", reason)
	assert.Equal(t, 1, dist)

	in.SeedKey = "shop|services-server"
	reason, dist = in.linkReason(relatedMember{alertMember: deploy, Relation: relChange, Hops: 1})
	assert.Equal(t, "shop|services-server depends on shop|temporal-frontend (1 hop(s)), which changed within the incident attach window", reason)
	assert.Equal(t, 1, dist)
	assert.NotContains(t, reason, "still firing", "a deploy never fires")

	// The seed is the change and the member the alert.
	in.SeedKey = "shop|temporal-frontend"
	alert := member("server-5xx", "services-server", decideNow)
	reason, _ = in.linkReason(relatedMember{alertMember: alert, Relation: relChange, Hops: 1})
	assert.Equal(t, "shop|services-server depends on shop|temporal-frontend (1 hop(s)), which changed within the incident attach window", reason)
}
