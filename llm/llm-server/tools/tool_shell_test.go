package tools

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"strings"
	"testing"
	"time"

	core "nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type captureShellWorkspaceManager struct {
	workspace.WorkspaceManager
	command string
}

func (m *captureShellWorkspaceManager) ExecuteOrLazyCreate(_ *security.RequestContext, _, _ string, command string, _ map[string]string) (string, error) {
	m.command = command
	return "ok", nil
}

type nbctlReportWorkspaceManager struct {
	workspace.WorkspaceManager
	env    map[string]string
	output string
	err    error
}

func (m *nbctlReportWorkspaceManager) ExecuteOrLazyCreate(_ *security.RequestContext, _, _ string, _ string, env map[string]string) (string, error) {
	m.env = env
	return m.output, m.err
}

// nbctl requests a script swallowed reach the model as failed_commands, not as
// an empty result (#44718).
func TestShellCallReportsNbctlRequestsThatReturnedNoData(t *testing.T) {
	const report = "245 of the 275 nbctl requests in this command returned no data: 244 refused."
	call := func(m *nbctlReportWorkspaceManager, command string) core.NBToolResponse {
		tool := ShellTool{workspaceManager: m}
		ctx := core.NewNbToolContext(security.NewRequestContextForSuperAdmin(), tool, "", "", "conversation", "", "", "", nil, "", core.NBQueryConfig{}, "")
		response, _ := tool.Call(ctx, core.NBToolCallRequest{Command: command})
		return response
	}

	m := &nbctlReportWorkspaceManager{output: "Found 0 devices\n" + workspace.NbctlReportMarker + report}
	response := call(m, "python3 check.py")
	assert.Equal(t, "1", m.env[workspace.ENV_NB_NBCTL_REPORT], "the shell tool asks for the report")
	assert.Equal(t, core.NBToolResponseStatusSuccess, response.Status)
	var envelope map[string]any
	require.NoError(t, common.UnmarshalJson([]byte(response.Data), &envelope))
	assert.Equal(t, "Found 0 devices\n", envelope["stdout"])
	assert.Equal(t, report, envelope[ShellFailedCommandsKey])

	m = &nbctlReportWorkspaceManager{output: workspace.NbctlReportMarker + report, err: &workspace.CommandFailure{Status: "failed", StdErr: "exit status 1"}}
	response = call(m, "grep cpu devices.txt")
	assert.Equal(t, core.NBToolResponseStatusError, response.Status, "no matches is not a result when nbctl requests failed")
	assert.Contains(t, response.Data, report)

	m = &nbctlReportWorkspaceManager{output: "ok"}
	response = call(m, "printf ok")
	assert.NotContains(t, response.Data, ShellFailedCommandsKey)
}

func TestShellCallDoesNotSourceWritableProfile(t *testing.T) {
	capture := &captureShellWorkspaceManager{}
	tool := ShellTool{workspaceManager: capture}
	ctx := core.NewNbToolContext(security.NewRequestContextForSuperAdmin(), tool, "", "", "conversation", "", "", "", nil, "", core.NBQueryConfig{}, "")
	response, err := tool.Call(ctx, core.NBToolCallRequest{Command: "printf hello"})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, response.Status)
	assert.Equal(t, "printf hello", capture.command)
	assert.NotContains(t, capture.command, ".nb_profile")
}

// --- Change 1: grep/find/jq exit 1 reclassified as success-with-no-matches ---

