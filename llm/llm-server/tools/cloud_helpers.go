package tools

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"nudgebee/llm/common"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"regexp"
	"slices"
	"strings"
)

var (
	ErrAccountNumberNotFound = errors.New("account number not found")
	ErrCloudProviderNotFound = errors.New("cloud provider not found")
)

type CloudAccountCredentials struct {
	ID         string
	AssumeRole *string
	// ExternalId is the sts:ExternalId to present when assuming AssumeRole.
	// Omitting it fails any trust policy carrying an sts:ExternalId condition.
	ExternalId    *string
	AccessKey     *string
	AccessSecret  *string
	Region        *string
	Data          *string
	AccountNumber string
	AccountName   string
	CloudProvider string
}

func GetCloudAccountCredentials(accountId string) (CloudAccountCredentials, error) {
	databaseManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return CloudAccountCredentials{}, err
	}

	query := `
		SELECT
			assume_role,
			external_id,
			access_key,
			access_secret,
			region,
			data::varchar,
			cloud_provider,
			account_number,
			account_name
		FROM cloud_accounts
		WHERE id = $1
	`
	r, err := databaseManager.QueryRow(query, accountId)
	if err != nil {
		return CloudAccountCredentials{}, err
	}

	var (
		assumeRole, externalId, accessKey, accessSecret, region, cloudProvider, accountNumber, accountName *string
		data                                                                                               sql.NullString
	)

	err = r.Scan(&assumeRole, &externalId, &accessKey, &accessSecret, &region, &data, &cloudProvider, &accountNumber, &accountName)
	if err != nil {
		if err == sql.ErrNoRows {
			return CloudAccountCredentials{}, fmt.Errorf("account with id %s not found", accountId)
		}
		return CloudAccountCredentials{}, err
	}

	if accountNumber == nil {
		return CloudAccountCredentials{}, ErrAccountNumberNotFound
	}
	if cloudProvider == nil {
		return CloudAccountCredentials{}, ErrCloudProviderNotFound
	}

	if accountName == nil {
		accountName = accountNumber
	}

	var dataValue *string
	if data.Valid {
		dataValue = &data.String
	}

	creds := CloudAccountCredentials{
		ID:            accountId,
		AssumeRole:    assumeRole,
		ExternalId:    externalId,
		AccessKey:     accessKey,
		AccessSecret:  accessSecret,
		Region:        region,
		Data:          dataValue,
		AccountNumber: *accountNumber,
		AccountName:   *accountName,
		CloudProvider: *cloudProvider,
	}

	// Attempt to decrypt AccessSecret
	if creds.AccessSecret != nil {
		decrypted, err := common.Decrypt(*creds.AccessSecret)
		if err != nil {
			return CloudAccountCredentials{}, fmt.Errorf("failed to decrypt access secret: %w", err)
		}
		creds.AccessSecret = &decrypted
	}

	return creds, nil
}

// extractCommandFromToolInput extracts the "command" field from a JSON tool input string.
// Tool inputs arrive as JSON (e.g. {"command":"az vm list --help"}) but the verb-classification
// heuristics expect a plain command string. Returns the input unchanged if it's not valid JSON
// or doesn't contain a "command" string field.
//
// The key is matched exactly, as the executor reads it when it builds the
// call (agents/core/executor_planner.go). A struct field would also match
// "Command" or "COMMAND", so an input carrying both could show the classifier
// one command while the other runs.
func extractCommandFromToolInput(input string) string {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(input), &parsed); err == nil {
		if command, ok := parsed["command"].(string); ok && command != "" {
			return command
		}
	}
	return input
}

// cloudGlobalFlags are each cloud CLI's global options, which may stand
// between the CLI and its service or verb (aws --region us-east-1 ec2 ...):
// true when the option takes the next word as its value.
var cloudGlobalFlags = map[string]map[string]bool{
	"aws": {
		"--region": true, "--output": true, "--profile": true, "--endpoint-url": true, "--query": true, "--color": true,
		"--ca-bundle": true, "--cli-read-timeout": true, "--cli-connect-timeout": true, "--cli-binary-format": true,
		"--debug": false, "--no-verify-ssl": false, "--no-paginate": false, "--no-sign-request": false,
		"--no-cli-pager": false, "--cli-auto-prompt": false, "--no-cli-auto-prompt": false,
	},
	"gcloud": {
		"--project": true, "--account": true, "--configuration": true, "--format": true, "--flatten": true,
		"--verbosity": true, "--billing-project": true, "--impersonate-service-account": true,
		"--access-token-file": true, "--trace-token": true,
		"--quiet": false, "-q": false, "--log-http": false, "--no-user-output-enabled": false,
	},
	"gsutil": {"-o": true, "-h": true, "-u": true, "-m": false, "-q": false, "-d": false, "-D": false},
	"bq":     {"--project_id": true, "--location": true, "--format": true, "--dataset_id": true, "--quiet": false, "-q": false},
	"az": {
		"--subscription": true, "--output": true, "-o": true, "--query": true,
		"--debug": false, "--verbose": false, "--only-show-errors": false,
	},
}

