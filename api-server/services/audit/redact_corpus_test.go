package audit

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const corpusPath = "../../../testdata/secret-redaction/corpus.json"

type redactionCase struct {
	Name           string          `json:"name"`
	Input          json.RawMessage `json:"input"`
	MustNotContain []string        `json:"must_not_contain"`
	MustContain    []string        `json:"must_contain"`
}

func loadCorpus(t *testing.T) []redactionCase {
	t.Helper()
	raw, err := os.ReadFile(corpusPath)
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	var corpus struct {
		Cases []redactionCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("parse corpus: %v", err)
	}
	if len(corpus.Cases) == 0 {
		t.Fatal("corpus has no cases")
	}
	return corpus.Cases
}

func encodeNoEscape(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestRedactValue_SharedCorpus(t *testing.T) {
	for _, c := range loadCorpus(t) {
		t.Run(c.Name, func(t *testing.T) {
			var input any
			if err := json.Unmarshal(c.Input, &input); err != nil {
				t.Fatal(err)
			}
			out := encodeNoEscape(t, redactValue(input))
			// A JSON-encoded string escapes newlines; compare against the
			// decoded text as well so multi-line inputs are judged fairly.
			text := out
			var s string
			if json.Unmarshal([]byte(strings.TrimSpace(out)), &s) == nil {
				text = s
			}
			for _, secret := range c.MustNotContain {
				if strings.Contains(text, secret) || strings.Contains(out, secret) {
					t.Errorf("secret %q survived: %s", secret, text)
				}
			}
			for _, keep := range c.MustContain {
				if !strings.Contains(text, keep) && !strings.Contains(out, keep) {
					t.Errorf("lost %q: %s", keep, text)
				}
			}
			// Redaction is idempotent.
			again := encodeNoEscape(t, redactValue(redactValue(input)))
			if again != out {
				t.Errorf("not idempotent:\n once:  %s\n twice: %s", out, again)
			}
		})
	}
}

// Row scans return jsonb columns as []byte. encoding/json writes []byte as
// base64, which no key or value rule can see, so a deleted account's `data`
// was audited with its credentials intact.
func TestRedactValue_DecodesByteSlices(t *testing.T) {
	row := map[string]any{
		"id":   []byte("acc-1"),
		"data": []byte(`{"aws_secret_access_key":"wJalrXUtnFEMIK7MDENG","role_arn":"arn:aws:iam::1:role/x"}`),
		"blob": []byte{0xff, 0xfe, 0x00},
	}
	out := encodeNoEscape(t, redactValue(row))
	if strings.Contains(out, "wJalrXUtnFEMIK7MDENG") {
		t.Errorf("jsonb secret survived: %s", out)
	}
	if !strings.Contains(out, "arn:aws:iam::1:role/x") || !strings.Contains(out, `"id":"acc-1"`) {
		t.Errorf("non-secret row data lost: %s", out)
	}
	if _, ok := row["data"].([]byte); !ok {
		t.Error("caller's map was modified")
	}

	// A nil slice is a NULL column and stays null, not "".
	nilOut := encodeNoEscape(t, redactValue(map[string]any{"x": []byte(nil), "y": []byte{}}))
	if !strings.Contains(nilOut, `"x":null`) || !strings.Contains(nilOut, `"y":""`) {
		t.Errorf("nil/empty []byte = %s; want x null and y empty string", nilOut)
	}
}

func TestRedactText(t *testing.T) {
	got := RedactText("kubectl patch deploy api -p '{\"spec\":{}}' --token tok3nvalue3")
	if strings.Contains(got, "tok3nvalue3") || !strings.Contains(got, "kubectl patch deploy api") {
		t.Errorf("RedactText = %q", got)
	}
	if RedactText("") != "" {
		t.Error("empty text must stay empty")
	}
}

// The rule file is copied into two other modules that write the same audit
// table. A drifted copy would let one writer store what another redacts.
func TestRedactRulesCopiesMatch(t *testing.T) {
	want, err := os.ReadFile("redact_rules.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, copyPath := range []string{
		"../../../runbook-server/services/audit/redact_rules.go",
		"../../../collector-server/cloud-collector/audit/redact_rules.go",
	} {
		got, err := os.ReadFile(filepath.FromSlash(copyPath))
		if err != nil {
			t.Fatalf("read %s: %v", copyPath, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from api-server/services/audit/redact_rules.go; copy it over", copyPath)
		}
	}
}
