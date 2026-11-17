package session

import (
	"strings"

	"nudgebee/code-analysis-agent/internal/credentials"
	"nudgebee/code-analysis-agent/planners"
)

// BuildConfig holds optional custom build/lint/test commands for verification.
// When provided, these commands override auto-detection by the agent.
type BuildConfig struct {
	SetupCommand string `json:"setup_command,omitempty"` // e.g., "npm ci --legacy-peer-deps"
	LintCommand  string `json:"lint_command,omitempty"`  // e.g., "npm run lint"
	BuildCommand string `json:"build_command,omitempty"` // e.g., "npm run build"
	TestCommand  string `json:"test_command,omitempty"`  // e.g., "npm test"
}

// SessionContext holds all the shared information for a single analysis session.
// It acts as a "case file" that is passed between agents.
type SessionContext struct {
	AnalysisID       string
	OriginalQuery    string
	Task             string // Delegated task from caller (when distinct from OriginalQuery)
	InitialLogs      string
	RepoContext      *planners.RepositoryContext
	Credentials      *credentials.ResolvedCredentials // Secure credentials for tools
	WorkingDirectory string                           // Current working directory for tools (set after repo clone)
	Scratchpad       string                           // Accumulates thoughts, tool calls, and discoveries from each agent
	EventID          string                           // Event ID for linking back to NudgeBee event investigation
	RecommendationID string                           // Recommendation ID for linking back to NudgeBee recommendation
	WorkflowID       string                           // Workflow definition ID for linking a raised PR back to the originating workflow
	Bee              string                           // Worker Bee whose run asked for this analysis; a raised PR names it
	BeeDisplayName   string                           // That bee's display name
	BeeRunID         string                           // The bee run that asked; a raised PR links to it on the bee's page
	AccountID        string                           // Account ID for constructing recommendation URLs
	BuildConfig      *BuildConfig                     // Optional custom build/lint/test commands for verification
	Mode             string                           // "explore" (read-only) or "fix"; templates render mode-specific instructions
	BaseDiff         string                           // Optional prior diff for the same fix (verify-and-adapt, not re-derive); fix-mode only
	SkillsContext    string                           // Operator-authored skills (rendered <skills> block) forwarded by llm-server; injected into agent prompts
	RepoFacts        string                           // Stable repository facts (module roots + verify commands) discovered once at clone; injected into every agent's prompt
	RunMemory        *planners.RunMemory              // Per-run working memory shared across phases (read cache; lifetime = one /analyze run, not persisted across runs)
}

// AddToScratchpad appends investigation notes to the shared context
func (sc *SessionContext) AddToScratchpad(agentName, entry string) {
	if sc.Scratchpad != "" {
		sc.Scratchpad += "\n\n"
	}
	sc.Scratchpad += "=== " + agentName + " ===" + "\n" + entry
}

// GetScratchpad returns the accumulated investigation history
func (sc *SessionContext) GetScratchpad() string {
	return sc.Scratchpad
}

// FormatQuerySection returns the formatted query section for agent prompts.
// When Task is distinct from OriginalQuery, it formats both the original user request
// and the delegated task. Otherwise, it formats the original user query.
func (sc *SessionContext) FormatQuerySection() string {
	if sc == nil {
		return ""
	}
	if sc.Task != "" && sc.OriginalQuery != "" && !strings.EqualFold(sc.Task, sc.OriginalQuery) {
		return "=== USER REQUEST ===\n" + sc.OriginalQuery + "\n\n=== DELEGATED TASK ===\n" + sc.Task + "\n\n"
	}
	return "=== USER QUERY ===\n" + sc.OriginalQuery + "\n\n"
}
