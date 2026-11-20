package workspace

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnscopedTurnIsUnchanged(t *testing.T) {
	ctx := context.Background()

	assert.Equal(t, "", RunScopeDir(ctx))
	assert.Equal(t, "evidence.json", scopedPath(ctx, "evidence.json"))
	assert.Equal(t, "ls -la", scopedCommand(ctx, "ls -la"))
}

func TestRunScopePlacesFilesAndCommandsInTheRunsDirectory(t *testing.T) {
	ctx := WithRunScope(context.Background(), "ed838c6b-de70-41e0-bc3e-a68879da30b7")

	assert.Equal(t, "runs/ed838c6b-de70-41e0-bc3e-a68879da30b7", RunScopeDir(ctx))
	assert.Equal(t, "runs/ed838c6b-de70-41e0-bc3e-a68879da30b7/evidence.json", scopedPath(ctx, "evidence.json"))

	cmd := scopedCommand(ctx, "ls -la")
	assert.Equal(t, "mkdir -p runs/ed838c6b-de70-41e0-bc3e-a68879da30b7 || exit 1\ncd runs/ed838c6b-de70-41e0-bc3e-a68879da30b7 || exit 1\nls -la", cmd)
}

// A command that cannot reach its own directory must not run workspace-wide,
// which is the state this change exists to end.
func TestScopedCommandStopsWhenTheDirectoryCannotBeMade(t *testing.T) {
	ctx := WithRunScope(context.Background(), "run-1")

	cmd := scopedCommand(ctx, "cat evidence.json")

	assert.Contains(t, cmd, "mkdir -p runs/run-1 || exit 1")
	assert.Contains(t, cmd, "cd runs/run-1 || exit 1")
}

// Agents write heredocs, so the cd must be its own line: `cd x; python3 - <<'PY'`
// leaves the heredoc body attached to the same line in some shells.
func TestScopedCommandKeepsAHeredocOnItsOwnLine(t *testing.T) {
	heredoc := "python3 - <<'PY'\nimport json\nprint(json.load(open('metrics_log.json')))\nPY"

	cmd := scopedCommand(WithRunScope(context.Background(), "run-1"), heredoc)

	lines := strings.Split(cmd, "\n")
	assert.Equal(t, "mkdir -p runs/run-1 || exit 1", lines[0])
	assert.Equal(t, "cd runs/run-1 || exit 1", lines[1])
	assert.Equal(t, "python3 - <<'PY'", lines[2])
	assert.True(t, strings.HasSuffix(cmd, "\nPY"), "heredoc terminator must stay last")
}

func TestAlreadyScopedPathIsNotNested(t *testing.T) {
	ctx := WithRunScope(context.Background(), "run-1")

	assert.Equal(t, "runs/run-1/a.json", scopedPath(ctx, "runs/run-1/a.json"))
	assert.Equal(t, "runs/run-1", scopedPath(ctx, "runs/run-1"))
}

func TestAbsolutePathIsLeftAlone(t *testing.T) {
	ctx := WithRunScope(context.Background(), "run-1")

	assert.Equal(t, "/tmp/evidence.json", scopedPath(ctx, "/tmp/evidence.json"))
}

// A run id that could escape the workspace or reach the shell is refused, and
// refusing it falls back to today's conversation-wide behaviour rather than
// writing somewhere unexpected.
func TestUnsafeRunIdIsIgnored(t *testing.T) {
	for _, bad := range []string{"", "../../etc", "a/b", "run 1", "run;rm -rf /", "run$(whoami)", strings.Repeat("x", 65)} {
		ctx := WithRunScope(context.Background(), bad)
		assert.Equal(t, "", RunScopeDir(ctx), "run id %q must be refused", bad)
		assert.Equal(t, "a.json", scopedPath(ctx, "a.json"))
		assert.Equal(t, "ls", scopedCommand(ctx, "ls"))
	}
}

func TestEmptyCommandIsNotWrapped(t *testing.T) {
	ctx := WithRunScope(context.Background(), "run-1")

	assert.Equal(t, "   ", scopedCommand(ctx, "   "))
}

// path.Join cleans but does not contain: path.Join("runs/a", "../../x") is "x".
// A path from a request must not be able to step out of the run's directory,
// or out of the isolation this package exists to provide.
func TestParentSegmentsCannotEscapeTheRunDirectory(t *testing.T) {
	ctx := WithRunScope(context.Background(), "run-1")

	for _, p := range []string{
		"../other-run/evidence.json",
		"../../etc/passwd",
		"../../../../../../etc/shadow",
		"a/../../b.json",
		"./../x",
	} {
		got := scopedPath(ctx, p)
		assert.True(t, strings.HasPrefix(got, "runs/run-1/"),
			"%q must stay under the run directory, got %q", p, got)
		assert.NotContains(t, got, "..", "%q must be cleaned, got %q", p, got)
	}
}

func TestUncleanButContainedPathIsCleaned(t *testing.T) {
	ctx := WithRunScope(context.Background(), "run-1")

	assert.Equal(t, "runs/run-1/a/b.json", scopedPath(ctx, "./a/./b.json"))
	assert.Equal(t, "runs/run-1/b.json", scopedPath(ctx, "a/../b.json"))
}

// ".", ".." and "a/.." clean away to nothing. They must mean the run's own
// directory, not the caller's unscoped path, which would escape it.
func TestPathsResolvingToNothingClampToTheRunDirectory(t *testing.T) {
	ctx := WithRunScope(context.Background(), "run-1")

	for _, p := range []string{".", "..", "a/..", "./.", "../..", "a/b/../.."} {
		assert.Equal(t, "runs/run-1", scopedPath(ctx, p), "%q must clamp to the run directory", p)
	}
}