// cloudCommandWords returns the words of a cloud CLI command that are not
// options, lowercased, in order: its service, resource groups, verb and
// positional arguments. A global option of executable and its value are
// skipped wherever they stand; the first other option ends the words, since
// what follows it may be that option's value.
func cloudCommandWords(executable string, args []string) []string {
	globals := cloudGlobalFlags[executable]
	var words []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			words = append(words, strings.ToLower(arg))
			continue
		}
		name, _, hasValue := strings.Cut(arg, "=")
		takesValue, global := globals[name]
		if !global {
			break
		}
		if takesValue && !hasValue {
			i++
		}
	}
	return words
}

// remoteScriptRule is a cloud CLI call that runs a script, written in the
// command, on a VM: what it does is that script, so the static rules leave it to
// the LLM classifier instead of calling it a write by its verb.
type remoteScriptRule struct {
	binary   string
	commands [][]string      // the call's words after the binary, exactly
	options  map[string]bool // the options it may use, true when one takes a value
	runs     string          // the option naming what runs
	scripts  map[string]bool // values of runs that run the command's own script
}

// remoteScriptRules: anything else these CLIs run on a VM (another SSM document
// or Azure command id, a managed run command, AKS command invoke) stays a write.
// An option not listed (output to S3 or a storage blob, a notification, a
// service role, an input file, an abbreviation, an Azure --subscription or --ids
// that could name another subscription) leaves the call a write too.
var remoteScriptRules = []remoteScriptRule{
	{
		binary:   "aws",
		commands: [][]string{{"ssm", "send-command"}},
		options: map[string]bool{
			"--document-name": true, "--instance-ids": true, "--targets": true, "--parameters": true,
			"--comment": true, "--timeout-seconds": true, "--max-concurrency": true, "--max-errors": true,
			"--region": true, "--output": true, "--query": true, "--no-cli-pager": false, "--no-paginate": false,
		},
		runs:    "--document-name",
		scripts: map[string]bool{"AWS-RunShellScript": true, "AWS-RunPowerShellScript": true},
	},
	{
		binary:   "az",
		commands: [][]string{{"vm", "run-command", "invoke"}, {"vmss", "run-command", "invoke"}},
		options: map[string]bool{
			"--command-id": true, "--scripts": true, "--parameters": true,
			"--resource-group": true, "-g": true, "--name": true, "-n": true, "--instance-id": true,
			"--output": true, "-o": true, "--query": true, "--only-show-errors": false,
		},
		runs:    "--command-id",
		scripts: map[string]bool{"RunShellScript": true, "RunPowerShellScript": true},
	},
}

// remoteScriptCall reports a call of binary matching one of its
// remoteScriptRules: one of its commands, only its options, a script-running
// value for its runs option, and no value read from a file or URL, so the script
// the LLM classifier judges is the one in the command.
func remoteScriptCall(binary string, parts []string) bool {
	if len(parts) < 3 || parts[0] != binary {
		return false
	}
	for _, rule := range remoteScriptRules {
		if rule.binary == binary && rule.matches(parts) {
			return true
		}
	}
	return false
}

func (r remoteScriptRule) matches(parts []string) bool {
	words := cloudCommandWords(r.binary, parts[1:])
	if !slices.ContainsFunc(r.commands, func(command []string) bool { return slices.Equal(words, command) }) {
		return false
	}
	runsScript := false
	for i := 1; i < len(parts); i++ {
		if localOrRemoteValue(parts, i) != "" {
			return false
		}
		if !strings.HasPrefix(parts[i], "-") {
			continue // a command word, or an option's value (--instance-ids and --scripts take several)
		}
		name, value, hasValue := strings.Cut(parts[i], "=")
		takesValue, allowed := r.options[name]
		if !allowed || hasValue && !takesValue {
			return false
		}
		if takesValue && !hasValue {
			if i+1 >= len(parts) {
				return false
			}
			i++
			value = parts[i]
			if localOrRemoteValue(parts, i) != "" {
				return false
			}
		}
		if name == r.runs {
			if !r.scripts[value] {
				return false
			}
			runsScript = true
		}
	}
	return runsScript
}

// isCloudCLIInfoFlag reports a command that only displays help or version
// information. See isHelpRequest for why a help flag elsewhere does not count.
func isCloudCLIInfoFlag(parts []string) core.ToolRequestType {
	if len(parts) > 0 && !strings.HasPrefix(parts[0], "-") {
		parts = parts[1:] // the executable
	}
	if isHelpRequest(parts) {
		return core.ToolRequestTypeRead
	}
	return ""
}

// CloudCliToolFor returns the registered cloud-CLI tool that owns this command, or "" when the
// command is not a cloud CLI.
//
// The generic executors (remediation, shell) run whatever they are given in a workspace pod carrying
// no provider credentials. A cloud CLI invoked that way does not fail loudly — it prints its
// auth-required hint to stdout and exits 0, so the caller records a success for an action that never
// ran (see #28804). Routing the command to its own tool is what gets the credentials injected.
func CloudCliToolFor(command string) string {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return ""
	}
	switch strings.ToLower(fields[0]) {
	case "aws":
		return ToolExecuteAwsCliCommand
	case "az":
		return ToolExecuteAzureCliCommand
	case "gcloud", "gsutil":
		return ToolExecuteGcpCliCommand
	default:
		return ""
	}
}

// wrapCloudCliErr wraps a cloud CLI execution failure. The %w matters: workspaceOutcome unwraps to
// *workspace.CommandFailure to recover the process exit code an operator is shown, and %v would
// break that silently.
func wrapCloudCliErr(toolName string, err error) error {
	return fmt.Errorf("cloud cli: %s failed: %w", toolName, err)
}

