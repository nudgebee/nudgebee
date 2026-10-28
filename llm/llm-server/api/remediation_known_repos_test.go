package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/agents"
	"nudgebee/llm/security"
)

// Each option that changes a repository is raised by how its repository is known: the workload's own (one click), a
// connected one the person confirms, or one the person picks. The stored plan keeps what the model wrote.
func TestOptionRepos(t *testing.T) {
	swap(t, &integrationRepo, func(_ *security.RequestContext, _, repo string) string {
		if repo == "acme/infra" || repo == "https://github.com/acme/infra" {
			return "https://github.com/acme/infra"
		}
		return ""
	})
	plan := RemediationPlan{Actions: []RemediationAction{
		{ExecuteCommand: "kubectl scale deployment web --replicas=2"},
		{RequiredChange: &RequiredChange{Where: "code", Change: "add a timeout", Repo: "acme/web"}},
		{RequiredChange: &RequiredChange{Where: "deployment_source", Change: "replicaCount: 2", Repo: "acme/infra"}},
		{RequiredChange: &RequiredChange{Where: "deployment_source", Change: "replicaCount: 2", Repo: "sample-app"}},
		{RequiredChange: &RequiredChange{Where: "code", Change: "bound the cache"}},
		{RequiredChange: &RequiredChange{Where: "infrastructure", Change: "raise the quota"}},
		{RequiredChange: &RequiredChange{Where: "infrastructure", Change: "raise the node pool", Repo: "acme/infra"}},
		{RequiredChange: &RequiredChange{Where: "process", Change: "page the owner", Repo: "acme/web"}},
	}}
	got := optionRepos(nil, "a", "e", plan, workloadRepoFacts{Repos: []string{"git@github.com:acme/web.git"}})
	assert.Equal(t, []optionRepo{
		{Option: 2, Repo: "git@github.com:acme/web.git", Known: repoKnownWorkload},
		{Option: 3, Repo: "https://github.com/acme/infra", Known: repoKnownIntegration},
		{Option: 4, Repo: "sample-app"},
		{Option: 5},
		{Option: 7, Repo: "https://github.com/acme/infra", Known: repoKnownIntegration},
	}, got, "a quota change and a process change are made outside a repository")
	assert.Equal(t, "acme/web", plan.Actions[1].RequiredChange.Repo, "the stored plan keeps the model's repository")
	assert.Equal(t, pickKindPR, pickMode(plan.Actions[4]), "a code change always lives in a repository")
	assert.Equal(t, "manual", pickMode(plan.Actions[5]))
	assert.Equal(t, "manual", pickMode(plan.Actions[7]))
}

// A target is checked against the known repository's file list: not found only when the whole list was read; a
// file beside it that differs only in the environment is named; nothing is said about an unread repository.
func TestOptionReposTargetCheck(t *testing.T) {
	swap(t, &integrationRepo, func(_ *security.RequestContext, _, repo string) string { return "" })
	trees := map[string]agents.RepoTree{
		"https://github.com/example-org/shop": agents.NewRepoTreeForTest("main", true, []string{
			"services/cart/pkg/queue/publish.go", "deploy/cart/values-dev.yaml", "deploy/cart/values-prod.yaml", "deploy/solo/values-prod.yaml",
			"deploy/web/values-dev.yaml",
		}),
		"https://github.com/example-org/big": agents.NewRepoTreeForTest("main", false, []string{"a.go"}),
	}
	swap(t, &repoTreeOf, func(_ *security.RequestContext, _, repo string) (agents.RepoTree, bool) {
		tree, ok := trees[repo]
		return tree, ok
	})
	code := func(target, repo string) RemediationAction {
		return RemediationAction{RequiredChange: &RequiredChange{Where: "code", Change: "x", Target: target, Repo: repo}}
	}
	plan := RemediationPlan{Actions: []RemediationAction{
		code("pkg/relay/publisher", "example-org/shop"),
		code("pkg/queue", "example-org/shop"),
		code("deploy/cart/values-dev.yaml", "example-org/shop"),
		code("deploy/solo/values-prod.yaml", "example-org/shop"),
		code("missing/path.go", "example-org/big"),
		code("missing/path.go", "example-org/unread"),
		code("values.yaml / the cart template", "example-org/shop"),
		code("solo/values-dev.yaml", "example-org/shop"),
		code("deploy/cart/values-canary.yaml", "example-org/shop"),
		code("values-dev.yaml", "example-org/shop"),
	}}
	ctx := security.NewRequestContextForTenantAdmin("t1")
	got := optionRepos(ctx, "a", "e", plan, workloadRepoFacts{Repos: []string{
		"https://github.com/example-org/shop", "https://github.com/example-org/big", "https://github.com/example-org/unread",
	}})
	require.Len(t, got, 10)
	assert.Equal(t, new(false), got[0].TargetFound, "a path nowhere in the repository")
	assert.Equal(t, "main", got[0].TargetRef)
	assert.Nil(t, got[1].TargetFound, "found below a service directory")
	assert.Nil(t, got[2].TargetFound)
	assert.Equal(t, []string{"deploy/cart/values-prod.yaml"}, got[2].OtherEnvs, "the same file for another environment exists")
	assert.Empty(t, got[3].OtherEnvs, "a repository with one environment is not told it covers one")
	assert.Nil(t, got[4].TargetFound, "a cut-short list says nothing about a missing path")
	assert.Nil(t, got[5].TargetFound, "an unread repository says nothing")
	assert.Nil(t, got[6].TargetFound, "a target in words is not checked")
	assert.Nil(t, got[7].TargetFound, "its directory exists (deploy/solo): it may be a file the change adds")
	assert.Empty(t, got[7].OtherEnvs, "another environment's file is looked for beside the target, not anywhere")
	assert.Nil(t, got[8].TargetFound, "a new file in a directory that exists may be the change itself")
	assert.Nil(t, got[9].TargetFound)
	assert.Empty(t, got[9].OtherEnvs, "a bare name found in more than one place names no other environment")
}

