package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/llm/security"
)

// A remediation plan names the path a code or deployment-source change touches, and the path is written by a model:
// it can name a file that does not exist, or one relative to a service directory rather than the repository root.
// RepoTreeOf reads the repository's file list once, through the account's own git integration, so the plan read can
// check such a path without a clone or an LLM call (llm-server api, remediation_known_repos.go).
//
// The read never holds up its caller: a tree not yet known is fetched in the background and the caller hears
// "not known" until it lands. Every failure (no credential on the repository's server, a refusal, a timeout, a host
// that cut the list short) leaves the answer unknown, never "not found".

// RepoTree is a repository's files on its default branch (Ref). Complete is false when the host cut the list short;
// then a path missing from it says nothing.
type RepoTree struct {
	Ref      string
	Complete bool
	// paths holds every file and every directory above one, from the repository root, without a leading slash.
	paths map[string]bool
}

// repoTreeTTL is how long a read tree is used; repositories change at commit pace, and the plan is read every few
// seconds while the tab is open.
const repoTreeTTL = 10 * time.Minute

// repoTreeTimeout bounds one background read of a tree.
const repoTreeTimeout = 20 * time.Second

// gitlabTreeMaxPages caps the pages of a GitLab tree (100 entries each); past it the tree is incomplete.
const gitlabTreeMaxPages = 100

// repoTreeStaleFor is how long past its expiry a read tree is still served while a fresh read is under way, so the
// notes it backs do not blink out every repoTreeTTL. repoTreeMaxEntries bounds the cache across accounts.
const (
	repoTreeStaleFor   = time.Hour
	repoTreeMaxEntries = 100
)

type repoTreeEntry struct {
	tree    RepoTree
	ok      bool
	expires time.Time
}

var (
	repoTreeMu       sync.Mutex
	repoTreeCache    = map[string]repoTreeEntry{}
	repoTreeInflight = map[string]bool{}
)

// repoTreeFetch reads a tree; a var so tests can stub the network.
var repoTreeFetch = fetchRepoTree

// RepoTreeOf is repo's tree as read through accountId's git integration, and whether it is known. A tree not yet
// read starts a background read and is not known on this call.
func RepoTreeOf(ctx *security.RequestContext, accountId, repo string) (RepoTree, bool) {
	if ctx == nil || strings.TrimSpace(repo) == "" {
		return RepoTree{}, false
	}
	key := accountId + "|" + strings.ToLower(strings.TrimSpace(repo))
	repoTreeMu.Lock()
	entry, hit := repoTreeCache[key]
	now := time.Now()
	fresh := hit && now.Before(entry.expires)
	stale := hit && !fresh && entry.ok && now.Before(entry.expires.Add(repoTreeStaleFor))
	start := !fresh && !repoTreeInflight[key]
	if start {
		repoTreeInflight[key] = true
	}
	repoTreeMu.Unlock()
	if start {
		// The read outlives the request that started it: same tenant and trace, not cancelled with it.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), repoTreeTimeout)
		bg := ctx.WithContext(readCtx)
		go func() {
			defer cancel()
			tree, ok := repoTreeFetch(bg, accountId, repo)
			repoTreeMu.Lock()
			defer repoTreeMu.Unlock()
			delete(repoTreeInflight, key)
			// A failed refresh keeps the tree read before (the repository did not vanish); it is tried again later.
			if prev, had := repoTreeCache[key]; !ok && had && prev.ok {
				tree, ok = prev.tree, true
			}
			repoTreeCache[key] = repoTreeEntry{tree: tree, ok: ok, expires: time.Now().Add(repoTreeTTL)}
			pruneRepoTrees(time.Now())
		}()
	}
	if fresh || stale {
		return entry.tree, entry.ok
	}
	return RepoTree{}, false
}