// ExecuteCloudCli runs a cloud CLI command through its own NBTool, which resolves the account's
// credentials and executes in a workspace pod. Returns the command output and any execution error.
//
// conversationId names the working directory the workspace runs the command in. The workspace
// rejects an empty one outright ("Conversation ID is empty"), so a caller that has no conversation
// -- the remediation panel's Run button is triggered by a click, not a chat -- must still supply
// something; DefaultCloudCliConversationId builds a stable per-account value for that case.
func ExecuteCloudCli(ctx *security.RequestContext, toolName, accountId, conversationId, command string) (string, error) {
	// Guarded here rather than at the GetUserId call below: ListToolConfigs dereferences the security
	// context first (for the tenant id), so a nil one panics before that line is ever reached.
	if ctx == nil || ctx.GetSecurityContext() == nil {
		return "", fmt.Errorf("cloud cli: a security context is required to run %s", toolName)
	}
	if strings.TrimSpace(accountId) == "" {
		return "", fmt.Errorf("cloud cli: account ID cannot be empty")
	}

	nbTool, found := core.GetNBTool(accountId, toolName)
	if !found {
		return "", fmt.Errorf("cloud cli: %s is not available", toolName)
	}

	// These tools source their config from the account list, which covers every active cloud account
	// of that provider in the tenant — so the account's own row has to be picked out by id. Its
	// absence is the useful signal that the command does not belong to this account, which is how an
	// `aws` command on a Kubernetes or Azure account is caught.
	configs, err := core.ListToolConfigs(ctx, accountId, nbTool)
	if err != nil {
		return "", fmt.Errorf("cloud cli: unable to resolve %s config: %w", toolName, err)
	}
	configName := ""
	for _, cfg := range configs {
		for _, v := range cfg.Values {
			if v.Name == "id" && strings.EqualFold(strings.TrimSpace(v.Value), strings.TrimSpace(accountId)) {
				configName = cfg.Name
				break
			}
		}
		if configName != "" {
			break
		}
	}
	if configName == "" {
		return "", fmt.Errorf("cloud cli: this account has no %s credentials configured, so the command cannot be run", toolName)
	}

	// Empty is not a usable value downstream, so normalize here rather than trusting every caller:
	// the workspace names its working directory after this and fails the run when it is blank.
	if strings.TrimSpace(conversationId) == "" {
		conversationId = DefaultCloudCliConversationId(accountId)
	}

	queryConfig := core.NBQueryConfig{ToolConfigs: map[string]string{nbTool.Name(): configName}}
	toolCtx := core.NewNbToolContext(ctx, nbTool, accountId, ctx.GetSecurityContext().GetUserId(), conversationId, "", "", command, nil, "", queryConfig, "")

	resp, err := nbTool.Call(toolCtx, core.NBToolCallRequest{Command: command})
	if err != nil {
		return resp.Data, wrapCloudCliErr(toolName, err)
	}
	// A credential or STS failure comes back as an error status with a nil error (the tool reports it
	// as data so the model can read it). Without this the caller would record that run as a success.
	if resp.Status == core.NBToolResponseStatusError {
		return resp.Data, fmt.Errorf("cloud cli: %s reported an error: %s", toolName, resp.Data)
	}
	return resp.Data, nil
}

// cloudCliConversationIdUnsafe matches every character the workspace's own path check rejects
// (it accepts ^[a-zA-Z0-9_-]+$), so an id built from an unexpected account id shape still lands
// inside a directory name the workspace will accept instead of failing the run.
var cloudCliConversationIdUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// DefaultCloudCliConversationId is the workspace working directory used by a cloud CLI command that
// did not originate in a conversation. It is per-account so those runs share one directory (and so
// reuse the account's workspace) while staying clear of the raw conversation ids the agent path uses.
func DefaultCloudCliConversationId(accountId string) string {
	return "remediation-" + cloudCliConversationIdUnsafe.ReplaceAllString(strings.TrimSpace(accountId), "-")
}

// RemediationSubstrate says how one remediation command should be run.
// Exactly one of CloudCliTool, RelayTool or Reject is set.
type RemediationSubstrate struct {
	// CloudCliTool is the credentialed cloud CLI tool to run this through (workspace pod).
	CloudCliTool string
	// RelayJob / RelayTool address the customer's own network through the relay.
	RelayJob  RelayJob
	RelayTool string
	// Reject, when set, is an operator-facing reason this command cannot run on this account.
	Reject string
}