func TestIsNoMatchExit(t *testing.T) {
	type tc struct {
		name    string
		err     error
		command string
		want    bool
	}

	exitOne := &workspace.CommandFailure{Status: "failed", StdErr: "exit status 1"}
	exitTwo := &workspace.CommandFailure{Status: "failed", StdErr: "exit status 2"}
	otherErr := errors.New("connection refused")
	wrappedOther := fmt.Errorf("wrap: %w", exitOne)

	cases := []tc{
		// Bare grep-family — exit 1 is no-match.
		{name: "grep exit 1", err: exitOne, command: "grep foo file", want: true},
		{name: "grep wrapped exit 1", err: wrappedOther, command: "grep foo file", want: true},
		{name: "egrep exit 1", err: exitOne, command: "egrep 'a|b' /tmp/x", want: true},
		{name: "fgrep exit 1", err: exitOne, command: "fgrep needle hay", want: true},
		{name: "rg exit 1", err: exitOne, command: "rg 'pattern' src/", want: true},
		{name: "ack exit 1", err: exitOne, command: "ack 'pattern' src/", want: true},
		{name: "ag exit 1", err: exitOne, command: "ag 'pattern' src/", want: true},

		// find and jq must NOT be reclassified (review feedback on PR #32007).
		// find exit 1 is ALWAYS a real error (bad path / permission). jq exit 1
		// only happens with `-e` flag and means "filter returned null/false",
		// which is uncommon; the cleaner default is to surface it.
		{name: "find exit 1 (real error: bad path / permission) — NOT reclassified", err: exitOne, command: "find . -name '*.go'", want: false},
		{name: "jq exit 1 (only happens with -e) — NOT reclassified", err: exitOne, command: "jq .foo data.json", want: false},

		// Pipeline-tail semantics — pipeline exit status is the last
		// command's, so look at the last segment, not the first token.
		{name: "grep at end of pipeline IS reclassified", err: exitOne, command: "cat x | grep foo", want: true},
		{name: "kubectl | grep no-match IS reclassified (dominant production pattern)", err: exitOne, command: "kubectl get pods | grep ready", want: true},
		{name: "three-segment pipeline ending in grep IS reclassified", err: exitOne, command: "cat f | sort | grep foo", want: true},
		{name: "pipeline ending in wc is NOT reclassified", err: exitOne, command: "grep foo file | wc -l", want: false},
		{name: "logical OR (||) is a chain — exit 1 may come from any command", err: exitOne, command: "grep foo file || true", want: false},
		{name: "kubectl || grep — first segment governs", err: exitOne, command: "kubectl get pods || grep foo file", want: false},
		{name: "pipe inside double-quotes is not a real pipe", err: exitOne, command: `grep "a|b" file`, want: true},
		{name: "pipe inside single-quotes is not a real pipe", err: exitOne, command: "grep 'a|b' file", want: true},
		{name: "escaped pipe is not a real pipe", err: exitOne, command: `grep foo\|bar file`, want: true},

		// Non-no-match commands.
		{name: "grep exit 2 (real error)", err: exitTwo, command: "grep foo file", want: false},
		{name: "kubectl exit 1 (not a no-match command)", err: exitOne, command: "kubectl get pods", want: false},
		{name: "ls exit 1 (not a no-match command)", err: exitOne, command: "ls /missing", want: false},
		{name: "cat exit 1 (not a no-match command)", err: exitOne, command: "cat /missing", want: false},
		{name: "non-workspace error", err: otherErr, command: "grep foo file", want: false},
		{name: "nil error", err: nil, command: "grep foo file", want: false},
		{name: "leading whitespace ok", err: exitOne, command: "   grep foo file", want: true},
		{name: "exit 1 with extra text — not reclassified", err: &workspace.CommandFailure{Status: "failed", StdErr: "exit status 1: something"}, command: "grep foo file", want: false},

		// env-prefix handling — Gemini round 3 (Jun 10 2026).
		{name: "LC_ALL=C grep — env prefix skipped", err: exitOne, command: "LC_ALL=C grep foo file", want: true},
		{name: "TZ=UTC grep — env prefix skipped", err: exitOne, command: "TZ=UTC grep foo file", want: true},
		{name: "multiple env prefixes — all skipped", err: exitOne, command: "LC_ALL=C LANG=C grep foo file", want: true},
		{name: "env prefix on non-no-match command — not reclassified", err: exitOne, command: "LC_ALL=C kubectl get pods", want: false},
		{name: "only env prefix, no command — not reclassified", err: exitOne, command: "LC_ALL=C", want: false},
		{name: "malformed VAR (starts with digit) — not env prefix, returned as-is", err: exitOne, command: "123x=foo grep bar file", want: false},
		{name: "env prefix on last pipeline segment", err: exitOne, command: "kubectl get pods | LC_ALL=C grep ready", want: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := isNoMatchExit(c.err, c.command)
			assert.Equal(t, c.want, got)
		})
	}
}

