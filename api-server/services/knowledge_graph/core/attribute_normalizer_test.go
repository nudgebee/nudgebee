package core

import (
	"database/sql/driver"
	"encoding/json"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/internal/database"
	"nudgebee/services/internal/testenv"
)

// Every region spelling seen on dev and test (2026-11). AWS, GCP and self-hosted
// codes are already canonical and must come back unchanged; Azure display names
// fold into the code Azure itself uses.
func TestNormalizeRegion(t *testing.T) {
	for in, want := range map[string]string{
		// AWS and self-hosted (region of the matched EC2 instance)
		"us-east-1": "us-east-1", "ap-south-1": "ap-south-1", "eu-west-1": "eu-west-1", "global": "global",
		// GCP: regions, the US multi-region, and a zone, which stays a zone
		"us-east1": "us-east1", "us-central1": "us-central1", "asia-southeast1": "asia-southeast1", "us": "us",
		"US": "us", "us-central1-c": "us-central1-c",
		// Azure: codes, display names, and the collector's placeholder
		"eastus": "eastus", "East US": "eastus", "Central India": "centralindia", "centralindia": "centralindia",
		"East US 2": "eastus2", "South Central US": "southcentralus", "UK South": "uksouth", "Global": "global",
		"unknown": "unknown", "": "",
	} {
		assert.Equal(t, want, NormalizeRegion(in), "NormalizeRegion(%q)", in)
	}
}

// GCP us-east1 (South Carolina) and AWS us-east-1 (N. Virginia) are different
// regions; folding spellings must never make them one value.
func TestNormalizeRegion_KeepsCloudsApart(t *testing.T) {
	assert.NotEqual(t, NormalizeRegion("us-east1"), NormalizeRegion("us-east-1"))
}

func TestFilterValueVariants(t *testing.T) {
	// A node keeps the old spelling until its account rebuilds, so both are searched.
	assert.Equal(t, []string{"East US", "eastus"}, filterValueVariants("region", "East US"))
	assert.Equal(t, []string{"eastus"}, filterValueVariants("region", "eastus"))
	// The ontology copies region into location.
	assert.Equal(t, []string{"South Central US", "southcentralus"}, filterValueVariants("location", "South Central US"))
	// Names, statuses and anything else keep the caller's spelling only.
	assert.Equal(t, []string{"Orders-API"}, filterValueVariants("name", "Orders-API"))
	assert.Equal(t, []string{"Active"}, filterValueVariants("status", "Active"))
}

// The main graph view filters attributes in memory; it must agree with the SQL path.
func TestMatchesFilters_RegionUnderEitherSpelling(t *testing.T) {
	s := &Service{}
	stored := func(region string) *DbNode {
		return &DbNode{QueryAttributes: map[string]interface{}{"region": region}, OntologyAttributes: map[string]interface{}{"location": region}}
	}
	for _, f := range []*GraphFilters{
		{Attributes: map[string]string{"region": "East US"}},
		{Attributes: map[string]string{"region": "eastus"}},
		{OntologyAttributes: map[string]string{"location": "East US"}},
	} {
		assert.True(t, s.matchesFilters(stored("eastus"), f), "canonical row, filter %+v", f)
	}
	// A row not yet rebuilt still matches the spelling it was saved with.
	assert.True(t, s.matchesFilters(stored("East US"), &GraphFilters{Attributes: map[string]string{"region": "East US"}}))
	// Different regions stay different.
	assert.False(t, s.matchesFilters(stored("us-east1"), &GraphFilters{Attributes: map[string]string{"region": "us-east-1"}}))
}

func TestNewNode_DerivedMapsCarryTheRegionCode(t *testing.T) {
	node := NewNode(NodeTypeDatabase, "azure:acc-1:eastus:Database:orders-rg:orders-db",
		map[string]interface{}{"name": "orders-db", "region": "East US", "specific_type": "AzureCosmosDB"}, "tenant-1", "acc-1", "azure")

	assert.Equal(t, "eastus", node.Properties["region"])
	assert.Equal(t, "eastus", node.QueryAttributes["region"])
	// The ontology copies region into a field named location for this type.
	assert.Equal(t, "eastus", node.OntologyAttributes["location"])
}

// jsonField matches a JSON column argument whose field has the wanted value.
type jsonField struct{ field, want string }

func (m jsonField) Match(v driver.Value) bool {
	var raw []byte
	switch t := v.(type) {
	case string:
		raw = []byte(t)
	case []byte:
		raw = t
	default:
		return false
	}
	var attrs map[string]interface{}
	return json.Unmarshal(raw, &attrs) == nil && attrs[m.field] == m.want
}

