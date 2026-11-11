package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSchemaValidation(t *testing.T) {
	schema := &Schema{
		Properties: map[string]Property{
			"name": {
				Type:     "string",
				Required: true,
			},
			"count": {
				Type:     "int",
				Required: false,
			},
		},
	}

	t.Run("should pass for valid parameters", func(t *testing.T) {
		params := map[string]any{
			"name":  "test-name",
			"count": 10,
		}
		err := schema.Validate(params)
		assert.NoError(t, err)
	})

	t.Run("should pass if optional parameter is missing", func(t *testing.T) {
		params := map[string]any{
			"name": "test-name",
		}
		err := schema.Validate(params)
		assert.NoError(t, err)
	})

	t.Run("should fail if required parameter is missing", func(t *testing.T) {
		params := map[string]any{
			"count": 10,
		}
		err := schema.Validate(params)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing required parameter: 'name'")
	})

	t.Run("should fill missing required nested parameter from its default", func(t *testing.T) {
		nestedSchema := &Schema{
			Properties: map[string]Property{
				"event": {
					Type:     PropertyTypeObject,
					Required: true,
					Schema: &Schema{Properties: map[string]Property{
						"title":    {Type: PropertyTypeString, Required: true},
						"priority": {Type: PropertyTypeString, Required: true, Default: "INFO"},
					}},
				},
			},
		}
		event := map[string]any{"title": "disk full", "priority": ""}
		err := nestedSchema.Validate(map[string]any{"event": event})
		assert.NoError(t, err)
		assert.Equal(t, "INFO", event["priority"])

		err = nestedSchema.Validate(map[string]any{"event": map[string]any{"priority": "HIGH"}})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "event.missing required parameter: 'title'")
	})

	t.Run("should apply RequiredWhen against a filled default regardless of map order", func(t *testing.T) {
		depSchema := &Schema{
			Properties: map[string]Property{
				"type": {Type: PropertyTypeString, Required: true, Default: "webhook"},
				"url":  {Type: PropertyTypeString, RequiredWhen: &RequiredWhen{Field: "type", Value: []string{"webhook"}}},
			},
		}
		for i := 0; i < 50; i++ {
			err := depSchema.Validate(map[string]any{})
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "missing required parameter: 'url'")
		}
	})

	t.Run("should fail if parameter has incorrect type", func(t *testing.T) {
		params := map[string]any{
			"name":  123, // Should be string
			"count": 10,
		}
		err := schema.Validate(params)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid type for parameter 'name'")
	})

	t.Run("should accept template strings for non-string typed params", func(t *testing.T) {
		templateSchema := &Schema{
			Properties: map[string]Property{
				"arguments":  {Type: PropertyTypeObject},
				"headers":    {Type: PropertyTypeObject},
				"recipients": {Type: PropertyTypeArray},
				"count":      {Type: PropertyTypeInteger},
				"ratio":      {Type: PropertyTypeNumber},
				"enabled":    {Type: PropertyTypeBoolean},
			},
		}
		params := map[string]any{
			"arguments":  "{{ Configs['dev-pg'] }}",
			"headers":    "{{ Tasks['prev'].output.headers }}",
			"recipients": "{% if oncall %}{{ oncall.emails }}{% else %}{{ Inputs.fallback }}{% endif %}",
			"count":      "{{ Inputs.count }}",
			"ratio":      "{{ Inputs.ratio }}",
			"enabled":    "{{ Inputs.enabled }}",
		}
		err := templateSchema.Validate(params)
		assert.NoError(t, err)
	})

	t.Run("should reject non-template strings for non-string typed params", func(t *testing.T) {
		objSchema := &Schema{Properties: map[string]Property{"arguments": {Type: PropertyTypeObject}}}
		params := map[string]any{"arguments": "not a template, not a map"}
		err := objSchema.Validate(params)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "expected object (map)")
	})

	t.Run("should accept empty string for optional object param", func(t *testing.T) {
		// UI sends "" for empty CodeMirror JSON fields. Optional object/array
		// params must treat "" as "not provided" rather than a type mismatch.
		s := &Schema{Properties: map[string]Property{
			"headers": {Type: PropertyTypeObject, Required: false},
			"items":   {Type: PropertyTypeArray, Required: false},
		}}
		params := map[string]any{"headers": "", "items": ""}
		err := s.Validate(params)
		assert.NoError(t, err)
	})

	t.Run("should still reject empty string for required object param", func(t *testing.T) {
		s := &Schema{Properties: map[string]Property{
			"headers": {Type: PropertyTypeObject, Required: true},
		}}
		err := s.Validate(map[string]any{"headers": ""})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing required parameter: 'headers'")
	})

	t.Run("should still reject wrong type on string-typed params even if string looks like template", func(t *testing.T) {
		strSchema := &Schema{Properties: map[string]Property{"url": {Type: PropertyTypeString}}}
		// Strings matching the template pattern are still valid for string fields —
		// they resolve to a string at runtime. Here the param is an int, which is
		// always invalid for a string field.
		params := map[string]any{"url": 42}
		err := strSchema.Validate(params)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid type for parameter 'url'")
	})
}

