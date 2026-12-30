package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"nudgebee/collector/cloud/providers"
	"path/filepath"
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
	// Every case also checks that no spool file is left behind (#44888).
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	assertNoSpool := func(t *testing.T) {
		t.Helper()
		left, err := filepath.Glob(filepath.Join(tmp, "cur-*.zip"))
		if err != nil {
			t.Fatal(err)
		}
		if len(left) != 0 {
			t.Errorf("spool files left behind: %v", left)
		}
	}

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
		if err := rc.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
		assertNoSpool(t)
	})

	t.Run("body read error is an error", func(t *testing.T) {
		body := io.MultiReader(bytes.NewReader([]byte("PK")), errReader{})
		if _, err := openCurZipCsv(ctx, body); err == nil {
			t.Error("expected an error when the body cannot be read")
		}
		assertNoSpool(t)
	})

	t.Run("corrupt archive is an error", func(t *testing.T) {
		if _, err := openCurZipCsv(ctx, bytes.NewReader([]byte("not a zip"))); err == nil {
			t.Error("expected an error for a corrupt archive")
		}
		assertNoSpool(t)
	})

	t.Run("archive without csv is an error", func(t *testing.T) {
		if _, err := openCurZipCsv(ctx, bytes.NewReader(zipOf(t, map[string]string{"readme.txt": "x"}))); err == nil {
			t.Error("expected an error for an archive with no csv")
		}
		assertNoSpool(t)
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
