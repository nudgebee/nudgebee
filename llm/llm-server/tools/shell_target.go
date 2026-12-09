package tools

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"nudgebee/llm/common"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"
	"sort"
	"strings"
)

// ErrAmbiguousShellTarget marks an aws script whose remote invocations cannot
// be tied to one explicit target (the aws call is not the leading command).
// Approval and write paths must refuse it; execution treats it as naming no
// explicit target, so each invocation's own --profile or the default applies.
var ErrAmbiguousShellTarget = errors.New("aws shell target requires an aws-led command; run other shell steps separately")

// variableShellTarget is an ErrAmbiguousShellTarget for a target chosen by a
// shell variable (`for c in a b; do kubectl --context $c ...`). The command
// text names no target. Reads run like a Python script that switches
// contexts: the workspace proxy authorizes each invocation with the value the
// shell expanded. Writes are refused, since no single target can be approved.
type variableShellTarget struct{ flag string }

func (e variableShellTarget) Error() string {
	return fmt.Sprintf("%s is set through a shell variable, so a write cannot be approved for one target; run each write as a single command with a literal %s", e.flag, e.flag)
}

func (variableShellTarget) Is(target error) bool { return target == ErrAmbiguousShellTarget }

// ShellConfigToolName uses the existing detector; script/AST detection is separate work.
func ShellConfigToolName(input string) string {
	_, owner := detectCloudCLI(extractCommandFromToolInput(input))
	return owner
}

func delegatedTargetMatchesShellOwner(provider, owner string) bool {
	switch provider {
	case "kubernetes":
		return owner == ToolExecuteKubectlCommand || owner == ToolExecuteHelmCommand
	case "aws":
		return owner == ToolExecuteAwsCliCommand
	case "gcp":
		return owner == ToolExecuteGcpCliCommand
	case "azure":
		return owner == ToolExecuteAzureCliCommand
	}
	return false
}

// ShellTargetConfigs filters cached tenant inventory for the current caller, on every use.
func ShellTargetConfigs(ctx *security.RequestContext, accountID string, tool core.NBTool) ([]core.ToolConfig, error) {
	configs, err := core.ListToolConfigs(ctx, accountID, tool)
	if err != nil {
		return nil, err
	}
	allowed := make([]core.ToolConfig, 0, len(configs))
	for _, c := range configs {
		for _, v := range c.Values {
			if v.Name == "id" && security.ToolPathAccountAccess(ctx, v.Value, TargetModule(tool.Name()), security.SecurityAccessTypeRead) {
				allowed = append(allowed, c)
				break
			}
		}
	}
	return allowed, nil
}

// ResolveShellTarget never substitutes another account for an invalid saved selection.
func ResolveShellTarget(ctx core.NbToolContext, owner string) (core.ToolConfig, error) {
	tool, ok := core.GetNBTool(ctx.AccountId, owner)
	if !ok {
		return core.ToolConfig{}, fmt.Errorf("shell: target tool %s unavailable", owner)
	}
	configs, err := ShellTargetConfigs(ctx.Ctx, ctx.AccountId, tool)
	if err != nil {
		return core.ToolConfig{}, fmt.Errorf("shell: target lookup: %w", err)
	}
	hint := ctx.QueryConfig.ToolConfigs[owner]
	if hint != "" {
		for _, c := range configs {
			if strings.EqualFold(c.Name, hint) {
				return c, nil
			}
		}
		return core.ToolConfig{}, fmt.Errorf("shell: selected %s configuration is unavailable or unauthorized", owner)
	}
	if len(configs) == 1 {
		return configs[0], nil
	}
	return core.ToolConfig{}, fmt.Errorf("shell: resolve %s account selection before executing this command", owner)
}

// CheckShellTargetWriteAccess keeps source-workspace permissions from authorizing target writes.
func CheckShellTargetWriteAccess(ctx *security.RequestContext, selected core.ToolConfig) error {
	for _, v := range selected.Values {
		if v.Name == "id" && security.ToolPathAccountAccess(ctx, v.Value, targetConfigModule(selected), security.SecurityAccessTypeCreate) {
			return nil
		}
	}
	return fmt.Errorf("shell: write access to the selected target account is required")
}

