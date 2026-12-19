package account

import (
	"context"
	"testing"

	"nudgebee/collector/cloud/providers"

	"github.com/stretchr/testify/assert"
)

func TestCrawlTrackerMarksIncomplete(t *testing.T) {
	ctx, tr := providers.WithCrawlTracker(context.Background())
	inc, _ := tr.Incomplete()
	assert.False(t, inc)

	providers.MarkCrawlIncomplete(ctx, "list disks: 403")
	inc, reasons := tr.Incomplete()
	assert.True(t, inc)
	assert.Equal(t, []string{"list disks: 403"}, reasons)

	// No tracker installed: must be a safe no-op.
	providers.MarkCrawlIncomplete(context.Background(), "ignored")
}