// RemediationSubstrateFor picks the executor from the ACCOUNT'S PROVIDER first, falling back to the
// command's shape only within what that provider can actually run.
//
// Dispatching on the command's first word alone (CloudCliToolFor) had two failure modes that a
// provider check removes outright. It missed cloud CLIs it did not enumerate -- `bq` is a GCP CLI
// that GcpCliTool advertises but the prefix table never listed, so it fell through to the shell path
// and ran with no GCP credentials, printing its auth hint and exiting 0: a remediation recorded as
// applied that never happened. And it happily sent `kubectl` from a cloud account down the relay to
// an agent that cannot exist there, which surfaced as `agent not connected` -- a connectivity error
// for what is really a category error, telling the operator nothing about why.
//
// An unknown or unreadable provider falls back to the old prefix dispatch rather than refusing to
// run: a metastore hiccup must not take every remediation offline.
func RemediationSubstrateFor(provider, command string) RemediationSubstrate {
	var binary string
	if fields := strings.Fields(command); len(fields) > 0 {
		binary = strings.ToLower(fields[0])
	}

	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "k8s":
		// A Kubernetes account is not kubectl-only: helm and argocd carry their own credentials and
		// are ordinary remediations on one. All three need the customer's cluster, so all three go
		// down the relay; anything else is a plain shell command.
		switch binary {
		case "kubectl":
			return RemediationSubstrate{RelayJob: RelayJobKubectl, RelayTool: ToolExecuteKubectlCommand}
		case "helm":
			return RemediationSubstrate{RelayJob: RelayJobHelm, RelayTool: ToolExecuteHelmCommand}
		case "argocd":
			return RemediationSubstrate{RelayJob: RelayJobArgoCD, RelayTool: ToolExecuteArgoCDCommand}
		case "aws", "az", "gcloud", "gsutil", "bq":
			return RemediationSubstrate{Reject: rejectWrongProvider(binary, "Kubernetes")}
		default:
			return RemediationSubstrate{RelayJob: RelayJobShell, RelayTool: ToolExecuteServerCommand}
		}
	case "aws":
		return cloudSubstrate(binary, "AWS", map[string]bool{"aws": true}, ToolExecuteAwsCliCommand)
	case "azure":
		return cloudSubstrate(binary, "Azure", map[string]bool{"az": true}, ToolExecuteAzureCliCommand)
	case "gcp":
		return cloudSubstrate(binary, "GCP", map[string]bool{"gcloud": true, "gsutil": true, "bq": true}, ToolExecuteGcpCliCommand)
	}

	// Unknown provider (CloudFoundry, a new one, or the lookup failed): behave exactly as before.
	if tool := CloudCliToolFor(command); tool != "" {
		return RemediationSubstrate{CloudCliTool: tool}
	}
	return RemediationSubstrate{RelayJob: RelayJobShell, RelayTool: ToolExecuteServerCommand}
}

// cloudSubstrate resolves one cloud provider's arm of RemediationSubstrateFor.
func cloudSubstrate(binary, label string, own map[string]bool, tool string) RemediationSubstrate {
	if own[binary] {
		return RemediationSubstrate{CloudCliTool: tool}
	}
	switch binary {
	case "kubectl", "helm", "argocd":
		// There is no cluster and no relay agent behind a cloud account, so this can only ever fail.
		// Saying which account this is beats the `agent not connected` the relay would have returned.
		return RemediationSubstrate{Reject: fmt.Sprintf(
			"this is a %s account, so %q cannot run here — there is no Kubernetes cluster attached to it. Regenerate the plan to get a %s CLI command.",
			label, binary, label)}
	case "aws", "az", "gcloud", "gsutil", "bq":
		return RemediationSubstrate{Reject: rejectWrongProvider(binary, label)}
	default:
		// A shell command still has somewhere to go: the account's workspace pod.
		return RemediationSubstrate{RelayJob: RelayJobShell, RelayTool: ToolExecuteServerCommand}
	}
}

func rejectWrongProvider(binary, label string) string {
	return fmt.Sprintf("this is a %s account, so the %q CLI has no credentials here. Regenerate the plan to get a command for %s.", label, binary, label)
}

// GetAccountEnvironment returns the account's environment (cloud_accounts.
// account_env: "prod" or "non_prod"), or "" when it cannot be read.
func GetAccountEnvironment(accountId string) string {
	if strings.TrimSpace(accountId) == "" {
		return ""
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return ""
	}
	return AccountEnvironmentFrom(dbms, accountId)
}

// AccountEnvironmentFrom is GetAccountEnvironment on a given database.
func AccountEnvironmentFrom(dbms *common.DatabaseManager, accountId string) string {
	var env string
	if err := dbms.Db.QueryRowx(`SELECT COALESCE(account_env,'') FROM cloud_accounts WHERE id = $1`, accountId).Scan(&env); err != nil {
		return ""
	}
	return env
}

// GetCloudProviderForAccount returns the account's cloud_provider ("AWS", "Azure", "GCP", "K8s",
// "CloudFoundry"), or "" when it cannot be read. It lives here rather than in agents because both
// remediation callers dispatch on it and tools cannot import agents.
//
// An empty return is deliberately not an error: callers fall back to command-shaped dispatch, so a
// metastore hiccup degrades routing instead of taking remediation offline.
func GetCloudProviderForAccount(accountId string) string {
	if strings.TrimSpace(accountId) == "" {
		return ""
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return ""
	}
	var cloudProvider string
	if err := dbms.Db.Get(&cloudProvider, "SELECT cloud_provider FROM cloud_accounts WHERE id = $1", accountId); err != nil {
		return ""
	}
	return cloudProvider
}

