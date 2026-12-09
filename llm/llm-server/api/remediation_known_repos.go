package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"nudgebee/llm/agents"
	"nudgebee/llm/common"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
)

// Raise a PR (#40734). A plan option's repository is written by the model, so it is checked when the plan is read,
// not trusted: "workload" when the alert's workload is known to come from it (its source or deployment annotations,
// a repository a person saved on the workload, or a VM service's linked repository), one click; "integration" when
// it is one of the account's connected repositories, which the person confirms; otherwise the person picks one.
// The stored plan keeps what the model wrote.
const (
	repoKnownWorkload    = "workload"
	repoKnownIntegration = "integration"
)

// optionRepo is how a plan option that changes a repository is raised: Option numbers it from 1; Repo is the known
// repository, else the model's guess ("" for none); Known is repoKnownWorkload, repoKnownIntegration or "".
//
// When the known repository's file list could be read (agents.RepoTreeOf), the option's target is checked against
// it: TargetFound is false, with the branch read (TargetRef), only when the full list was read and nothing matched;
// OtherEnvs names the files that differ from the target only in an environment ("values-prod.yaml" beside a target
// "values-dev.yaml"), present in the repository. Unknown means no field: an unread repository says nothing.
type optionRepo struct {
	Option      int      `json:"option"`
	Repo        string   `json:"repo,omitempty"`
	Known       string   `json:"known,omitempty"`
	TargetFound *bool    `json:"target_found,omitempty"`
	TargetRef   string   `json:"target_ref,omitempty"`
	OtherEnvs   []string `json:"other_envs,omitempty"`
}

// workloadRepoFacts are the repositories the event's workload is known to come from, and its inventory row (where
// the Workloads page's Git dialog saves a repository).
type workloadRepoFacts struct {
	Repos      []string `json:"repos,omitempty"`
	ResourceId string   `json:"resource_id,omitempty"`
}

const workloadReposCacheNS = "remediation_workload_repos"

func init() {
	// The tab reads the plan every few seconds, and the lookup can ask Argo CD; repositories change at deploy pace.
	common.CacheCreateNamespace(workloadReposCacheNS, common.CacheNamespaceWithExpiration(5*time.Minute))
}

// workloadRepos reads workloadRepoFacts for eventId; ok is false when they could not be read. A var so tests can
// stub it.
var workloadRepos = func(ctx *security.RequestContext, accountId, eventId string) (facts workloadRepoFacts, ok bool) {
	key := accountId + "/" + eventId
	if raw, hit := common.CacheGet(workloadReposCacheNS, key); hit && json.Unmarshal(raw, &facts) == nil {
		return facts, true
	}
	event, err := getEventData(ctx, EventAnalysisRequest{AccountId: accountId, EventId: eventId})
	if err != nil {
		return facts, false
	}
	labels := map[string]any{}
	if text, isText := event.Labels.(string); isText {
		if parsed := parseEventLabels(text); parsed != nil {
			labels = parsed
		}
	}
	dbm, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return facts, false
	}
	if namespace, workload := resolveEventWorkload(ctx, event, labels); namespace != "" && workload != "" {
		caps, err := services_server.ResolveEventCodeCapabilities(ctx, dbm, accountId, services_server.SourceCodeAnnotationOptions{
			EventId: eventId, WorkloadName: workload, Namespace: namespace,
		})
		if err != nil {
			return facts, false
		}
		if caps.Source != nil {
			facts.Repos = append(facts.Repos, caps.Source.Repo)
		}
		if caps.Deployment != nil {
			facts.Repos = append(facts.Repos, caps.Deployment.Repo)
		}
		err = dbm.Db.Get(&facts.ResourceId, `SELECT COALESCE(cloud_resource_id::text, '') FROM k8s_workloads
			WHERE cloud_account_id = $1 AND namespace = $2 AND name = $3 LIMIT 1`, accountId, namespace, workload)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return facts, false // not cached: the tab would not save a picked repository for 5 minutes
		}
	}
	if link := vmServiceCodeLink(ctx, eventId, labels); link.Repo != "" {
		facts.Repos = append(facts.Repos, link.Repo)
	}
	if raw, err := json.Marshal(facts); err == nil {
		_ = common.CacheSet(workloadReposCacheNS, key, raw)
	}
	return facts, true
}