// pruneRepoTrees drops trees too old to serve, then the soonest to expire past repoTreeMaxEntries. Callers hold
// repoTreeMu.
func pruneRepoTrees(now time.Time) {
	for key, e := range repoTreeCache {
		if now.After(e.expires.Add(repoTreeStaleFor)) {
			delete(repoTreeCache, key)
		}
	}
	for len(repoTreeCache) > repoTreeMaxEntries {
		oldest, at := "", time.Time{}
		for key, e := range repoTreeCache {
			if oldest == "" || e.expires.Before(at) {
				oldest, at = key, e.expires
			}
		}
		delete(repoTreeCache, oldest)
	}
}

// Has reports whether the tree holds path as a file or a directory: at the root, or below a directory when the path
// is relative to one ("pkg/mq" in "services/relay/pkg/mq").
func (t RepoTree) Has(path string) bool {
	return len(t.Find(path)) > 0
}

// Find is every path from the root that path names: itself, or each one ending in "/"+path.
func (t RepoTree) Find(path string) []string {
	p := strings.Trim(strings.TrimPrefix(strings.TrimSpace(path), "./"), "/")
	if p == "" || t.paths == nil {
		return nil
	}
	var out []string
	for known := range t.paths {
		if known == p || strings.HasSuffix(known, "/"+p) {
			out = append(out, known)
		}
	}
	slices.Sort(out)
	return out
}

// HasExact reports whether the tree holds path from the root.
func (t RepoTree) HasExact(path string) bool {
	return t.paths[strings.Trim(path, "/")]
}

// newRepoTree indexes files (paths from the repository root) with every directory above them.
func newRepoTree(ref string, complete bool, files []string) RepoTree {
	paths := make(map[string]bool, len(files)*2)
	for _, f := range files {
		f = strings.Trim(f, "/")
		if f == "" {
			continue
		}
		paths[f] = true
		for i := strings.LastIndex(f, "/"); i > 0; i = strings.LastIndex(f[:i], "/") {
			paths[f[:i]] = true
		}
	}
	return RepoTree{Ref: ref, Complete: complete, paths: paths}
}

// repoTreeAPIBase is the REST API root of a git server; a var so tests can point it at a test server.
var repoTreeAPIBase = func(provider, host string) string {
	switch {
	case provider == "gitlab":
		return "https://" + host + "/api/v4"
	case host == "github.com":
		return "https://api.github.com"
	}
	return "https://" + host + "/api/v3"
}

var repoTreeClient = &http.Client{Timeout: repoTreeTimeout}

// fetchRepoTree reads repo's default branch and its files through the account's credential for repo's server.
func fetchRepoTree(ctx *security.RequestContext, accountId, repo string) (RepoTree, bool) {
	creds, _, provider, err := CodeAgent2{}.getGitCredentials(ctx, repo, accountId)
	if err != nil || len(creds) == 0 {
		return RepoTree{}, false
	}
	target, ok := repoTreeTarget(ctx, creds, provider, repo)
	if !ok {
		return RepoTree{}, false
	}
	// The token is resolved for the repository on the credential's own server, so a fallback token for the public
	// services is never sent anywhere else.
	token := resolveGitToken(ctx, creds, "https://"+target.host+"/"+target.path, target.provider)
	if token == "" {
		return RepoTree{}, false
	}
	base := repoTreeAPIBase(target.provider, target.host)
	var tree RepoTree
	if target.provider == "gitlab" {
		tree, err = gitlabTree(ctx.GetContext(), base, target.path, token)
	} else {
		tree, err = githubTree(ctx.GetContext(), base, target.path, token)
	}
	if err != nil {
		ctx.GetLogger().Info("remediation: repository tree not read", "repo", repo, "error", err)
		return RepoTree{}, false
	}
	return tree, true
}

// repoTreeRequest is where a tree is read: the server, the repository path on it and the provider's API.
type repoTreeRequest struct {
	host, path, provider string
}

