package common

import (
	stdjson "encoding/json"
	"os"
	"testing"
	"time"
)

// The shared contract every service and both renderers are tested against.
const presentationVectors = "../../../testdata/presentation-time/vectors.json"

type presentationVectorFile struct {
	Layout struct {
		Go             string `json:"go"`
		RangeSeparator string `json:"range_separator"`
	} `json:"layout"`
	Times []struct {
		Instant time.Time `json:"instant"`
		Text    string    `json:"text"`
	} `json:"times"`
	Ranges []struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
		Text string    `json:"text"`
	} `json:"ranges"`
}

func TestPresentationTimeMatchesTheSharedContract(t *testing.T) {
	raw, err := os.ReadFile(presentationVectors)
	if err != nil {
		t.Fatalf("read %s: %v", presentationVectors, err)
	}
	var v presentationVectorFile
	if err := stdjson.Unmarshal(raw, &v); err != nil {
		t.Fatalf("parse %s: %v", presentationVectors, err)
	}
	if v.Layout.Go != PresentationTimeLayout || v.Layout.RangeSeparator != PresentationRangeSeparator {
		t.Fatalf("layout %q / %q, contract says %q / %q", PresentationTimeLayout, PresentationRangeSeparator, v.Layout.Go, v.Layout.RangeSeparator)
	}
	india := time.FixedZone("IST", 5*3600+1800)
	for _, c := range v.Times {
		if got := PresentationTime(c.Instant.In(india)); got != c.Text {
			t.Errorf("PresentationTime(%s) = %q, want %q", c.Instant, got, c.Text)
		}
	}
	for _, c := range v.Ranges {
		if got := PresentationRange(c.From, c.To); got != c.Text {
			t.Errorf("PresentationRange(%s, %s) = %q, want %q", c.From, c.To, got, c.Text)
		}
	}
	if got := FormatPresentationTime(nil); got != "unknown" {
		t.Errorf("FormatPresentationTime(nil) = %q", got)
	}
}
