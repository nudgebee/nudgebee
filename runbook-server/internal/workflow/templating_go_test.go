package workflow

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTemplateContextClonePreservesTemplateEngine(t *testing.T) {
	ctx := NewTemplateContextWithEngine(nil, map[string]any{"items": []string{"a", "b"}}, "go")

	rendered, err := ctx.Clone().Render("{{range .Inputs.items}}{{.}}:{{end}}")

	assert.NoError(t, err)
	assert.Equal(t, "a:b:", rendered)
}

func TestTemplateContext_Secrets(t *testing.T) {
	t.Run("does not read secrets from the process environment", func(t *testing.T) {
		t.Setenv("SECRET_MY_API_KEY", "supersecretkey123")

		ctx := NewTemplateContextWithEngine(nil, nil, "go")
		assert.Empty(t, ctx.Secrets)

		renderedString, err := ctx.Render("My API Key is: {{.Secrets.MY_API_KEY}}")

		assert.NoError(t, err)
		assert.Equal(t, "My API Key is: <no value>", renderedString)
	})

	t.Run("renders secrets merged in by the caller", func(t *testing.T) {
		ctx := NewTemplateContextWithEngine(nil, nil, "go")
		ctx.Secrets["MY_API_KEY"] = "from-config"

		renderedString, err := ctx.Render("My API Key is: {{.Secrets.MY_API_KEY}}")

		assert.NoError(t, err)
		assert.Equal(t, "My API Key is: from-config", renderedString)
	})

	t.Run("should not template non-existent secrets", func(t *testing.T) {
		ctx := NewTemplateContextWithEngine(nil, nil, "go")

		renderedString, err := ctx.Render("Non-existent secret: {{.Secrets.NON_EXISTENT_SECRET}}")

		assert.NoError(t, err)
		assert.Equal(t, "Non-existent secret: <no value>", renderedString)
	})
}
