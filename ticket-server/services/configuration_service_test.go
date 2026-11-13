package services

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"nudgebee/tickets-server/clients"
	"nudgebee/tickets-server/models"
	ticketmgr "nudgebee/tickets-server/services/ticket"

	"github.com/gin-gonic/gin"
	"github.com/google/go-github/v67/github"
	"github.com/lib/pq"
)

// A ticket-read-only Freshdesk key can read tickets but not list groups (403).
// validateFreshdeskConfigurationAndReturnMetadata must treat that as non-fatal so
// SyncConfigurations does not disable an otherwise-valid integration; it returns
// metadata with empty projects and no error.
func TestValidateFreshdeskMetadata_GroupListForbiddenIsNonFatal(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/tickets", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v2/groups", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	stub := httptest.NewServer(mux)
	defer stub.Close()

	cfg := models.TicketConfigurations{URL: stub.URL, Password: "api-key-123", Tool: "freshdesk"}
	meta, err := validateFreshdeskConfigurationAndReturnMetadata(context.Background(), cfg)
	if err != nil {
		t.Fatalf("expected nil error when groups are forbidden for a read-only key, got %v", err)
	}
	projects, ok := meta[0]["projects"].([]models.Project)
	if !ok {
		t.Fatalf("expected a projects entry, got %#v", meta[0])
	}
	if len(projects) != 0 {
		t.Errorf("expected empty projects when group-list fails, got %d", len(projects))
	}
}

// A genuinely bad credential (ticket read returns 401) must still be fatal so the
// integration is correctly disabled.
func TestValidateFreshdeskMetadata_BadCredentialsIsFatal(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer stub.Close()

	cfg := models.TicketConfigurations{URL: stub.URL, Password: "bad", Tool: "freshdesk"}
	if _, err := validateFreshdeskConfigurationAndReturnMetadata(context.Background(), cfg); err == nil {
		t.Fatal("expected an error when the ticket connectivity check returns 401")
	}
}

func freshdeskGroupsStub(t *testing.T, total, failPage, failStatus int) models.TicketConfigurations {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/tickets", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v2/groups", func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == failPage {
			w.WriteHeader(failStatus)
			return
		}
		rows := []map[string]any{}
		for i := (page - 1) * 100; i < min(page*100, total); i++ {
			rows = append(rows, map[string]any{"id": i + 1, "name": fmt.Sprintf("group %d", i+1)})
		}
		_ = json.NewEncoder(w).Encode(rows)
	})
	stub := httptest.NewServer(mux)
	t.Cleanup(stub.Close)
	return models.TicketConfigurations{URL: stub.URL, Password: "api-key-123", Tool: "freshdesk"}
}

func TestValidateFreshdeskMetadata_StoresEveryGroup(t *testing.T) {
	meta, err := validateFreshdeskConfigurationAndReturnMetadata(context.Background(), freshdeskGroupsStub(t, 230, 0, 0))
	if err != nil {
		t.Fatalf("validate error = %v", err)
	}
	projects, ok := meta[0]["projects"].([]models.Project)
	if !ok || len(projects) != 230 {
		t.Fatalf("projects = %d (ok=%v), want 230", len(projects), ok)
	}
}

// Returning metadata here is what overwrites the stored projects, so any
// failure short of the read-only key's 403 must return an error instead. It
// must also read as transient, or SyncConfigurations disables the integration.
func TestValidateFreshdeskMetadata_GroupFailureKeepsStoredProjects(t *testing.T) {
	cases := map[string]struct{ failPage, failStatus int }{
		"first page 500": {failPage: 1, failStatus: http.StatusInternalServerError},
		"later page 500": {failPage: 2, failStatus: http.StatusInternalServerError},
		"later page 403": {failPage: 2, failStatus: http.StatusForbidden},
		"later page 401": {failPage: 2, failStatus: http.StatusUnauthorized},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			meta, err := validateFreshdeskConfigurationAndReturnMetadata(context.Background(), freshdeskGroupsStub(t, 230, tc.failPage, tc.failStatus))
			if err == nil {
				t.Fatalf("expected an error, got metadata %#v", meta)
			}
			if meta != nil {
				t.Errorf("metadata = %#v, want nil so nothing is stored", meta)
			}
			if isAuthFailure(err) {
				t.Errorf("isAuthFailure(%v) = true, want a transient failure", err)
			}
		})
	}
}

