package common

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestMapDecoding(t *testing.T) {
	t.Run("TestTimeDecoding", func(t *testing.T) {
		type TestStruct struct {
			CreatedAt time.Time `json:"created_at"`
		}

		// Test decoding of time
		t1 := TestStruct{}

		err := UnmarshalMapToStruct(map[string]any{
			"created_at": "2021-08-01T00:00:00Z",
		}, &t1)

		assert.Nil(t, err)

		assert.Equal(t, time.Date(2021, 8, 1, 0, 0, 0, 0, time.UTC), t1.CreatedAt)

	})

	t.Run("TestTimeDecoding", func(t *testing.T) {
		type TestStruct struct {
			CreatedAt time.Time `json:"created_at"`
		}

		// Test decoding of time
		t1 := TestStruct{}

		err := UnmarshalMapToStruct(map[string]any{
			"created_at": "2024-02-14T15:25:05.608513",
		}, &t1)

		assert.Nil(t, err)

		assert.Equal(t, time.Date(2024, 2, 14, 15, 25, 5, 608513000, time.UTC), t1.CreatedAt)

	})

	//2024-02-14T15:25:05.608513
	t.Run("TestStructToMap", func(t *testing.T) {
		type TestStruct struct {
			Field1 string
			Field2 int
			Field3 bool
		}

		testObj := TestStruct{
			Field1: "value1",
			Field2: 123,
			Field3: true,
		}

		expectedResult := map[string]interface{}{
			"Field1": "value1",
			"Field2": 123,
			"Field3": true,
		}

		result, err := MarshalStructToMap(testObj)
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}

		if !reflect.DeepEqual(result, expectedResult) {
			t.Errorf("Unexpected result. Expected: %v, Got: %v", expectedResult, result)
		}
	})

	t.Run("TestStructToMapWithNil", func(t *testing.T) {
		type TestStruct struct {
			Field1 string
			Field2 int
			Field3 bool
		}
		var testObj *TestStruct
		_, err := MarshalStructToMap(testObj)
		if err == nil {
			t.Errorf("Expected error but got nil")
		}
	})
}

// A field tagged json:"-" is never filled from the input, as with encoding/json.
// mapstructure v1.5.0 took "-" as the field's name, so a request body with a key
// "-" set fields the server means to set itself.
func TestUnmarshalMapToStructNeverFillsDashFields(t *testing.T) {
	type inner struct {
		Name   string `json:"name"`
		Secret string `json:"-"`
	}
	type request struct {
		Name     string            `json:"name"`
		TenantID string            `json:"-"`
		Timeout  time.Duration     `json:"-"`
		Inner    inner             `json:"inner"`
		Ptr      *inner            `json:"ptr"`
		List     []inner           `json:"list"`
		Labels   map[string]string `json:"labels"`
	}

	t.Run("at every level a struct is decoded", func(t *testing.T) {
		in := map[string]any{
			"name":   "a",
			"-":      "tenant-b",
			"inner":  map[string]any{"name": "i", "-": "s"},
			"ptr":    map[string]any{"name": "p", "-": "s"},
			"list":   []any{map[string]any{"name": "l", "-": "s"}},
			"labels": map[string]any{"-": "keep", "app": "web"},
		}
		var got request
		assert.NoError(t, UnmarshalMapToStruct(in, &got))
		assert.Equal(t, "a", got.Name)
		assert.Empty(t, got.TenantID)
		assert.Equal(t, "i", got.Inner.Name)
		assert.Empty(t, got.Inner.Secret)
		if assert.NotNil(t, got.Ptr) {
			assert.Empty(t, got.Ptr.Secret)
		}
		if assert.Len(t, got.List, 1) {
			assert.Empty(t, got.List[0].Secret)
		}
		// In a map field "-" is data, not a field name: kept.
		assert.Equal(t, map[string]string{"-": "keep", "app": "web"}, got.Labels)
		// The caller's map is not changed.
		assert.Contains(t, in, "-")
	})

	t.Run("a value no dash field could hold no longer fails the decode", func(t *testing.T) {
		// Before, 3.6e12 filled Timeout (an hour) and a string failed it.
		for _, v := range []any{3.6e12, "x"} {
			var got request
			assert.NoError(t, UnmarshalMapToStruct(map[string]any{"-": v}, &got))
			assert.Zero(t, got.Timeout)
			assert.Empty(t, got.TenantID)
		}
	})

	t.Run("a typed map is handled the same way", func(t *testing.T) {
		var got inner
		assert.NoError(t, UnmarshalMapToStruct(map[string]any{"name": "n", "-": "s"}, &got))
		var got2 struct {
			Inner inner `json:"inner"`
		}
		assert.NoError(t, UnmarshalMapToStruct(map[string]any{"inner": map[string]string{"name": "n", "-": "s"}}, &got2))
		assert.Equal(t, inner{Name: "n"}, got2.Inner)
	})
}
