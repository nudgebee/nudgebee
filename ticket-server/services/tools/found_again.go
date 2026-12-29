package tools

import (
	"time"

	"nudgebee/tickets-server/common"
)

// foundAgainAt is when a "Found <ticket> again at …" comment was written, as a presentation time (#44561): the
// tracker shows the text as is, to readers in any zone, and the server's own zone is no part of it.
func foundAgainAt(now time.Time) string {
	return common.PresentationTime(now)
}
