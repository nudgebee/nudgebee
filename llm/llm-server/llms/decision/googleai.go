package decision

import (
	"encoding/json"
	"fmt"
)

// Gemini Decisions API (POST /v1beta/decisions): an "input" and a map of
// questions keyed by id; a choice question's options ("criteria") are a map of
// option id to description. The response has no model field, and a request its
// safety filters block comes back as HTTP 400, which the caller treats like any
// other provider error (the LLM answers instead).

type googleaiQuestion struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

type googleaiRequest struct {
	Model     string                      `json:"model"`
	Input     string                      `json:"input"`
	Questions map[string]googleaiQuestion `json:"questions"`
}

type googleaiResponse struct {
	Answers map[string]struct {
		Type          string             `json:"type"`
		Choice        string             `json:"choice"`
		Probabilities map[string]float64 `json:"probabilities"`
		Confidence    *float64           `json:"confidence"`
	} `json:"answers"`
	Usage struct {
		TotalInputTokens int `json:"total_input_tokens"`
	} `json:"usage"`
}

// googleaiRequestFor builds the Gemini Decisions body.
func googleaiRequestFor(model, state, instructions string, options []Option) googleaiRequest {
	criteria := make(map[string]string, len(options))
	for _, o := range options {
		criteria[o.Label] = o.Description
	}
	return googleaiRequest{Model: model, Input: state, Questions: map[string]googleaiQuestion{
		questionKey: {Type: "choice", Instructions: instructions, Criteria: criteria},
	}}
}

// decodeGoogleAI reads a Gemini Decisions answer.
func decodeGoogleAI(raw []byte) (Choice, error) {
	var parsed googleaiResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Choice{}, fmt.Errorf("decode response: %w", err)
	}
	a, ok := parsed.Answers[questionKey]
	if !ok || a.Type != "choice" || a.Choice == "" {
		return Choice{}, fmt.Errorf("response has no answer")
	}
	return Choice{
		Choice:        a.Choice,
		Probabilities: a.Probabilities,
		Confidence:    a.Confidence,
		InputTokens:   parsed.Usage.TotalInputTokens,
	}, nil
}
