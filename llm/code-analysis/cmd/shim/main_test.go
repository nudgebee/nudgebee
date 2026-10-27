package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"runtime"
	"strings"
	"testing"
)

func TestResultExitCode(t *testing.T) {
	tests := []struct {
		name   string
		result any
		want   int
	}{
		{name: "structured map", result: map[string]any{"exit_code": float64(7)}, want: 7},
		{name: "legacy JSON string", result: `{"exit_code":124}`, want: 124},
		{name: "success", result: map[string]any{"exit_code": float64(0)}},
		{name: "invalid high exit", result: map[string]any{"exit_code": float64(999)}},
		{name: "unstructured", result: "plain output"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resultExitCode(tc.result); got != tc.want {
				t.Fatalf("resultExitCode() = %d, want %d", got, tc.want)
			}
		})
	}
}

func gzipBase64(t *testing.T, text string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestRequestArguments_AsksForGzipOnlyForKubectl(t *testing.T) {
	if got := requestArguments("kubectl"); got[outputEncodingParam] != outputEncodingGzip {
		t.Fatalf("kubectl arguments = %v; want output_encoding=gzip", got)
	}
	// Other tools route through executors that do not take the param, and the
	// DB paths forward arguments to the proxy agent as query config.
	if got := requestArguments("psql"); len(got) != 0 {
		t.Fatalf("psql arguments = %v; want none", got)
	}
}

func TestWriteExecResult(t *testing.T) {
	tests := []struct {
		name               string
		result             map[string]any
		wantOut, wantErr   string
		wantHandled, isErr bool
	}{
		{
			name:        "plain stdout and stderr get a final newline",
			result:      map[string]any{"stdout": "a\nb", "stderr": "warn", "exit_code": float64(0)},
			wantOut:     "a\nb\n",
			wantErr:     "warn\n",
			wantHandled: true,
		},
		{
			name:        "gzip stdout is decoded",
			result:      map[string]any{"stdout_gzip_b64": gzipBase64(t, "namespace/default\n"), "output_encoding": "gzip", "stderr": ""},
			wantOut:     "namespace/default\n",
			wantHandled: true,
		},
		{
			name:        "gzip stdout without a final newline gets one",
			result:      map[string]any{"stdout_gzip_b64": gzipBase64(t, "x"), "output_encoding": "gzip"},
			wantOut:     "x\n",
			wantHandled: true,
		},
		{
			name:        "empty gzip stdout prints nothing",
			result:      map[string]any{"stdout_gzip_b64": gzipBase64(t, ""), "output_encoding": "gzip", "stderr": "Error from server (NotFound)"},
			wantErr:     "Error from server (NotFound)\n",
			wantHandled: true,
		},
		{
			name:        "empty stdout alone is still an exec result",
			result:      map[string]any{"stdout": ""},
			wantHandled: true,
		},
		{
			name:   "other shapes are left to the caller",
			result: map[string]any{"rows": []any{}},
		},
		{
			name:        "corrupt gzip is an error",
			result:      map[string]any{"stdout_gzip_b64": "bm90IGd6aXA=", "output_encoding": "gzip"},
			wantHandled: true,
			isErr:       true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			handled, err := writeExecResult(tc.result, &out, &errOut)
			if (err != nil) != tc.isErr {
				t.Fatalf("err = %v; want error %v", err, tc.isErr)
			}
			if handled != tc.wantHandled || out.String() != tc.wantOut || errOut.String() != tc.wantErr {
				t.Fatalf("handled=%v stdout=%q stderr=%q; want %v %q %q", handled, out.String(), errOut.String(), tc.wantHandled, tc.wantOut, tc.wantErr)
			}
		})
	}
}

// Decompressed output streams to stdout: decoding 64 MiB must not allocate
// anything close to that.
func TestWriteGzipBase64_Streams(t *testing.T) {
	if testing.Short() {
		t.Skip("compresses 64 MiB")
	}
	const size = 64 << 20
	encoded := gzipBase64(t, strings.Repeat(`{"__name__":"up","namespace":"demo"},`, size/37+1)[:size])

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	n, err := countingCopy(encoded)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if n != size+1 { // plus the newline the output lacks
		t.Fatalf("wrote %d bytes; want %d", n, size+1)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 4<<20 {
		t.Fatalf("allocated %d MiB decoding %d MiB; want under 4 MiB", alloc>>20, size>>20)
	}
}

func countingCopy(encoded string) (int64, error) {
	var w countWriter
	err := writeGzipBase64(&w, encoded)
	return int64(w), err
}

type countWriter int64

func (c *countWriter) Write(p []byte) (int, error) {
	*c += countWriter(len(p))
	return len(p), nil
}