// KubernetesTargetEnv binds the command's execution token to the selected
// target, keeping its workspace account and files unchanged.
func KubernetesTargetEnv(ctx core.NbToolContext, selected core.ToolConfig) (map[string]string, error) {
	for _, v := range selected.Values {
		if v.Name == "id" && v.Value != "" {
			if !security.ToolPathAccountAccess(ctx.Ctx, v.Value, "k8s", security.SecurityAccessTypeRead) {
				return nil, fmt.Errorf("target cluster access denied")
			}
			return map[string]string{workspace.ENV_NB_TOOL_CONFIG_NAME: selected.Name, workspace.ENV_NB_TARGET_ACCOUNT_ID: v.Value}, nil
		}
	}
	return nil, fmt.Errorf("selected cluster has no account id")
}

// scanValueFlags finds `<flag> X` / `<flag>=X` flags that stand as their own
// shell word. Text inside quotes and the remote command after a bare `--`
// (e.g. `kubectl exec pod -- sh -c ...`) is never treated as a flag; a shell
// operator (|, ;, &, newline) ends that remote command. It returns the flag
// values and the command with those flags removed. A longer flag that merely
// contains this one (e.g. `--kube-context` for `--context`) does not match.
func scanValueFlags(command, flag string) ([]string, string) {
	var values []string
	var out strings.Builder
	var quote byte
	afterSeparator := false
	n := len(command)
	for i := 0; i < n; {
		c := command[i]
		if quote != 0 {
			out.WriteByte(c)
			if c == '\\' && quote == '"' && i+1 < n {
				out.WriteByte(command[i+1])
				i += 2
				continue
			}
			if c == quote {
				quote = 0
			}
			i++
			continue
		}
		switch c {
		case '\\':
			out.WriteByte(c)
			if i+1 < n {
				out.WriteByte(command[i+1])
			}
			i += 2
			continue
		case '\'', '"':
			quote = c
		case '\n', '|', ';', '&':
			afterSeparator = false
		}
		wordStart := i == 0 || isShellBlank(command[i-1]) || command[i-1] == '\n'
		if wordStart && quote == 0 && !afterSeparator {
			if command[i] == '-' && strings.HasPrefix(command[i:], "--") && (i+2 == n || isShellBlank(command[i+2]) || command[i+2] == '\n') {
				afterSeparator = true
			} else if value, next, ok := matchValueFlag(command, i, flag); ok {
				values = append(values, value)
				i = next
				continue
			}
		}
		out.WriteByte(c)
		i++
	}
	return values, strings.TrimRight(out.String(), " \t")
}

// matchValueFlag reads `flag` starting at i. It returns the value and the
// index just past the flag and any trailing blanks.
func matchValueFlag(command string, i int, flag string) (string, int, bool) {
	if !strings.HasPrefix(command[i:], flag) {
		return "", 0, false
	}
	j := i + len(flag)
	n := len(command)
	switch {
	case j < n && command[j] == '=':
		j++
	case j < n && isShellBlank(command[j]):
		for j < n && isShellBlank(command[j]) {
			j++
		}
	default:
		return "", 0, false
	}
	if j >= n {
		return "", 0, false
	}
	var value string
	if q := command[j]; q == '\'' || q == '"' {
		closing := strings.IndexByte(command[j+1:], q)
		if closing < 0 {
			return "", 0, false
		}
		value = command[j+1 : j+1+closing]
		j += closing + 2
	} else {
		k := j
		for k < n && !isShellBlank(command[k]) && !strings.ContainsRune("\n|;&<>'\"", rune(command[k])) {
			k++
		}
		value = command[j:k]
		j = k
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", 0, false
	}
	for j < n && isShellBlank(command[j]) {
		j++
	}
	return value, j, true
}

