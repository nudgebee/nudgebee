package workflow

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// The bundled profile_memory_near_limit template drives its cooldown and its target
// from template expressions. They are rendered here through the real engine, so a
// typo in one is a failing test rather than a template that profiles on every alert.
func TestProfileMemoryNearLimitTemplateExpressions(t *testing.T) {
	raw, err := os.ReadFile("../templatesource/templates/profile_memory_near_limit.yaml")
	require.NoError(t, err)
	var tmpl struct {
		Definition struct {
			Tasks []struct {
				ID       string            `yaml:"id"`
				If       string            `yaml:"if"`
				Params   map[string]string `yaml:"params"`
				SetState map[string]any    `yaml:"set_state"`
			} `yaml:"tasks"`
		} `yaml:"definition"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &tmpl))
	tasks := map[string]int{}
	for i, task := range tmpl.Definition.Tasks {
		tasks[task.ID] = i
	}
	last := tmpl.Definition.Tasks[tasks["last_profiled"]]
	mark := tmpl.Definition.Tasks[tasks["mark_profiled"]]
	capture := tmpl.Definition.Tasks[tasks["capture_memory_profile"]]

	event := map[string]any{
		"id":                 "ev-1",
		"cloud_account_id":   "acc-1",
		"subject_namespace":  "nudgebee",
		"subject_name":       "workflow-server",
		"subject_owner":      "workflow-server",
		"subject_owner_kind": "deployment",
	}
	ctxWith := func(event map[string]any, state map[string]any) *TemplateContext {
		c := NewTemplateContextWithEngine(nil, map[string]any{"event": event}, "jinja")
		c.State = state
		return c
	}
	render := func(c *TemplateContext, tpl string) string {
		out, err := Render(tpl, c)
		require.NoError(t, err, tpl)
		return out
	}
	stateKey := func(c *TemplateContext) string {
		for k := range mark.SetState {
			return render(c, k)
		}
		return ""
	}

	t.Run("not profiled yet: runs, targets the owning workload", func(t *testing.T) {
		c := ctxWith(event, map[string]any{})
		c.Tasks = map[string]map[string]any{"last_profiled": {"output": map[string]any{"data": render(c, last.Params["message"])}}}
		assert.Equal(t, "true", strings.ToLower(render(c, capture.If)))
		assert.Equal(t, "true", strings.ToLower(render(c, mark.If)))
		assert.Equal(t, "deployment", render(c, capture.Params["kind"]))
		assert.Equal(t, "workflow-server", render(c, capture.Params["pod_name"]))
		assert.Equal(t, "memory_profile_acc-1_nudgebee_workflow-server", stateKey(c))
	})

	t.Run("profiled within the window: skipped", func(t *testing.T) {
		c := ctxWith(event, map[string]any{"memory_profile_acc-1_nudgebee_workflow-server": "ev-0"})
		c.Tasks = map[string]map[string]any{"last_profiled": {"output": map[string]any{"data": render(c, last.Params["message"])}}}
		assert.Equal(t, "false", strings.ToLower(render(c, capture.If)))
	})

	t.Run("a bare pod with no owner is profiled as a pod", func(t *testing.T) {
		pod := map[string]any{"id": "ev-2", "cloud_account_id": "acc-1", "subject_namespace": "ns", "subject_name": "postgresql-0", "subject_owner": "", "subject_owner_kind": ""}
		c := ctxWith(pod, map[string]any{})
		assert.Equal(t, "Pod", render(c, capture.Params["kind"]))
		assert.Equal(t, "postgresql-0", render(c, capture.Params["pod_name"]))
		assert.Equal(t, "memory_profile_acc-1_ns_postgresql-0", stateKey(c))
	})
}