// TestLooksLikeMissingDynamicFile uses the exact response text captured in
// production (llm_conversation_tool_calls, conversation dc975df2, tool_call
// 21509804 — a `grep A FILE | grep B` pipeline against a not-yet-created
// fetch_logs file_ref) to confirm the piped-command masking case is caught:
// isNoMatchExit alone would reclassify this as a benign no-match (the tail
// grep saw empty input and exited 1), silently hiding the real "file not
// found" — this check is what routes it to the error/hint path instead.
func TestLooksLikeMissingDynamicFile(t *testing.T) {
	cases := []struct {
		name     string
		response string
		want     bool
	}{
		{
			name:     "real production response from a piped Call B against an unfetched file_ref",
			response: "grep: logs_kubectl_1784552026142158849.txt: No such file or directory\n",
			want:     true,
		},
		{
			// The dominant production shape: the model reconstructs a plausible
			// name with a SHORT unix-second timestamp (10 digits). The old
			// \d{15,19} pattern missed these, so a piped `grep <guess> | head`
			// was reclassified as a benign no-match and the storm looped.
			name:     "hallucinated name with a short unix-second timestamp",
			response: "grep: logs_kubectl_1786095612.txt: No such file or directory\n",
			want:     true,
		},
		{
			name:     "hallucinated name with hyphenated pod segment",
			response: "grep: logs_quote-6969d5454-v6v6v_1723034414.txt: No such file or directory\n",
			want:     true,
		},
		{
			name:     "missing system-offloaded evidence file",
			response: "grep: evidence_logs_77c1f690.txt: No such file or directory\n",
			want:     true,
		},
		{
			name:     "missing structured event evidence file",
			response: "jq: error: Could not open event_77c1f690_evidence.json: No such file or directory\n",
			want:     true,
		},
		{
			name:     "missing system-offloaded investigation-query file",
			response: "grep: investigation_query_abc123.txt: No such file or directory\n",
			want:     true,
		},
		{
			name:     "genuine empty no-match result",
			response: "",
			want:     false,
		},
		{
			name:     "missing file that isn't dynamic-workspace-shaped",
			response: "cat: /tmp/notes.txt: No such file or directory\n",
			want:     false,
		},
		{
			name:     "dynamic-shaped filename present but no missing-file signal",
			response: "some_field: logs_kubectl_1784552005015449081.txt\n",
			want:     false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, looksLikeMissingDynamicFile(c.response))
		})
	}
}

// --- Change 2: empty / JSON-envelope rejection ---

func TestLooksLikeJSONEnvelope(t *testing.T) {
	cases := []struct {
		name    string
		command string
		want    bool
	}{
		{name: "empty", command: "", want: false},
		{name: "plain shell", command: "ls -la", want: false},
		{name: "jq brace filter", command: "jq '{name: .name}'", want: false},
		{name: "bash brace expansion", command: "echo {1,2,3}", want: false},
		{name: "JSON envelope with command key", command: `{"command":"ls -la"}`, want: true},
		{name: "JSON envelope single-quoted", command: `{'command':'ls'}`, want: true},
		{name: "JSON envelope with whitespace before colon", command: `{"command" : "ls"}`, want: true},
		{name: "JSON envelope with leading whitespace", command: "  \n{\"command\":\"ls\"}", want: true},
		{name: "JSON envelope with extra keys", command: `{"command":"ls","work_dir":"/tmp"}`, want: true},
		{name: "leading brace without command key", command: `{"foo":"bar"}`, want: false},
		{name: "truncated JSON envelope from production", command: `{command:: not found`, want: false}, // leading { but no quoted "command"
		// False-positive guard rails — bash grouped commands that contain the
		// substring `"command"` but are not JSON envelopes must pass through.
		{name: "bash grouped echo with quoted command literal", command: `{ echo "command"; }`, want: false},
		{name: "bash grouped echo with phrase containing the word command", command: `{ echo "running command"; }`, want: false},
		{name: "bash command builtin in a group", command: `{ command -v jq; }`, want: false},
		{name: "bash assignment of the word command", command: `{ x="command"; echo $x; }`, want: false},
		// First-non-whitespace-after-`{` guard: a bash group whose body
		// embeds a full quoted JSON envelope must still not be flagged.
		// In any genuine JSON envelope the first non-whitespace char after
		// `{` is a quote; in a bash group it is a command name.
		{name: "bash grouped echo of a quoted JSON envelope literal", command: `{ echo '{"command":"ls"}'; }`, want: false},
		{name: "bash grouped printf of a quoted JSON envelope literal", command: `{ printf '%s\n' '{"command":"x"}'; }`, want: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, looksLikeJSONEnvelope(c.command))
		})
	}
}