func isShellBlank(c byte) bool { return c == ' ' || c == '\t' }

// requestedTarget combines an explicit argument with a selector flag in the
// command. noun names the target in errors ("cluster", "account").
func requestedTarget(command string, args map[string]any, argName, flag, noun string) (string, error) {
	fromArg, _ := args[argName].(string)
	fromArg = strings.TrimSpace(fromArg)
	fromFlag := ""
	values, _ := scanValueFlags(command, flag)
	for _, value := range values {
		if strings.ContainsAny(value, "$`") {
			return "", variableShellTarget{flag: flag}
		}
		if flag == "--profile" {
			// One aws invocation uses its last --profile, as the CLI does. Across
			// several invocations, approving the last profile would let an earlier
			// command write to another account, so that is ambiguous instead.
			if fromFlag != "" && !strings.EqualFold(fromFlag, value) && strings.ContainsAny(command, ";|&\n") {
				return "", ErrAmbiguousShellTarget
			}
			fromFlag = value
			continue
		}
		if fromFlag != "" && !strings.EqualFold(fromFlag, value) {
			return "", fmt.Errorf("the command names two %ss (%q and %q); run one command per %s", noun, fromFlag, value, noun)
		}
		if fromFlag == "" {
			fromFlag = value
		}
	}
	if fromArg != "" && fromFlag != "" && !strings.EqualFold(fromArg, fromFlag) {
		return "", fmt.Errorf("%s %q and %s %q disagree; pass only one", argName, fromArg, flag, fromFlag)
	}
	if fromArg != "" {
		return fromArg, nil
	}
	return fromFlag, nil
}

// RequestedKubernetesCluster returns the cluster a kubectl call explicitly asks
// for: the `cluster` argument, else a `--context` flag in the command. Empty
// means the call did not ask, so the conversation's saved cluster applies.
func RequestedKubernetesCluster(command string, args map[string]any) (string, error) {
	return requestedTarget(command, args, "cluster", "--context", "cluster")
}

// RequestedAwsAccount returns the AWS account an aws_execute call explicitly
// asks for via its `account` argument. shell_execute AWS selection remains a
// concrete --profile flag resolved at the workspace proxy.
func RequestedAwsAccount(args map[string]any) string {
	return RequestedCloudAccount(args)
}

// RequestedCloudAccount returns the connected cloud account explicitly named
// by a dedicated cloud tool or shell_execute call.
func RequestedCloudAccount(args map[string]any) string {
	account, _ := args["account"].(string)
	return strings.TrimSpace(account)
}

func requestedCloudAccountFromCall(input core.NBToolCallRequest) string {
	parsed := core.ParseNBToolCallRequestFromInput(input.Command)
	for key, value := range input.Arguments {
		if parsed.Arguments == nil {
			parsed.Arguments = map[string]any{}
		}
		parsed.Arguments[key] = value
	}
	return RequestedCloudAccount(parsed.Arguments)
}

func identifyExplicitCloudAccount(input core.NBToolCallRequest, configs []core.ToolConfig) (core.ToolConfig, bool) {
	requested := requestedCloudAccountFromCall(input)
	if requested == "" {
		return core.ToolConfig{}, false
	}
	var byNumber []core.ToolConfig
	for _, config := range configs {
		if strings.EqualFold(config.Name, requested) {
			return config, true
		}
		if strings.EqualFold(targetAccountNumber(config), requested) {
			byNumber = append(byNumber, config)
		}
	}
	if len(byNumber) == 1 {
		return byNumber[0], true
	}
	return core.ToolConfig{}, false
}

// StripKubectlContextFlag removes `--context` flags. The workspace has no
// kubeconfig contexts; the target travels in the per-call token instead.
func StripKubectlContextFlag(command string) string {
	_, stripped := scanValueFlags(command, "--context")
	return stripped
}

