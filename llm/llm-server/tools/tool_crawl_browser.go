package tools

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

const (
	crawlNavigationTimeout = 30 * time.Second
	crawlSelectorTimeout   = 5 * time.Second
	crawlBodyTimeout       = 30 * time.Second
)

// crawlInitScript hides the automation signals that bot detection looks for.
const crawlInitScript = `
	Object.defineProperty(navigator, 'webdriver', {get: () => undefined});

	// Spoof navigator.plugins
	Object.defineProperty(navigator, 'plugins', {
		get: () => [
			{ name: 'Chrome PDF Plugin', filename: 'internal-pdf-viewer', description: 'Portable Document Format' },
			{ name: 'Chrome PDF Viewer', filename: 'mhjfbmdgcfjbbpaeojofohoefgiehjai', description: '' },
			{ name: 'Native Client', filename: 'internal-nacl-plugin', description: '' },
		],
	});

	// Spoof navigator.permissions
	const originalQuery = window.navigator.permissions.query;
	window.navigator.permissions.query = (parameters) => (
		parameters.name === 'notifications'
			? Promise.resolve({ state: Notification.permission })
			: originalQuery(parameters)
	);

	// Spoof WebGL renderer
	try {
		const getParameter = WebGLRenderingContext.prototype.getParameter;
		WebGLRenderingContext.prototype.getParameter = function(parameter) {
			if (parameter === 37445) { // VENDOR
				return 'Intel Open Source Technology Center';
			}
			if (parameter === 37446) { // RENDERER
				return 'Mesa DRI Intel(R) Ivybridge Mobile';
			}
			return getParameter.apply(this, arguments);
		};
	} catch (e) {}
`

// crawlPage is one tab in a headless browser started for a single crawl.
type crawlPage struct {
	ctx context.Context
}

// crawlBrowserOptions returns the Chrome flags for a crawl. no-sandbox is needed because
// the container runs as an arbitrary non-root UID without user namespaces, and
// disable-dev-shm-usage because /dev/shm is small in pods.
//
// Site isolation stays off for SSRF safety: it moves cross-site iframes into their own
// targets, where the Fetch interception on the page target can't see their requests.
func crawlBrowserOptions() []chromedp.ExecAllocatorOption {
	return append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.NoSandbox,
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("disable-infobars", true),
		chromedp.Flag("disable-popup-blocking", true),
		chromedp.Flag("disable-notifications", true),
		chromedp.Flag("disable-site-isolation-trials", true),
		chromedp.Flag("disable-features", "IsolateOrigins,site-per-process,Translate,BlinkGenPropertyTrees"),
	)
}