// repoTreeTarget picks the server to ask for repo's tree, from the credential that will authenticate the request:
// a repository named without a server ("org/repo") is on the credential's server, and a repository whose server is
// not the credential's is not read. A credential's token is only ever sent to its own server.
func repoTreeTarget(ctx *security.RequestContext, creds []GitCredentials, provider, repo string) (repoTreeRequest, bool) {
	hosts := map[string]bool{}
	for _, c := range creds {
		hosts[normalizeRepoHost(canonicalGitHost(credentialHost(c)))] = true
	}
	ref, ok := parseRepoRef(repo, hosts)
	if !ok || ref.path == "" {
		return repoTreeRequest{}, false
	}
	if p := providerForRepoHost(creds, repo); p != "" {
		provider = p
	}
	var logger *slog.Logger
	if ctx != nil {
		logger = ctx.GetLogger()
	}
	// selectGitCredential matches a server named in the URL; a bare name is matched on the credential's repository
	// list, so the server comes from the credential either way.
	cred := selectGitCredential(logger, creds, repo, provider)
	if strings.TrimSpace(cred.Password) == "" {
		return repoTreeRequest{}, false
	}
	credHost := canonicalGitHost(credentialHost(cred))
	host := canonicalGitHost(ref.host)
	if host == "" {
		host = credHost
	}
	if host == "" || host != credHost {
		return repoTreeRequest{}, false
	}
	if cred.Provider != "" {
		provider = cred.Provider
	}
	if provider != "gitlab" {
		provider = "github"
	}
	return repoTreeRequest{host: host, path: ref.path, provider: provider}, true
}

// getJSON GETs rawURL with the token as a bearer (GitHub and GitLab both take a personal, OAuth or installation
// token that way) and decodes a 200 into out.
func getJSON(ctx context.Context, rawURL, token string, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := repoTreeClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d", req.URL.Path, resp.StatusCode)
	}
	return resp.Header, json.NewDecoder(resp.Body).Decode(out)
}

// githubTree reads the default branch and its recursive tree (one call; GitHub says when it truncated it).
func githubTree(ctx context.Context, base, path, token string) (RepoTree, error) {
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := getJSON(ctx, base+"/repos/"+path, token, &repo); err != nil {
		return RepoTree{}, err
	}
	if repo.DefaultBranch == "" {
		return RepoTree{}, fmt.Errorf("no default branch")
	}
	var tree struct {
		Truncated bool `json:"truncated"`
		Tree      []struct {
			Path string `json:"path"`
			Type string `json:"type"`
		} `json:"tree"`
	}
	branch := strings.Split(repo.DefaultBranch, "/")
	for i, seg := range branch {
		branch[i] = url.PathEscape(seg)
	}
	if _, err := getJSON(ctx, base+"/repos/"+path+"/git/trees/"+strings.Join(branch, "/")+"?recursive=1", token, &tree); err != nil {
		return RepoTree{}, err
	}
	files := make([]string, 0, len(tree.Tree))
	for _, e := range tree.Tree {
		files = append(files, e.Path)
	}
	return newRepoTree(repo.DefaultBranch, !tree.Truncated, files), nil
}

// gitlabTree reads the default branch and its recursive tree, page by page, up to gitlabTreeMaxPages.
func gitlabTree(ctx context.Context, base, path, token string) (RepoTree, error) {
	project := base + "/projects/" + url.PathEscape(path)
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := getJSON(ctx, project, token, &repo); err != nil {
		return RepoTree{}, err
	}
	if repo.DefaultBranch == "" {
		return RepoTree{}, fmt.Errorf("no default branch")
	}
	var files []string
	for page := 1; page <= gitlabTreeMaxPages; page++ {
		var entries []struct {
			Path string `json:"path"`
		}
		q := url.Values{"recursive": {"true"}, "per_page": {"100"}, "ref": {repo.DefaultBranch}, "page": {strconv.Itoa(page)}}
		header, err := getJSON(ctx, project+"/repository/tree?"+q.Encode(), token, &entries)
		if err != nil {
			return RepoTree{}, err
		}
		for _, e := range entries {
			files = append(files, e.Path)
		}
		if strings.TrimSpace(header.Get("X-Next-Page")) == "" {
			return newRepoTree(repo.DefaultBranch, true, files), nil
		}
	}
	return newRepoTree(repo.DefaultBranch, false, files), nil
}

// NewRepoTreeForTest builds a tree from files, for other packages' tests.
func NewRepoTreeForTest(ref string, complete bool, files []string) RepoTree {
	return newRepoTree(ref, complete, files)
}
