package workspace

import (
	"context"
	"path"
	"strings"
)

// runsDir holds one subdirectory per run inside a conversation's workspace.
const runsDir = "runs"

// runScopeKey carries the current run's workspace subdirectory.
//
// A workspace belongs to a conversation, and an alert's conversation is reused
// for every firing, so without this the files one firing writes are still in
// the directory the next firing lists. An investigation then opened a file left
// by a run days earlier and reported it as today's evidence (#43290): on one dev
// conversation the alert fired 21 times over 28 days into one directory, and a
// run's first command was `head` of another run's saved output.
//
// Scoping the run gives each firing its own directory for the shell's working
// directory and for the files the server saves for it, so `ls` shows that run's
// own files. Earlier runs stay on disk alongside, readable by a person and by an
// explicit path, just not found by looking around.
//
// Unset means no scope and the conversation's own directory, which is what a
// person's chat wants: a later turn there should still see the file an earlier
// turn wrote.
type runScopeKey struct{}

// WithRunScope marks ctx as belonging to run runID. A runID that is empty or
// not a plain identifier is ignored, leaving the conversation-wide behaviour.
func WithRunScope(ctx context.Context, runID string) context.Context {
	if ctx == nil || !isPlainRunID(runID) {
		return ctx
	}
	return context.WithValue(ctx, runScopeKey{}, runID)
}

// RunScopeDir is the run's directory relative to the workspace, or "" when this
// turn is not scoped to a run.
func RunScopeDir(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	runID, _ := ctx.Value(runScopeKey{}).(string)
	if runID == "" {
		return ""
	}
	return runsDir + "/" + runID
}

// isPlainRunID keeps anything that could escape the workspace, or confuse the
// shell, out of a directory name and out of a command. Message ids are UUIDs.
func isPlainRunID(runID string) bool {
	if runID == "" || len(runID) > 64 {
		return false
	}
	for _, r := range runID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// ScopedPath resolves p inside the active run's workspace directory when
// WithRunScope is set on ctx, or returns p unchanged for unscoped turns and
// absolute paths. Callers that post directly to /api/v1/files/save (instead of
// SaveFile) must scope their path with ScopedPath so ReadFileStream and
// shell_execute find the saved file inside the run directory.
func ScopedPath(ctx context.Context, p string) string {
	return scopedPath(ctx, p)
}

// scopedPath places a saved or read file inside this run's directory. An
// absolute path and an unscoped turn are left alone; a path that already names
// the run's directory is not nested again.
//
// The path is cleaned as if rooted at the run's directory first. path.Join
// cleans its result but does not contain it — path.Join("runs/a", "../../x") is
// "x" — so a relative path with enough parent segments would otherwise step out
// of the run, and out of the isolation this exists to provide.
func scopedPath(ctx context.Context, p string) string {
	dir := RunScopeDir(ctx)
	if dir == "" || p == "" || strings.HasPrefix(p, "/") {
		return p
	}
	// Rooting at "/" turns any number of leading ".." into a no-op, so the
	// result can only ever be below the run's directory.
	contained := strings.TrimPrefix(path.Clean("/"+p), "/")
	if contained == "" || contained == "." {
		// ".", ".." and "a/.." all clean to "/", leaving nothing. Returning the
		// caller's path here would hand back an unscoped "..", which is the
		// escape this cleaning exists to stop; the run's own directory is what
		// those paths mean once contained.
		return dir
	}
	if contained == dir || strings.HasPrefix(contained, dir+"/") {
		return contained
	}
	return path.Join(dir, contained)
}

// scopedCommand runs a command in this run's directory, creating it first. The
// `cd` is a separate line rather than `cd x; cmd` because agents write heredocs
// (`python3 - <<'PY' ... PY`), and a leading `cmd;` would still be read as one
// line by the shell. `|| exit 1` keeps a command from running workspace-wide if
// the directory cannot be made, which would quietly reintroduce the bug.
func scopedCommand(ctx context.Context, command string) string {
	dir := RunScopeDir(ctx)
	if dir == "" || strings.TrimSpace(command) == "" {
		return command
	}
	return "mkdir -p " + dir + " || exit 1\ncd " + dir + " || exit 1\n" + command
}
