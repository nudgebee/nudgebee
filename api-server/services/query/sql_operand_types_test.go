package query

import (
	"nudgebee/services/internal/database"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Operand shapes come from request JSON. A wrong shape must come back as an
// error, never a panic.
func TestGenerateWhereClause_WrongOperandShapeIsAnError(t *testing.T) {
	tableDef := TableDefinition{
		Type:   Normal,
		Source: database.Metastore,
		Name:   "test_table",
		Columns: map[string]ColumnDefinition{
			"name":    {Type: ColumnDefinitionTypeString},
			"count":   {Type: ColumnDefinitionTypeInt},
			"payload": {Type: "json"},
			"flag":    {Type: "bool"},
		},
	}

	tests := []struct {
		name   string
		column string
		op     BinaryWhereClauseType
		value  any
	}{
		{"EqF with number", "name", EqF, 1},
		{"NqF with object", "name", NqF, map[string]any{"a": 1}},
		{"LtF with list", "count", LtF, []any{"name"}},
		{"LteF with bool", "count", LteF, true},
		{"GtF with nil", "count", GtF, nil},
		{"GteF with number", "count", GteF, 2.5},
		{"LikeF with number", "name", LikeF, 3},
		{"ILikeF with list", "name", ILikeF, []any{}},
		{"In on json column with a string", "payload", In, "x"},
		{"NotIn on bool column with an object", "flag", NotIn, map[string]any{}},
		{"Between with a string", "count", Between, "1"},
		{"Between with a list", "count", Between, []any{1, 2}},
		{"Between with no bounds", "count", Between, map[string]any{}},
		{"Between with an unknown bound", "count", Between, map[string]any{"_eq": 1}},
		{"Between on json column", "payload", Between, map[string]any{"_gt": 1}},
		{"Between on bool column", "flag", Between, map[string]any{"_gt": 1}},
		{"Between on string column", "name", Between, map[string]any{"_gt": "a"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			where := QueryWhereClause{Binary: BinaryWhereClause{tt.column: {tt.op: tt.value}}}
			var (
				sql string
				err error
			)
			require.NotPanics(t, func() { sql, err = generateWhereClause(where, tableDef) })
			assert.Error(t, err)
			assert.Empty(t, sql)
		})
	}
}

func TestGenerateWhereClause_ValidOperandShapesStillWork(t *testing.T) {
	tableDef := TableDefinition{
		Type:   Normal,
		Source: database.Metastore,
		Name:   "test_table",
		Columns: map[string]ColumnDefinition{
			"name":  {Type: ColumnDefinitionTypeString},
			"other": {Type: ColumnDefinitionTypeString},
			"count": {Type: ColumnDefinitionTypeInt},
			"flag":  {Type: "bool"},
		},
	}

	tests := []struct {
		name  string
		where QueryWhereClause
		want  string
	}{
		{"EqF", QueryWhereClause{Binary: BinaryWhereClause{"name": {EqF: "other"}}}, "(name = other)"},
		{"In on bool column", QueryWhereClause{Binary: BinaryWhereClause{"flag": {In: []any{true}}}}, "(flag IN (true))"},
		{"Between", QueryWhereClause{Binary: BinaryWhereClause{"count": {Between: map[string]any{"_gte": 1, "_lt": 5}}}}, "((count >= 1 AND count < 5))"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sql, err := generateWhereClause(tt.where, tableDef)
			require.NoError(t, err)
			assert.Equal(t, tt.want, sql)
		})
	}
}

// A column name containing a comment marker is never written into ORDER BY.
func TestGenerateOrderByClause_RefusesCommentMarkers(t *testing.T) {
	tableDef := TableDefinition{
		Type:   Normal,
		Source: database.AgentWarehouse,
		Name:   "traces",
		Columns: map[string]ColumnDefinition{
			"timestamp": {Type: ColumnDefinitionTypeDatetime},
			"a--b":      {Type: ColumnDefinitionTypeString, WhereDef: "spanattributes['a--b']"},
			"a//b":      {Type: ColumnDefinitionTypeString, WhereDef: "spanattributes['a//b']"},
		},
	}
	for _, column := range []string{"a--b", "a//b"} {
		_, err := generateOrderByClause(QueryRequest{OrderBy: []QueryOrderBy{{Column: column, Order: Desc}}}, tableDef)
		assert.Error(t, err, column)
	}
	sql, err := generateOrderByClause(QueryRequest{OrderBy: []QueryOrderBy{{Column: "timestamp", Order: Desc}}}, tableDef)
	require.NoError(t, err)
	assert.Contains(t, sql, "timestamp")
}
