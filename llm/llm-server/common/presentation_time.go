package common

import "time"

// PresentationTimeLayout is the one way a time shown to a person is written: "Nov 18, 2026 06:10:39 UTC".
// testdata/presentation-time/vectors.json pins it for every service; the page and notifications-server read exactly
// this shape and show it in each reader's own zone, and .semgrep/nb-time.yaml flags any other layout that says UTC.
const PresentationTimeLayout = "Jan 02, 2006 15:04:05 UTC"

// PresentationRangeSeparator joins the two ends of a range: "… UTC – … UTC".
const PresentationRangeSeparator = " – "

// PresentationTime writes t in PresentationTimeLayout.
func PresentationTime(t time.Time) string {
	return t.UTC().Format(PresentationTimeLayout)
}

// PresentationRange writes from and to as two full presentation times.
func PresentationRange(from, to time.Time) string {
	return PresentationTime(from) + PresentationRangeSeparator + PresentationTime(to)
}

// FormatPresentationTime is PresentationTime for a pointer; "unknown" for nil (callers that need "" check
// themselves).
func FormatPresentationTime(t *time.Time) string {
	if t == nil {
		return "unknown"
	}
	return PresentationTime(*t)
}
