package core

import (
	"bytes"
	"fmt"
	"nudgebee/llm/knowledge"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"regexp"
	"strings"
	"text/template"

	"github.com/samber/lo"
	"github.com/tmc/langchaingo/llms"
)

var slackIDRegex = regexp.MustCompile(`^[CUW][A-Z0-9]{8,}`)

// Platform values a caller may send explicitly on NBAgentRequest.Platform —
// see ConversationApiRequest.Platform. Mirrors the "slack"/"ms_teams"/
// "google_chat" vocabulary notifications-server already uses for its own
// messaging-platform rows.
const (
	PlatformSlack      = "slack"
	PlatformMSTeams    = "ms_teams"
	PlatformGoogleChat = "google_chat"
	PlatformWeb        = "web"
)

// teamsSessionIdPrefixes and googleChatSessionIdPrefix are the SessionId
// shapes watch/notifier.go's isRoutableChatSession already treats as Teams
// (Bot Framework conversation ids) and Google Chat (space names).
var teamsSessionIdPrefixes = []string{"a:", "19:"}

const googleChatSessionIdPrefix = "spaces/"

// resolvePlatform returns the app a conversation is answered in: the caller's
// explicit NBAgentRequest.Platform when set, else a guess from SessionId's
// shape (the only signal available before this field existed, and still the
// fallback for older callers and in-flight conversations). Defaults to
// PlatformWeb when nothing matches — the web app never has to send it, and
// it's the one destination with no table/chart limits to write around.
func resolvePlatform(request NBAgentRequest) string {
	// request.Platform crosses an HTTP boundary (/v1/completions/chat), so a
	// caller could send different casing or stray whitespace; normalize
	// before comparing. Returning the normalized form, not request.Platform
	// as-is, matters: every caller of resolvePlatform compares the result
	// against the lowercase Platform* constants by equality.
	switch normalized := strings.ToLower(strings.TrimSpace(request.Platform)); normalized {
	case PlatformSlack, PlatformMSTeams, PlatformGoogleChat, PlatformWeb:
		return normalized
	}
	if request.SessionId != "" {
		if slackIDRegex.MatchString(request.SessionId) {
			return PlatformSlack
		}
		for _, prefix := range teamsSessionIdPrefixes {
			if strings.HasPrefix(request.SessionId, prefix) {
				return PlatformMSTeams
			}
		}
		if strings.HasPrefix(request.SessionId, googleChatSessionIdPrefix) {
			return PlatformGoogleChat
		}
	}
	return PlatformWeb
}

// fenceLanguageRegex matches a language token on a code fence's opening line
// (e.g. "```markdown\n"), which Slack mrkdwn renders as a literal first line.
var fenceLanguageRegex = regexp.MustCompile("^```[ \\t]*[A-Za-z][A-Za-z0-9_+#.-]*[ \\t]*\\r?\\n")

// Pre-compiled markdown-to-Slack conversion patterns — avoids recompiling on every agent response.
var (
	reCodeBlock        = regexp.MustCompile("(?s)```(.*?)```")
	reInlineCodeDouble = regexp.MustCompile("``([^`]+)``")
	reInlineCode       = regexp.MustCompile("`([^`]+)`")
	reBoldItalic       = regexp.MustCompile(`\*\*\*(.+?)\*\*\*`)
	reBold             = regexp.MustCompile(`\*\*(.+?)\*\*`)
	reNestedItalic     = regexp.MustCompile(`\*(_[^*]+?_)\*`)
	reItalic           = regexp.MustCompile(`\*(.+?)\*`)
	reHeader           = regexp.MustCompile(`(?m)^#+\s+(.*)$`)
	reUnderlineBold    = regexp.MustCompile(`__(.*?)__`)
	reLink             = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	reStrikethrough    = regexp.MustCompile(`~~(.*?)~~`)
)

// citationLabelCleaner drops the characters that would break a Slack link label.
var citationLabelCleaner = strings.NewReplacer("<", "", ">", "", "|", "")

// isSlackRequest checks if the request originated from Slack: request.Platform
// when the caller set it, else resolvePlatform's SessionId-shape guess.
func isSlackRequest(request NBAgentRequest) bool {
	return resolvePlatform(request) == PlatformSlack
}