// --- Change 6: structured error wrappers ---

func TestMaskedFailureNote(t *testing.T) {
	azFailed := "WARNING: Preview version of extension is disabled by default.\n" +
		"ERROR: (PathNotFoundError) The requested path does not exist\n" +
		"Code: PathNotFoundError\n" +
		"Message: The requested path does not exist\n" +
		"Error from tool: command exited with status 3\n"
	cases := []struct {
		name, output, command string
		want                  []string // substrings; nil = expect no note
	}{
		{
			name:    "a failure hidden by || true is named with its last output",
			output:  azFailed,
			command: `az monitor log-analytics query -w law-1 --analytics-query "Heartbeat" 2>&1 || true`,
			want:    []string{"1 command(s)", "Message: The requested path does not exist (command exited with status 3)", "never as data such as an empty result"},
		},
		{
			name:    "every failure in a script is counted",
			output:  azFailed + "{\"items\": []}\n" + "Error from server (NotFound): pods \"x\" not found\nError from tool: command exited with status 1\n",
			command: "az monitor log-analytics query -w law-1 --analytics-query Heartbeat; kubectl get pod x",
			want:    []string{"2 command(s)", `pods "x" not found (command exited with status 1)`},
		},
		{
			name:    "re-reading a saved output is not a failure",
			output:  azFailed,
			command: "cat shell_execute_1794058373.txt",
		},
		{
			name:    "the marker inside a line is not the shim's",
			output:  `{"log": "Error from tool: command exited with status 2"}`,
			command: "kubectl get cm x -o json",
		},
		{
			name:    "a clean run has no note",
			output:  "{\"value\": []}\n",
			command: "az monitor log-analytics query -w 1f0c --analytics-query Heartbeat",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := maskedFailureNote(tc.output, tc.command)
			if tc.want == nil {
				assert.Empty(t, got)
				return
			}
			for _, sub := range tc.want {
				assert.Contains(t, got, sub)
			}
		})
	}

	body, err := common.MarshalJson(map[string]string{"stdout": azFailed, ShellFailedCommandsKey: "note"})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(body), `{"`+ShellFailedCommandsKey+`":`), "the note leads the output so a cut keeps it")
}

