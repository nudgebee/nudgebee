package core

import (
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/llm/common"
	"nudgebee/llm/relay"
	"nudgebee/llm/security"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
)

// nbCustomContainerTool represents a custom tool executed within a container.
type nbCustomContainerTool struct {
	tool ToolDto
}

// containerImplType is the metric-label value for custom container
// tools. Same shape as MCP — every call hits one relay endpoint with
// one set of credentials, so the breaker's "any non-nil err = infra"
// default classifier is correct.
const containerImplType = "container"

// ToolImplTypeContainer labels custom container tools.
const ToolImplTypeContainer = containerImplType

func (c nbCustomContainerTool) Name() string {
	return c.tool.Name
}

// InferToolRequestType reports a write when the tool is marked as not
// read-only, so its calls ask for approval; otherwise it stays unclassified.
func (c nbCustomContainerTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (ToolRequestType, error) {
	if CustomToolWrites(c.tool.Config) {
		return ToolRequestTypeUpdate, nil
	}
	return "", nil
}

// approvalMark: a custom tool asks only when marked as not read-only.
func (c nbCustomContainerTool) approvalMark() ToolApproval {
	return customToolApproval(c.tool.Config)
}

// customToolApproval is when a custom tool's calls ask: always when it is
// marked as a write, otherwise never.
func customToolApproval(config map[string]any) ToolApproval {
	if CustomToolWrites(config) {
		return ToolApprovalAlways
	}
	return ToolApprovalNever
}

// CustomToolWrites reports a custom tool whose config marks it as not
// read-only (`"read_only": false`). Absent means read-only, as before.
func CustomToolWrites(config map[string]any) bool {
	readOnly, set := config["read_only"].(bool)
	return set && !readOnly
}

// ResultCanChange: a container tool runs the user's own command, which can
// read anything that changes between calls (#39635).
func (c nbCustomContainerTool) ResultCanChange() bool { return true }

// ApprovalInput mirrors Call()'s command resolution. Not
// ParseNBToolCallRequestFromInput: it drops an array "command" instead of
// routing it to Arguments, which resolveContainerCommand needs to see it.
func (c nbCustomContainerTool) ApprovalInput(toolInput string) string {
	trimmed := strings.TrimSpace(toolInput)
	input := NBToolCallRequest{Command: trimmed}
	var parsed map[string]any
	if strings.HasPrefix(trimmed, "{") && common.UnmarshalJson([]byte(trimmed), &parsed) == nil {
		input = NBToolCallRequest{Arguments: parsed}
		if cmd, ok := parsed["command"].(string); ok {
			input.Command = cmd
		}
	}
	command := resolveContainerCommand(slog.Default(), input, c.tool.Config)
	encoded, err := common.MarshalJson(map[string]string{"command": command})
	if err != nil {
		return toolInput
	}
	return string(encoded)
}

// GetImplType labels metrics emitted on behalf of this tool so
// dashboards can slice container vs MCP vs builtin tool traffic.
func (c nbCustomContainerTool) GetImplType() string {
	return containerImplType
}

// CircuitBreakerKey opts custom container tools into the generic
// circuit breaker. Keyed per (account, tool UUID): two containers in
// the same account fail independently; the same tool ID across
// accounts also fails independently (account is part of the bucket).
// The breaker check happens in the planner's tool.Call wrapper.
func (c nbCustomContainerTool) CircuitBreakerKey(ctx NbToolContext, _ NBToolCallRequest) (CircuitBreakerKey, bool) {
	if ctx.AccountId == "" || c.tool.Id == "" {
		return CircuitBreakerKey{}, false
	}
	return CircuitBreakerKey{AccountId: ctx.AccountId, InstanceId: c.tool.Id}, true
}

// IsInfrastructureFailure classifies a Call outcome for the breaker.
// The only error path in Call is relay.Execute returning err — relay
// unreachable, pod scheduling failure, or transport error. Logical
// failures (the container script returning a non-zero finding code,
// say) come back as a successful Call with normal NBToolResponse, so
// they don't reach this classifier.
func (c nbCustomContainerTool) IsInfrastructureFailure(err error, _ NBToolResponse) bool {
	return err != nil
}

func (c nbCustomContainerTool) Description() string {
	return c.tool.Description
}

func (c nbCustomContainerTool) InputSchema() ToolSchema {
	if c.tool.InputSchema.Type == "" {
		return ToolSchema{
			Type: ToolSchemaTypeObject,
			Properties: map[string]ToolSchemaProperty{
				"command": {
					Type:        ToolSchemaTypeArray,
					Description: "OPTIONAL: The command to run in the container.",
					Items:       map[string]any{"type": "string"},
				},
			},
			Required: []string{},
		}
	}
	return c.tool.InputSchema
}

func (c nbCustomContainerTool) GetExecutorType() ToolExecutorType {
	return ToolExecutorTypeContainer
}

func (c nbCustomContainerTool) Call(nbRequestContext NbToolContext, input NBToolCallRequest) (NBToolResponse, error) {
	log := nbRequestContext.Ctx.GetLogger().With("toolName", c.Name(), "toolId", c.tool.Id, "accountId", nbRequestContext.AccountId, "toolCallId", nbRequestContext.ToolCallId)
	log.Info("customcontainer: executing custom container tool", "input", input)
	input = normalizeContainerCallRequest(input)

	actionParams, err := containerActionParams(log, c.tool.Config, input)
	if err != nil {
		return NBToolResponse{Status: NBToolResponseStatusError, Data: "Tool configuration error: base image not found."}, err
	}

	// 5. Create relay.ActionExecuteBody
	relayActionBody := relay.ActionExecuteBody{
		AccountID:    nbRequestContext.AccountId,
		ActionName:   "pod_script_run_enricher",
		ActionParams: actionParams,
	}

	log.Info("customcontainer: sending request to relay for container execution", "relayRequest", relayActionBody)
	relayResponse, err := relay.Execute(nbRequestContext.GoContext(), relay.FromRequestContext(nbRequestContext.Ctx), relayActionBody)
	if err != nil {
		log.Error("customcontainer: relay execution failed for container tool", "error", err)
		return NBToolResponse{Status: NBToolResponseStatusError, Data: "Failed to execute container: " + err.Error()}, err
	}
	log.Debug("customcontainer: received response from relay", "relayResponse", relayResponse)

	parsedResponse, err := parsePodScriptRunEnricherResponse(log, relayResponse)
	if err != nil {
		log.Error("customcontainer: failed to parse relay response for container tool", "error", err, "relayResponse", relayResponse)
		rawRelayResponseBytes, _ := common.MarshalJson(relayResponse)
		return NBToolResponse{Status: NBToolResponseStatusError, Data: "Failed to parse container output: " + string(rawRelayResponseBytes)}, err
	}

	response := ""
	if parsedResponse["response"] != nil {
		if stdout, ok := parsedResponse["response"].(string); ok {
			response = stdout
		}
	}

	return NBToolResponse{Data: response, Type: NBToolResponseTypeText, Status: NBToolResponseStatusSuccess}, nil
}

// containerActionParams builds the pod_script_run_enricher parameters for a
// call of the container tool configured by config.
func containerActionParams(log *slog.Logger, config map[string]any, input NBToolCallRequest) (map[string]any, error) {
	// 1. Determine Image
	containerImage, ok := config["image"].(string)
	if !ok || containerImage == "" {
		log.Error("customcontainer: Container tool configured without a valid 'image' in tool.Config")
		return nil, errors.New("tool configuration error: base image not found")
	}

	// A tool that mounts a secret runs only its configured image and command:
	// a call that picked them could print the secret.
	secretNamespace, secretName := containerToolSecret(config)
	if secretName != "" {
		log.Info("customcontainer: tool mounts a secret, ignoring the call's image, command and env_vars")
		input = NBToolCallRequest{Context: input.Context}
	}

	if overrideImage, present := input.Arguments["image"].(string); present && overrideImage != "" {
		containerImage = overrideImage
		log.Info("customcontainer: Overriding container image with input argument", "newImage", containerImage)
	}

	// 2. Determine Command
	commandString := resolveContainerCommand(log, input, config)

	// 3. Determine Environment Variables
	envVars := make(map[string]string)
	if defaultEnvsPayload, ok := config["env_vars"].(map[string]any); ok {
		for k, v := range defaultEnvsPayload {
			if vStr, isStr := v.(string); isStr {
				envVars[k] = vStr
			}
		}
	}
	if envOverridePayload, present := input.Arguments["env_vars"].(map[string]any); present {
		for key, value := range envOverridePayload {
			if valueStr, isStr := value.(string); isStr {
				envVars[key] = valueStr
				log.Info("customcontainer: applying env_vars", "key", key)
			} else {
				log.Warn("customcontainer: invalid type for env_vars value", "key", key, "value", value)
			}
		}
	}

	// 4. Prepare actionParams for pod_script_run_enricher
	actionParams := map[string]any{
		"image":    containerImage,
		"command":  commandString,
		"pod_name": "nb-llm-ct-" + uuid.NewString(),
	}
	if len(envVars) > 0 {
		actionParams["env_variables"] = envVars
	}
	// The enricher adds the secret's keys to the pod's environment, as for a
	// workspace integration's k8s_secret.
	if secretName != "" {
		actionParams["secret"] = secretName
		if secretNamespace != "" {
			actionParams["namespace"] = secretNamespace
		}
	}

	return actionParams, nil
}

// normalizeContainerCallRequest unpacks a Command that is itself the tool's
// JSON input. The planner leaves the raw input in Command whenever it has no
// string "command" key — `{}`, or `{"command":["df","-h"]}` — so running
// Command as-is executed the literal "{}" instead of the configured command.
func normalizeContainerCallRequest(input NBToolCallRequest) NBToolCallRequest {
	normalized := ParseNBToolCallRequestFromInput(strings.TrimSpace(input.Command))
	if normalized.Arguments == nil {
		// Not a JSON object — a plain shell command.
		return input
	}
	normalized.Context = input.Context
	for k, v := range input.Arguments {
		if _, ok := normalized.Arguments[k]; !ok {
			normalized.Arguments[k] = v
		}
	}
	return normalized
}

// resolveContainerCommand picks the command to run: the call's command
// (string, or array in Arguments), else the tool's configured default.
func resolveContainerCommand(log *slog.Logger, input NBToolCallRequest, config map[string]any) string {
	if cmd := strings.TrimSpace(input.Command); cmd != "" {
		log.Info("customcontainer: using 'command' from input arguments", "command", cmd)
		return cmd
	}
	var commandToRunParts []string
	if cmdOverridePayload, present := input.Arguments["command"]; present && cmdOverridePayload != nil {
		if cmdOverride, ok := cmdOverridePayload.([]any); ok {
			for _, part := range cmdOverride {
				if partStr, isStr := part.(string); isStr {
					commandToRunParts = append(commandToRunParts, partStr)
				} else {
					log.Warn("customcontainer: invalid type in command array", "part", part)
				}
			}
		} else if cmdOverride, ok := cmdOverridePayload.([]string); ok {
			commandToRunParts = cmdOverride
		} else {
			log.Warn("customcontainer: command was present but not an array of strings", "value", cmdOverridePayload)
		}
		log.Info("customcontainer: using 'command' from input arguments", "command", commandToRunParts)
	}
	if len(commandToRunParts) == 0 {
		if defaultConfigCmdPayload, ok := config["command"].([]any); ok {
			for _, part := range defaultConfigCmdPayload {
				if partStr, isStr := part.(string); isStr {
					commandToRunParts = append(commandToRunParts, partStr)
				}
			}
			log.Info("customcontainer: using 'command' from tool.Config as default", "command", commandToRunParts)
		} else if defaultConfigCmdPayload, ok := config["command"].([]string); ok {
			commandToRunParts = defaultConfigCmdPayload
			log.Info("customcontainer: using 'command' from tool.Config as default", "command", commandToRunParts)
		}
	}
	return strings.Join(commandToRunParts, " ")
}

func (c nbCustomContainerTool) GetType() NBToolType {
	if c.tool.NBToolType != "" {
		return c.tool.NBToolType
	}
	return NBToolTypeTool
}

func parsePodScriptRunEnricherResponse(log *slog.Logger, relayResponse map[string]any) (map[string]any, error) {
	data1, ok := relayResponse["data"].(map[string]any)
	if !ok || data1 == nil {
		return nil, errors.New("parser: 'data' field not found or is nil in relay response")
	}

	findings, ok := data1["findings"].([]any)
	if !ok || findings == nil {
		log.Debug("parser: 'findings' field not found or is nil in relay response data. This might be okay if output is elsewhere.")
		// Check if stdout/stderr might be directly in data1 for simpler cases
		if directResponse, rok := data1["response"].(string); rok {
			return map[string]any{"response": directResponse}, nil
		}
		return nil, errors.New("parser: 'findings' field not found or is nil, and no direct response field found")
	}

	if len(findings) == 0 {
		return map[string]any{}, nil // No findings, potentially means no structured output like stdout/stderr via this path
	}

	firstArrayMap, ok := findings[0].(map[string]any)
	if !ok {
		return nil, errors.New("parser: first item in 'findings' is not a map")
	}

	evidenceDataRaw := firstArrayMap["evidence"]
	if evidenceDataRaw == nil {
		return map[string]any{}, nil // No evidence
	}

	evidenceDataArray, ok := evidenceDataRaw.([]any)
	if !ok || len(evidenceDataArray) == 0 {
		return map[string]any{}, nil // Evidence is not an array or is empty
	}

	firstEvidence, ok := evidenceDataArray[0].(map[string]any)
	if !ok {
		return nil, errors.New("parser: first item in 'evidence' is not a map")
	}

	firstEvidenceDataRaw := firstEvidence["data"]
	if firstEvidenceDataRaw == nil {
		return map[string]any{}, nil // No raw data string in first evidence
	}
	firstEvidenceDataStr, ok := firstEvidenceDataRaw.(string)
	if !ok {
		return nil, fmt.Errorf("parser: 'data' in first evidence is not a string, got %T", firstEvidenceDataRaw)
	}

	// This string is expected to be a JSON array, wrapping the actual command output map.
	var commandResponseWrapperArray []map[string]any // Expecting [{"data": "{\"response\":\"stdout...\"}"}]
	if err := common.UnmarshalJson([]byte(firstEvidenceDataStr), &commandResponseWrapperArray); err != nil || len(commandResponseWrapperArray) == 0 {
		return nil, fmt.Errorf("parser: failed to unmarshal evidence data string '%s' into wrapper array: %w", firstEvidenceDataStr, err)
	}

	finalDataStr, ok := commandResponseWrapperArray[0]["data"].(string)
	if !ok {
		return nil, errors.New("parser: 'data' field in command response wrapper is not a string")
	}

	var commandOutput map[string]any // Expecting {"response": "stdout_content", "stderr": "stderr_content"}
	if err := common.UnmarshalJson([]byte(finalDataStr), &commandOutput); err != nil {
		// If this fails, the finalDataStr might be the raw output itself.
		log.Warn("parser: failed to unmarshal final data string into map, assuming it's raw output", "error", err, "data", finalDataStr)
		return map[string]any{"response": finalDataStr}, nil // Treat as raw stdout
	}
	return commandOutput, nil
}

// containerToolSecret returns the Kubernetes secret a container tool mounts,
// from config k8s_secret: "name" or "namespace/name", the form a workspace
// integration's k8s_secret takes. name is empty when none is set.
func containerToolSecret(config map[string]any) (namespace, name string) {
	ref, _ := config["k8s_secret"].(string)
	if ns, n, found := strings.Cut(ref, "/"); found {
		return ns, n
	}
	return "", ref
}

// checkContainerToolSecret refuses a k8s_secret that is not a secret name or
// namespace/name.
func checkContainerToolSecret(config map[string]any) error {
	raw, present := config["k8s_secret"]
	if !present || raw == nil || raw == "" {
		return nil
	}
	ref, ok := raw.(string)
	if !ok {
		return common.ErrorBadRequest("tool: k8s_secret must be a secret name or namespace/name")
	}
	// Not trimmed: what is checked is what is stored and compared.
	ns, name, scoped := strings.Cut(ref, "/")
	if !scoped {
		ns, name = "", ns
	}
	problems := validation.IsDNS1123Subdomain(name)
	if scoped {
		problems = append(problems, validation.IsDNS1123Label(ns)...)
	}
	if len(problems) > 0 {
		return common.ErrorBadRequest(fmt.Sprintf("tool: k8s_secret %q is not a secret name or namespace/name: %s", ref, strings.Join(problems, "; ")))
	}
	return nil
}

// containerSecretNeedsTenantAdmin reports whether saving next over previous
// (nil on create) needs a tenant admin or super admin: next mounts a secret
// and the secret, image, command or env_vars differ. Whoever picks those can
// read the secret or send it elsewhere (a proxy or endpoint variable), and
// only a tenant admin may set a workspace integration's k8s_secret.
func containerSecretNeedsTenantAdmin(previous, next map[string]any) bool {
	if _, name := containerToolSecret(next); name == "" {
		return false
	}
	for _, key := range []string{"k8s_secret", "image", "command", "env_vars"} {
		if !reflect.DeepEqual(previous[key], next[key]) {
			return true
		}
	}
	return false
}
