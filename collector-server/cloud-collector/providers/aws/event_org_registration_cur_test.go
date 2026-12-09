package aws

import (
	"encoding/json"
	"testing"
)

func TestSingleAccountCurData(t *testing.T) {
	t.Run("stack with a cost report writes the report location", func(t *testing.T) {
		got := singleAccountCurData(CfnRegistrationProperties{
			CurBucketName:       "nudgebee-cur-123",
			CurReportName:       "nudgebeeReport-123",
			CurS3Prefix:         "daily-v1",
			CurS3Region:         "us-east-1",
			CurCompression:      "GZIP",
			CurTimeUnit:         "DAILY",
			CurReportVersioning: "OVERWRITE_REPORT",
			CurFormat:           "textORcsv",
		})
		if got["cost_report_s3_bucket"] != "nudgebee-cur-123" {
			t.Fatalf("bucket = %v", got["cost_report_s3_bucket"])
		}
		if got["cost_report_s3_prefix"] != "daily-v1/nudgebeeReport-123" {
			t.Fatalf("prefix = %v", got["cost_report_s3_prefix"])
		}
		if got["cur_source"] != "auto_callback" {
			t.Fatalf("cur_source = %v", got["cur_source"])
		}
	})

	t.Run("stack without a cost report writes nothing", func(t *testing.T) {
		// NudgebeeCostReport=disabled: the template sends every Cur* property empty.
		got := singleAccountCurData(CfnRegistrationProperties{})
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		// Merged into cloud_accounts.data with ||, so "{}" leaves an existing
		// cost report (e.g. one attached via Edit Billing Config) untouched.
		if string(raw) != "{}" {
			t.Fatalf("want {}, got %s", raw)
		}
	})
}

func TestSingleAccountCurKeysMatchWrittenKeys(t *testing.T) {
	// The keys cleared when a stack stops creating a cost report must be exactly
	// the keys the callback writes, or a switched-off account keeps stale config.
	written := singleAccountCurData(CfnRegistrationProperties{CurBucketName: "b"})
	if len(written) != len(singleAccountCurKeys) {
		t.Fatalf("writes %d keys, clears %d", len(written), len(singleAccountCurKeys))
	}
	for _, k := range singleAccountCurKeys {
		if _, ok := written[k]; !ok {
			t.Fatalf("clears %q, which is never written", k)
		}
	}
}

func TestDroppedStackCurBucket(t *testing.T) {
	withCur := CfnRegistrationProperties{CurBucketName: "nudgebee-cur-1"}
	without := CfnRegistrationProperties{}
	if b, ok := droppedStackCurBucket(withCur, without); !ok || b != "nudgebee-cur-1" {
		t.Fatalf("enabled -> disabled: got %q %v", b, ok)
	}
	for name, c := range map[string][2]CfnRegistrationProperties{
		"enabled stays enabled":   {withCur, withCur},
		"disabled stays disabled": {without, without},
		"disabled -> enabled":     {without, withCur},
	} {
		if _, ok := droppedStackCurBucket(c[0], c[1]); ok {
			t.Fatalf("%s: should not clear", name)
		}
	}
}