func TestShellErrorHint(t *testing.T) {
	cases := []struct {
		name        string
		rawError    string
		command     string
		wantHintSub string // substring expected in hint; empty = expect no hint
	}{
		{
			name:        "unterminated quoted string",
			rawError:    `sh: syntax error: unterminated quoted string`,
			command:     `grep "foo file`,
			wantHintSub: "unbalanced quotes",
		},
		// Every missing file-read gets the SAME generic hint that leads with
		// `ls -la` — no branching on the filename shape. The cases below span the
		// range of names (plain path, tool-output shape, reconstructed short-
		// timestamp guess, system-offloaded artifact) to lock that they all get
		// the one hint rather than pattern-specific variants.
		{
			name:        "no such file on cat leads with ls",
			rawError:    `cat: /tmp/missing.json: No such file or directory`,
			command:     "cat /tmp/missing.json",
			wantHintSub: "ls -la",
		},
		{
			name:        "no such file on grep leads with ls",
			rawError:    `grep: /tmp/missing.json: No such file or directory`,
			command:     "grep foo /tmp/missing.json",
			wantHintSub: "ls -la",
		},
		{
			name:        "no such file on non-file-reader gets no hint",
			rawError:    `kubectl: /tmp/missing.yaml: No such file or directory`,
			command:     "kubectl apply -f /tmp/missing.yaml",
			wantHintSub: "", // first token is kubectl, not a file reader
		},
		{
			// The generic hint retains the fetch_logs / tool-output race caveat
			// as one sentence, so we don't lose that guidance by collapsing hints.
			name:        "no such file on a fetch_logs-shaped filename keeps the same-batch race caveat",
			rawError:    `grep: logs_kubectl_1784552026142158849.txt: No such file or directory`,
			command:     `grep -nE "ERROR" logs_kubectl_1784552026142158849.txt`,
			wantHintSub: "SAME batch",
		},
		{
			// The storm shape: a reconstructed name with a short unix-second
			// timestamp. Gets the same generic hint (leads with `ls`).
			name:        "no such file on a hallucinated short-timestamp name leads with ls",
			rawError:    `grep: logs_kubectl_1786095612.txt: No such file or directory`,
			command:     `grep -nE "ERROR" logs_kubectl_1786095612.txt`,
			wantHintSub: "ls -la",
		},
		{
			name:        "no such file on a system-offloaded evidence file leads with ls",
			rawError:    `grep: evidence_logs_77c1f690.txt: No such file or directory`,
			command:     `grep -iE "error|timeout" evidence_logs_77c1f690.txt`,
			wantHintSub: "ls -la",
		},
		{
			name:        "no such file on a plain non-artifact filename leads with ls",
			rawError:    `grep: notes.txt: No such file or directory`,
			command:     `grep -nE "ERROR" notes.txt`,
			wantHintSub: "ls -la",
		},
		{
			name:        "command not found",
			rawError:    `sh: nosuchcmd: command not found`,
			command:     "nosuchcmd --help",
			wantHintSub: "Available CLIs",
		},
		{
			name:        "alpine ash command not found",
			rawError:    `sh: nosuchcmd: not found`,
			command:     "nosuchcmd --help",
			wantHintSub: "Available CLIs",
		},
		{
			name:        "unknown stderr gets no hint",
			rawError:    "exit status 137: killed",
			command:     "yes > /dev/null",
			wantHintSub: "",
		},
		// env-prefix handling — Gemini round 3 (Jun 10 2026)
		{
			name:        "no such file on env-prefixed cat gets the hint",
			rawError:    `cat: /tmp/missing.json: No such file or directory`,
			command:     "LC_ALL=C cat /tmp/missing.json",
			wantHintSub: "ls -la",
		},
		{
			name:        "no such file on env-prefixed kubectl gets no hint (not a file reader)",
			rawError:    `kubectl: /tmp/missing.yaml: No such file or directory`,
			command:     "LC_ALL=C kubectl apply -f /tmp/missing.yaml",
			wantHintSub: "",
		},
		// Tightened command-not-found discriminator — Gemini Jun 12 2026.
		// `strings.Contains(": not found")` used to fire on CLI
		// resource-not-found messages and tell the LLM the CLI itself
		// was missing. Anchor to a shell prefix + trailing `: not found`.
		{
			name:        "helm resource-not-found does NOT get the command-not-found hint",
			rawError:    `Error: release: not found`,
			command:     "helm status myrelease",
			wantHintSub: "",
		},
		{
			name:        "kubectl resource-not-found does NOT get the command-not-found hint",
			rawError:    `Error from server (NotFound): pods "missing-pod": not found`,
			command:     "kubectl get pod missing-pod",
			wantHintSub: "",
		},
		{
			name:        "custom script error with `: not found` does NOT get the command-not-found hint",
			rawError:    `error: user: not found`,
			command:     "myscript --user nobody",
			wantHintSub: "",
		},
		{
			name:        "bash command-not-found still hits via 'command not found' substring",
			rawError:    `bash: nosuchcmd: command not found`,
			command:     "nosuchcmd --help",
			wantHintSub: "Available CLIs",
		},
		{
			name:        "alpine ash command-not-found still hits via shell-prefix + : not found",
			rawError:    `sh: nosuchcmd: not found`,
			command:     "nosuchcmd --help",
			wantHintSub: "Available CLIs",
		},
		{
			name:        "absolute-path /bin/sh form still hits",
			rawError:    `/bin/sh: nosuchcmd: not found`,
			command:     "nosuchcmd --help",
			wantHintSub: "Available CLIs",
		},
		{
			name:        "multi-line stderr with command-not-found on first line still hits",
			rawError:    "sh: nosuchcmd: not found\nadditional context here",
			command:     "nosuchcmd --help",
			wantHintSub: "Available CLIs",
		},
		{
			name:        "missing python package points at the CLIs",
			rawError:    "Traceback (most recent call last):\n  File \"<stdin>\", line 1, in <module>\nModuleNotFoundError: No module named 'boto3'",
			command:     "python3 - <<'PY'\nimport boto3\nPY",
			wantHintSub: "aws",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := shellErrorHint(c.rawError, c.command)
			if c.wantHintSub == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, c.wantHintSub)
		})
	}
}