// integrationRepo is the account's connected repository repo names, or "". A var so tests can stub it.
var integrationRepo = agents.IntegrationRepo

// repoTreeOf is a repository's file list as read through the account's integration. A var so tests can stub it.
var repoTreeOf = agents.RepoTreeOf

// inRepoWheres are the changes always made in a repository (code, a deployment source), so a person can pick it when
// none is known; an infrastructure or dependency change may be made elsewhere (a cloud quota, another team's
// service), so it is a pull request only when the plan names a repository.
var inRepoWheres = map[string]bool{"code": true, "deployment_source": true}

// repoChange reports whether a is a change made in a repository, so raised as a pull request.
func repoChange(a RemediationAction) bool {
	rc := a.RequiredChange
	if rc == nil || strings.TrimSpace(rc.Change) == "" {
		return false
	}
	where := strings.ToLower(strings.TrimSpace(rc.Where))
	return inRepoWheres[where] || (prWheres[where] && strings.TrimSpace(rc.Repo) != "")
}

// planOptionRepos is optionRepos for eventId's plan, with the workload's inventory row; it reads the workload's
// repositories only when an option changes one.
func planOptionRepos(ctx *security.RequestContext, accountId, eventId string, plan RemediationPlan) ([]optionRepo, string) {
	if !slices.ContainsFunc(plan.Actions, repoChange) {
		return nil, ""
	}
	workload, _ := workloadRepos(ctx, accountId, eventId)
	return optionRepos(ctx, accountId, eventId, plan, workload), workload.ResourceId
}

// optionRepos says, for each option of plan that changes a repository, which repository and how it is known.
func optionRepos(ctx *security.RequestContext, accountId, eventId string, plan RemediationPlan, workload workloadRepoFacts) []optionRepo {
	var out []optionRepo
	for i, a := range plan.Actions {
		if !repoChange(a) {
			continue
		}
		o := optionRepo{Option: i + 1, Repo: strings.TrimSpace(a.RequiredChange.Repo)}
		if o.Repo != "" {
			if known := matchingRepo(o.Repo, workload.Repos); known != "" {
				o.Repo, o.Known = known, repoKnownWorkload
			} else if listed := integrationRepo(ctx, accountId, o.Repo); listed != "" {
				o.Repo, o.Known = listed, repoKnownIntegration
			}
		}
		if target := singlePath(a.RequiredChange.Target); o.Known != "" && target != "" {
			if tree, ok := repoTreeOf(ctx, accountId, o.Repo); ok {
				checkTarget(&o, tree, target)
			}
		}
		out = append(out, o)
	}
	return out
}

// singlePath is target when it names one repository path ("deploy/values-dev.yaml"), else "". Not checked: a
// target in words or naming several paths ("values.yaml / the deployment template"), a glob, a URL, a line or anchor
// reference ("app.go:42", "values.yaml#L5"), a Windows path, and a Kubernetes object ("deployment/checkout").
func singlePath(target string) string {
	t := strings.Trim(strings.TrimPrefix(strings.TrimSpace(target), "./"), "/")
	if t == "" || strings.ContainsAny(t, " \t,;*?:#{}\\") || !strings.ContainsAny(t, "/.") {
		return ""
	}
	if kind, name, ok := strings.Cut(t, "/"); ok && !strings.Contains(name, "/") && !strings.Contains(t, ".") && k8sKinds[strings.ToLower(kind)] {
		return ""
	}
	return t
}

// k8sKinds are the kinds a "kind/name" target names, as kubectl writes them.
var k8sKinds = map[string]bool{
	"deployment": true, "deploy": true, "statefulset": true, "sts": true, "daemonset": true, "ds": true, "replicaset": true,
	"pod": true, "service": true, "svc": true, "configmap": true, "cm": true, "secret": true, "ingress": true, "job": true,
	"cronjob": true, "hpa": true, "horizontalpodautoscaler": true, "pvc": true, "namespace": true, "ns": true, "node": true,
}

