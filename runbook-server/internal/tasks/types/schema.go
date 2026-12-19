package types

import (
	"fmt"
	"math"
	"nudgebee/runbook/common"
	"reflect"
	"slices"
	"strings"
)

// isTemplateString reports whether s contains Gonja/Go template delimiters.
// Such strings pass save-time type validation because ProcessValue resolves
// them to the proper type (map, slice, scalar) at execution time.
func isTemplateString(s string) bool {
	return strings.Contains(s, "{{") || strings.Contains(s, "{%")
}

// PropertyType defines the type of a schema property.
type PropertyType string

const (
	PropertyTypeTimestamp    PropertyType = "timestamp"
	PropertyTypeString       PropertyType = "string"
	PropertyTypeNumber       PropertyType = "number"
	PropertyTypeBoolean      PropertyType = "boolean"
	PropertyTypeArray        PropertyType = "array"
	PropertyTypeObject       PropertyType = "object"
	PropertyTypeAny          PropertyType = "any"
	PropertyTypeAccount      PropertyType = "account"
	PropertyTypeIntegration  PropertyType = "integration"
	PropertyTypeNotification PropertyType = "notification"
	PropertyTypeTicket       PropertyType = "ticket"
	PropertyTypeInteger      PropertyType = "integer"
)

// Schema defines the expected input or output of a task.
type Schema struct {
	Properties map[string]Property `json:"properties"`
}

// OptionsSource defines how to dynamically fetch dropdown options for a field.
type OptionsSource struct {
	Type              string            `json:"type"`
	DependencyMapping map[string]string `json:"dependency_mapping,omitempty"`
}

// DynamicFieldsSource defines how to fetch additional field definitions at runtime.
type DynamicFieldsSource struct {
	Type              string            `json:"type"`
	DependencyMapping map[string]string `json:"dependency_mapping,omitempty"`
}

// VisibleWhen defines a condition for when a field should be visible.
type VisibleWhen struct {
	Field string   `json:"field"`
	Value []string `json:"value"`
}

// RequiredWhen defines a condition for when a field becomes required.
type RequiredWhen struct {
	Field string   `json:"field"`
	Value []string `json:"value"`
}

// PropertyExample is a ready-to-use sample value for a field. The frontend
// renders one click-to-fill chip per example directly below the field's input,
// so Label must stay short enough to read as a chip and Value must be valid on
// its own — clicking a chip replaces whatever the field currently holds.
type PropertyExample struct {
	// Label is the chip text. Keep it to the sample itself where that reads
	// well (`status = "active"`), or a short phrase where it does not.
	Label string `json:"label"`
	// Value is inserted into the field verbatim.
	Value any `json:"value"`
	// Note is the chip's tooltip — why this example exists / what it teaches.
	Note string `json:"note,omitempty"`
}

// Property defines a single field within a schema.
type Property struct {
	Type        PropertyType `json:"type"`
	Description string       `json:"description"`
	// Help is long-form reference content for the field, rendered by the
	// frontend as markdown inside an info-icon tooltip in the guidance row
	// below the field's input. Use this for column lists, operator
	// cheatsheets, or other reference material that would clutter Description.
	Help string `json:"help,omitempty"`
	// Examples are ready-to-use sample values rendered as click-to-fill chips
	// in the same guidance row. Use them for fields whose accepted syntax is
	// not guessable from Description alone (expressions, JSON payloads).
	Examples    []PropertyExample `json:"examples,omitempty"`
	Required    bool              `json:"required"`
	Default     any               `json:"default,omitempty"`
	IsEncrypted bool              `json:"is_encrypted,omitempty"`
	Options     []string          `json:"options,omitempty"`
	// OpenOptions: the task accepts more than Options (e.g. any Go duration), so save
	// still fixes the case of a listed value but keeps one no option matches.
	OpenOptions bool   `json:"open_options,omitempty"`
	SubType     string `json:"sub_type,omitempty"`
	// SubTypes narrows an integration-backed dropdown (PropertyTypeTicket) to a
	// set of integration types, for fields that accept more than one but not
	// all of them — e.g. the incident-only tasks accept pagerduty/zenduty. The
	// frontend filters the option list by it; SubType stays the single-value form.
	SubTypes            []string             `json:"sub_types,omitempty"`
	Title               string               `json:"title,omitempty"`
	Order               int                  `json:"order,omitempty"`
	Hidden              bool                 `json:"hidden,omitempty"`
	ReadOnly            bool                 `json:"read_only,omitempty"`
	Schema              *Schema              `json:"schema,omitempty"`
	DependsOn           []string             `json:"depends_on,omitempty"`
	VisibleWhen         *VisibleWhen         `json:"visible_when,omitempty"`
	RequiredWhen        *RequiredWhen        `json:"required_when,omitempty"`
	OptionsSource       *OptionsSource       `json:"options_source,omitempty"`
	DynamicFieldsSource *DynamicFieldsSource `json:"dynamic_fields_source,omitempty"`
}

