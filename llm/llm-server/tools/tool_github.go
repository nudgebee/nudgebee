package tools

import (
	"errors"
	"fmt"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/utils"
	"nudgebee/llm/workspace"
	"os"
	"strings"
)

const ToolExecuteGithubCliCommand = "github_execute"

func init() {
	core.RegisterNBToolFactory(ToolExecuteGithubCliCommand, func(accountId string) (core.NBTool, error) {
		return GithubCliTool{AccountId: accountId}, nil
	})
}

type GithubCliTool struct {
	AccountId string
}

func (m GithubCliTool) Name() string {
	return ToolExecuteGithubCliCommand
}

func (m GithubCliTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

// ShellCommandPrefixes returns the shell command prefixes that map to this
// tool. Implements core.ShellWrappable so shell_execute's classifier can
// delegate confirmation-gate decisions to this tool when the LLM invokes
// the CLI via `shell_execute("gh ...")` instead of `github_execute`.
func (m GithubCliTool) ShellCommandPrefixes() []string { return []string{"gh"} }

func (m GithubCliTool) Description() string {
	return `Executes Github CLI ('gh') commands based on natural language queries. This tool allows you to interact with GitHub resources like repositories, issues, pull requests, actions, etc.

		**Usage:**

		* **Prioritize this tool:** Whenever you need to interact with GitHub resources or perform GitHub operations, use this tool.
		* **Input:** Provide a valid, 'gh' command as input. Always pass --repo owner/repo: gh cannot infer the repository from a local clone here.
		* **Output:** The tool will return the raw output of the executed 'gh' command.

		**Examples:**

		* 'gh issue list --repo nudgebee/llm-server --state open'
		* 'gh pr view 123 --repo nudgebee/llm-server --json title,body'
		* 'gh workflow list --repo owner/repo'
		* 'gh api repos/owner/repo/actions/runs --jq .workflow_runs[0].id'

		**Important Notes:**

		* Ensure the 'gh' command is correctly formatted with appropriate subcommands and flags.
		* Specify the repository using '--repo owner/repo' when the context isn't clear.
		* Use the output of this tool to inform your responses and suggestions to the user.
		* Consider using '--json' and '--template' flags with 'gh' or piping to 'jq' for structured data when appropriate.
		`
}

func (m GithubCliTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "Github CLI command to execute",
			},
		},
		Required: []string{"command"},
	}
}

func (m GithubCliTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {

	nbRequestContext.Ctx.GetLogger().Info("github: executing executeShellCommand tool call", "query", input.Command)

	if nbRequestContext.ToolConfig.Name == "" {
		return core.NBToolResponse{}, fmt.Errorf("no tool configs found for - %s, please configure", m.Name())
	}

	command := strings.TrimSpace(input.Command)

	if scmProxied(&nbRequestContext.ToolConfig, ToolExecuteGithubCliCommand) {
		env := scmProxyEnv(nbRequestContext, &nbRequestContext.ToolConfig, nil)
		return m.execute(nbRequestContext, expandEscapedNewlines(command), env)
	}

	// Extract auth_type, url, and password from tool config
	authType := ""
	apiUrl := ""
	password := ""
	for _, v := range nbRequestContext.ToolConfig.Values {
		if v.Name == "auth_type" {
			authType = v.Value
		}
		if v.Name == "url" {
			apiUrl = v.Value
		}
		if v.Name == "password" {
			password = v.Value
		}
	}

	// For GitHub App authentication, get installation token
	githubToken := password
	if authType == "application" {
		// Local-dev escape hatch: a local llm-server has no GitHub App
		// credentials (GITHUB_APP_ID/GITHUB_PRIVATE_KEY) provisioned, so the
		// installation-token exchange below always fails there even though
		// the tenant's DB config is otherwise correct. GITHUB_TOKEN matches
		// the existing local-testing fallback in agent_code2.go's
		// resolveGitToken — reuse the same var instead of adding a new one.
		if localToken := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); localToken != "" {
			githubToken = localToken
		} else {
			installationID := int64(0)
			if _, err := fmt.Sscanf(password, "%d", &installationID); err != nil {
				return core.NBToolResponse{}, errors.New("invalid installation_id in password field: not a number")
			}

			token, err := utils.GetGithubAppInstallationToken(nbRequestContext.Ctx.GetContext(), apiUrl, installationID)
			if err != nil {
				nbRequestContext.Ctx.GetLogger().Error("github: unable to get installation token", "error", err.Error())
				return core.NBToolResponse{}, fmt.Errorf("failed to get GitHub App installation token: %w", err)
			}
			githubToken = token
		}
	}

	command = expandEscapedNewlines(command)

	// Prepare env with GITHUB_TOKEN
	env := map[string]string{
		"GITHUB_TOKEN": githubToken,
	}
	return m.execute(nbRequestContext, command, env)
}