// checkTarget fills o's target fields from the repository's file list.
//   - Not found: neither the target nor the directory it would sit in is in the full list. A file missing from a
//     directory that exists may be one the change adds.
//   - Other environments: looked for beside the target, and only when the target is found in exactly one place, so a
//     bare "values-dev.yaml" is never matched with another service's files.
func checkTarget(o *optionRepo, tree agents.RepoTree, target string) {
	found := tree.Find(target)
	if len(found) == 0 && tree.Complete {
		if dir := path.Dir(target); dir == "." || !tree.Has(dir) {
			o.TargetFound, o.TargetRef = new(false), tree.Ref
		}
	}
	if len(found) != 1 {
		return
	}
	for _, other := range otherEnvPaths(found[0]) {
		if tree.HasExact(other) && !slices.Contains(o.OtherEnvs, other) {
			o.OtherEnvs = append(o.OtherEnvs, other)
		}
	}
}

// envWords are the environment names a path segment or a file-name token can carry. They are the common names of
// deployment environments, not any one account's: a match only counts when the repository also holds the same path
// for another of them, so a repository with one environment is never told its change covers one environment.
var envWords = []string{"dev", "develop", "development", "test", "qa", "uat", "stage", "staging", "preprod", "prod", "production"}

// otherEnvPaths is target with one environment name in it swapped for each other one: "a/values-dev.yaml" gives
// "a/values-prod.yaml", "a/values-staging.yaml", ...; "overlays/dev/kustomization.yaml" gives "overlays/prod/...".
// A name counts only as a whole directory or a whole token of the file name (split on "-", "_" and "."), so
// "devtools/" and "device.go" do not.
func otherEnvPaths(target string) []string {
	isEnv := func(s string) bool { return slices.Contains(envWords, strings.ToLower(s)) }
	var out []string
	add := func(p string) {
		if p != target && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	segments := strings.Split(target, "/")
	for i, seg := range segments {
		last := i == len(segments)-1
		if !last && isEnv(seg) {
			for _, env := range envWords {
				add(strings.Join(slices.Concat(segments[:i], []string{env}, segments[i+1:]), "/"))
			}
			continue
		}
		if !last {
			continue
		}
		// The file name's tokens, keeping the separators so the swap leaves the rest of the name as it was.
		tokens := strings.FieldsFunc(seg, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
		for _, tok := range tokens[:max(len(tokens)-1, 0)] { // the extension is not an environment
			if !isEnv(tok) {
				continue
			}
			for _, env := range envWords {
				name := swapToken(seg, tok, env)
				add(strings.Join(slices.Concat(segments[:i], []string{name}), "/"))
			}
		}
	}
	return out
}

// swapToken replaces the whole token tok in name (bounded by "-", "_", "." or the ends) with env.
func swapToken(name, tok, env string) string {
	sep := func(b byte) bool { return b == '-' || b == '_' || b == '.' }
	for i := 0; i+len(tok) <= len(name); i++ {
		if !strings.EqualFold(name[i:i+len(tok)], tok) {
			continue
		}
		if (i == 0 || sep(name[i-1])) && (i+len(tok) == len(name) || sep(name[i+len(tok)])) {
			return name[:i] + env + name[i+len(tok):]
		}
	}
	return name
}

// matchingRepo is the repository of known that repo names, or "".
func matchingRepo(repo string, known []string) string {
	for _, k := range known {
		if strings.TrimSpace(k) != "" && agents.SameRepo(repo, k) {
			return k
		}
	}
	return ""
}

// optionRepoOf is the option's entry in repos, or the zero value.
func optionRepoOf(repos []optionRepo, option int) optionRepo {
	for _, r := range repos {
		if r.Option == option {
			return r
		}
	}
	return optionRepo{}
}