// RequestedShellTarget returns the target a shell command names for the CLI
// that owns it. kubectl and AWS encode their selector in concrete CLI argv;
// GCP and Azure use shell_execute's account field because their native project,
// subscription and account flags have different provider-level semantics.
func RequestedShellTarget(owner, command string) (string, error) {
	if owner == ToolExecuteKubectlCommand {
		return RequestedKubernetesCluster(command, nil)
	}
	if owner == ToolExecuteHelmCommand {
		return RequestedHelmCluster(command, nil)
	}
	if owner == ToolExecuteAwsCliCommand {
		// A --profile on an earlier shell segment must not become the approval
		// target for a later aws invocation. Keep this bounded to an aws-led
		// command; scripts should collect from one target per remote call.
		if firstShellToken(strings.ToLower(command)) != "aws" {
			return "", ErrAmbiguousShellTarget
		}
		return requestedTarget(command, nil, "account", "--profile", "account")
	}
	return "", nil
}

// RequestedShellTargetFromInput is RequestedShellTarget for a raw
// shell_execute tool input; it also returns the owning tool name.
func RequestedShellTargetFromInput(toolInput string) (string, string, error) {
	return RequestedShellTargetFromCall(core.ParseNBToolCallRequestFromInput(toolInput))
}

// RequestedShellTargetFromCall keeps approval and execution on the same
// selector, including a delegated default materialized in the tool input.
func RequestedShellTargetFromCall(req core.NBToolCallRequest) (string, string, error) {
	owner := ShellConfigToolName(req.Command)
	// Helm is recognized for delegated-target preparation and approval keys, but
	// not as a config-backed shell owner: Helm's shim resolves its cluster at
	// the workspace proxy without a separate origin-account integration.
	if owner == "" && firstShellToken(strings.ToLower(req.Command)) == "helm" {
		owner = ToolExecuteHelmCommand
	}
	if requested := RequestedCloudAccount(req.Arguments); requested != "" &&
		(owner == ToolExecuteGcpCliCommand || owner == ToolExecuteAzureCliCommand || owner == ToolExecuteAwsCliCommand) {
		if owner == ToolExecuteAwsCliCommand {
			// The shim lets an invocation's own --profile override the account
			// default, so a differing --profile would run somewhere other than
			// the account that was authorized and approved.
			profiles, _ := scanValueFlags(req.Command, "--profile")
			for _, profile := range profiles {
				if !strings.EqualFold(profile, requested) {
					return owner, "", ErrAmbiguousShellTarget
				}
			}
		}
		return owner, requested, nil
	}
	switch owner {
	case ToolExecuteGcpCliCommand, ToolExecuteAzureCliCommand:
		return owner, RequestedCloudAccount(req.Arguments), nil
	case ToolExecuteKubectlCommand:
		requested, err := RequestedKubernetesCluster(req.Command, req.Arguments)
		return owner, requested, err
	case ToolExecuteHelmCommand:
		requested, err := RequestedHelmCluster(req.Command, req.Arguments)
		return owner, requested, err
	case ToolExecuteAwsCliCommand:
		if firstShellToken(strings.ToLower(req.Command)) != "aws" {
			return owner, "", ErrAmbiguousShellTarget
		}
		requested, err := requestedTarget(req.Command, req.Arguments, "account", "--profile", "account")
		return owner, requested, err
	}
	return owner, "", nil
}

// TenantAccountLister lists every connected account of a tool's provider in
// the caller's tenant. It is a variable so tests can supply accounts without a
// database.
var TenantAccountLister = core.ListTenantAccountToolConfigs

// tenantAccountTargets is TenantAccountLister narrowed to the origin account
// when the tenant has cross-account access turned off. The flag is read only
// when the listing holds another account.
func tenantAccountTargets(ctx *security.RequestContext, origin string, tool core.NBTool) ([]core.ToolConfig, error) {
	visible, _, err := splitTenantAccountTargets(ctx, origin, tool)
	return visible, err
}