func TestWrapShellError_PreservesOriginal(t *testing.T) {
	raw := "cat: /tmp/missing.json: No such file or directory"
	wrapped := wrapShellError(raw, "cat /tmp/missing.json")

	// The wrapped form must contain both the hint and the raw error verbatim.
	assert.Contains(t, wrapped, "ls -la")
	assert.Contains(t, wrapped, raw)
	assert.Contains(t, wrapped, `"original_error"`)
	assert.Contains(t, wrapped, `"error_hint"`)
}

func TestWrapShellError_PassesThroughOnNoHint(t *testing.T) {
	raw := "exit status 137: killed"
	wrapped := wrapShellError(raw, "yes > /dev/null")
	// No hint matched → return raw unchanged so callers see the underlying message.
	assert.Equal(t, raw, wrapped)
}

func TestFirstTokenIsFileReader(t *testing.T) {
	assert.True(t, firstTokenIsFileReader("cat /tmp/x"))
	assert.True(t, firstTokenIsFileReader("grep foo /tmp/x"))
	assert.True(t, firstTokenIsFileReader("jq .foo /tmp/x.json"))
	assert.False(t, firstTokenIsFileReader("kubectl get pods"))
	assert.False(t, firstTokenIsFileReader("aws s3 ls"))
	assert.False(t, firstTokenIsFileReader("bash -c 'rm -rf /'"))
	// env-prefix handling — Gemini round 3 (Jun 10 2026)
	assert.True(t, firstTokenIsFileReader("LC_ALL=C cat /tmp/x"))
	assert.True(t, firstTokenIsFileReader("TZ=UTC LANG=C grep foo /tmp/x"))
	assert.False(t, firstTokenIsFileReader("LC_ALL=C kubectl get pods"))
}

// --- Cross-cutting: CommandFailure still satisfies errors.Is ---

func TestCommandFailure_IsErrWorkspaceCommandFailed(t *testing.T) {
	cf := &workspace.CommandFailure{Status: "failed", StdErr: "exit status 1"}
	assert.True(t, errors.Is(cf, workspace.ErrWorkspaceCommandFailed),
		"CommandFailure must satisfy errors.Is(ErrWorkspaceCommandFailed) so existing call-site discrimination keeps working")
}

// --- ShellTool.Description() carries the canonical workspace contract ---