// execute runs a gh command in the conversation's workspace with env.
func (m GithubCliTool) execute(nbRequestContext core.NbToolContext, command string, env map[string]string) (core.NBToolResponse, error) {
	wm := workspace.NewWorkspaceManager()
	env[workspace.ENV_NB_TOOL_CONFIG_NAME] = nbRequestContext.ToolConfig.Name

	// Use the encapsulated lazy creation/execution logic
	// Use nbRequestContext.AccountId as it is guaranteed to be populated from the session
	execCommand, execEnv := withPipelineStatus(command, env)
	response, err := wm.ExecuteOrLazyCreate(nbRequestContext.Ctx, nbRequestContext.AccountId, nbRequestContext.ConversationId, execCommand, execEnv)

	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("github: unable to execute shell script", "error", err.Error(), "command", command)
		if response == "" {
			response = err.Error()
		}
		return core.NBToolResponse{
			Data:   cliRecoveryEnvelope(response, githubErrorHint(response), "gh", "gh <subcommand> --help"),
			Status: core.NBToolResponseStatusError,
		}, err
	}

	// A command piped into grep, tail, head, sed or awk already chose its lines; it is not reduced again.
	isLogView := strings.Contains(command, "run view") && (strings.Contains(command, "--log") || strings.Contains(command, "--log-failed"))
	if isLogView && !pipesToLineSelector(command) {
		response = ReduceCILog(response, "gh")
	}

	return githubReply(nbRequestContext, response), nil
}

// githubReply judges a gh reply that exited 0 by its fields: a JSON object with
// a non-empty top-level "error"/"errors" (a `gh api graphql` failure prints one
// and still exits 0). Plain text and JSON arrays are never judged. Counted only
// until github_execute is listed in LlmServerToolReportedFailureEnforceTools.
func githubReply(nbCtx core.NbToolContext, response string) core.NBToolResponse {
	return withReportedFailure(nbCtx, ToolExecuteGithubCliCommand, core.NBToolResponse{
		Data:   response,
		Type:   core.NBToolResponseTypeText,
		Status: core.NBToolResponseStatusSuccess,
	}, core.FailureRules{})
}

// githubErrorHint returns an actionable recovery hint for the two gh CLI
// failure classes the model most often thrashes on: invalid --json fields and
// unknown flags. Both surface answers the model already has (gh prints the valid
// field list / usage in the error), yet the model tends to switch to a different
// command instead of reading it. The hint steers it to correct THIS command —
// read the printed field list, use GraphQL timelineItems for PR↔issue linkage,
// sort/aggregate via --jq. Returns "" for unrecognized errors so the raw gh
// output is preserved unchanged (matching shellErrorHint's contract).
func githubErrorHint(rawError string) string {
	lower := strings.ToLower(rawError)
	switch {
	case strings.Contains(lower, "unknown json field"):
		return "That --json field is not valid for this gh subcommand. Use only the names listed under \"Available fields:\" in the error above. In particular, `gh issue list` and `gh search issues` do NOT expose a `pullRequests` field — to find PRs linked to an issue, use `gh api graphql` and read the issue's timelineItems (CROSS_REFERENCED_EVENT / CONNECTED_EVENT) instead. Run `gh <subcommand> --help` to see the valid --json fields."
	case strings.Contains(lower, "unknown flag"), strings.Contains(lower, "unknown shorthand flag"):
		return "That flag is not valid for this gh subcommand (for example, `gh issue list` has no `--sort` or `--direction`). Run `gh <subcommand> --help` to see valid flags, and do sorting/counting/grouping with `--jq` (sort_by, group_by, length). Correct this command rather than switching to a different one."
	}
	return ""
}

func (m GithubCliTool) ConfigSchema(ctx *security.RequestContext) core.ToolConfigSchema {
	return core.ToolConfigSchema{
		Type:         core.ToolSchemaTypeObject,
		Required:     []string{"id", "name", "username", "url", "password", "auth_type", "projects"},
		ConfigType:   "github",
		ConfigSource: core.ToolConfigSourceTicket,
		Properties:   map[string]core.ToolSchemaProperty{},
	}
}

func (m GithubCliTool) InferToolRequestTypePrompt(ctx *security.RequestContext, toolName, input string) (string, error) {
	prompt := `You are a Github security expert. Your task is to classify a 'gh' CLI command.

	Based on the provided command, you must categorize its intent into exactly one of the following types:
	* create
	* update
	* delete
	* read

	Your answer must be a single word without any explanations and internal thoughts added added. If you cannot definitively classify the command's intent, answer 'unknown'.

	Examples:

	input: gh issue list
	answer: read

	input: gh pr view 123
	answer: read

	input: gh repo view my-repo
	answer: read

	input: gh gist list
	answer: read

	input: gh issue create --title "New bug" --body "I found a bug"
	answer: create

	input: gh repo create my-new-repo --public
	answer: create

	input: gh gist create my-file.txt
	answer: create

	input: gh pr edit 123 --add-label "bug"
	answer: update

	input: gh issue comment 123 --body "This is a comment"
	answer: update

	input: gh pr merge 123 --squash
	answer: update

	input: gh secret set MY_SECRET --body "my-secret-value"
	answer: update

	input: gh workflow run my-workflow.yml
	answer: update

	input: gh issue delete 123
	answer: delete

	input: gh repo delete my-repo --yes
	answer: delete

	input: gh gist delete 123456
	answer: delete
	`
	return prompt, nil
}

func (m GithubCliTool) InferToolRequestType(ctx *security.RequestContext, toolName, input string) (core.ToolRequestType, error) {
	command := expandEscapedNewlines(extractCommandFromToolInput(input))
	requestType := inferGithubRequestType(command)
	if requestType == "" {
		requestType = classifyOwnCLIChain(ctx, command, inferGithubRequestType, "gh")
	}
	if requestType == "" {
		ctx.GetLogger().Warn("github: action not recognized by heuristic, falling through to LLM classification", "input", input)
	}
	return requestType, nil
}
