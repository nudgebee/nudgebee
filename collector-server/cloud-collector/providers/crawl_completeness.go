package providers

import (
	"context"
	"sync"
)

// A resource crawl that swallowed a failed list call (permission denied, throttle,
// timeout, DNS failure…) did not observe everything, so the absence of a resource
// from its result proves nothing. CrawlTracker is how providers say so: they mark it
// at the point an error is turned into a shorter list, and the caller that archives
// missing resources reads it back and skips archival. It travels in the
// context.Context, so no provider signature changes.
type CrawlTracker struct {
	mu      sync.Mutex
	reasons []string
}

type crawlTrackerKey struct{}

// WithCrawlTracker returns a context carrying a fresh tracker, and the tracker.
func WithCrawlTracker(ctx context.Context) (context.Context, *CrawlTracker) {
	t := &CrawlTracker{}
	return context.WithValue(ctx, crawlTrackerKey{}, t), t
}

// MarkCrawlIncomplete records that the crawl running under ctx did not observe
// everything it set out to list. It is a no-op when no tracker is installed, so it
// is safe to call from any code path. reason should name the failed call.
func MarkCrawlIncomplete(ctx context.Context, reason string) {
	if ctx == nil {
		return
	}
	t, ok := ctx.Value(crawlTrackerKey{}).(*CrawlTracker)
	if !ok || t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Bounded: one failing call repeated per zone/page must not grow without limit.
	if len(t.reasons) < 20 {
		t.reasons = append(t.reasons, reason)
	}
}

// Incomplete reports whether anything was marked, and why.
func (t *CrawlTracker) Incomplete() (bool, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.reasons) > 0, append([]string(nil), t.reasons...)
}
