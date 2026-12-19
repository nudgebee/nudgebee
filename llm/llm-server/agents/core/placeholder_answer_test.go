package core

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsPlaceholderAnswer(t *testing.T) {
	for _, a := range []string{"...", " … ", ".", "\n...\n", ". . ."} {
		require.True(t, isPlaceholderAnswer(a), "%q", a)
	}
	for _, a := range []string{"", "   ", "OK", "No.", "...done", "👍"} {
		require.False(t, isPlaceholderAnswer(a), "%q", a)
	}
}

// A "..." final answer is never shown to the user (#44202): the model is asked
// once for the full answer, then this turn's last real answer is used, and
// with neither the turn fails as a parse failure (the executor's fallback).
func TestReAct4PlaceholderFinalAnswer(t *testing.T) {
	steps := []NBAgentPlannerToolActionStep{{Action: NBAgentPlannerToolAction{Tool: "metrics"}, Observation: "CPU high"}}
	newPlanner := func() *NBReActPlanner4 {
		return &NBReActPlanner4{ctx: llmOverrideContext(), request: NBAgentRequest{Query: "list pods"}, nbAgent: notebookOptOutAgent{}}
	}

	t.Run("re-prompt gets the full answer", func(t *testing.T) {
		fake := &fakeLLMModel{turns: []fakeTurn{{content: "..."}, {content: "full answer"}}}
		withFakeLLMModel(t, fake)
		_, finish, err := newPlanner().Plan(llmOverrideContext().GetContext(), steps, "list pods")
		require.NoError(t, err)
		require.Equal(t, "full answer", finish.Data)
		require.Equal(t, 2, fake.callCount())
		require.Contains(t, lastMessageText(fake.lastSent()), `only "..."`)
	})

	t.Run("still a placeholder: previous real answer of the turn", func(t *testing.T) {
		fake := &fakeLLMModel{turns: []fakeTurn{{content: "..."}}}
		withFakeLLMModel(t, fake)
		p := newPlanner()
		p.refinementData = []refinementRecord{{Answer: "earlier answer", Feedback: "add more"}, {Answer: "...", Feedback: "again"}}
		_, finish, err := p.Plan(llmOverrideContext().GetContext(), steps, "list pods")
		require.NoError(t, err)
		require.Equal(t, "earlier answer", finish.Data)
		require.Nil(t, p.refinementData)
		require.Equal(t, 2, fake.callCount())
	})

	t.Run("still a placeholder and nothing earlier: parse failure", func(t *testing.T) {
		fake := &fakeLLMModel{turns: []fakeTurn{{content: "..."}}}
		withFakeLLMModel(t, fake)
		_, finish, err := newPlanner().Plan(llmOverrideContext().GetContext(), steps, "list pods")
		require.Nil(t, finish)
		require.True(t, errors.Is(err, ErrParseFailure))
		require.Equal(t, 2, fake.callCount())
	})
}
