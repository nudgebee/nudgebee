package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"nudgebee/collector/cloud/providers"
	"testing"
)

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestOpenCurZipCsv pins #43333: an unreadable ZIP file is an error, not a
// skipped file — skipping would store the month without its rows.
func TestOpenCurZipCsv(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())

	t.Run("opens the csv", func(t *testing.T) {
		rc, err := openCurZipCsv(ctx, bytes.NewReader(zipOf(t, map[string]string{"report.CSV": "a,b\n"})))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() { _ = rc.Close() }()
		got, _ := io.ReadAll(rc)
		if string(got) != "a,b\n" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("corrupt archive is an error", func(t *testing.T) {
		if _, err := openCurZipCsv(ctx, bytes.NewReader([]byte("not a zip"))); err == nil {
			t.Error("expected an error for a corrupt archive")
		}
	})

	t.Run("archive without csv is an error", func(t *testing.T) {
		if _, err := openCurZipCsv(ctx, bytes.NewReader(zipOf(t, map[string]string{"readme.txt": "x"}))); err == nil {
			t.Error("expected an error for an archive with no csv")
		}
	})
}