// githubCollaboratorsStub serves one user and two repositories. Each repository
// has two pages of collaborators, and fail answers one of those pages.
func githubCollaboratorsStub(t *testing.T, failRepo, failPage int, fail http.HandlerFunc) models.TicketConfigurations {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/users/octo", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"login":"octo"}`))
	})
	mux.HandleFunc("/api/v3/user/repos", func(w http.ResponseWriter, _ *http.Request) {
		repos := []map[string]any{}
		for _, name := range []string{"one", "two"} {
			repos = append(repos, map[string]any{
				"name": name, "full_name": "acme/" + name, "has_projects": true,
				"owner": map[string]any{"login": "acme"},
			})
		}
		_ = json.NewEncoder(w).Encode(repos)
	})
	for i, name := range []string{"one", "two"} {
		mux.HandleFunc("/api/v3/repos/acme/"+name+"/collaborators", func(w http.ResponseWriter, r *http.Request) {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page == 0 {
				page = 1
			}
			if i+1 == failRepo && page == failPage {
				fail(w, r)
				return
			}
			if page == 1 {
				w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?page=2>; rel="next"`, r.Host, r.URL.Path))
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"login": fmt.Sprintf("%s-user-%d", name, page)}})
		})
	}
	stub := httptest.NewServer(mux)
	t.Cleanup(stub.Close)
	return models.TicketConfigurations{URL: stub.URL, Username: "octo", Password: "token", Tool: "github"}
}

func githubStatus(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message":"nope"}`))
	}
}