func TestSchemaValidateOptions(t *testing.T) {
	schema := &Schema{Properties: map[string]Property{
		"mode":    {Type: PropertyTypeString, Options: []string{"kubernetes", "ssh"}},
		"stats":   {Type: PropertyTypeArray, Options: []string{"Average", "Sum"}},
		"free":    {Type: PropertyTypeString},
		"dynamic": {Type: PropertyTypeString, Options: []string{"a"}, OptionsSource: &OptionsSource{Type: "live"}},
		"event": {Type: PropertyTypeObject, Schema: &Schema{Properties: map[string]Property{
			"priority": {Type: PropertyTypeString, Options: []string{"LOW", "HIGH"}},
		}}},
	}}

	cases := []struct {
		name    string
		params  map[string]any
		wantErr string
	}{
		{name: "allowed option", params: map[string]any{"mode": "ssh"}},
		{name: "allowed option, other case and spacing", params: map[string]any{"mode": " SSH "}},
		{name: "templated value", params: map[string]any{"mode": "{{ inputs.mode }}"}},
		{name: "templated block", params: map[string]any{"mode": "{% if x %}ssh{% endif %}"}},
		{name: "free text field", params: map[string]any{"free": "anything"}},
		{name: "options fetched live are not fixed", params: map[string]any{"dynamic": "b"}},
		{name: "empty value is unset", params: map[string]any{"mode": ""}},
		{name: "array of allowed options", params: map[string]any{"stats": []any{"Average", "sum"}}},
		{name: "nested allowed option", params: map[string]any{"event": map[string]any{"priority": "high"}}},
		{name: "invalid option", params: map[string]any{"mode": "local"}, wantErr: `invalid value for parameter 'mode': "local" is not one of the allowed values [kubernetes, ssh]`},
		{name: "invalid array element", params: map[string]any{"stats": []any{"Average", "p99"}}, wantErr: `"p99" is not one of the allowed values [Average, Sum]`},
		{name: "invalid []string element", params: map[string]any{"stats": []string{"Max"}}, wantErr: `"Max"`},
		{name: "non-string array element", params: map[string]any{"stats": []any{"Average", 123}}, wantErr: `"123" is not one of the allowed values`},
		{name: "invalid nested option", params: map[string]any{"event": map[string]any{"priority": "urgent"}}, wantErr: `event.invalid value for parameter 'priority'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := schema.Validate(tc.params)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				assert.Empty(t, schema.OptionViolations(tc.params))
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
			assert.NotEmpty(t, schema.OptionViolations(tc.params))
		})
	}

	t.Run("violations name nested params, not values", func(t *testing.T) {
		got := schema.OptionViolations(map[string]any{"mode": "local", "event": map[string]any{"priority": "urgent"}})
		assert.ElementsMatch(t, []string{"mode", "event.priority"}, got)
	})
}