// CloudReadRejection returns the account's CLI tool for command, or why it isn't an unconfirmed read: shell syntax,
// cloudReadDeniedCalls, another provider's CLI, or not a read per the CLI's rules. Used by
// the panel's verify/outcome checks, which a person runs and reads.
func CloudReadRejection(ctx *security.RequestContext, accountId, provider, command string) (string, error) {
	if command == "" {
		return "", errors.New("pass one cloud CLI command")
	}
	// hasShellExpansion: a variable expands inside double quotes too, so --query "'$NAME'" would print the
	// workspace's environment.
	if hasUnquotedShellSyntax(command) || hasFileRedirection(command) || hasShellExpansion(command) {
		return "", errors.New("run one command, without pipes, redirection, variables or other shell syntax")
	}
	if why := cloudReadDenied(command); why != "" {
		return "", errors.New(why)
	}
	substrate := RemediationSubstrateFor(provider, command)
	if substrate.Reject != "" || substrate.CloudCliTool == "" {
		return "", errors.New(cmp.Or(substrate.Reject, "only this account's cloud CLI (aws, az or gcloud) can be read here"))
	}
	tool, ok := core.GetNBTool(accountId, substrate.CloudCliTool)
	inference, classifies := tool.(core.ToolRequestInference)
	if !ok || !classifies {
		return "", fmt.Errorf("%s is not available on this account", substrate.CloudCliTool)
	}
	if requestType, err := inference.InferToolRequestType(ctx, substrate.CloudCliTool, command); err != nil || requestType != core.ToolRequestTypeRead {
		return "", errors.New("this command is not one the CLI's rules classify as a read, so it was not sent. Use a describe, get or list command")
	}
	return substrate.CloudCliTool, nil
}

// cloudReadDeniedFlags point the CLI at another identity, profile, endpoint or configuration, read a local file,
// or print the signed request with its session token (aws --debug).
var cloudReadDeniedFlags = []string{"--endpoint-url", "--profile", "--impersonate-service-account", "--account", "--configuration", "--with-decryption", "--cli-input-json", "--cli-input-yaml", "--debug"}

// cloudReadDeniedCalls return credentials, secrets or tokens to the caller, change the CLI's identity or
// configuration (a kubeconfig), or write local files. The CLIs' static rules class several of them as reads.
// ponytail: a fixed list; a credential-returning call not on it passes if the CLI's rules call it a read.
var cloudReadDeniedCalls = [][]string{
	{"sts", "get-session-token"}, {"sts", "get-federation-token"}, {"sts", "assume-role"}, {"sts", "assume-role-with-saml"}, {"sts", "assume-role-with-web-identity"},
	{"secretsmanager", "get-secret-value"}, {"secretsmanager", "batch-get-secret-value"},
	{"ecr", "get-login-password"}, {"ecr", "get-authorization-token"}, {"ecr-public", "get-login-password"},
	{"kms", "decrypt"}, {"rds", "generate-db-auth-token"}, {"eks", "get-token"}, {"codeartifact", "get-authorization-token"},
	{"eks", "update-kubeconfig"}, {"sso", "get-role-credentials"}, {"ec2", "get-password-data"}, {"cognito-identity", "get-credentials-for-identity"},
	{"lightsail", "get-instance-access-details"}, {"storage", "account", "keys", "list"}, {"storage", "account", "show-connection-string"},
	{"auth", "print-access-token"}, {"auth", "print-identity-token"}, {"auth", "application-default", "print-access-token"}, {"auth", "login"}, {"auth", "activate-service-account"},
	{"config", "set"}, {"config", "unset"}, {"config", "configurations", "activate"}, {"secrets", "versions", "access"},
	{"account", "get-access-token"}, {"account", "set"}, {"keyvault", "secret", "show"}, {"keyvault", "secret", "download"}, {"login"}, {"acr", "login"},
	{"keys", "list"}, {"list-keys"}, {"credential", "show"}, {"appsettings", "list"}, {"list-publishing-credentials"}, {"get-credentials"},
	{"blob", "download"}, {"s3api", "get-object"}, {"s3", "cp"}, {"s3", "sync"},
}

// cloudReadDenied is why command is not sent although it may read, or "". It reads the command's words as the
// shell passes them (quotes removed), so a quoted flag is still the flag.
func cloudReadDenied(command string) string {
	all, ok := splitShellWords(strings.TrimSpace(command))
	if !ok {
		return "the command could not be read word by word; it is not sent"
	}
	var words []string // the command's words that are not flags; a flag's value stays among them
	for i, w := range all {
		if flag := deniedFlagIn(w, cloudReadDeniedFlags); flag != "" {
			return fmt.Sprintf("%s points the CLI at another identity, endpoint or configuration, decrypts a secret or prints credentials; it is not sent", flag)
		}
		if why := localOrRemoteValue(all, i); why != "" {
			return why
		}
		if i > 0 && !strings.HasPrefix(w, "-") {
			words = append(words, strings.ToLower(w))
		}
	}
	for _, call := range cloudReadDeniedCalls {
		if inOrder(words, call) {
			return fmt.Sprintf("%q returns credentials or secrets, or changes the CLI's identity or configuration; it is not sent", strings.Join(call, " "))
		}
	}
	return ""
}

// deniedFlagIn is the flag of denied that word names, exactly or abbreviated as the CLIs' parsers accept it
// (aws takes --endpo for --endpoint-url), or "".
func deniedFlagIn(word string, denied []string) string {
	name, _, _ := strings.Cut(strings.ToLower(word), "=")
	if !strings.HasPrefix(name, "--") || len(name) < 3 {
		return ""
	}
	for _, flag := range denied {
		if strings.HasPrefix(flag, name) {
			return flag
		}
	}
	return ""
}