// convertMarkdownToSlackMarkdown converts an answer to Slack mrkdwn. A step
// citation links to that step on citationPageURL (the app page showing the
// answer); without one it is reduced to its label.
func convertMarkdownToSlackMarkdown(response string, citationPageURL string) string {
	// Map to store code blocks and their placeholders
	codeBlocks := make(map[string]string)
	i := 0

	response = reCodeBlock.ReplaceAllStringFunc(response, func(match string) string {
		match = fenceLanguageRegex.ReplaceAllString(match, "```\n")
		placeholder := fmt.Sprintf("||CODE_BLOCK_%d||", i)
		codeBlocks[placeholder] = match
		i++
		return placeholder
	})

	response = reInlineCodeDouble.ReplaceAllStringFunc(response, func(match string) string {
		inner := match[2 : len(match)-2]
		placeholder := fmt.Sprintf("||CODE_BLOCK_%d||", i)
		codeBlocks[placeholder] = "`" + inner + "`"
		i++
		return placeholder
	})

	response = reInlineCode.ReplaceAllStringFunc(response, func(match string) string {
		placeholder := fmt.Sprintf("||CODE_BLOCK_%d||", i)
		codeBlocks[placeholder] = match
		i++
		return placeholder
	})

	// A step citation's #task-<id> target only resolves inside the app; Slack
	// would show <#task-<id>|Tool - E3> as raw text. Link it to the step on the
	// app page instead, or keep just the label. The result is held out like
	// code so the passes below leave it alone.
	response = anyStepLink.ReplaceAllStringFunc(response, func(link string) string {
		m := anyStepLink.FindStringSubmatch(link)
		label := strings.TrimSpace(citationLabelCleaner.Replace(m[1]))
		if label == "" {
			return ""
		}
		cited := "[" + label + "]"
		if citationPageURL != "" && rowIDTarget.MatchString(m[2]) {
			cited = "<" + citationPageURL + "#task-" + m[2] + "|" + label + ">"
		}
		placeholder := fmt.Sprintf("||CODE_BLOCK_%d||", i)
		codeBlocks[placeholder] = cited
		i++
		return placeholder
	})

	response = reBoldItalic.ReplaceAllString(response, "||BI_S||$1||BI_E||")
	response = reBold.ReplaceAllString(response, "||B_S||$1||B_E||")
	response = reNestedItalic.ReplaceAllString(response, "$1")
	response = reItalic.ReplaceAllString(response, "||I_S||$1||I_E||")
	response = reHeader.ReplaceAllString(response, "*$1*")
	response = reUnderlineBold.ReplaceAllString(response, "*$1*")
	response = reLink.ReplaceAllString(response, "<$2|$1>")
	response = reStrikethrough.ReplaceAllString(response, "~$1~")

	// 4. Replace placeholders with final Slack markup
	response = strings.ReplaceAll(response, "||BI_S||", "_*")
	response = strings.ReplaceAll(response, "||BI_E||", "*_")
	response = strings.ReplaceAll(response, "||B_S||", "*")
	response = strings.ReplaceAll(response, "||B_E||", "*")
	response = strings.ReplaceAll(response, "||I_S||", "_")
	response = strings.ReplaceAll(response, "||I_E||", "_")

	// 5. Restore code blocks
	for placeholder, codeBlock := range codeBlocks {
		response = strings.ReplaceAll(response, placeholder, codeBlock)
	}

	return response
}

// buildStepReferenceParts renders the per-step supporting-data block and, for
// ReAct3-executed responses, a Step Reference Guide that maps each step's
// sequential ID (E1, E2, …) to its tool so the formatter LLM cites real IDs.
// plannerType must be the effective (runtime) type: orchestrating and react
// agents run as react_3 and assign DisplayIDs, so they get the guide too.
// Returns the guide block (empty when not applicable) and the joined supporting data.
func buildStepReferenceParts(response NBAgentResponse, plannerType AgentPlannerType) (guide string, supportingData string) {
	buildGuide := plannerType == AgentPlannerTypeReAct3
	var refGuideLines []string
	var supportingParts []string
	for i, t := range response.AgentStepResponse {
		toolName := ""
		if t.Call.FunctionCall != nil {
			toolName = t.Call.FunctionCall.Name
		}
		if buildGuide {
			// The planner's own id, which the answer already cites. Counting by
			// position drifts from it whenever a step was dropped, replaced or
			// reused from the cache, and the guide then relabels citations.
			stepID := t.DisplayID
			if stepID == "" {
				stepID = fmt.Sprintf("E%d", i+1)
			}
			if toolName != "" {
				refGuideLines = append(refGuideLines, fmt.Sprintf("- %s = %s", stepID, toolName))
			}
			label := stepID
			if toolName != "" {
				label = fmt.Sprintf("%s (%s)", stepID, toolName)
			}
			supportingParts = append(supportingParts, fmt.Sprintf("[%s]\n%s", label, t.Response.Content))
		} else {
			supportingParts = append(supportingParts, t.Response.Content)
		}
	}

	if len(refGuideLines) > 0 {
		guide = "**Step Reference Guide** (use these IDs for citations — do NOT invent new ones):\n" +
			strings.Join(refGuideLines, "\n") + "\n\n"
	}
	return guide, strings.Join(supportingParts, "\n\n")
}