// NewSchema creates a new, empty schema.
func NewSchema() *Schema {
	return &Schema{
		Properties: make(map[string]Property),
	}
}

// Process transforms the input parameters based on the schema types.
// It modifies the params map in-place.
func (s *Schema) Process(params map[string]any) error {
	for name, prop := range s.Properties {
		value, exists := params[name]
		if !exists {
			continue
		}

		// Dereference pointers
		val := reflect.ValueOf(value)
		if val.Kind() == reflect.Pointer && !val.IsNil() {
			value = val.Elem().Interface()
			params[name] = value
		}

		if prop.Type == PropertyTypeTimestamp {
			t, err := common.ParseTime(value)
			if err != nil {
				return fmt.Errorf("invalid timestamp for parameter '%s': %w", name, err)
			}
			params[name] = t
		}
	}
	return nil
}

// outsideOptions reports the first value of a fixed-option parameter that is
// not one of its declared Options. The builder only offers those values; this
// holds the JSON editor, imports and AI-written automations to the same set.
// A template ({{ … }}) resolves at run time and is not checked, nor is a field
// without Options (free text) or with an OptionsSource (options fetched live).
// Matching ignores case and surrounding space, as the tasks do when they read
// these values. An array is checked element by element (multi-select).
// OpenOptions fields accept more than their list and are never reported.
func outsideOptions(prop Property, value any) (string, bool) {
	if len(prop.Options) == 0 || prop.OptionsSource != nil || prop.OpenOptions {
		return "", false
	}
	allowed := func(s string) bool {
		if isTemplateString(s) {
			return true
		}
		for _, o := range prop.Options {
			if strings.EqualFold(strings.TrimSpace(s), o) {
				return true
			}
		}
		return false
	}
	switch v := value.(type) {
	case string:
		if !allowed(v) {
			return v, true
		}
	case []string:
		for _, e := range v {
			if !allowed(e) {
				return e, true
			}
		}
	case []any:
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				return fmt.Sprint(e), true
			}
			if !allowed(s) {
				return s, true
			}
		}
	}
	return "", false
}

// OptionViolations lists the parameters (dotted for nested objects) whose value
// is outside the declared Options. It is for run time, where an automation
// saved before Validate checked options must keep running: the caller logs the
// names, never the values, which may have been rendered from secrets.
func (s *Schema) OptionViolations(params map[string]any) []string {
	var out []string
	for name, prop := range s.Properties {
		value, ok := params[name]
		if !ok || value == nil || value == "" {
			continue
		}
		if _, bad := outsideOptions(prop, value); bad {
			out = append(out, name)
		}
		if nested, ok := value.(map[string]any); ok && prop.Schema != nil {
			for _, n := range prop.Schema.OptionViolations(nested) {
				out = append(out, name+"."+n)
			}
		}
	}
	return out
}

// normalizeOption rewrites a string value to the one option it matches ignoring
// case and surrounding whitespace; values no option matches are left for outsideOptions.
func normalizeOption(params map[string]any, name string, prop Property) {
	value, ok := params[name].(string)
	if !ok || value == "" || len(prop.Options) == 0 || prop.OptionsSource != nil || isTemplateString(value) || slices.Contains(prop.Options, value) {
		return
	}
	trimmed := strings.TrimSpace(value)
	match, matches := "", 0
	for _, opt := range prop.Options {
		if strings.EqualFold(trimmed, opt) {
			match = opt
			matches++
		}
	}
	if matches == 1 {
		params[name] = match
	}
}