// TestShellToolDescription_CarriesWorkspaceContract pins the tool
// description to the ground truth in
// llm/code-analysis/api/handlers/execution_handler.go:114-179 — every
// shell_execute lands in a per-conversation directory
// (workDir = baseDir/<conversationId>), with HOME and PWD pointing at
// it; /tmp is pod-wide and shared across conversations on the same
// account.
//
// Why the description is the only source of truth: the tool's
// description ships with the tool list, so every agent that has
// shell_execute available automatically receives these facts. No
// per-agent injection, no template gate. This is the consolidation
// PR #32007 made — see the merge plan in that PR description.
//
// Regressions to watch for:
//
//   - "cd /app/workspaces" — the pre-fix wrong example claiming the
//     cwd is /app. Restoring it would re-introduce the same lie that
//     14 specialized agents were unwittingly repeating.
//   - Tool-list omissions — if the canonical list of shim binaries
//     (kubectl/helm/psql/...) or native CLIs (aws/gcloud/az/gh/python3)
//     drops out, the LLM stops knowing they exist and falls back to
//     inferring availability from tool names alone.
//   - no_matches semantic — if this drops out, the LLM goes back to
//     interpreting grep-family exit-1 as a tool failure and retries.
//     (find and jq were dropped post-review; see TestIsNoMatchExit.)
//   - Automatic credential handling — if this drops out, the LLM plans
//     `aws configure` / `gcloud auth login` / `gh auth login` steps
//     that pollute the shared workspace and confuse later turns.
func TestShellToolDescription_CarriesWorkspaceContract(t *testing.T) {
	desc := ShellTool{}.Description()

	// --- Positive assertions: facts that must be present ---
	required := map[string]string{
		"per-conversation directory": "must state the cwd scope is per-conversation, not per-account or per-task",
		"`/tmp/`":                    "must explicitly call out absolute /tmp/... as the cross-conversation leak vector",
		"shared with other conversations on the same account": "must explain the /tmp/ scope so the LLM treats it as system scratch, not per-chat scratch",
		"`ls -la`": "must point the LLM at the discovery move for tool-saved artifacts",
		"environment setup and the command that consumes it in the same call": "must explain how to use environment variables without persistent executable profiles",
		"`kubectl`":                         "must surface the shim CLIs the LLM is supposed to call via shell when no specialized agent fits",
		"`aws`":                             "must surface the cloud CLIs the LLM is supposed to call via shell when no specialized agent fits",
		"`gh`":                              "must surface the GitHub CLI (auto-injected token relies on it)",
		"`python3`":                         "must surface python3, which the LLM uses for arithmetic / quick data shaping",
		"`logs_*`":                          "must name the tool-saved artifact pattern so cleanup advice has a concrete referent",
		"evidence chain":                    "must justify why tool-saved artifacts must not be deleted",
		"no_matches":                        "must teach the grep-family exit-1 semantic so the LLM stops retrying empty matches",
		"Credentials handled automatically": "must teach that CLI credentials are provided by their execution boundary, so the LLM does not plan an `aws configure` / `gh auth login` step",
		"`error_hint`":                      "must teach the LLM how to read the structured-error envelope produced by Change 6 wrappers (unbalanced quotes, no-such-file, command-not-found)",
		"`original_error`":                  "must teach that raw stderr is preserved verbatim under original_error so the LLM still sees the underlying signal",
		"It does NOT apply to `find`":       "must clarify the post-review narrowing of the no-match rule — find exit 1 is a real error and is NOT reclassified",
	}
	for snippet, why := range required {
		assert.Contains(t, desc, snippet,
			"ShellTool.Description() is missing %q — %s", snippet, why)
	}
	assert.NotContains(t, desc, ".nb_profile", "writable shell profiles must not be advertised or sourced automatically")

	// --- Negative assertions: claims the execution handler contradicts ---
	forbidden := map[string]string{
		"/app/workspaces":       "execution_handler.go sets cmd.Dir = workDir (= baseDir/<conversationId>), not /app — this was the wrong example that started PR #32007",
		"/app/workspaces && ls": "the pre-fix example combining `cd /app/workspaces` and `ls -la` was misleading on two axes (wrong path + suggesting cd persists)",
		"isolated workspace environment for this specific task": "the workspace pod is per-account and persistent across conversations — only cwd/HOME/PWD are conversation-scoped",
	}
	for snippet, why := range forbidden {
		assert.NotContains(t, desc, snippet,
			"ShellTool.Description() reintroduced a known-wrong claim %q — %s", snippet, why)
	}
}

