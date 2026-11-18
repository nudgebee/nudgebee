package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSplitFinalAnswer(t *testing.T) {
	summary := "### 📝 Event Summary\n- **Title:** Pod api-1 OOMKilled\n\n### 🔍 Root Cause\nMemory limit 128Mi is below the 300MB cache."
	tests := []struct {
		name, in, answer, notes string
	}{
		{
			name:   "plain answer passes through",
			in:     "The deployment has 3 ready replicas.",
			answer: "The deployment has 3 ready replicas.",
		},
		{
			name:   "leading thought block without a wrapper",
			in:     "<thought> The investigation is complete. We identified the pod. </thought>\n\n" + summary,
			answer: summary,
			notes:  "The investigation is complete. We identified the pod.",
		},
		{
			name:   "closed final_answer wrapper",
			in:     "<final_answer><thought>done</thought><content>" + summary + "</content></final_answer>",
			answer: summary,
			notes:  "done",
		},
		{
			name:   "wrapper left unclosed",
			in:     "<final_answer>\n<thought>The review notes the answer was truncated.</thought>\n<content>\n" + summary,
			answer: summary,
			notes:  "The review notes the answer was truncated.",
		},
		{
			name:   "stray closing tag before the thought block",
			in:     "<final_answer>see </thought> below<thought>real notes</thought><content>" + summary,
			answer: summary,
			notes:  "real notes",
		},
		{
			// A live reply quoted the answer instructions in its thought; the answer began with them (#41809).
			name:   "thought that quotes the content tag",
			in:     "<final_answer>\n<thought>I need a <thought> tag and a <content> tag. The text inside the <content> tag MUST follow this specific format: one line.</thought>\n<content>\n" + summary + "\n</content>\n</final_answer>",
			answer: summary,
			notes:  "I need a <thought> tag and a <content> tag. The text inside the <content> tag MUST follow this specific format: one line.",
		},
		{
			// A revision quoted the whole wrapper in its thought and "..." reached the user (#44202).
			name:   "thought that quotes the whole wrapper",
			in:     "<final_answer>\n<thought>\nThe review asked me to:\n1. Wrap the output in <final_answer><thought>...</thought><content>...</content></final_answer>.\n</thought>\n<content>\n" + summary + "\n</content>\n</final_answer>",
			answer: summary,
			notes:  "The review asked me to:\n1. Wrap the output in <final_answer><thought>...</thought><content>...</content></final_answer>.",
		},
		{
			name:   "content that quotes the wrapper keeps its start",
			in:     "<final_answer><thought>real</thought><content>Use this format: <thought>x</thought><content>y</content> done</content></final_answer>",
			answer: "Use this format: <thought>x</thought><content>y",
			notes:  "real",
		},
		{
			name:   "short answer in the wrapper",
			in:     "<final_answer><thought>t</thought><content>yes</content></final_answer>",
			answer: "yes",
			notes:  "t",
		},
		{
			name:   "thought that quotes the content tag, with no content tag after it",
			in:     "<final_answer><thought>I need a <content> tag.</thought>" + summary + "</final_answer>",
			answer: summary,
			notes:  "I need a <content> tag.",
		},
		{
			name:   "thought block inside the content is kept",
			in:     "<final_answer><thought>t</thought><content>Wrap reasoning in a <thought>x</thought> block.</content></final_answer>",
			answer: "Wrap reasoning in a <thought>x</thought> block.",
			notes:  "t",
		},
		{
			name:   "unclosed thought tag inside the content is kept",
			in:     "<final_answer><thought>t</thought><content>Use a <thought> tag.</content></final_answer>",
			answer: "Use a <thought> tag.",
			notes:  "t",
		},
		{
			name:   "wrapper without a content tag",
			in:     "<final_answer><thought>notes</thought>" + summary + "</final_answer>",
			answer: summary,
			notes:  "notes",
		},
		{
			name:   "plain notes before the event summary",
			in:     "Look at build-images first. That discriminates it definitively!\n\n" + summary,
			answer: summary,
			notes:  "Look at build-images first. That discriminates it definitively!",
		},
		{
			name:   "answer that starts with the event summary is unchanged",
			in:     summary,
			answer: summary,
		},
		{
			name:   "thought tag inside the answer body is kept",
			in:     "Use the <thought> tag in prompts to separate reasoning.",
			answer: "Use the <thought> tag in prompts to separate reasoning.",
		},
		{
			name:   "heading quoted mid-sentence is kept",
			in:     "Alert emails start with `### 📝 Event Summary` and then list causes.",
			answer: "Alert emails start with `### 📝 Event Summary` and then list causes.",
		},
		{
			name:   "a real section before the heading is kept",
			in:     "## Overview\nfoo\n" + summary,
			answer: "## Overview\nfoo\n" + summary,
		},
		{
			name:   "thought-only output keeps the text",
			in:     "<thought>only notes</thought>",
			answer: "<thought>only notes</thought>",
		},
		{
			name:   "unclosed leading thought is left alone",
			in:     "<thought> still working",
			answer: "<thought> still working",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answer, notes := splitFinalAnswer(tt.in)
			assert.Equal(t, tt.answer, answer)
			assert.Equal(t, tt.notes, notes)
		})
	}
}

// react_3 reads the same wrapper: a thought that quotes the content tag is not the answer (#41809).
func TestReAct3FinalAnswerSkipsContentTagQuotedInThought(t *testing.T) {
	out := "<final_answer><thought>The text inside the <content> tag MUST follow this specific format: one line.</thought><content>Scaled the worker to 2 replicas.</content></final_answer>"
	action := (&NBReActPlanner3{}).processFinalAnswer(out)
	if assert.NotNil(t, action) {
		assert.Equal(t, "Scaled the worker to 2 replicas.", action.Data)
		assert.Contains(t, action.Log, "MUST follow this specific format")
	}
	// A thought quoting the whole wrapper (#44202).
	out = "<final_answer><thought>Use <thought>...</thought><content>...</content>.</thought><content>Scaled the worker to 2 replicas.</content></final_answer>"
	action = (&NBReActPlanner3{}).processFinalAnswer(out)
	if assert.NotNil(t, action) {
		assert.Equal(t, "Scaled the worker to 2 replicas.", action.Data)
	}
}