// splitTenantAccountTargets is tenantAccountTargets that also returns the other
// accounts' targets it left out because cross-account access is turned off.
func splitTenantAccountTargets(ctx *security.RequestContext, origin string, tool core.NBTool) (visible, withheld []core.ToolConfig, err error) {
	all, err := TenantAccountLister(ctx, tool)
	if err != nil {
		return nil, nil, err
	}
	own := make([]core.ToolConfig, 0, 1)
	for _, c := range all {
		if TargetAccountID(c) == origin {
			own = append(own, c)
		}
	}
	for _, c := range all {
		allowed, err := mayCross(ctx, origin, TargetAccountID(c))
		if err != nil {
			ctx.GetLogger().Warn("tools: cross-account setting unreadable; listing this account only", "error", err, "account_id", origin)
			return own, nil, nil
		}
		if allowed {
			visible = append(visible, c)
		} else {
			withheld = append(withheld, c)
		}
	}
	return visible, withheld, nil
}

// withheldTargetError is the cross-account refusal when requested names, by
// name, shell-safe name or account number, a target the caller could read
// that was withheld because cross-account access is turned off; nil otherwise.
func withheldTargetError(ctx *security.RequestContext, withheld []core.ToolConfig, toolName, noun, requested string) error {
	for _, c := range withheld {
		if !security.ToolPathAccountAccess(ctx, TargetAccountID(c), TargetModule(toolName), security.SecurityAccessTypeRead) {
			continue
		}
		number := targetAccountNumber(c)
		if strings.EqualFold(c.Name, requested) || strings.EqualFold(shellSafeKubernetesContext(c.Name), requested) || number != "" && strings.EqualFold(number, requested) {
			return fmt.Errorf("%s %q is on another account: %w", noun, requested, common.ErrCrossAccountDisabled)
		}
	}
	return nil
}

// callerTenant is the caller's tenant, "" when the context has none (the
// cross-account checks then resolve it from the account).
func callerTenant(ctx *security.RequestContext) string {
	if ctx != nil && ctx.GetSecurityContext() != nil {
		return ctx.GetSecurityContext().GetTenantId()
	}
	return ""
}

// crossAccountAllowed reads the caller's tenant flag; with no tenant in the
// context, the tenant is resolved from accountID. A failed read is logged here
// so callers that fall back to this account need not.
func crossAccountAllowed(ctx *security.RequestContext, accountID string) (bool, error) {
	allowed, err := common.CrossAccountAllowedFor(callerTenant(ctx), accountID)
	if err != nil && ctx != nil {
		ctx.GetLogger().Warn("tools: cross-account setting unreadable; staying on this account", "error", err, "account_id", accountID)
	}
	return allowed, err
}

// mayCross is common.MayCross for the caller's tenant.
func mayCross(ctx *security.RequestContext, from, to string) (bool, error) {
	return common.MayCross(callerTenant(ctx), from, to)
}

// CheckCrossAccount refuses candidate when work on origin may not use it.
func CheckCrossAccount(ctx *security.RequestContext, origin, candidate string) error {
	return common.CheckCrossAccount(callerTenant(ctx), origin, candidate)
}

// ShellTargetHint returns what a tool's target is called and how a shell
// command names it, for messages that ask the model to pick one.
func ShellTargetHint(toolName string) (noun, howTo string) {
	switch toolName {
	case ToolExecuteKubectlCommand:
		return "cluster", "add `--context <cluster>` to each kubectl command"
	case ToolExecuteHelmCommand:
		return "cluster", "add `--kube-context <cluster>` to each helm command"
	case ToolExecuteAwsCliCommand:
		return "account", "add `--profile <account>` to each aws command"
	case ToolExecuteGcpCliCommand, ToolExecuteAzureCliCommand:
		return "account", "pass the account in shell_execute's `account` field"
	}
	return targetNoun(toolName), "name the " + targetNoun(toolName) + " to use"
}

// targetNoun names what a tool targets, for error messages.
func targetNoun(toolName string) string {
	if toolName == ToolExecuteKubectlCommand || toolName == ToolExecuteHelmCommand {
		return "cluster"
	}
	return "account"
}