// TestShellTool_SchemaKeepsCommandRequired pins that the LLM-facing schema
// still declares command as required. Rejection message customization
// flows through OnMissingRequiredFields (see below) so the model still
// sees the honest spec at call time but gets an actionable message on
// screwup.
func TestShellTool_SchemaKeepsCommandRequired(t *testing.T) {
	tool := ShellTool{}
	schema := tool.InputSchema()
	assert.Contains(t, schema.Properties, "command")
	assert.Contains(t, schema.Properties, "work_dir")
	assert.Equal(t, []string{"command"}, schema.Required,
		"Required stays honest so the LLM sees the correct spec")
}

// TestShellTool_EmptyCommandRejectedByCall pins the belt-and-suspenders
// empty-check inside Call(). Planner-level validation normally catches
// this via schema-Required + OnMissingRequiredFields, but Call() is
// invoked directly in tests and by custom invokers, so the defensive
// check stays.
func TestShellTool_EmptyCommandRejectedByCall(t *testing.T) {
	tool := ShellTool{}
	cases := []struct {
		name string
		req  core.NBToolCallRequest
	}{
		{"nil arguments and empty command", core.NBToolCallRequest{}},
		{"whitespace-only command", core.NBToolCallRequest{Command: "   \n\t  "}},
		{"empty command in arguments", core.NBToolCallRequest{Arguments: map[string]any{"command": ""}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, err := tool.Call(core.NbToolContext{}, c.req)
			assert.Error(t, err)
			assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
			assert.Contains(t, resp.Data, "empty 'command'")
			assert.Contains(t, resp.Data, "drop this action",
				"must nudge the model at the universal recovery — drop the action if no work")
		})
	}
}

// The logs agent holds shell_execute, so on an account whose log backend counts lines the
// shell description must not offer nbctl count queries next to the prompt's count form:
// the counting sentence is swapped, and nothing else changes.
func TestShellNbctlHint_CountingSentenceFollowsTheAccount(t *testing.T) {
	// strings.Replace is a no-op when the sentence drifts; pin it to the hint.
	require.Contains(t, shellNbctlHint, shellNbctlCountAdvice)

	var providerJSON string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(providerJSON))
	}))
	t.Cleanup(srv.Close)
	prev := config.Config
	t.Cleanup(func() { config.Config = prev })
	config.Config.ServiceEndpoint = srv.URL
	config.Config.LlmServerWorkspaceNbctlEnabled = true
	config.Config.LlmServerFetchLogsCountModeEnabled = true
	newAccount := func(t *testing.T) string {
		account := fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
		security.SetTenantIdCacheForTest(account, "tenant-1")
		return account
	}

	t.Run("a backend that counts", func(t *testing.T) {
		providerJSON = `{"provider":"otel_clickhouse","capabilities":{"supports_log_count":true}}`
		desc := ShellTool{AccountId: newAccount(t)}.Description()
		assert.Contains(t, desc, shellLogsCountAdvice)
		assert.NotContains(t, desc, shellNbctlCountAdvice)
		assert.Equal(t, strings.Replace(shellToolDescription+shellNbctlHint, shellNbctlCountAdvice, shellLogsCountAdvice, 1), desc, "only the counting sentence changes")
	})

	t.Run("a backend that cannot count", func(t *testing.T) {
		providerJSON = `{"provider":"signoz"}`
		assert.Equal(t, shellToolDescription+shellNbctlHint, ShellTool{AccountId: newAccount(t)}.Description())
	})

	t.Run("count mode switched off", func(t *testing.T) {
		providerJSON = `{"provider":"otel_clickhouse","capabilities":{"supports_log_count":true}}`
		config.Config.LlmServerFetchLogsCountModeEnabled = false
		t.Cleanup(func() { config.Config.LlmServerFetchLogsCountModeEnabled = true })
		assert.Equal(t, shellToolDescription+shellNbctlHint, ShellTool{AccountId: newAccount(t)}.Description())
	})

	t.Run("no account", func(t *testing.T) {
		assert.Equal(t, shellToolDescription+shellNbctlHint, ShellTool{}.Description())
	})
}

// A file read again after a later command rewrote it must not come from the turn cache (#48602).
func TestShellResultCanChange(t *testing.T) {
	assert.True(t, core.ResultCanChange(ShellTool{}))
}