// localOrRemoteValue is why words[i] makes the CLI read a value from somewhere else, or "": a local file (aws
// file:// and fileb://, az @file), or for aws a URL it may fetch (cli_follow_urlparam), except an SQS queue's URL.
func localOrRemoteValue(words []string, i int) string {
	w, binary := strings.ToLower(words[i]), strings.ToLower(words[0])
	switch {
	case strings.Contains(w, "file://") || strings.Contains(w, "fileb://"),
		binary == "az" && (strings.HasPrefix(w, "@") || strings.Contains(w, "=@") ||
			len(w) > 2 && w[0] == '-' && w[1] != '-' && strings.Contains(w, "@")): // -n@file
		return fmt.Sprintf("%q reads a local file; it is not sent", words[i])
	case binary == "aws" && (strings.Contains(w, "http://") || strings.Contains(w, "https://")) &&
		!strings.HasPrefix(w, "--queue-url=") && (i == 0 || strings.ToLower(words[i-1]) != "--queue-url"):
		return fmt.Sprintf("%q is a URL the CLI may fetch; it is not sent", words[i])
	}
	return ""
}

// inOrder reports whether call's words all appear in words, in order, with anything between them (a flag's
// value, as in "aws sts --region x get-session-token").
func inOrder(words, call []string) bool {
	next := 0
	for _, w := range words {
		if next < len(call) && w == call[next] {
			next++
		}
	}
	return next == len(call)
}

// strictCloudRead is one cloud CLI's strict read rule (ValidateCloudReadOnly).
type strictCloudRead struct {
	binary string
	// reads are the commands it may run, each the exact words after the binary. They read what an alert is about
	// and return no credentials, secrets, environment variables or user data. Exact commands, no prefixes:
	// describe-*, show and list commands include ones that return a task's or function's environment (ecs
	// describe-task-definition, lambda list-functions, gcloud run services list) or a VM's user data or startup
	// script (ec2 describe-instance-attribute, gcloud compute instances describe, az vmss show). Nor a read whose scope
	// a value cannot be held to (az monitor log-analytics query: any workspace id, cross-resource KQL).
	reads []string
	// flags, when set, are the flags each read may take besides commonFlags; any other flag is refused, so an
	// option that changes what a command returns (az vm show --include-user-data) or where it reads (az --ids,
	// gcloud --folder) is not sent. aws has none: its operations take no such option, and its global ones are
	// cloudReadDeniedFlags.
	flags       map[string][]string
	commonFlags []string
	// foreignValue is why a value names another subscription or project, or "".
	foreignValue func(read, value string) string
}

// azGroupNameFlags name a resource in the account's own subscription.
var azGroupNameFlags = []string{"-g", "--resource-group", "-n", "--name"}

// gcpLocationFlags place a command in a region or zone.
var gcpLocationFlags = []string{"--region", "--zone", "--location", "--global", "--regions", "--zones"}

// strictCloudReads are the strict read rules, by tool.
var strictCloudReads = map[string]strictCloudRead{
	ToolExecuteAwsCliCommand: {binary: "aws", reads: []string{
		"cloudwatch describe-alarms", "cloudwatch describe-alarm-history", "cloudwatch describe-alarms-for-metric",
		"cloudwatch get-metric-data", "cloudwatch get-metric-statistics", "cloudwatch list-metrics",
		"logs describe-log-groups", "logs describe-log-streams", "logs describe-metric-filters", "logs filter-log-events",
		"logs get-log-events", "logs start-query", "logs get-query-results",
		"ec2 describe-instances", "ec2 describe-instance-status", "ec2 describe-volumes", "ec2 describe-volume-status",
		"ec2 describe-security-groups", "ec2 describe-network-interfaces", "ec2 describe-subnets", "ec2 describe-route-tables",
		"ec2 describe-nat-gateways", "ec2 describe-vpcs", "ec2 describe-addresses",
		"autoscaling describe-auto-scaling-groups", "autoscaling describe-scaling-activities", "autoscaling describe-policies",
		"application-autoscaling describe-scalable-targets", "application-autoscaling describe-scaling-activities",
		"application-autoscaling describe-scaling-policies",
		"elbv2 describe-load-balancers", "elbv2 describe-target-groups", "elbv2 describe-target-health", "elbv2 describe-listeners",
		"rds describe-db-instances", "rds describe-db-clusters", "rds describe-events", "rds describe-pending-maintenance-actions",
		"ecs describe-clusters", "ecs describe-services", "ecs list-services", "ecs list-tasks",
		"eks describe-cluster", "eks describe-nodegroup", "eks list-nodegroups",
		"lambda get-function-concurrency", "lambda list-event-source-mappings", "lambda get-event-source-mapping",
		"sqs get-queue-attributes", "sqs list-queues", "dynamodb describe-table",
		"elasticache describe-cache-clusters", "elasticache describe-replication-groups",
		"cloudtrail lookup-events", "health describe-events",
	}},
	ToolExecuteAzureCliCommand: azStrictReads(),
	ToolExecuteGcpCliCommand:   gcpStrictReads(),
}

