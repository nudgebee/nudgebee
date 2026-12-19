package runtime

import (
	"database/sql"
	"testing"

	"nudgebee/llm/common"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var pricingColumns = []string{
	"provider_name", "model_name",
	"cost_per_million_input_tokens", "cost_per_million_output_tokens",
	"cache_cost_per_million_tokens_per_hour", "cost_per_million_cached_input_tokens",
	"cost_per_million_cache_creation_tokens", "cost_per_million_cached_storage_per_hour",
	"context_threshold_tokens", "cost_per_million_input_tokens_long_ctx",
	"cost_per_million_output_tokens_long_ctx", "cost_per_million_cached_input_tokens_long_ctx",
	"cost_per_million_cache_creation_tokens_long_ctx",
}

func TestLookupPricing(t *testing.T) {
	googleai := ModelPricing{CostPerMillionInput: 0.75, CostPerMillionOutput: 3.75,
		CostPerMillionCachedInput: sql.NullFloat64{Float64: 0.075, Valid: true}}
	pricing := map[string]ModelPricing{
		"googleai:gemini-3.6-flash":                  googleai,
		"vertexai:gemini-3.6-flash":                  {CostPerMillionInput: 9, CostPerMillionOutput: 9},
		"custom:NVIDIA-Nemotron-3-Nano-30B-A3B-BF16": {},
		"huggingface:Qwen/Qwen3.6-35B-A3B-FP8":       {},
		"openai:gpt-6-astra":                         {CostPerMillionInput: 10, CostPerMillionOutput: 50},
	}

	// Exact provider:model wins, even when it is priced 0 (a free model stays free).
	p, ok := LookupPricing(pricing, "custom", "NVIDIA-Nemotron-3-Nano-30B-A3B-BF16")
	assert.True(t, ok)
	assert.Zero(t, p.CostPerMillionInput)

	// A custom (gateway) integration borrows the model's price; the first provider by name wins.
	p, ok = LookupPricing(pricing, "custom", "gemini-3.6-flash")
	require.True(t, ok)
	assert.Equal(t, googleai, p)

	// A row priced 0 is never borrowed: those are context-window seeds (V886), not prices.
	_, ok = LookupPricing(pricing, "vertex_openai", "Qwen/Qwen3.6-35B-A3B-FP8")
	assert.False(t, ok)

	// No row for the model anywhere stays unpriced.
	_, ok = LookupPricing(pricing, "custom", "gemini-9-flash")
	assert.False(t, ok)
}

// #41245: a gemini-3.6-flash call through an AI Gateway integration (provider "custom")
// must store a cost, priced at the googleai row, instead of "found no pricing data".
func TestGetConversationCost_CustomProviderBorrowsModelPrice(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	dao := &usageDAO{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}}

	mock.ExpectQuery("FROM llm_model_pricing").
		WithArgs("gemini-3.6-flash").
		WillReturnRows(sqlmock.NewRows(pricingColumns).AddRow(
			"googleai", "gemini-3.6-flash", 0.75, 3.75, nil, 0.075, nil, nil, nil, nil, nil, nil, nil))

	cost, err := dao.GetConversationCost("custom", "gemini-3.6-flash", 1_000_000, 0, 0, 1_000_000, 0, "")
	require.NoError(t, err)
	assert.InDelta(t, 4.5, cost, 1e-9) // $0.75 input + $3.75 output
	require.NoError(t, mock.ExpectationsWereMet())
}
