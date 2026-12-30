package agents

import (
	"strings"
	"testing"
)

func TestBuildWorkflowPRLink(t *testing.T) {
	const (
		baseURL    = "https://example.com"
		workflowID = "e2bfadac-f122-4cca-91ef-f1e94da3717f"
		accountID  = "ff87fbfd-5729-4474-b9d6-96beb693e3fd"
	)

	t.Run("renders link when all fields present", func(t *testing.T) {
		got := buildWorkflowPRLink(baseURL, workflowID, accountID)
		want := "https://example.com/automation/" + workflowID + "?accountId=" + accountID
		if !strings.Contains(got, want) {
			t.Errorf("expected workflow URL %q in output, got:\n%s", want, got)
		}
		if !strings.Contains(got, "[View Workflow]") {
			t.Errorf("expected 'View Workflow' label, got:\n%s", got)
		}
	})

	// A trailing slash on the base URL must not produce a double slash in the path.
	t.Run("trims trailing slash on base url", func(t *testing.T) {
		got := buildWorkflowPRLink(baseURL+"/", workflowID, accountID)
		if strings.Contains(got, "in//automation") {
			t.Errorf("expected no double slash before /automation, got:\n%s", got)
		}
		want := "https://example.com/automation/" + workflowID + "?accountId=" + accountID
		if !strings.Contains(got, want) {
			t.Errorf("expected %q, got:\n%s", want, got)
		}
	})

	// Missing any required field must yield no link block so non-workflow PRs
	// (chat-driven, event/recommendation-driven without a workflow) are unaffected.
	t.Run("empty when a required field is missing", func(t *testing.T) {
		cases := map[string][3]string{
			"no workflow id": {baseURL, "", accountID},
			"no account id":  {baseURL, workflowID, ""},
			"no base url":    {"", workflowID, accountID},
		}
		for name, in := range cases {
			if got := buildWorkflowPRLink(in[0], in[1], in[2]); got != "" {
				t.Errorf("%s: expected empty string, got %q", name, got)
			}
		}
	})
}

func TestBuildBeePRLink(t *testing.T) {
	const baseURL = "https://example.com"

	t.Run("names the bee and links to the run that asked", func(t *testing.T) {
		got := buildBeePRLink(baseURL+"/", "image_cve_fix", "Image CVE Fix Bee", "4f1c2a9e-0000-4000-8000-000000000001")
		want := "🐝 Opened by **Image CVE Fix Bee** — [the run that asked](https://example.com/bees/image_cve_fix#activity/4f1c2a9e-0000-4000-8000-000000000001)"
		if !strings.Contains(got, want) {
			t.Errorf("expected %q, got:\n%s", want, got)
		}
	})

	t.Run("falls back to the bee's name", func(t *testing.T) {
		// The name renders as image_cve_fix: the underscores are escaped so they cannot start emphasis.
		if got := buildBeePRLink(baseURL, "image_cve_fix", " ", "run-1"); !strings.Contains(got, `**image\_cve\_fix**`) {
			t.Errorf("expected the bee's name, got:\n%s", got)
		}
	})

	t.Run("a display name cannot break the markdown", func(t *testing.T) {
		got := buildBeePRLink(baseURL, "b", "Bee *[x](y)*", "run-1")
		if !strings.Contains(got, `**Bee \*\[x\](y)\***`) {
			t.Errorf("expected the name escaped, got:\n%s", got)
		}
	})

	t.Run("a display name stays one plain line", func(t *testing.T) {
		got := buildBeePRLink(baseURL, "b", "Bee\n# Heading <img src=x> @acme/team _a_ ~b~", "run-1")
		want := "**Bee \\# Heading &lt;img src=x&gt; @\u200bacme/team \\_a\\_ \\~b\\~**"
		if !strings.Contains(got, want) {
			t.Errorf("expected %q, got:\n%s", want, got)
		}
		if strings.Count(got, "\n") != 2 {
			t.Errorf("expected one line between the leading and trailing newline, got:\n%q", got)
		}
	})

	t.Run("a long display name is cut", func(t *testing.T) {
		got := buildBeePRLink(baseURL, "b", strings.Repeat("x", 200), "run-1")
		if !strings.Contains(got, strings.Repeat("x", maxBeeNameRunes)+"…**") || strings.Contains(got, strings.Repeat("x", maxBeeNameRunes+1)) {
			t.Errorf("expected the name cut at %d runes, got:\n%s", maxBeeNameRunes, got)
		}
	})

	t.Run("empty when a required field is missing", func(t *testing.T) {
		cases := map[string][3]string{
			"no base url": {"", "b", "run-1"},
			"no bee":      {baseURL, "", "run-1"},
			"no run":      {baseURL, "b", ""},
		}
		for name, in := range cases {
			if got := buildBeePRLink(in[0], in[1], "Bee", in[2]); got != "" {
				t.Errorf("%s: expected empty string, got %q", name, got)
			}
		}
	})
}