// AccountTargetByName returns the connected account (cluster, cloud account)
// for an account-sourced tool that the caller can read, matched by name, or by
// account number when exactly one readable connection has it. Account numbers
// are not unique within a tenant, so an ambiguous number is refused. Errors
// list the usable names so the model can correct itself.
func AccountTargetByName(ctx *security.RequestContext, accountID, toolName, requested string) (core.ToolConfig, error) {
	tool, ok := core.GetNBTool(accountID, toolName)
	if !ok {
		return core.ToolConfig{}, fmt.Errorf("tool %s unavailable", toolName)
	}
	noun := targetNoun(toolName)
	// Not ShellTargetConfigs: that list is narrowed to the conversation's own
	// account when the conversation was opened on one.
	all, withheld, err := splitTenantAccountTargets(ctx, accountID, tool)
	if err != nil {
		return core.ToolConfig{}, fmt.Errorf("%s lookup: %w", noun, err)
	}
	names := make([]string, 0, len(all))
	var byNumber []core.ToolConfig
	for _, c := range all {
		if !security.ToolPathAccountAccess(ctx, TargetAccountID(c), TargetModule(toolName), security.SecurityAccessTypeRead) {
			continue
		}
		if strings.EqualFold(c.Name, requested) {
			return c, nil
		}
		if number := targetAccountNumber(c); number != "" && strings.EqualFold(number, requested) {
			byNumber = append(byNumber, c)
		}
		names = append(names, c.Name)
	}
	switch len(byNumber) {
	case 1:
		return byNumber[0], nil
	case 0:
		if err := withheldTargetError(ctx, withheld, toolName, noun, requested); err != nil {
			return core.ToolConfig{}, err
		}
		sortNames(names)
		return core.ToolConfig{}, fmt.Errorf("%s %q is not connected or you do not have access to it; available %ss: %s", noun, requested, noun, strings.Join(names, ", "))
	default:
		matches := make([]string, 0, len(byNumber))
		for _, c := range byNumber {
			matches = append(matches, c.Name)
		}
		sortNames(matches)
		return core.ToolConfig{}, fmt.Errorf("%s number %q matches several connections (%s); pass the connection name instead", noun, requested, strings.Join(matches, ", "))
	}
}

// KubernetesTargetByName is AccountTargetByName for kubectl clusters.
func KubernetesTargetByName(ctx *security.RequestContext, accountID, name string) (core.ToolConfig, error) {
	targets, withheld, err := listAccountTargets(ctx, accountID, ToolExecuteKubectlCommand)
	if err != nil {
		return core.ToolConfig{}, err
	}
	aliases := KubernetesTargetAliases(targets)
	// Prefer persisted names so an alias can never shadow a real connection.
	for _, target := range aliases {
		if strings.EqualFold(target.Config.Name, name) {
			return target.Config, nil
		}
	}
	for _, target := range aliases {
		if strings.EqualFold(target.Name, name) {
			return target.Config, nil
		}
	}
	var byNumber []core.ToolConfig
	for _, target := range aliases {
		if number := targetAccountNumber(target.Config); number != "" && strings.EqualFold(number, name) {
			byNumber = append(byNumber, target.Config)
		}
	}
	if len(byNumber) == 1 {
		return byNumber[0], nil
	}
	if len(byNumber) > 1 {
		matches := make([]string, 0, len(byNumber))
		for _, target := range byNumber {
			matches = append(matches, target.Name)
		}
		sortNames(matches)
		return core.ToolConfig{}, fmt.Errorf("cluster number %q matches several connections (%s); pass the connection name instead", name, strings.Join(matches, ", "))
	}
	if err := withheldTargetError(ctx, withheld, ToolExecuteKubectlCommand, "cluster", name); err != nil {
		return core.ToolConfig{}, err
	}
	names := make([]string, 0, len(aliases))
	for _, target := range aliases {
		names = append(names, target.Name)
	}
	return core.ToolConfig{}, fmt.Errorf("cluster %q is not connected or you do not have access to it; available clusters: %s", name, strings.Join(names, ", "))
}