// FormatAgentResponse reformats the raw agent answer into a polished markdown
// response.  plannerType must be the *effective* (runtime) planner type — see
// resolveEffectivePlannerType. When it is ReAct3 the planner assigned sequential
// DisplayIDs (E1, E2, …) to every action, and the guide anchors those IDs for the
// formatter LLM so it cites real step IDs instead of inventing new ones.
func FormatAgentResponse(ctx *security.RequestContext, request NBAgentRequest, response NBAgentResponse, plannerType AgentPlannerType) NBAgentResponse {
	questionType := lo.Ternary(IsInvestigationRequestTask(request.Query), "investigation", "query")

	// Render the formatter prompt as a Go template so the causality-chain instructions
	// are gated on `is_investigation`. On a query turn the LLM never sees the
	// "how to build a Causality Chain" spec — removing the instruction is far more
	// reliable than the prose "if query, do NOT add" it was observed ignoring (a
	// "generate dashboard" turn came back with a `### Causality Chain (5-Whys)`).
	tmplData := map[string]interface{}{"is_investigation": questionType == "investigation"}
	systemPrompt, promptErr := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptResponseFormatter, request.AccountId)
	if promptErr != nil {
		// Formatting with an empty system prompt would silently mangle the answer.
		// Returning the response unformatted is the safe outcome: the content is
		// intact and merely un-prettified, where proceeding would ship the user a
		// garbled answer produced under no instruction.
		ctx.GetLogger().Error("formatter: system prompt failed to load, returning response unformatted", "error", promptErr)
		return response
	}
	systemPrompt = renderFormatterTemplate(systemPrompt, tmplData)
	systemPrompt = prompts.ApplyRunbookSteps(systemPrompt, knowledge.RunbookStepsEnabled(ctx.GetLogger(), ctx.GetSecurityContext().GetTenantId(), request.AccountId))

	stepReferenceGuide, supportingDataSteps := buildStepReferenceParts(response, plannerType)

	userPrompt := fmt.Sprintf(`
	**Question Type** = %s
	**Question** = %s

	**Answer** = %s

	%s**Supporting Data** = %s

	`,
		questionType,
		request.Query,
		response.Response,
		stepReferenceGuide,
		supportingDataSteps,
	)

	messageContent := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, systemPrompt),
	}
	messageContent = append(messageContent,
		llms.TextParts(llms.ChatMessageTypeHuman, userPrompt),
	)
	completion, err := llmruntime.GenerateAndTrackLLMContent(ctx, request.UserId, request.AccountId, request.ConversationId, request.MessageId, request.ParentAgentId, true, messageContent, false, llmruntime.WithThinkingLevel(llmruntime.ThinkingLevelFastTask))
	if err != nil {
		ctx.GetLogger().Error("request: unable to generate content", "error", err)
		return response
	}

	if len(completion.Choices) == 0 || completion.Choices[0].Content == "" {
		return response
	}

	response.Response = []string{completion.Choices[0].Content}
	return response
}

// renderFormatterTemplate renders the formatter system prompt as a Go template so its
// `{{if .is_investigation}}` gates resolve. It returns the input unchanged if the text
// isn't a valid template or rendering fails (e.g. a DB-overridden prompt with no
// template actions), so a malformed override never breaks formatting.
func renderFormatterTemplate(text string, data map[string]interface{}) string {
	tmpl, err := template.New("formatter").Parse(text)
	if err != nil {
		return text
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return text
	}
	return buf.String()
}