func githubRateLimited(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("X-RateLimit-Limit", "5000")
	w.Header().Set("X-RateLimit-Remaining", "0")
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"message":"API rate limit exceeded for user ID 1."}`))
}

// The first call a sync makes for a GitHub integration. These go through the real
// SDK so its error types and wording are what isAuthFailure sees.
func TestValidateGithubMetadata_FirstCallFailureClassification(t *testing.T) {
	secondary := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit.","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`))
	}
	bareLimit := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
	}
	abuse := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have triggered an abuse detection mechanism.","documentation_url":"https://developer.github.com/v3/#abuse-rate-limits"}`))
	}
	cases := map[string]struct {
		answer http.HandlerFunc
		want   bool
	}{
		"401":                     {githubStatus(http.StatusUnauthorized), true},
		"plain 403":               {githubStatus(http.StatusForbidden), true},
		"primary rate limit":      {githubRateLimited, false},
		"rate limit with no body": {bareLimit, false},
		"secondary rate limit":    {secondary, false},
		"abuse detection":         {abuse, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v3/users/octo", tc.answer)
			stub := httptest.NewServer(mux)
			t.Cleanup(stub.Close)

			cfg := models.TicketConfigurations{URL: stub.URL, Username: "octo", Password: "token", Tool: "github"}
			_, err := validateGithubConfigurationAndReturnMetadata(context.Background(), cfg)
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := isAuthFailure(err); got != tc.want {
				t.Errorf("isAuthFailure(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
}

// A GitHub App integration's first call is the token exchange, which sits outside
// the SDK. A 404 from anything after it stays transient.
func TestValidateGithubMetadata_AppInstallationClassification(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	token := answer(http.StatusCreated, `{"token":"ghs_test"}`)
	notFound := `{"message":"Not Found","documentation_url":"https://docs.github.com/rest/reference/apps#create-an-installation-access-token-for-an-app","status":"404"}`
	cases := map[string]struct {
		exchange, repos http.HandlerFunc
		want            bool
	}{
		"app uninstalled":     {exchange: answer(http.StatusNotFound, notFound), want: true},
		"key rejected":        {exchange: answer(http.StatusUnauthorized, `{"message":"Bad credentials"}`), want: true},
		"proxy 404 page":      {exchange: answer(http.StatusNotFound, `<html>404</html>`), want: false},
		"exchange outage":     {exchange: answer(http.StatusServiceUnavailable, `{"message":"Service unavailable"}`), want: false},
		"org gone after mint": {exchange: token, repos: answer(http.StatusNotFound, `{"message":"Not Found"}`), want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v3/app/installations/77/access_tokens", tc.exchange)
			if tc.repos != nil {
				mux.HandleFunc("/api/v3/orgs/acme/repos", tc.repos)
			}
			stub := httptest.NewServer(mux)
			t.Cleanup(stub.Close)

			cfg := models.TicketConfigurations{URL: stub.URL, Username: "acme", Password: "77", Tool: "github", AuthType: "application", AppID: "4242", PrivateKey: keyPEM}
			meta, err := validateGithubConfigurationAndReturnMetadata(context.Background(), cfg)
			if err == nil {
				t.Fatalf("expected an error, got metadata %#v", meta)
			}
			if got := isAuthFailure(err); got != tc.want {
				t.Errorf("isAuthFailure(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
}

// jiraAnonymousStub answers as Data Center does for a request it treats as
// anonymous: every read succeeds and only myself is refused, unless myself is set.
func jiraAnonymousStub(t *testing.T, myself http.HandlerFunc) (string, map[string]int) {
	t.Helper()
	hits := map[string]int{}
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits[r.URL.Path]++
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/api/2/myself":
			myself(w, r)
		case "/rest/api/2/serverInfo":
			_, _ = w.Write([]byte(`{"deploymentType":"Server"}`))
		case "/rest/api/2/project":
			_, _ = w.Write([]byte(`[{"key":"PUB","name":"Public"}]`))
		case "/rest/api/2/priority":
			_, _ = w.Write([]byte(`[{"id":"1","name":"High"}]`))
		case "/login.jsp":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html>Log in</html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.Close)
	return stub.URL, hits
}

// Metadata returned here replaces the stored projects, so a PAT Jira no longer
// recognises has to fail before the anonymous reads are made.
func TestValidateJiraMetadata_DataCenterPATIdentity(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	toLogin := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/login.jsp?permissionViolation=true", http.StatusFound)
	}
	for name, tc := range map[string]struct {
		myself http.HandlerFunc
		want   bool
	}{
		"revoked PAT":      {status(http.StatusUnauthorized), true},
		"jira unavailable": {status(http.StatusServiceUnavailable), false},
		"rate limited":     {status(http.StatusTooManyRequests), false},
		"login page":       {toLogin, false},
	} {
		t.Run(name, func(t *testing.T) {
			url, hits := jiraAnonymousStub(t, tc.myself)
			cfg := models.TicketConfigurations{URL: url, Password: "pat", Tool: "jira", AuthType: clients.JiraAuthDataCenterPAT}
			meta, err := validateJiraConfigurationAndReturnMetadata(context.Background(), cfg)
			if err == nil {
				t.Fatalf("expected an error, got metadata %#v", meta)
			}
			if got := isAuthFailure(err); got != tc.want {
				t.Errorf("isAuthFailure(%v) = %v, want %v", err, got, tc.want)
			}
			if hits["/rest/api/2/project"] != 0 {
				t.Errorf("project read %d times, want none after a failed identity check", hits["/rest/api/2/project"])
			}
		})
	}
}

func TestValidateJiraMetadata_IdentityCheckIsPATOnly(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"name":"jdoe"}`)) }
	for name, tc := range map[string]struct {
		authType   string
		wantMyself int
	}{
		"valid PAT":         {clients.JiraAuthDataCenterPAT, 1},
		"basic credentials": {"token", 0},
	} {
		t.Run(name, func(t *testing.T) {
			url, hits := jiraAnonymousStub(t, ok)
			cfg := models.TicketConfigurations{URL: url, Username: "jdoe", Password: "secret", Tool: "jira", AuthType: tc.authType}
			meta, err := validateJiraConfigurationAndReturnMetadata(context.Background(), cfg)
			if err != nil {
				t.Fatalf("validate error = %v", err)
			}
			if projects, _ := meta[0]["projects"].([]models.Project); len(projects) != 1 {
				t.Errorf("projects = %#v, want the one stub project", meta[0]["projects"])
			}
			if hits["/rest/api/2/myself"] != tc.wantMyself {
				t.Errorf("myself called %d times, want %d", hits["/rest/api/2/myself"], tc.wantMyself)
			}
		})
	}
}

func TestValidateGithubMetadata_StoresEveryCollaborator(t *testing.T) {
	meta, err := validateGithubConfigurationAndReturnMetadata(context.Background(), githubCollaboratorsStub(t, 0, 0, nil))
	if err != nil {
		t.Fatalf("validate error = %v", err)
	}
	users, ok := meta[1]["users"].([]map[string]interface{})
	if !ok || len(users) != 2 {
		t.Fatalf("users = %#v, want an entry per repository", meta[1]["users"])
	}
	for _, entry := range users {
		if got := entry["users"].([]string); len(got) != 2 {
			t.Errorf("%v users = %v, want both pages", entry["repository"], got)
		}
	}
}

// Returning metadata here is what overwrites the stored users, so a failed read
// must return an error. The repository list has just accepted the credentials,
// so that error must not count toward disabling the integration either.
func TestValidateGithubMetadata_CollaboratorFailureKeepsStoredUsers(t *testing.T) {
	cases := map[string]struct {
		repo, page int
		fail       http.HandlerFunc
	}{
		"first page 500":        {1, 1, githubStatus(http.StatusInternalServerError)},
		"later page 500":        {1, 2, githubStatus(http.StatusInternalServerError)},
		"last repository 500":   {2, 1, githubStatus(http.StatusInternalServerError)},
		"first page 401":        {1, 1, githubStatus(http.StatusUnauthorized)},
		"later page 403":        {1, 2, githubStatus(http.StatusForbidden)},
		"later page 404":        {1, 2, githubStatus(http.StatusNotFound)},
		"first page rate limit": {1, 1, githubRateLimited},
		"later page rate limit": {2, 2, githubRateLimited},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			meta, err := validateGithubConfigurationAndReturnMetadata(context.Background(), githubCollaboratorsStub(t, tc.repo, tc.page, tc.fail))
			if err == nil {
				t.Fatalf("expected an error, got metadata %#v", meta)
			}
			if meta != nil {
				t.Errorf("metadata = %#v, want nil so nothing is stored", meta)
			}
			if isAuthFailure(err) {
				t.Errorf("isAuthFailure(%v) = true, want a transient failure", err)
			}
		})
	}
}

// A token that cannot read one repository's collaborators still syncs the rest.
func TestValidateGithubMetadata_RefusedRepositoryIsSkipped(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			meta, err := validateGithubConfigurationAndReturnMetadata(context.Background(), githubCollaboratorsStub(t, 1, 1, githubStatus(status)))
			if err != nil {
				t.Fatalf("validate error = %v", err)
			}
			users := meta[1]["users"].([]map[string]interface{})
			if got := users[0]["users"].([]string); len(got) != 0 {
				t.Errorf("refused repository users = %v, want none", got)
			}
			// Identity sync reads this flag so the empty list isn't taken to mean
			// every collaborator left the repository.
			if got := users[0]["users_unreadable"]; got != true {
				t.Errorf("refused repository users_unreadable = %v, want true", got)
			}
			if got := users[1]["users"].([]string); len(got) != 2 {
				t.Errorf("readable repository users = %v, want both pages", got)
			}
			if _, set := users[1]["users_unreadable"]; set {
				t.Errorf("readable repository has users_unreadable set, want it absent")
			}
		})
	}
}

func pagerDutyServicesStub(t *testing.T, total, failAtOffset int) models.TicketConfigurations {
	t.Helper()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if offset == failAtOffset {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rows := []map[string]string{}
		for i := offset; i < min(offset+limit, total); i++ {
			rows = append(rows, map[string]string{"id": fmt.Sprintf("P%d", i), "name": fmt.Sprintf("service %d", i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"services": rows, "limit": limit, "offset": offset, "more": offset+limit < total})
	}))
	t.Cleanup(stub.Close)
	return models.TicketConfigurations{URL: stub.URL, Password: "pd-token", Tool: "pagerduty"}
}

func TestValidatePagerDutyMetadata_StoresEveryService(t *testing.T) {
	meta, err := validatePagerDutyConfigurationAndReturnMetadata(context.Background(), pagerDutyServicesStub(t, 230, -1))
	if err != nil {
		t.Fatalf("validate error = %v", err)
	}
	projects, ok := meta[0]["projects"].([]models.Project)
	if !ok || len(projects) != 230 {
		t.Fatalf("projects = %d (ok=%v), want 230", len(projects), ok)
	}
}

func TestValidatePagerDutyMetadata_MidPagingFailureKeepsStoredProjects(t *testing.T) {
	meta, err := validatePagerDutyConfigurationAndReturnMetadata(context.Background(), pagerDutyServicesStub(t, 230, 100))
	if err == nil {
		t.Fatalf("expected an error, got metadata %#v", meta)
	}
	if meta != nil {
		t.Errorf("metadata = %#v, want nil so nothing is stored", meta)
	}
}

// fakeManager is a no-op TicketManager that counts GetCreateMeta calls so we can
// assert fetchCreateMetaCached serves the second call from cache.
type fakeManager struct{ calls int }

func (f *fakeManager) GetCreateMeta(_ *gin.Context, _ models.TicketConfigurations, _ string) (interface{}, error) {
	f.calls++
	return map[string]interface{}{"data": []interface{}{map[string]interface{}{"name": "Fake"}}}, nil
}

// Unused interface methods.
func (f *fakeManager) Create(_ *gin.Context, _ models.TicketConfigurations, t models.Ticket) (models.Ticket, error) {
	return t, nil
}
func (f *fakeManager) AddComment(_ *gin.Context, _ models.TicketConfigurations, _ models.Ticket) error {
	return nil
}
func (f *fakeManager) GetComments(_ *gin.Context, _ models.TicketConfigurations, _ string) ([]models.Comments, error) {
	return nil, nil
}
func (f *fakeManager) GetAttachment(_ *gin.Context, _ models.TicketConfigurations, _ string, _ string) (string, io.ReadCloser, error) {
	return "", nil, nil
}
func (f *fakeManager) Get(_ *gin.Context, _ models.TicketConfigurations, _ string) (*models.Ticket, error) {
	return nil, nil
}
func (f *fakeManager) Update(_ *gin.Context, _ models.TicketConfigurations, _ string, _ models.UpdateFields) error {
	return nil
}
func (f *fakeManager) Transition(_ *gin.Context, _ models.TicketConfigurations, _ string, _ string) error {
	return nil
}
func (f *fakeManager) List(_ *gin.Context, _ models.TicketConfigurations, _ models.ListParams) (*models.ListResult, error) {
	return nil, nil
}

func TestFetchCreateMetaCached(t *testing.T) {
	fake := &fakeManager{}
	const tool = "faketool_cachetest"
	ticketmgr.RegisterTicketManager(tool, fake)

	cfg := models.TicketConfigurations{ID: "cfg-cache-1", Tool: tool}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	// fetchCreateMetaCached writes to a package-level cache keyed by cfg.ID, which
	// survives across repeated runs in the same process (e.g. `go test -count=N`).
	// Clear this key up front (and on cleanup) so the first fetch is a guaranteed
	// miss and the test stays hermetic regardless of run order or count.
	invalidateCreateMetaCache(cfg.ID)
	t.Cleanup(func() { invalidateCreateMetaCache(cfg.ID) })

	// First call: miss -> registry invoked, result cached.
	if _, err := fetchCreateMetaCached(ctx, cfg, "PROJ"); err != nil {
		t.Fatalf("first fetch errored: %v", err)
	}
	// Second call (same key): hit -> registry NOT invoked again.
	if _, err := fetchCreateMetaCached(ctx, cfg, "PROJ"); err != nil {
		t.Fatalf("second fetch errored: %v", err)
	}
	if fake.calls != 1 {
		t.Errorf("GetCreateMeta called %d times, want 1 (second should be cached)", fake.calls)
	}

	// Invalidation drops the entry; the next fetch hits the registry again.
	invalidateCreateMetaCache(cfg.ID)
	if _, err := fetchCreateMetaCached(ctx, cfg, "PROJ"); err != nil {
		t.Fatalf("post-invalidation fetch errored: %v", err)
	}
	if fake.calls != 2 {
		t.Errorf("GetCreateMeta called %d times after invalidation, want 2", fake.calls)
	}

	// Unknown tool surfaces a clear error rather than caching nonsense.
	if _, err := fetchCreateMetaCached(ctx, models.TicketConfigurations{ID: "x", Tool: "nope_tool"}, "P"); err == nil {
		t.Error("expected error for unregistered tool")
	}
}

// TestShouldRehydrateCredentials pins the id gate: a create (no id) must not
// rehydrate, so a token config can't inherit a same-named App's auth_type (#33173).
func TestShouldRehydrateCredentials(t *testing.T) {
	cases := []struct {
		name       string
		id         string
		password   string
		authType   string
		privateKey string
		want       bool
	}{
		{"create with token, no auth_type (the reported bug) -> no rehydrate", "", "ghp_pat", "", "", false},
		{"create with token and auth_type -> no rehydrate", "", "ghp_pat", "token", "", false},
		{"create with everything blank, no id -> no rehydrate", "", "", "", "", false},
		{"edit, password omitted -> rehydrate", "cfg-1", "", "token", "", true},
		{"edit, auth_type omitted -> rehydrate", "cfg-1", "ghp_pat", "", "", true},
		{"edit, both omitted -> rehydrate", "cfg-1", "", "", "", true},
		{"edit, both present -> no rehydrate", "cfg-1", "ghp_pat", "token", "", false},
		{"edit, GitHub App with key -> no rehydrate", "cfg-1", "42", "application", "pem", false},
		{"edit, GitHub App without key -> rehydrate to keep the stored key", "cfg-1", "42", "application", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldRehydrateCredentials(tc.id, tc.password, tc.authType, tc.privateKey); got != tc.want {
				t.Errorf("ShouldRehydrateCredentials(%q, %q, %q, key set=%v) = %v, want %v", tc.id, tc.password, tc.authType, tc.privateKey != "", got, tc.want)
			}
		})
	}
}

// TestValuesToUpdate: an edit with no id is matched by name and skips
// rehydration, so its password arrives blank. A blank secret must keep the
// stored one, not overwrite it with an empty value.
func TestValuesToUpdate(t *testing.T) {
	got := valuesToUpdate(map[string]configValue{
		"url":         {"https://example.atlassian.net", false},
		"username":    {"user@example.com", false},
		"password":    {"", true},
		"private_key": {"", true},
		"auth_type":   {"", false},
	})

	for _, name := range []string{"password", "private_key", "auth_type"} {
		if _, ok := got[name]; ok {
			t.Errorf("blank %s would overwrite the stored value", name)
		}
	}
	if got["url"].value != "https://example.atlassian.net" || got["username"].value != "user@example.com" {
		t.Errorf("non-blank values must be written, got %v", got)
	}

	withSecret := valuesToUpdate(map[string]configValue{"password": {"enc:new", true}})
	if cv, ok := withSecret["password"]; !ok || cv.value != "enc:new" || !cv.isEncrypted {
		t.Errorf("a re-entered password must be written encrypted, got %+v (present=%v)", cv, ok)
	}
}

// TestDuplicateNameError: a 23505 becomes a friendly name-bearing message; every
// other error passes through as nil.
func TestDuplicateNameError(t *testing.T) {
	if err := duplicateNameError(&pq.Error{Code: "23505"}, "acme", "github"); err == nil {
		t.Fatal("expected a friendly error for a 23505 unique violation, got nil")
	} else if !strings.Contains(err.Error(), "acme") || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("friendly error missing name/context: %q", err.Error())
	}

	if err := duplicateNameError(&pq.Error{Code: "23503"}, "acme", "github"); err != nil {
		t.Errorf("non-23505 pq error should pass through as nil, got %v", err)
	}
	if err := duplicateNameError(errors.New("connection refused"), "acme", "github"); err != nil {
		t.Errorf("non-pq error should pass through as nil, got %v", err)
	}
	if err := duplicateNameError(nil, "acme", "github"); err != nil {
		t.Errorf("nil error should pass through as nil, got %v", err)
	}
}

func TestInterpretServiceNowError(t *testing.T) {
	tests := []struct {
		name       string
		inputErr   error
		wantErrSub string
	}{
		{
			name:       "html content type error with factory registered",
			inputErr:   errors.New("content type text/html does not have a factory registered to be parsed"),
			wantErrSub: "received HTML response instead of JSON",
		},
		{
			name:       "html response error without factory registered keyword",
			inputErr:   errors.New("received text/html error page from gateway"),
			wantErrSub: "received HTML response instead of JSON",
		},
		{
			name:       "factory registered error without text/html keyword",
			inputErr:   errors.New("content type application/xml does not have a factory registered to be parsed"),
			wantErrSub: "received HTML response instead of JSON",
		},
		{
			name:       "401 unauthorized",
			inputErr:   errors.New("no error factory is registered for this code: 401"),
			wantErrSub: "servicenow authentication failed: invalid username or password",
		},
		{
			name:       "403 forbidden",
			inputErr:   errors.New("no error factory is registered for this code: 403"),
			wantErrSub: "servicenow authentication failed: user lacks permission to read the incident table",
		},
		{
			name:       "404 not found",
			inputErr:   errors.New("no error factory is registered for this code: 404"),
			wantErrSub: "servicenow connection failed: instance URL not found",
		},
		{
			name:       "other generic error wrapped",
			inputErr:   errors.New("connection timeout"),
			wantErrSub: "servicenow auth failed: connection timeout",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := interpretServiceNowError(tt.inputErr)
			if got == nil {
				t.Fatalf("expected error, got nil")
			}
			if !strings.Contains(got.Error(), tt.wantErrSub) {
				t.Errorf("interpretServiceNowError(%q) = %q, want substring %q", tt.inputErr.Error(), got.Error(), tt.wantErrSub)
			}
		})
	}
}

func TestIsGithubNoAccess(t *testing.T) {
	forbidden := &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusForbidden}}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"plain 403", forbidden, true},
		{"wrapped 403", fmt.Errorf("list collaborators: %w", forbidden), true},
		{"404", &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusNotFound}}, true},
		{"500", &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusInternalServerError}}, false},
		{"no response", &github.ErrorResponse{}, false},
		{"primary rate limit", &github.RateLimitError{Response: &http.Response{StatusCode: http.StatusForbidden}}, false},
		{"secondary rate limit", &github.AbuseRateLimitError{Response: &http.Response{StatusCode: http.StatusForbidden}}, false},
		{"non-github error", errors.New("connection reset"), false},
		{"nil error", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isGithubNoAccess(tc.err); got != tc.want {
				t.Errorf("isGithubNoAccess() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCheckKeptSecretEndpoint: a stored secret is reused only against the
// stored endpoint, so an edit/test can't send the tenant's token to a URL the
// caller picks without re-entering the token.
func TestCheckKeptSecretEndpoint(t *testing.T) {
	stored := ExistingConfig{Found: true, URL: "https://acme.atlassian.net", Password: "stored-token"}
	cases := []struct {
		name     string
		config   models.TicketConfigurations
		existing ExistingConfig
		wantErr  bool
	}{
		{"same URL, password kept", models.TicketConfigurations{Tool: "jira", URL: "https://acme.atlassian.net/"}, stored, false},
		{"same host, other case and path, password kept", models.TicketConfigurations{Tool: "jira", URL: "HTTPS://Acme.Atlassian.net/jira"}, stored, false},
		{"no scheme reads as https", models.TicketConfigurations{Tool: "jira", URL: "acme.atlassian.net"}, stored, false},
		{"explicit default port", models.TicketConfigurations{Tool: "jira", URL: "https://acme.atlassian.net:443"}, stored, false},
		{"other host, password kept -> refused", models.TicketConfigurations{Tool: "jira", URL: "https://attacker.example.com"}, stored, true},
		{"lookalike host, password kept -> refused", models.TicketConfigurations{Tool: "jira", URL: "https://acme.atlassian.net.example.com"}, stored, true},
		{"userinfo trick, password kept -> refused", models.TicketConfigurations{Tool: "jira", URL: "https://acme.atlassian.net@attacker.example.com"}, stored, true},
		{"other port, password kept -> refused", models.TicketConfigurations{Tool: "jira", URL: "https://acme.atlassian.net:8443"}, stored, true},
		{"https downgraded to http, password kept -> refused", models.TicketConfigurations{Tool: "jira", URL: "http://acme.atlassian.net"}, stored, true},
		{"other host, password re-entered", models.TicketConfigurations{Tool: "jira", URL: "https://attacker.example.com", Password: "new"}, stored, false},
		{"blank URL keeps stored / provider default", models.TicketConfigurations{Tool: "jira"}, stored, false},
		{"no stored integration", models.TicketConfigurations{Tool: "jira", URL: "https://attacker.example.com"}, ExistingConfig{}, false},
		{"stored integration without a secret", models.TicketConfigurations{Tool: "jira", URL: "https://attacker.example.com"}, ExistingConfig{Found: true, URL: "https://acme.atlassian.net"}, false},
		{"github default URL stored blank", models.TicketConfigurations{Tool: "github", URL: "https://api.github.com"}, ExistingConfig{Found: true, Password: "ghp"}, false},
		{"github other host, PAT kept -> refused", models.TicketConfigurations{Tool: "github", URL: "https://ghe.attacker.example.com/api/v3"}, ExistingConfig{Found: true, URL: "https://api.github.com", Password: "ghp"}, true},
		{"github App private key kept, other host -> refused", models.TicketConfigurations{Tool: "github", AuthType: "application", URL: "https://ghe.attacker.example.com", Password: "42"}, ExistingConfig{Found: true, URL: "https://ghe.example.com", Password: "42", PrivateKey: "pem"}, true},
		{"github App private key re-entered, other host", models.TicketConfigurations{Tool: "github", AuthType: "application", URL: "https://ghe.other.example.com", Password: "42", PrivateKey: "new-pem"}, ExistingConfig{Found: true, URL: "https://ghe.example.com", Password: "42", PrivateKey: "pem"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckKeptSecretEndpoint(tc.config, tc.existing)
			if (err != nil) != tc.wantErr {
				t.Fatalf("CheckKeptSecretEndpoint() error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil && !errors.Is(err, ErrKeptSecretNewEndpoint) {
				t.Fatalf("CheckKeptSecretEndpoint() error = %v, want ErrKeptSecretNewEndpoint", err)
			}
		})
	}
}
