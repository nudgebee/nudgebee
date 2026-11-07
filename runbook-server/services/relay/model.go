package relay

import "time"

type ActionExecuteBody struct {
	AccountID    string         `json:"account_id" validate:"required"`
	ActionName   string         `json:"action_name" validate:"required"`
	ActionParams map[string]any `json:"action_params"`
	Origin       string         `json:"origin,omitempty"`
	Timeout      time.Duration  `json:"timeout,omitempty"`
	AgentType    string         `json:"agent_type,omitempty"`
}

type RelayExecuteRequest struct {
	Body    ActionExecuteBody `json:"body" validate:"required"`
	NoSinks bool              `json:"no_sinks,omitempty"`
	Cache   bool              `json:"cache,omitempty"`
	// TimeoutSeconds tells the relay, and through it the agent, when this
	// caller stops waiting, so the agent does not keep working after that.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}