func TestOtherEnvPaths(t *testing.T) {
	assert.Contains(t, otherEnvPaths("deploy/app/values-dev.yaml"), "deploy/app/values-prod.yaml")
	assert.Contains(t, otherEnvPaths("deploy/app/values.staging.yaml"), "deploy/app/values.prod.yaml")
	assert.Contains(t, otherEnvPaths("overlays/dev/kustomization.yaml"), "overlays/prod/kustomization.yaml")
	assert.Contains(t, otherEnvPaths("env/prod_vars.tfvars"), "env/dev_vars.tfvars")
	assert.Empty(t, otherEnvPaths("devtools/device.go"), "a name that only starts like an environment is none")
	assert.Empty(t, otherEnvPaths("values.yaml"))
	assert.NotContains(t, otherEnvPaths("deploy/app/values-dev.yaml"), "deploy/app/values-dev.yaml")
}

func TestSinglePath(t *testing.T) {
	assert.Equal(t, "pkg/mq", singlePath("./pkg/mq/"))
	assert.Equal(t, "values-dev.yaml", singlePath("values-dev.yaml"))
	assert.Empty(t, singlePath("values.yaml / the deployment template"))
	assert.Empty(t, singlePath("a.go, b.go"))
	assert.Empty(t, singlePath("the cart service publisher logic"))
	assert.Empty(t, singlePath("tests/**/x.ts"))
	for _, notAPath := range []string{"deployment/checkout", "https://example.com/a/b", `src\app\values.yaml`, "src/App.java:42", "k8s/values.yaml#L5", "charts/app/values.yaml?ref=1", "{{ .Values }}/x"} {
		assert.Empty(t, singlePath(notAPath), notAPath)
	}
	assert.Equal(t, "deploy/values.yaml", singlePath("deploy/values.yaml"), "a directory named like a kind is still a path when it holds a file")
}

// A Raise a PR pick goes to the workload's repository, else to the connected one the person picked.
func TestPrRepoOf(t *testing.T) {
	facts := pickFacts{Repos: []optionRepo{{Option: 1, Repo: "https://github.com/acme/web", Known: repoKnownWorkload},
		{Option: 2, Repo: "https://github.com/acme/infra", Known: repoKnownIntegration}}}
	assert.Equal(t, "https://github.com/acme/web", prRepoOf(remediationPickRequest{Option: 1, Repo: "acme/other"}, facts), "the workload's wins")
	assert.Empty(t, prRepoOf(remediationPickRequest{Option: 2}, facts), "a connected guess is confirmed, not assumed")
	facts.PickedRepo = "https://github.com/acme/infra"
	assert.Equal(t, "https://github.com/acme/infra", prRepoOf(remediationPickRequest{Option: 2, Repo: "acme/infra"}, facts))
	facts.PickedRepo = ""
	assert.Empty(t, prRepoOf(remediationPickRequest{Option: 3, Repo: "acme/elsewhere"}, facts), "not connected")
}
