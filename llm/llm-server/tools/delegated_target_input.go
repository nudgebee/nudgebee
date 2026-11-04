package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"nudgebee/llm/tools/core"
)

// addDelegatedTargetArgument preserves the model's tool input and adds only
// the selector that the specific execution tool has chosen to inherit.
func addDelegatedTargetArgument(input, field, name string) (string, error) {
	var fields map[string]json.RawMessage
	if strings.HasPrefix(strings.TrimSpace(input), "{") {
		if err := json.Unmarshal([]byte(input), &fields); err != nil {
			return "", fmt.Errorf("decode tool input for delegated target: %w", err)
		}
	} else {
		command, err := json.Marshal(input)
		if err != nil {
			return "", fmt.Errorf("encode tool command for delegated target: %w", err)
		}
		fields = map[string]json.RawMessage{"command": command}
	}
	value, err := json.Marshal(name)
	if err != nil {
		return "", fmt.Errorf("encode delegated target: %w", err)
	}
	fields[field] = value
	encoded, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("encode tool input with delegated target: %w", err)
	}
	return string(encoded), nil
}

// AddDelegatedTargetObject preserves the model's tool input and injects or updates
// the target object argument ({provider, name}).
func AddDelegatedTargetObject(input string, target *core.ExecutionTarget) (string, error) {
	if target == nil {
		return input, nil
	}
	var fields map[string]json.RawMessage
	if strings.HasPrefix(strings.TrimSpace(input), "{") {
		if err := json.Unmarshal([]byte(input), &fields); err != nil {
			return "", fmt.Errorf("decode tool input for delegated target: %w", err)
		}
	} else {
		command, err := json.Marshal(input)
		if err != nil {
			return "", fmt.Errorf("encode tool command for delegated target: %w", err)
		}
		fields = map[string]json.RawMessage{"command": command}
	}
	// Do not override an already explicit target object.
	if _, exists := fields["target"]; exists {
		return input, nil
	}
	targetBytes, err := json.Marshal(struct {
		Provider string `json:"provider"`
		Name     string `json:"name"`
	}{
		Provider: target.Provider,
		Name:     target.Name,
	})
	if err != nil {
		return "", fmt.Errorf("encode delegated target: %w", err)
	}
	fields["target"] = targetBytes
	encoded, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("encode tool input with delegated target: %w", err)
	}
	return string(encoded), nil
}

var errNoBrief = errors.New("input has no text command to name the target in: pass the request as a plain-text command")

// AddDelegatedTargetToBrief names the target in the brief of an agent that runs
// on the conversation's account, so what it builds acts on the target. The brief
// is plain text, or the command or query field of JSON input, which can nest. A
// fix of an existing automation (a workflow_id) is left unchanged, input with no
// brief is refused rather than run without its target, and adding the note twice
// changes nothing: every approval site prepares the input.
func AddDelegatedTargetToBrief(input string, target *core.ExecutionTarget) (string, error) {
	if target == nil {
		return input, nil
	}
	note := fmt.Sprintf("Target: the %s %q. Save on this account; the steps act on that target.", target.Kind(), target.Name)
	return addNoteToBrief(input, note)
}

func addNoteToBrief(input, note string) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &fields); err != nil || fields == nil {
		switch {
		case strings.TrimSpace(input) == "":
			return "", errNoBrief
		case strings.Contains(input, note):
			return input, nil
		}
		return strings.TrimSpace(input) + "\n\n" + note, nil
	}
	var workflowID string
	if json.Unmarshal(fields["workflow_id"], &workflowID) == nil && strings.TrimSpace(workflowID) != "" {
		return input, nil
	}
	for _, field := range []string{"command", "query"} {
		var brief string
		if json.Unmarshal(fields[field], &brief) != nil || strings.TrimSpace(brief) == "" {
			continue
		}
		updated, err := addNoteToBrief(brief, note)
		if err != nil {
			return "", err
		}
		encodedBrief, err := json.Marshal(updated)
		if err != nil {
			return "", fmt.Errorf("encode tool command for delegated target: %w", err)
		}
		fields[field] = encodedBrief
		encoded, err := json.Marshal(fields)
		if err != nil {
			return "", fmt.Errorf("encode tool input for delegated target: %w", err)
		}
		return string(encoded), nil
	}
	return "", errNoBrief
}