// openCrawlPage starts a browser and returns a page that checks every request against
// validate, and the func that stops the browser. A launch failure is returned as an
// error so the caller can fall back to another crawler.
//
// SSRF defense-in-depth: the caller only validates the entry URL. The browser follows
// redirects and loads subresources (iframes, images, fetch/XHR), any of which could
// resolve to an internal IP. Every request from this page is paused and validated before
// the browser fetches it, and a request that nothing answers stays paused, so this fails
// closed. Requests from other targets are not covered: popups, shared workers and service
// workers have their own targets and reach the network without this check.
// Results are cached per host (within this crawl) so we don't hammer the DNS resolver on
// pages with hundreds of subresources.
func openCrawlPage(userAgent string, viewport crawlViewport, validate func(string) error, onBlocked func(string, error)) (*crawlPage, func(), error) {
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), crawlBrowserOptions()...)
	ctx, cancelCtx := chromedp.NewContext(allocCtx)
	closeBrowser := func() {
		cancelCtx()
		cancelAlloc()
	}

	// The first run starts the browser, and its context must have no timeout.
	if err := chromedp.Do(ctx); err != nil {
		closeBrowser()
		return nil, nil, err
	}

	var hostCheckMu sync.Mutex
	hostCheckCache := make(map[string]bool)
	allowed := func(reqURL string) bool {
		u, err := url.Parse(reqURL)
		if err != nil {
			onBlocked(reqURL, err)
			return false
		}
		host := u.Hostname()
		hostCheckMu.Lock()
		cached, seen := hostCheckCache[host]
		hostCheckMu.Unlock()
		if seen {
			if !cached {
				onBlocked(reqURL, fmt.Errorf("host %q already blocked", host))
			}
			return cached
		}
		err = validate(reqURL)
		hostCheckMu.Lock()
		hostCheckCache[host] = err == nil
		hostCheckMu.Unlock()
		if err != nil {
			onBlocked(reqURL, err)
			return false
		}
		return true
	}

	// Subscribe before Fetch.enable so that no paused request is missed.
	paused := chromedp.Events(ctx, fetch.RequestPaused)
	go func() {
		for ev, err := range paused {
			if err != nil {
				return
			}
			// Answer outside the loop: validation does a DNS lookup, and the browser
			// loads subresources in parallel.
			go func() {
				_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
					var callErr error
					if allowed(ev.Request.URL) {
						_, callErr = cdp.Call(ctx, t, fetch.ContinueRequest, fetch.ContinueRequestParams{RequestID: ev.RequestID})
					} else {
						_, callErr = cdp.Call(ctx, t, fetch.FailRequest, fetch.FailRequestParams{RequestID: ev.RequestID, ErrorReason: network.ErrorReasonAddressUnreachable})
					}
					return callErr
				}))
			}()
		}
	}()

	setup := chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		if _, err := cdp.Call(ctx, t, fetch.Enable, fetch.EnableParams{}); err != nil {
			return fmt.Errorf("unable to install SSRF interception: %w", err)
		}
		if _, err := cdp.Call(ctx, t, page.SetBypassCSP, page.SetBypassCSPParams{Enabled: true}); err != nil {
			return err
		}
		if _, err := cdp.Call(ctx, t, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{UserAgent: userAgent, AcceptLanguage: "en-US"}); err != nil {
			return err
		}
		if _, err := cdp.Call(ctx, t, emulation.SetLocaleOverride, emulation.SetLocaleOverrideParams{Locale: "en_US"}); err != nil {
			return err
		}
		if _, err := cdp.Call(ctx, t, emulation.SetTimezoneOverride, emulation.SetTimezoneOverrideParams{TimezoneID: "America/New_York"}); err != nil {
			return err
		}
		_, err := cdp.Call(ctx, t, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: crawlInitScript})
		return err
	})
	if err := chromedp.Do(ctx, setup, chromedp.EmulateViewport(viewport.Width, viewport.Height)); err != nil {
		closeBrowser()
		return nil, nil, fmt.Errorf("crawl: unable to set up browser page: %w", err)
	}
	return &crawlPage{ctx: ctx}, closeBrowser, nil
}

// navigate loads the URL and returns the HTTP status of the final document.
func (p *crawlPage) navigate(target string) (int64, error) {
	ctx, cancel := context.WithTimeout(p.ctx, crawlNavigationTimeout)
	defer cancel()
	resp, err := chromedp.RunResponse(ctx, chromedp.Navigate(target))
	if err != nil {
		return 0, err
	}
	if resp == nil {
		return 0, nil
	}
	return resp.Status, nil
}

func (p *crawlPage) evaluate(expression string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	defer cancel()
	return chromedp.Run(ctx, chromedp.Evaluate[string](expression))
}

// selectorText returns the rendered text of the first match, or "" when nothing matches.
func (p *crawlPage) selectorText(selector string) (string, error) {
	return p.evaluate(fmt.Sprintf(`(document.querySelector(%q) || {}).innerText || ""`, selector), crawlSelectorTimeout)
}

func (p *crawlPage) bodyText() (string, error) {
	return p.evaluate(`document.body ? document.body.innerText : ""`, crawlBodyTimeout)
}

func (p *crawlPage) html() (string, error) {
	return p.evaluate(`(document.doctype ? new XMLSerializer().serializeToString(document.doctype) : "") + document.documentElement.outerHTML`, crawlBodyTimeout)
}
