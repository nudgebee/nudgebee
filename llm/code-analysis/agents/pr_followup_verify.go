package agents

import (
	"path"
	"path/filepath"
	"strings"
)

// normalizeRepoPath turns a path reported by a tool or the LLM (absolute,
// "./"-prefixed, backslashed) into a clean repo-relative slash path.
func normalizeRepoPath(workspaceDir, p string) string {
	p = strings.TrimSpace(filepath.ToSlash(p))
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		rel, err := filepath.Rel(workspaceDir, filepath.FromSlash(p))
		if err != nil || strings.HasPrefix(rel, "..") {
			return ""
		}
		p = filepath.ToSlash(rel)
	}
	p = path.Clean(p)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return ""
	}
	return p
}

// buildAllowlist is the set of repo-relative files this run is allowed to
// commit: what the agent changed through its mutation tools plus what it
// reported in submit_analysis.
func buildAllowlist(workspaceDir string, sources ...[]string) map[string]bool {
	set := map[string]bool{}
	for _, src := range sources {
		for _, f := range src {
			if n := normalizeRepoPath(workspaceDir, f); n != "" {
				set[n] = true
			}
		}
	}
	return set
}

// parsePorcelainZ returns the dirty paths from `git status --porcelain -z`.
// A rename/copy entry yields both its new and old path.
func parsePorcelainZ(out string) []string {
	var paths []string
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		paths = append(paths, e[3:])
		if (e[0] == 'R' || e[0] == 'C' || e[1] == 'R' || e[1] == 'C') && i+1 < len(entries) {
			i++
			paths = append(paths, entries[i])
		}
	}
	return paths
}