func azStrictReads() strictCloudRead {
	flags := map[string][]string{
		"monitor metrics list": {"-g", "--resource-group", "--resource", "--resource-type", "--resource-namespace", "--resource-parent",
			"--metric", "--metrics", "--namespace", "--interval", "--start-time", "--end-time", "--offset", "--aggregation", "--filter",
			"--dimension", "--top", "--orderby"},
		"monitor metrics list-definitions": {"-g", "--resource-group", "--resource", "--resource-type", "--resource-namespace", "--namespace"},
		"monitor metrics alert list":       {"-g", "--resource-group"},
		"monitor metrics alert show":       azGroupNameFlags,
		"monitor activity-log list": {"-g", "--resource-group", "--offset", "--start-time", "--end-time", "--max-events", "--status",
			"--caller", "--correlation-id", "--namespace"},
		"vm show":                          append([]string{"-d", "--show-details"}, azGroupNameFlags...),
		"vm list":                          {"-g", "--resource-group", "-d", "--show-details"},
		"vm get-instance-view":             azGroupNameFlags,
		"vmss get-instance-view":           append([]string{"--instance-id"}, azGroupNameFlags...),
		"aks show":                         azGroupNameFlags,
		"aks list":                         {"-g", "--resource-group"},
		"aks nodepool show":                append([]string{"--cluster-name"}, azGroupNameFlags...),
		"aks nodepool list":                {"-g", "--resource-group", "--cluster-name"},
		"webapp show":                      append([]string{"-s", "--slot"}, azGroupNameFlags...),
		"webapp list":                      {"-g", "--resource-group"},
		"functionapp show":                 append([]string{"-s", "--slot"}, azGroupNameFlags...),
		"functionapp list":                 {"-g", "--resource-group"},
		"appservice plan show":             azGroupNameFlags,
		"sql server show":                  azGroupNameFlags,
		"sql db show":                      append([]string{"-s", "--server"}, azGroupNameFlags...),
		"sql db list":                      {"-g", "--resource-group", "-s", "--server"},
		"postgres flexible-server show":    azGroupNameFlags,
		"mysql flexible-server show":       azGroupNameFlags,
		"cosmosdb show":                    azGroupNameFlags,
		"redis show":                       azGroupNameFlags,
		"storage account show":             azGroupNameFlags,
		"servicebus queue show":            append([]string{"--namespace-name"}, azGroupNameFlags...),
		"network lb show":                  azGroupNameFlags,
		"network application-gateway show": azGroupNameFlags,
		"network application-gateway show-backend-health": azGroupNameFlags,
		"network nsg show":       azGroupNameFlags,
		"network nic show":       azGroupNameFlags,
		"network public-ip show": azGroupNameFlags,
		"network vnet show":      azGroupNameFlags,
	}
	return strictCloudRead{binary: "az", reads: slices.Sorted(maps.Keys(flags)), flags: flags,
		commonFlags: []string{"--query", "-o", "--output", "--only-show-errors"},
		foreignValue: func(read, value string) string {
			if strings.Contains(strings.ToLower(value), "/subscriptions/") {
				return "a full resource id names its subscription; name the resource with -g and -n (az monitor metrics list: --resource <name> -g <group> --resource-type <type>)"
			}
			return ""
		}}
}

func gcpStrictReads() strictCloudRead {
	flags := map[string][]string{
		"logging read":                                   {"--freshness", "--order"},
		"monitoring policies list":                       nil,
		"monitoring policies describe":                   nil,
		"compute instance-groups managed list":           gcpLocationFlags,
		"compute instance-groups managed describe":       gcpLocationFlags,
		"compute instance-groups managed list-instances": gcpLocationFlags,
		"compute backend-services list":                  gcpLocationFlags,
		"compute backend-services describe":              gcpLocationFlags,
		"compute backend-services get-health":            gcpLocationFlags,
		"compute forwarding-rules list":                  gcpLocationFlags,
		"compute forwarding-rules describe":              gcpLocationFlags,
		"compute disks list":                             gcpLocationFlags,
		"compute disks describe":                         gcpLocationFlags,
		"compute operations list":                        gcpLocationFlags,
		"container clusters list":                        gcpLocationFlags,
		"container node-pools list":                      append([]string{"--cluster"}, gcpLocationFlags...),
		"container operations list":                      gcpLocationFlags,
		"sql instances list":                             nil,
		"sql instances describe":                         nil,
		"sql operations list":                            {"--instance"},
		"redis instances list":                           gcpLocationFlags,
		"redis instances describe":                       gcpLocationFlags,
		"pubsub topics describe":                         nil,
		"pubsub subscriptions list":                      nil,
		"pubsub subscriptions describe":                  nil,
	}
	return strictCloudRead{binary: "gcloud", reads: slices.Sorted(maps.Keys(flags)), flags: flags,
		commonFlags: []string{"--format", "--filter", "--limit", "--page-size", "--sort-by"},
		foreignValue: func(read, value string) string {
			if read != "logging read" && strings.Contains(strings.ToLower(value), "projects/") ||
				strings.HasPrefix(read, "sql ") && strings.Contains(value, ":") { // project:instance
				return "a resource path names its project; name the resource alone"
			}
			return ""
		}}
}