// Flow sources build some nodes without NewNode; SaveNodes is the one write they
// all reach, so it normalises every map it stores.
func TestSaveNodes_NormalizesNodesBuiltWithoutNewNode(t *testing.T) {
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	service := &Service{dbManager: &database.DatabaseManager{Db: sqlx.NewDb(rawDB, "postgresql")}}

	// No tenant: the user-role lookup is skipped (its table check is cached
	// process-wide), so the insert is the only statement.
	node := &DbNode{
		UniqueKey: "azure:acc-1:eastus:Database:orders-rg:orders-db", CloudAccountID: "acc-1",
		NodeType: NodeTypeDatabase, Source: "azure",
		Properties:         map[string]interface{}{"name": "orders-db", "region": "East US"},
		QueryAttributes:    map[string]interface{}{"region": "East US"},
		OntologyAttributes: map[string]interface{}{"region": "East US"},
	}

	mock.ExpectBegin()
	region := jsonField{"region", "eastus"}
	any := sqlmock.AnyArg()
	mock.ExpectExec(`INSERT INTO "knowledge_graph_node"`).
		WithArgs(any, any, any, region, any, region, region, any, any, any, any, any, any, any, any, any).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	require.NoError(t, service.SaveNodes([]*DbNode{node}, 1))
	require.NoError(t, mock.ExpectationsWereMet())
}

// A region typed in the filter in the display spelling finds rows saved under
// either spelling; other attributes are matched as given.
func TestBuildNodeFilterSQL_RegionUnderEitherSpelling(t *testing.T) {
	sql, args, err := buildNodeFilterSQL(&GraphFilters{
		Attributes:         map[string]string{"region": "East US"},
		OntologyAttributes: map[string]string{"name": "Orders-API"},
	}, nil, 2)
	require.NoError(t, err)
	assert.Contains(t, sql, "(query_attributes @> $2::jsonb OR query_attributes @> $3::jsonb)")
	assert.Contains(t, sql, "ontology_attributes @> $4::jsonb")
	assert.Equal(t, []interface{}{`{"region":"East US"}`, `{"region":"eastus"}`, `{"name":"Orders-API"}`}, args)
}

// The attribute dropdown offers every stored value as text, so a picked boolean or
// number has to find rows holding the JSON scalar as well as the string.
func TestBuildNodeFilterSQL_NonStringStoredValues_DB(t *testing.T) {
	dbm := testenv.RequireMetastore(t)
	s := &Service{}

	cases := []struct {
		name   string
		stored string
		key    string
		wanted string
		match  bool
	}{
		{"boolean true", `{"encrypted":true}`, "encrypted", "true", true},
		{"boolean false", `{"is_default":false}`, "is_default", "false", true},
		{"boolean stored as a string", `{"encrypted":"true"}`, "encrypted", "true", true},
		{"other boolean", `{"encrypted":false}`, "encrypted", "true", false},
		{"number", `{"port":8080}`, "port", "8080", true},
		{"number stored as a string", `{"port":"8080"}`, "port", "8080", true},
		{"other number", `{"port":443}`, "port", "8080", false},
		{"string", `{"state":"available"}`, "state", "available", true},
		{"key missing", `{"state":"available"}`, "encrypted", "true", false},
		{"region under its display name", `{"region":"eastus"}`, "region", "East US", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filters := &GraphFilters{Attributes: map[string]string{tc.key: tc.wanted}}
			where, args, err := buildNodeFilterSQL(filters, nil, 2)
			require.NoError(t, err)

			var count int
			query := `SELECT count(*) FROM (SELECT $1::jsonb AS query_attributes) AS node WHERE true` + where
			require.NoError(t, dbm.Db.Get(&count, query, append([]interface{}{tc.stored}, args...)...))
			assert.Equal(t, tc.match, count == 1, "SQL filter")

			var attrs map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(tc.stored), &attrs))
			assert.Equal(t, tc.match, s.matchesFilters(&DbNode{QueryAttributes: attrs}, filters), "in-memory filter")
		})
	}
}

// Runs without a database: a boolean or number is sent as both the string and the scalar.
func TestBuildNodeFilterSQL_ScalarVariants(t *testing.T) {
	for value, scalar := range map[string]string{"true": `{"k":true}`, "false": `{"k":false}`, "8080": `{"k":8080}`} {
		sql, args, err := buildNodeFilterSQL(&GraphFilters{Attributes: map[string]string{"k": value}}, nil, 2)
		require.NoError(t, err)
		assert.Equal(t, " AND (query_attributes @> $2::jsonb OR query_attributes @> $3::jsonb)", sql)
		assert.Equal(t, []interface{}{`{"k":"` + value + `"}`, scalar}, args)
	}
}

// A value that only looks like a scalar stays a plain string match.
func TestBuildNodeFilterSQL_ScalarVariantOnlyForJSONScalars(t *testing.T) {
	for _, value := range []string{"True", "null", "0x10", "NaN", "Infinity", "1_000", "[1]", `{"a":1}`, ""} {
		sql, args, err := buildNodeFilterSQL(&GraphFilters{Attributes: map[string]string{"k": value}}, nil, 2)
		require.NoError(t, err)
		assert.Equal(t, " AND query_attributes @> $2::jsonb", sql, "value %q", value)
		assert.Len(t, args, 1, "value %q", value)
	}
}