// Validate checks if the given parameters map conforms to the schema.
func (s *Schema) Validate(params map[string]any) error {
	// UI shows defaults as selected without writing them (e.g. nested event.priority); fill before the loop so RequiredWhen sees them regardless of map order.
	for name, prop := range s.Properties {
		if !prop.Required || prop.Default == nil || params == nil {
			continue
		}
		if v, ok := params[name]; !ok || v == nil || v == "" {
			params[name] = prop.Default
		}
	}

	// Before the loop below, so RequiredWhen compares against the canonical option.
	for name, prop := range s.Properties {
		normalizeOption(params, name, prop)
	}

	for name, prop := range s.Properties {
		value, exists := params[name]

		isRequired := prop.Required
		if !isRequired && prop.RequiredWhen != nil {
			if depVal, ok := params[prop.RequiredWhen.Field]; ok {
				// Coerce to string so a boolean form value (e.g. true) compares
				// against RequiredWhen.Value entries like "true". Without this,
				// every non-string controller silently skipped the check.
				depStr := fmt.Sprintf("%v", depVal)
				for _, v := range prop.RequiredWhen.Value {
					if depStr == v {
						isRequired = true
						break
					}
				}
			}
		}

		isMissing := !exists || value == nil
		if s, ok := value.(string); ok && s == "" {
			isMissing = true
		}

		if isRequired && isMissing {
			return fmt.Errorf("missing required parameter: '%s'", name)
		}

		if exists && !isMissing {
			if bad, ok := outsideOptions(prop, value); ok {
				return fmt.Errorf("invalid value for parameter '%s': %q is not one of the allowed values [%s]", name, bad, strings.Join(prop.Options, ", "))
			}

			expectedType := prop.Type
			actualType := reflect.TypeOf(value)

			if expectedType == PropertyTypeAny {
				continue
			}

			if expectedType == PropertyTypeTimestamp {
				// Allow strings for timestamps (they will be parsed later)
				if actualType.Kind() == reflect.String {
					continue
				}
				// Also allow time.Time (if already parsed)
				if actualType.String() == "time.Time" {
					continue
				}
			}

			// Template strings (e.g. "{{ Configs['dev-pg'] }}") are legal at save time for
			// any non-string type: ProcessValue resolves them to the correct shape before
			// the task's Execute() runs. Runtime type assertions inside each Execute()
			// handle the resolved value (and silently skip if the resolved shape is wrong,
			// same as the existing core.call-workflow workflow_name check in service.go).
			if s, ok := value.(string); ok && isTemplateString(s) && expectedType != PropertyTypeString {
				continue
			}

			if expectedType == PropertyTypeArray {
				if actualType.Kind() != reflect.Slice && actualType.Kind() != reflect.Array {
					return fmt.Errorf("invalid type for parameter '%s': expected array, got %s", name, actualType.String())
				}
			} else if expectedType == PropertyTypeObject {
				if actualType.Kind() != reflect.Map {
					return fmt.Errorf("invalid type for parameter '%s': expected object (map), got %s", name, actualType.String())
				}
				// Recurse into the nested schema so RequiredWhen / Required
				// rules declared on inner fields (e.g. gitops_config's
				// integration_name) actually run.
				if prop.Schema != nil {
					if nested, ok := value.(map[string]any); ok {
						if err := prop.Schema.Validate(nested); err != nil {
							return fmt.Errorf("%s.%w", name, err)
						}
					}
				}
			} else if expectedType == PropertyTypeAccount || expectedType == PropertyTypeIntegration || expectedType == PropertyTypeNotification || expectedType == PropertyTypeTicket {
				// These types are essentially strings that refer to IDs
				if actualType.Kind() != reflect.String {
					return fmt.Errorf("invalid type for parameter '%s': expected string (ID for %s), got %s", name, expectedType, actualType.String())
				}
			} else if expectedType == PropertyTypeInteger {
				// Accept int types directly, and float64 if it's a whole number.
				// json.Unmarshal into map[string]any always produces float64 for JSON numbers.
				switch v := value.(type) {
				case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
					// valid
				case float64:
					if v != math.Trunc(v) {
						return fmt.Errorf("invalid type for parameter '%s': expected integer, got non-whole number (%v)", name, v)
					}
				default:
					return fmt.Errorf("invalid type for parameter '%s': expected integer, got %s", name, actualType.String())
				}
			} else if expectedType == PropertyTypeNumber {
				// Accept any numeric type (int or float)
				switch actualType.Kind() {
				case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
					reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
					reflect.Float32, reflect.Float64:
					// valid
				default:
					return fmt.Errorf("invalid type for parameter '%s': expected number, got %s", name, actualType.String())
				}
			} else if expectedType == PropertyTypeBoolean {
				if actualType.Kind() != reflect.Bool {
					return fmt.Errorf("invalid type for parameter '%s': expected boolean, got %s", name, actualType.String())
				}
			} else if actualType.String() != string(expectedType) {
				return fmt.Errorf("invalid type for parameter '%s': expected %s, got %s", name, expectedType, actualType.String())
			}
		}
	}
	return nil
}