// KubernetesTargetAlias pairs the shell-safe virtual kubeconfig name with the
// persisted integration config it resolves to.
type KubernetesTargetAlias struct {
	Name   string
	Config core.ToolConfig
}

// KubernetesTargetAliases exposes connection names as tokens that can be
// copied into unquoted shell commands. Persisted integration names are never
// mutated; colliding aliases receive a stable account-bound suffix.
func KubernetesTargetAliases(targets []core.ToolConfig) []KubernetesTargetAlias {
	baseCounts := make(map[string]int, len(targets))
	bases := make([]string, len(targets))
	for i, target := range targets {
		bases[i] = shellSafeKubernetesContext(target.Name)
		baseCounts[strings.ToLower(bases[i])]++
	}

	aliases := make([]KubernetesTargetAlias, 0, len(targets))
	used := make(map[string]struct{}, len(targets))
	for i, target := range targets {
		name := bases[i]
		if baseCounts[strings.ToLower(name)] > 1 {
			sum := sha256.Sum256([]byte(target.Name + "\x00" + KubernetesTargetAccountID(target)))
			name = fmt.Sprintf("%s-%x", name, sum[:4])
		}
		baseName := name
		for suffix := 2; ; suffix++ {
			key := strings.ToLower(name)
			if _, exists := used[key]; !exists {
				used[key] = struct{}{}
				break
			}
			name = fmt.Sprintf("%s-%d", baseName, suffix)
		}
		aliases = append(aliases, KubernetesTargetAlias{Name: name, Config: target})
	}
	return aliases
}

