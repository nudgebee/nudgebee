package agents

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/security"
)

func TestRepoTreeHas(t *testing.T) {
	tree := newRepoTree("main", true, []string{"services/relay/pkg/mq/publish.go", "deploy/shop/values-dev.yaml", "README.md"})
	assert.True(t, tree.Has("services/relay/pkg/mq"), "a directory from the root")
	assert.True(t, tree.Has("pkg/mq"), "a directory relative to a service directory")
	assert.True(t, tree.Has("./deploy/shop/values-dev.yaml"))
	assert.True(t, tree.Has("/README.md"))
	assert.False(t, tree.Has("pkg/relay/publisher"))
	assert.False(t, tree.Has("mq/publish"), "a partial name is not a path")
	assert.False(t, RepoTree{}.Has("README.md"), "an unread tree holds nothing")
}

func TestGithubTree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/repos/example-org/shop":
			_ = json.NewEncoder(w).Encode(map[string]any{"default_branch": "trunk"})
		case "/repos/example-org/shop/git/trees/trunk":
			assert.Equal(t, "1", r.URL.Query().Get("recursive"))
			_ = json.NewEncoder(w).Encode(map[string]any{"truncated": true, "tree": []map[string]string{{"path": "cart", "type": "tree"}, {"path": "cart/main.go", "type": "blob"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	tree, err := githubTree(context.Background(), srv.URL, "example-org/shop", "tok")
	require.NoError(t, err)
	assert.Equal(t, "trunk", tree.Ref)
	assert.False(t, tree.Complete, "GitHub said it cut the list short")
	assert.True(t, tree.Has("cart/main.go"))

	_, err = githubTree(context.Background(), srv.URL, "example-org/missing", "tok")
	assert.Error(t, err, "a refusal is an error, never an empty tree")
}

func TestGitlabTreePages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/projects/group%2Fsub%2Fshop":
			_ = json.NewEncoder(w).Encode(map[string]any{"default_branch": "main"})
		case "/projects/group%2Fsub%2Fshop/repository/tree":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page < 2 {
				w.Header().Set("X-Next-Page", strconv.Itoa(page+1))
			}
			_ = json.NewEncoder(w).Encode([]map[string]string{{"path": "p" + strconv.Itoa(page) + "/a.yaml"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	tree, err := gitlabTree(context.Background(), srv.URL, "group/sub/shop", "tok")
	require.NoError(t, err)
	assert.True(t, tree.Complete)
	assert.True(t, tree.Has("p1/a.yaml"))
	assert.True(t, tree.Has("p2/a.yaml"))
}

func TestRepoTreeOfReadsInTheBackground(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	prev := repoTreeFetch
	repoTreeFetch = func(_ *security.RequestContext, _, _ string) (RepoTree, bool) {
		calls.Add(1)
		<-release
		return newRepoTree("main", true, []string{"a/b.go"}), true
	}
	t.Cleanup(func() {
		repoTreeFetch = prev
		repoTreeMu.Lock()
		repoTreeCache, repoTreeInflight = map[string]repoTreeEntry{}, map[string]bool{}
		repoTreeMu.Unlock()
	})
	ctx := security.NewRequestContextForTenantAdmin("t1")
	_, ok := RepoTreeOf(ctx, "acc", "https://github.com/example-org/shop")
	assert.False(t, ok, "not known on the first read: it is being read")
	_, ok = RepoTreeOf(ctx, "acc", "https://github.com/example-org/shop")
	assert.False(t, ok, "a read under way is not started twice")
	close(release)
	require.Eventually(t, func() bool {
		tree, ok := RepoTreeOf(ctx, "acc", "https://github.com/example-org/shop")
		return ok && tree.Has("a/b.go")
	}, 2*time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 1, calls.Load())
}

// A credential's token only goes to its own server: a bare name is read on the credential's server, and a repository
// on another server is not read at all.
func TestRepoTreeTargetStaysOnTheCredentialsServer(t *testing.T) {
	ghe := GitCredentials{Provider: "github", Url: "https://ghe.example.com", Password: "tok", AuthType: "token"}
	gitlab := GitCredentials{Provider: "gitlab", Url: "https://git.example.org", Password: "tok", AuthType: "token"}

	got, ok := repoTreeTarget(nil, []GitCredentials{ghe}, "github", "acme/app")
	require.True(t, ok)
	assert.Equal(t, repoTreeRequest{host: "ghe.example.com", path: "acme/app", provider: "github"}, got, "never api.github.com")

	_, ok = repoTreeTarget(nil, []GitCredentials{ghe}, "github", "https://github.com/acme/app")
	assert.False(t, ok, "a github.com repository is not read with an enterprise server's token")

	got, ok = repoTreeTarget(nil, []GitCredentials{ghe}, "github", "ghe.example.com/acme/app")
	require.True(t, ok)
	assert.Equal(t, "ghe.example.com", got.host, "a server named without a scheme is still the server")
	assert.Equal(t, "acme/app", got.path)

	got, ok = repoTreeTarget(nil, []GitCredentials{gitlab}, "", "https://git.example.org/group/sub/app")
	require.True(t, ok)
	assert.Equal(t, repoTreeRequest{host: "git.example.org", path: "group/sub/app", provider: "gitlab"}, got)

	_, ok = repoTreeTarget(nil, []GitCredentials{{Provider: "github", Url: "https://ghe.example.com"}}, "github", "acme/app")
	assert.False(t, ok, "a credential without a token reads nothing")
}

// A tree past its expiry is served while it is read again; a failed refresh keeps it; the cache stays bounded.
func TestRepoTreeOfServesStaleAndKeepsAGoodTree(t *testing.T) {
	prev := repoTreeFetch
	var fail atomic.Bool
	repoTreeFetch = func(_ *security.RequestContext, _, repo string) (RepoTree, bool) {
		if fail.Load() {
			return RepoTree{}, false
		}
		return newRepoTree("main", true, []string{repo + "/a.go"}), true
	}
	t.Cleanup(func() {
		repoTreeFetch = prev
		repoTreeMu.Lock()
		repoTreeCache, repoTreeInflight = map[string]repoTreeEntry{}, map[string]bool{}
		repoTreeMu.Unlock()
	})
	ctx := security.NewRequestContextForTenantAdmin("t1")
	RepoTreeOf(ctx, "acc", "r")
	require.Eventually(t, func() bool { _, ok := RepoTreeOf(ctx, "acc", "r"); return ok }, 2*time.Second, 10*time.Millisecond)

	// Expired: still served while the refresh runs, and kept when the refresh fails.
	fail.Store(true)
	repoTreeMu.Lock()
	e := repoTreeCache["acc|r"]
	e.expires = time.Now().Add(-time.Minute)
	repoTreeCache["acc|r"] = e
	repoTreeMu.Unlock()
	tree, ok := RepoTreeOf(ctx, "acc", "r")
	assert.True(t, ok)
	assert.True(t, tree.Has("r/a.go"))
	require.Eventually(t, func() bool {
		repoTreeMu.Lock()
		defer repoTreeMu.Unlock()
		e := repoTreeCache["acc|r"]
		return !repoTreeInflight["acc|r"] && e.ok && time.Now().Before(e.expires)
	}, 2*time.Second, 10*time.Millisecond)

	// Bounded: past the cap the soonest to expire go, and entries too old to serve go first.
	repoTreeMu.Lock()
	now := time.Now()
	repoTreeCache["acc|ancient"] = repoTreeEntry{ok: true, expires: now.Add(-2 * repoTreeStaleFor)}
	for i := 0; i < repoTreeMaxEntries+5; i++ {
		repoTreeCache["acc|r"+strconv.Itoa(i)] = repoTreeEntry{ok: true, expires: now.Add(time.Duration(i) * time.Second)}
	}
	pruneRepoTrees(now)
	_, ancient := repoTreeCache["acc|ancient"]
	_, soonest := repoTreeCache["acc|r0"]
	size := len(repoTreeCache)
	repoTreeMu.Unlock()
	assert.False(t, ancient)
	assert.False(t, soonest)
	assert.Equal(t, repoTreeMaxEntries, size)
}
