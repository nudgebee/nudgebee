package agents

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeRepoFile(t *testing.T, clone, rel, content string) {
	t.Helper()
	p := filepath.Join(clone, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// committedFiles lists the files in HEAD's commit.
func committedFiles(t *testing.T, clone string) []string {
	t.Helper()
	out := strings.TrimSpace(pushProbeGitCmd(t, clone, "show", "--name-only", "--format=", "HEAD"))
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// A dirty file outside the run's allowlist must never be staged, even when the
// total diff is far under autoCommitMaxFiles. The legitimate multi-file change
// still lands.
func TestAutoCommitOrDiscard_UnexpectedFilesNeverStaged(t *testing.T) {
	a, clone, preHead := newAutoCommitFixture(t)
	writeRepoFile(t, clone, "f.txt", "changed\n")
	writeRepoFile(t, clone, "docs/new.md", "legit second file\n")
	writeRepoFile(t, clone, "poetry.lock", "verify-step churn\n")

	allow := buildAllowlist(clone, []string{"f.txt", "./docs/new.md"})
	committed, head, _ := a.autoCommitOrDiscard(context.Background(), preHead, "main", "multi file fix", "PR", "36914", allow)
	if !committed {
		t.Fatal("expected the allowlisted multi-file change to commit")
	}
	got := strings.Join(committedFiles(t, clone), ",")
	if got != "docs/new.md,f.txt" {
		t.Fatalf("committed files = %q, want only the allowlisted pair", got)
	}
	if !a.headPushedToRemote(head, "main") {
		t.Fatal("commit did not reach the remote")
	}
	if status := strings.TrimSpace(pushProbeGitCmd(t, clone, "status", "--porcelain")); !strings.Contains(status, "poetry.lock") {
		t.Fatalf("unexpected file should remain untouched and dirty, status=%q", status)
	}
}

// Only unexpected files dirty: nothing is committed.
func TestAutoCommitOrDiscard_OnlyUnexpectedFilesCommitsNothing(t *testing.T) {
	a, clone, preHead := newAutoCommitFixture(t)
	writeRepoFile(t, clone, "stray.txt", "x\n")

	committed, head, v := a.autoCommitOrDiscard(context.Background(), preHead, "main", "s", "PR", "36914", buildAllowlist(clone, []string{"f.txt"}))
	if committed || head != preHead || v != nil {
		t.Fatalf("committed=%v head=%q verification=%v, want a no-op", committed, head, v)
	}
}

// Allowlisted but unchanged (agent rewrote identical content): no-op.
func TestAutoCommitOrDiscard_NoOpChange(t *testing.T) {
	a, clone, preHead := newAutoCommitFixture(t)
	writeRepoFile(t, clone, "f.txt", "base\n")

	committed, head, _ := a.autoCommitOrDiscard(context.Background(), preHead, "main", "s", "PR", "36914", buildAllowlist(clone, []string{"f.txt"}))
	if committed || head != preHead {
		t.Fatalf("committed=%v head=%q, want no-op at %q", committed, head, preHead)
	}
}

func goModFixture(t *testing.T, clone string) {
	t.Helper()
	writeRepoFile(t, clone, "svc/go.mod", "module example.com/svc\n\ngo 1.21\n")
	writeRepoFile(t, clone, "svc/main.go", "package svc\n\nfunc Ok() int { return 1 }\n")
	pushProbeGitCmd(t, clone, "add", ".")
	pushProbeGitCmd(t, clone, "commit", "-qm", "add svc")
	pushProbeGitCmd(t, clone, "push", "-q")
}

func requireGo(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
}

// Clean change in a Go module: verified, with the verbatim command and exit 0.
func TestAutoCommitOrDiscard_CleanGoChangeVerified(t *testing.T) {
	requireGo(t)
	a, clone, _ := newAutoCommitFixture(t)
	goModFixture(t, clone)
	pre := strings.TrimSpace(pushProbeGitCmd(t, clone, "rev-parse", "HEAD"))
	writeRepoFile(t, clone, "svc/main.go", "package svc\n\nfunc Ok() int { return 2 }\n")

	committed, _, v := a.autoCommitOrDiscard(context.Background(), pre, "main", "tweak", "PR", "36914", buildAllowlist(clone, []string{"svc/main.go"}))
	if !committed {
		t.Fatal("expected clean change to commit")
	}
	if v == nil || v.Status != VerificationVerified || len(v.Steps) == 0 || v.Steps[0].ExitCode != 0 || !strings.Contains(v.Steps[0].Command, "go build") {
		t.Fatalf("verification = %+v, want verified with a go build step at exit 0", v)
	}
}

// A real compile error fails verification, blocks the commit, and records the
// non-zero exit code and compiler output.
func TestAutoCommitOrDiscard_CompileFailureBlocksCommit(t *testing.T) {
	requireGo(t)
	a, clone, _ := newAutoCommitFixture(t)
	goModFixture(t, clone)
	pre := strings.TrimSpace(pushProbeGitCmd(t, clone, "rev-parse", "HEAD"))
	writeRepoFile(t, clone, "svc/main.go", "package svc\n\nfunc Ok() int { return \"nope\" }\n")

	committed, head, v := a.autoCommitOrDiscard(context.Background(), pre, "main", "break", "PR", "36914", buildAllowlist(clone, []string{"svc/main.go"}))
	if committed || head != pre {
		t.Fatalf("committed=%v head=%q, a failing build must not be committed", committed, head)
	}
	if v == nil || v.Status != VerificationFailed {
		t.Fatalf("verification = %+v, want failed", v)
	}
	var evidence bool
	for _, s := range v.Steps {
		if !s.Passed && s.ExitCode != 0 && strings.Contains(s.Output, "main.go") {
			evidence = true
		}
	}
	if !evidence {
		t.Fatalf("expected a failed step with non-zero exit code and compiler output, got %+v", v.Steps)
	}
}

// With no go toolchain on PATH the check cannot run: that is an environment
// problem (unverified), never a code failure, and the commit still lands.
func TestAutoCommitOrDiscard_MissingToolchainIsUnverified(t *testing.T) {
	requireGo(t)
	a, clone, _ := newAutoCommitFixture(t)
	goModFixture(t, clone)
	pre := strings.TrimSpace(pushProbeGitCmd(t, clone, "rev-parse", "HEAD"))
	writeRepoFile(t, clone, "svc/main.go", "package svc\n\nfunc Ok() int { return 3 }\n")

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found")
	}
	bin := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	committed, _, v := a.autoCommitOrDiscard(context.Background(), pre, "main", "tweak", "PR", "36914", buildAllowlist(clone, []string{"svc/main.go"}))
	if !committed {
		t.Fatal("an unverifiable change must still commit")
	}
	if v == nil || v.Status != VerificationUnverified {
		t.Fatalf("verification = %+v, want unverified", v)
	}
}

func TestNormalizeRepoPath(t *testing.T) {
	ws := "/ws"
	cases := map[string]string{
		"a/b.go":      "a/b.go",
		"./a/b.go":    "a/b.go",
		"/ws/a/b.go":  "a/b.go",
		"/etc/passwd": "",
		"../x":        "",
		"..":          "",
		"":            "",
	}
	for in, want := range cases {
		if got := normalizeRepoPath(ws, in); got != want {
			t.Errorf("normalizeRepoPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParsePorcelainZ_Rename(t *testing.T) {
	got := parsePorcelainZ("R  new.txt\x00old.txt\x00?? x y.txt\x00 M a.go\x00")
	want := []string{"new.txt", "old.txt", "x y.txt", "a.go"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v want %v", got, want)
	}
}

// The LLM stopped between `git add` and `git commit`: a lockfile it staged
// earlier must not ride along with the allowlisted file.
func TestAutoCommitOrDiscard_PreStagedUnexpectedFileNotCommitted(t *testing.T) {
	a, clone, preHead := newAutoCommitFixture(t)
	writeRepoFile(t, clone, "poetry.lock", "staged churn\n")
	pushProbeGitCmd(t, clone, "add", "poetry.lock")
	writeRepoFile(t, clone, "f.txt", "changed\n")

	committed, _, _ := a.autoCommitOrDiscard(context.Background(), preHead, "main", "fix", "PR", "36914", buildAllowlist(clone, []string{"f.txt"}))
	if !committed {
		t.Fatal("expected the allowlisted change to commit")
	}
	if got := strings.Join(committedFiles(t, clone), ","); got != "f.txt" {
		t.Fatalf("committed files = %q, want only f.txt", got)
	}
}

// A local commit the LLM made but never pushed must not be pushed with the
// allowlisted change: `git push` would send it.
func TestAutoCommitOrDiscard_UnpushedLocalCommitFilteredByAllowlist(t *testing.T) {
	a, clone, preHead := newAutoCommitFixture(t)
	writeRepoFile(t, clone, "poetry.lock", "local commit churn\n")
	writeRepoFile(t, clone, "f.txt", "changed\n")
	pushProbeGitCmd(t, clone, "add", "-A")
	pushProbeGitCmd(t, clone, "commit", "-q", "-m", "llm local commit")

	committed, head, _ := a.autoCommitOrDiscard(context.Background(), preHead, "main", "fix", "PR", "36914", buildAllowlist(clone, []string{"f.txt"}))
	if !committed {
		t.Fatal("expected the allowlisted change to commit")
	}
	if got := strings.Join(committedFiles(t, clone), ","); got != "f.txt" {
		t.Fatalf("pushed files = %q, want only f.txt", got)
	}
	if parent := strings.TrimSpace(pushProbeGitCmd(t, clone, "rev-parse", "HEAD~1")); parent != preHead {
		t.Fatalf("HEAD~1 = %q, want preHead %q (the LLM's local commit must not be in history)", parent, preHead)
	}
	if !a.headPushedToRemote(head, "main") {
		t.Fatal("commit did not reach the remote")
	}
}

// Churn outside the allowlist must not trip the size limit and discard the
// real fix.
func TestAutoCommitOrDiscard_UnexpectedChurnDoesNotCountTowardCap(t *testing.T) {
	a, clone, preHead := newAutoCommitFixture(t)
	writeRepoFile(t, clone, "f.txt", "changed\n")
	for i := range autoCommitMaxFiles + 5 {
		writeRepoFile(t, clone, fmt.Sprintf("churn_%d.txt", i), "churn\n")
	}

	committed, _, _ := a.autoCommitOrDiscard(context.Background(), preHead, "main", "fix", "PR", "36914", buildAllowlist(clone, []string{"f.txt"}))
	if !committed {
		t.Fatal("expected the real fix to commit despite unexpected churn")
	}
	if got := strings.Join(committedFiles(t, clone), ","); got != "f.txt" {
		t.Fatalf("committed files = %q, want only f.txt", got)
	}
}