func shellSafeKubernetesContext(name string) string {
	var b strings.Builder
	separator := false
	lastHyphen := false
	for _, r := range name {
		allowed := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
		if allowed {
			if separator && b.Len() > 0 && !lastHyphen && r != '-' {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			lastHyphen = r == '-'
			separator = false
			continue
		}
		separator = true
	}
	result := strings.Trim(b.String(), "-")
	if result == "" {
		result = "context"
	}
	if result[0] == '.' {
		result = "context-" + result
	}
	return result
}

// ListKubernetesTargets returns every connected cluster the current caller may
// read. It powers the workspace shim's virtual kubeconfig discovery commands.
func ListKubernetesTargets(ctx *security.RequestContext, accountID string) ([]core.ToolConfig, error) {
	return ListAccountTargets(ctx, accountID, ToolExecuteKubectlCommand)
}

// ListAccountTargets returns every connected account for an account-sourced
// tool that the current caller may read. Workspace CLI virtual configuration
// commands use it without exposing credentials.
func ListAccountTargets(ctx *security.RequestContext, accountID, toolName string) ([]core.ToolConfig, error) {
	readable, _, err := listAccountTargets(ctx, accountID, toolName)
	return readable, err
}

// listAccountTargets is ListAccountTargets that also returns the other
// accounts' targets withheld because cross-account access is turned off.
func listAccountTargets(ctx *security.RequestContext, accountID, toolName string) (readable, withheld []core.ToolConfig, err error) {
	tool, ok := core.GetNBTool(accountID, toolName)
	if !ok {
		return nil, nil, fmt.Errorf("tool %s unavailable", toolName)
	}
	all, withheld, err := splitTenantAccountTargets(ctx, accountID, tool)
	if err != nil {
		return nil, nil, err
	}
	readable = make([]core.ToolConfig, 0, len(all))
	for _, candidate := range all {
		if security.ToolPathAccountAccess(ctx, TargetAccountID(candidate), TargetModule(toolName), security.SecurityAccessTypeRead) {
			readable = append(readable, candidate)
		}
	}
	sort.Slice(readable, func(i, j int) bool {
		return strings.ToLower(readable[i].Name) < strings.ToLower(readable[j].Name)
	})
	return readable, withheld, nil
}

// ResolveRequestedTarget picks the target for one call: the conversation's
// current config when nothing is requested or the request names it (by name
// or account number), otherwise the requested connection. It never changes
// the conversation's saved selection.
func ResolveRequestedTarget(ctx *security.RequestContext, accountID, toolName string, current core.ToolConfig, requested string) (core.ToolConfig, error) {
	if requested == "" || current.Name != "" && (strings.EqualFold(requested, current.Name) || strings.EqualFold(requested, targetAccountNumber(current))) {
		return current, nil
	}
	if toolName == ToolExecuteHelmCommand {
		return KubernetesTargetByName(ctx, accountID, requested)
	}
	return AccountTargetByName(ctx, accountID, toolName, requested)
}

// ResolveKubernetesTarget is ResolveRequestedTarget for kubectl clusters.
func ResolveKubernetesTarget(ctx core.NbToolContext, current core.ToolConfig, requested string) (core.ToolConfig, error) {
	if requested == "" || current.Name != "" && (strings.EqualFold(requested, current.Name) || strings.EqualFold(requested, targetAccountNumber(current))) {
		return current, nil
	}
	return KubernetesTargetByName(ctx.Ctx, ctx.AccountId, requested)
}

// TargetAccountID returns the canonical account id behind an account-sourced
// tool configuration.
func TargetAccountID(selected core.ToolConfig) string {
	for _, v := range selected.Values {
		if v.Name == "id" {
			return v.Value
		}
	}
	return ""
}

// KubernetesTargetAccountID is retained for existing Kubernetes callers.
func KubernetesTargetAccountID(selected core.ToolConfig) string { return TargetAccountID(selected) }

// TargetModule is the custom-role module that governs an account-sourced
// tool's targets: k8s for clusters (kubectl, helm), cloud for cloud accounts
// (the cloud CLIs). "" for any other tool, which only a built-in role reaches.
func TargetModule(toolName string) string {
	switch toolName {
	case ToolExecuteKubectlCommand, ToolExecuteHelmCommand:
		return "k8s"
	case ToolExecuteAwsCliCommand, ToolExecuteGcpCliCommand, ToolExecuteAzureCliCommand:
		return "cloud"
	}
	return ""
}

// WriteGrantModule is the custom-role module a write through tool needs
// Execute on: k8s for kubectl and helm, cloud for the cloud CLIs, and for a
// tool that uses an integration integrations.<type> of the integration the
// call resolved (boundType; "" when it is not known yet). "" means no grant
// covers the tool's writes. It is the one map from a write to its grant.
func WriteGrantModule(ctx *security.RequestContext, tool core.NBTool, boundType string) string {
	if tool == nil {
		return ""
	}
	if core.UsesIntegration(ctx, tool) {
		if strings.TrimSpace(boundType) == "" {
			return ""
		}
		return security.IntegrationModule(boundType)
	}
	return TargetModule(tool.Name())
}

// targetConfigModule is TargetModule for a selected target, from the kind of
// account its tool lists.
func targetConfigModule(selected core.ToolConfig) string {
	kind := selected.Schema.ConfigType
	for _, v := range selected.Values {
		if v.Name == "cloud_provider" && v.Value != "" {
			kind = v.Value
		}
	}
	switch strings.ToLower(kind) {
	case "k8s", "kubernetes":
		return "k8s"
	case "aws", "gcp", "azure":
		return "cloud"
	}
	return ""
}

// sortNames orders names case-insensitively, as a person would read them.
func sortNames(names []string) {
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
}

func targetAccountNumber(selected core.ToolConfig) string {
	for _, v := range selected.Values {
		if v.Name == "account_number" {
			return v.Value
		}
	}
	return ""
}

// targetConfirmationKey scopes a write approval to the target the call
// explicitly names, so approving a write on one cluster or account never
// covers another. Calls without an explicit target keep the per-tool key ("").
func targetConfirmationKey(toolName, requested string) string {
	if requested == "" {
		return ""
	}
	return toolName + "@" + strings.ToLower(requested)
}
