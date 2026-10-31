package tools

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireBrowser skips when no browser can start here, so the suite stays green on
// machines without Chrome.
func requireBrowser(t *testing.T, allow func(string) error) *crawlPage {
	t.Helper()
	found := false
	for _, name := range []string{"headless-shell", "chromium", "google-chrome", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"} {
		if _, err := exec.LookPath(name); err == nil {
			found = true
		}
	}
	if !found {
		t.Skip("no Chrome available")
	}
	page, closeBrowser, err := openCrawlPage("test-agent", crawlViewport{Width: 1366, Height: 768}, allow, func(string, error) {})
	require.NoError(t, err)
	t.Cleanup(closeBrowser)
	return page
}

func allowAll(string) error { return nil }

func TestCrawlPageReturnsStatusOfFinalDocument(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			http.Error(w, "gone", http.StatusNotFound)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			_, _ = fmt.Fprint(w, "<html><body>fine</body></html>")
		}
	}))
	defer srv.Close()
	page := requireBrowser(t, allowAll)

	status, err := page.navigate(srv.URL + "/missing")
	require.NoError(t, err)
	assert.EqualValues(t, http.StatusNotFound, status)

	status, err = page.navigate(srv.URL + "/redirect")
	require.NoError(t, err)
	assert.EqualValues(t, http.StatusOK, status)
}

func TestCrawlPageExtractsRenderedContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<!DOCTYPE html><html><body><script>
			document.body.insertAdjacentHTML('beforeend', '<article>' + navigator.userAgent + '/' + navigator.webdriver + '/' + Intl.DateTimeFormat().resolvedOptions().timeZone + '</article>');
		</script></body></html>`)
	}))
	defer srv.Close()
	page := requireBrowser(t, allowAll)

	_, err := page.navigate(srv.URL)
	require.NoError(t, err)

	text, err := page.selectorText("article")
	require.NoError(t, err)
	assert.Equal(t, "test-agent/undefined/America/New_York", text)

	missing, err := page.selectorText("main")
	require.NoError(t, err)
	assert.Empty(t, missing)

	body, err := page.bodyText()
	require.NoError(t, err)
	assert.Contains(t, body, "test-agent")

	html, err := page.html()
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(html, "<!DOCTYPE html>"), html)
}

// Cross-site iframes are the case that only works with site isolation off: 127.0.0.1 and
// localhost are different sites, and the iframe and its children must still be checked.
func TestCrawlPageBlocksEveryPathToARestrictedHost(t *testing.T) {
	var restrictedHits, allowedHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "localhost") {
			restrictedHits.Add(1)
			return
		}
		u, _ := url.Parse(srv.URL)
		restricted := "http://localhost:" + u.Port()
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, restricted+"/via-redirect", http.StatusFound)
		case "/allowed.png":
			allowedHits.Add(1)
		case "/worker.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = fmt.Fprintf(w, `fetch(%q).finally(() => postMessage('done'));`, restricted+"/via-worker")
		default:
			_, _ = fmt.Fprintf(w, `<html><body>
				<img src="/allowed.png">
				<img src="%[1]s/via-img">
				<iframe src="%[1]s/via-iframe"></iframe>
				<iframe src="/redirect"></iframe>
				<script>
					fetch(%[1]q + '/via-fetch').catch(() => {});
					new Image().src = %[1]q + '/via-js-img';
					new Worker('/worker.js');
				</script>
			</body></html>`, restricted)
		}
	}))
	defer srv.Close()

	page := requireBrowser(t, func(reqURL string) error {
		if strings.Contains(reqURL, "//localhost:") {
			return errors.New("restricted")
		}
		return nil
	})

	_, err := page.navigate(srv.URL)
	require.NoError(t, err)
	// Give late subresources and the worker time to attempt their requests.
	time.Sleep(1500 * time.Millisecond)

	assert.EqualValues(t, 0, restrictedHits.Load(), "a request reached the restricted host")
	assert.EqualValues(t, 1, allowedHits.Load(), "allowed subresources must still load")
}

func TestCrawlPageRedirectToRestrictedHostFails(t *testing.T) {
	var restrictedHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "localhost") {
			restrictedHits.Add(1)
			return
		}
		u, _ := url.Parse(srv.URL)
		http.Redirect(w, r, "http://localhost:"+u.Port()+"/secret", http.StatusFound)
	}))
	defer srv.Close()

	page := requireBrowser(t, func(reqURL string) error {
		if strings.Contains(reqURL, "//localhost:") {
			return errors.New("restricted")
		}
		return nil
	})

	_, err := page.navigate(srv.URL)
	assert.Error(t, err)
	assert.EqualValues(t, 0, restrictedHits.Load())
}
