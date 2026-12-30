package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const dedupTestSecret = "dedup-test-secret"

// githubDedupTestRouter serves the real GitHub webhook handler with the PR
// lookup answered by lookup and the followup dispatch recorded on the
// returned channel, so no database is needed.
func githubDedupTestRouter(t *testing.T, lookup func(string) (bool, error)) (*gin.Engine, <-chan string) {
	t.Helper()
	dispatched := make(chan string, 100)
	origSecret, origLookup, origProcess := config.Config.GithubWebhookSecret, hasOpenPRResolutionForURL, processOpenPRFollowup
	config.Config.GithubWebhookSecret = dedupTestSecret
	hasOpenPRResolutionForURL = lookup
	processOpenPRFollowup = func(_ *security.RequestContext, prURL string) error {
		dispatched <- prURL
		return nil
	}
	t.Cleanup(func() {
		config.Config.GithubWebhookSecret, hasOpenPRResolutionForURL, processOpenPRFollowup = origSecret, origLookup, origProcess
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	handlePublicWebhooksApis(r, nil, nil, slog.Default())
	return r, dispatched
}

// sendGithubWebhook posts a correctly signed issue_comment delivery.
func sendGithubWebhook(r *gin.Engine, deliveryID, body string) *httptest.ResponseRecorder {
	mac := hmac.New(sha256.New, []byte(dedupTestSecret))
	mac.Write([]byte(body))
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/github", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "issue_comment")
	req.Header.Set("X-GitHub-Delivery", deliveryID)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func prCommentBody(prURL string) string {
	return fmt.Sprintf(`{
		"action": "created",
		"issue": {"html_url": %q, "number": 1, "pull_request": {"url": "https://api.github.com/repos/acme/infra/pulls/1"}},
		"comment": {"id": 1, "body": "please take another look", "user": {"login": "tester", "type": "User"}},
		"repository": {"html_url": "https://github.com/acme/infra", "full_name": "acme/infra"}
	}`, prURL)
}

// uniqueDelivery keeps delivery IDs apart across tests and reruns, since the
// dedup namespace is shared by the whole package.
func uniqueDelivery(t *testing.T) string {
	return fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
}

func requireDispatched(t *testing.T, dispatched <-chan string, prURL string) {
	t.Helper()
	select {
	case got := <-dispatched:
		require.Equal(t, prURL, got)
	case <-time.After(3 * time.Second):
		t.Fatal("the followup was never dispatched")
	}
}

func requireNotDispatched(t *testing.T, dispatched <-chan string) {
	t.Helper()
	select {
	case got := <-dispatched:
		t.Fatalf("an extra followup was dispatched for %s", got)
	case <-time.After(200 * time.Millisecond):
	}
}

func alwaysOwned(string) (bool, error) { return true, nil }

// The issue's reproduction: a signed delivery that fails to parse used to be
// marked as seen first, so resending that delivery ID was dropped as a
// duplicate. #43464
func TestGithubWebhookParseFailureLeavesDeliveryUnclaimed(t *testing.T) {
	r, dispatched := githubDedupTestRouter(t, alwaysOwned)
	delivery := uniqueDelivery(t)
	prURL := "https://github.com/acme/infra/pull/1"

	w := sendGithubWebhook(r, delivery, `{not json`)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

	w = sendGithubWebhook(r, delivery, prCommentBody(prURL))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"status":"queued"`)
	requireDispatched(t, dispatched, prURL)
}

// A failed PR lookup answers 500, which GitHub shows as a failed delivery.
// Someone redelivering it must get the followup, not "duplicate". #43464
func TestGithubWebhookFailedLookupLeavesDeliveryUnclaimed(t *testing.T) {
	dbDown := true
	r, dispatched := githubDedupTestRouter(t, func(string) (bool, error) {
		if dbDown {
			return false, errors.New("connection refused")
		}
		return true, nil
	})
	delivery := uniqueDelivery(t)
	prURL := "https://github.com/acme/infra/pull/2"

	w := sendGithubWebhook(r, delivery, prCommentBody(prURL))
	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())

	dbDown = false
	w = sendGithubWebhook(r, delivery, prCommentBody(prURL))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"status":"queued"`)
	requireDispatched(t, dispatched, prURL)
}

// A delivery that did dispatch is a duplicate the second time.
func TestGithubWebhookRepeatDeliveryIsDuplicate(t *testing.T) {
	r, dispatched := githubDedupTestRouter(t, alwaysOwned)
	delivery := uniqueDelivery(t)
	prURL := "https://github.com/acme/infra/pull/3"

	w := sendGithubWebhook(r, delivery, prCommentBody(prURL))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"status":"queued"`)
	requireDispatched(t, dispatched, prURL)

	w = sendGithubWebhook(r, delivery, prCommentBody(prURL))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"status":"duplicate"`)
	requireNotDispatched(t, dispatched)
}

// Copies of one delivery arriving together used to both pass the separate
// Get and Set and start two AI runs. Only one may dispatch. #43464
func TestGithubWebhookConcurrentCopiesDispatchOnce(t *testing.T) {
	r, dispatched := githubDedupTestRouter(t, alwaysOwned)
	delivery := uniqueDelivery(t)
	prURL := "https://github.com/acme/infra/pull/4"

	const copies = 20
	statuses := make([]string, copies)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := sendGithubWebhook(r, delivery, prCommentBody(prURL))
			statuses[i] = fmt.Sprintf("%d %s", w.Code, w.Body.String())
		}()
	}
	close(start)
	wg.Wait()

	queued, duplicate := 0, 0
	for _, s := range statuses {
		switch {
		case strings.Contains(s, `"status":"queued"`):
			queued++
		case strings.Contains(s, `"status":"duplicate"`):
			duplicate++
		default:
			t.Errorf("unexpected response: %s", s)
		}
	}
	assert.Equal(t, 1, queued, "exactly one copy may dispatch")
	assert.Equal(t, copies-1, duplicate)
	requireDispatched(t, dispatched, prURL)
	requireNotDispatched(t, dispatched)
}