// ValidateCloudReadOnly reports why command is not a strict read for the cloud CLI tool named: one command of
// that CLI, one of its strictCloudReads first, only that read's flags where the CLI has a flag list, with no
// shell syntax or variables, no local file read, no value naming another subscription or project, and no flag
// that changes the CLI's identity or endpoint or prints credentials. NudgeBee runs a cloud CLI command with no
// one to confirm it (the follow-up check, a re-check condition) only when this returns nil.
func ValidateCloudReadOnly(tool, command string) error {
	rule, ok := strictCloudReads[tool]
	if !ok {
		return fmt.Errorf("%s has no strict reads", tool)
	}
	command = strings.TrimSpace(command)
	if hasUnquotedShellSyntax(command) || hasFileRedirection(command) || hasShellExpansion(command) {
		return fmt.Errorf("%s: run one %s command, without pipes, redirection, variables or other shell syntax", rule.binary, rule.binary)
	}
	if why := cloudReadDenied(command); why != "" {
		return fmt.Errorf("%s: %s", rule.binary, why)
	}
	words, ok := splitShellWords(command)
	if !ok || len(words) < 2 || words[0] != rule.binary {
		return fmt.Errorf("%s: not a single %s command", rule.binary, rule.binary)
	}
	if strings.HasPrefix(words[1], "-") {
		return fmt.Errorf("%s: put the command first (%s %s ..., then its flags)", rule.binary, rule.binary, rule.reads[0])
	}
	if helpOnly(words) {
		return nil // prints the command's usage, so a plan's command can be written right; calls no API
	}
	var group []string // the allowed commands in the command's first word's group
	for _, read := range rule.reads {
		path := strings.Fields(read)
		if len(words) > len(path) && slices.Equal(words[1:1+len(path)], path) {
			return rule.checkArgs(read, words[1+len(path):])
		}
		if path[0] == words[1] {
			group = append(group, read)
		}
	}
	if len(group) == 0 {
		var groups []string
		for _, read := range rule.reads {
			if g, _, _ := strings.Cut(read, " "); !slices.Contains(groups, g) {
				groups = append(groups, g)
			}
		}
		slices.Sort(groups)
		return fmt.Errorf("%s: %q is not one this check reads; it reads %s", rule.binary, words[1], strings.Join(groups, ", "))
	}
	return fmt.Errorf("%s: this is not a read this check runs; for %s it runs %s", rule.binary, words[1], strings.Join(group, ", "))
}

// checkArgs is why read's arguments are refused, or nil: a flag not on its list (where the CLI has one), or a
// value naming another subscription or project. A flag's value is any word that is not a flag.
func (rule strictCloudRead) checkArgs(read string, args []string) error {
	for _, arg := range args {
		if rule.flags != nil && strings.HasPrefix(arg, "-") {
			name, _, _ := strings.Cut(arg, "=")
			if !slices.Contains(rule.commonFlags, name) && !slices.Contains(rule.flags[read], name) {
				allowed := append(slices.Clone(rule.flags[read]), rule.commonFlags...)
				return fmt.Errorf("%s: %s is not a flag this check allows on %s %s; it allows %s", rule.binary, name, rule.binary, read, strings.Join(allowed, ", "))
			}
		}
		if rule.foreignValue != nil {
			if why := rule.foreignValue(read, arg); why != "" {
				return fmt.Errorf("%s: %q: %s; this check reads only the alert's own account", rule.binary, arg, why)
			}
		}
	}
	return nil
}

// helpOnly reports whether words ask only for a command's usage: az or gcloud, the command's words, then --help or
// -h, and no other flag. Not aws: its help is a positional word, which a command such as configure set takes as a
// value.
func helpOnly(words []string) bool {
	last := words[len(words)-1]
	if words[0] == "aws" || last != "--help" && last != "-h" {
		return false
	}
	for _, w := range words[1 : len(words)-1] {
		if strings.HasPrefix(w, "-") {
			return false
		}
	}
	return true
}

// strictKubectlRule tells the model how to get the same evidence within the follow-up check's rule, so a refused
// call is rewritten rather than retried.
const strictKubectlRule = "This check runs one kubectl read of the alert's own cluster per call (get, describe, logs, events, top, " +
	"rollout status or history), with no pipes, chains or redirection. Filter with kubectl itself: -l or --field-selector to " +
	"choose objects, -o jsonpath='{.items[0:10].metadata.name}' or -o custom-columns=... to shape and limit the output, " +
	"--sort-by, --no-headers, and --tail for logs. Make several reads as separate calls in the same turn. kubectl exec and " +
	"writes are not run here"

// readOnlyCheckRefusal is why kubectl_execute or a cloud CLI tool refuses a call in the follow-up check
// (NBQueryConfig.StrictReadOnly), or nil: nobody can approve there, so only strict kubectl reads of the
// account's own cluster and strict cloud reads of its own cloud account (ValidateCloudReadOnly) run.
func readOnlyCheckRefusal(ctx core.NbToolContext, tool string, input core.NBToolCallRequest) error {
	if !ctx.QueryConfig.StrictReadOnly {
		return nil
	}
	if tool == ToolExecuteKubectlCommand {
		if v, _ := input.Arguments["cluster"].(string); strings.TrimSpace(v) != "" {
			return errors.New(`read-only check: omit "cluster"; this check reads only the alert's own cluster`)
		}
		if err := ValidateKubectlReadOnly(strings.TrimSpace(input.Command)); err != nil {
			return fmt.Errorf("read-only check: %w. %s", err, strictKubectlRule)
		}
		return nil
	}
	if RequestedCloudAccount(input.Arguments) != "" {
		return errors.New(`read-only check: omit "account"; this check reads only the alert's own cloud account`)
	}
	if err := ValidateCloudReadOnly(tool, input.Command); err != nil {
		return fmt.Errorf("read-only check: %w", err)
	}
	return nil
}
