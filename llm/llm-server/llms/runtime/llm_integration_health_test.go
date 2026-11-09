package runtime

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
)

// seedDBConfigFrom is seedDBConfig for a config read from a known integration
// at a known version.
func seedDBConfigFrom(t *testing.T, accountId, integrationId, version string, cfg map[string]string) {
	t.Helper()
	llmIntegrationConfigCacheMutex.Lock()
	llmIntegrationConfigCache[accountId] = llmConfigCacheEntry{config: cfg, integrationId: integrationId, version: version, ts: time.Now()}
	llmIntegrationConfigCacheMutex.Unlock()
	t.Cleanup(func() {
		llmIntegrationConfigCacheMutex.Lock()
		delete(llmIntegrationConfigCache, accountId)
		llmIntegrationConfigCacheMutex.Unlock()
	})
}

const testIntegrationVersion = "2026-11-01 10:00:00.123456"

func TestResolveLLMConfigCarriesTheIntegrationAndItsVersion(t *testing.T) {
	const acct = "acct-health-carry"
	pinGlobalModel(t, "", "")
	seedDBConfigFrom(t, acct, "int-carry", testIntegrationVersion, map[string]string{
		"llm_provider": "openai", "llm_model_name": "gpt-5.6-terra", "llm_provider_api_key": "k",
	})

	res, err := ResolveLLMConfig(newCtxWith(ContextKeyModelTier, ModelTier("")), acct, "", "")
	require.NoError(t, err)
	assert.Equal(t, "db-global", res.Source)
	assert.Equal(t, "int-carry", res.integrationID)
	assert.Equal(t, testIntegrationVersion, res.integrationVersion)
}

func TestPinnedSlotCarriesTheIntegrationAndItsVersion(t *testing.T) {
	const acct = "acct-health-pin"
	gw := openaiGateway
	gw.version = testIntegrationVersion
	seedLLMIntegrations(t, acct, gw)
	parsed, err := ParseConfigSourceId("db:int-openai-gw")
	require.NoError(t, err)

	res, _, _, err := readPinnedSlot(nil, "db:int-openai-gw", parsed, acct, "", "")
	require.NoError(t, err)
	assert.Equal(t, "int-openai-gw", res.integrationID)
	assert.Equal(t, testIntegrationVersion, res.integrationVersion)
}

// The version is read in the same statement as the config values, so it can
// never describe a different save than the values do.
func TestAccountConfigReadReturnsTheIntegrationVersion(t *testing.T) {
	dbManager, mock := mockLLMConfigDB(t)
	expectSelect(mock, [4]any{"int-a", true, true, false})
	expectConfig(mock, "int-a", [2]string{"llm_provider", "openai"}, [2]string{"llm_provider_api_key", "k"})

	cfg, id, version, err := fetchLLMIntegrationConfigAndIDByAccount(nil, dbManager, "acct-version")
	require.NoError(t, err)
	assert.Equal(t, "openai", cfg["llm_provider"])
	assert.Equal(t, "int-a", id)
	assert.Equal(t, "2026-11-01 10:00:00.123456", version)
	require.NoError(t, mock.ExpectationsWereMet())
}

// queryLLMIntegrations scans by position; this pins the column order of
// llmIntegrationRowsSelect.
func TestQueryLLMIntegrationsKeepsTheVersion(t *testing.T) {
	dbManager, mock := mockLLMConfigDB(t)
	mock.ExpectQuery("integration_version").WillReturnRows(sqlmock.NewRows([]string{
		"integration_id", "integration_name", "integration_version", "config_key", "config_value",
		"is_encrypted", "linked", "has_accounts", "tenant_default",
	}).AddRow("int-q", "gw", testIntegrationVersion, "llm_provider", "openai", false, true, true, false))

	got, err := queryLLMIntegrations(nil, dbManager, llmIntegrationRowsSelect+" WHERE true",
		map[string]any{"ac_id": "acct"}, func(llmCandidate) bool { return true }, "acct")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "openai", got[0].Config["llm_provider"])
	assert.Equal(t, testIntegrationVersion, got[0].version)
	assert.Equal(t, testIntegrationVersion, cloneIntegrations(got)[0].version)
}

func TestResolveLLMApiKeyReportsWhereTheKeyCameFrom(t *testing.T) {
	prevProvider, prevKey := config.Config.LlmProvider, config.Config.LlmProviderApiKey
	t.Cleanup(func() { config.Config.LlmProvider, config.Config.LlmProviderApiKey = prevProvider, prevKey })
	config.Config.LlmProvider, config.Config.LlmProviderApiKey = "googleai", "platform-key"

	tenant := &LLMConfigResolution{dbConfig: map[string]string{"llm_provider": "openai", "llm_provider_api_key": "tenant-key"}}
	key, source := resolveLLMApiKey("acct", "openai", "", false, tenant)
	assert.Equal(t, [2]string{"tenant-key", llmKeySourceDBGlobal}, [2]string{key, source})

	key, source = resolveLLMApiKey("acct", "googleai", "", false, tenant)
	assert.Equal(t, [2]string{"platform-key", "ENV-global"}, [2]string{key, source})

	_, source = resolveLLMApiKey("acct", "anthropic", "", false, tenant)
	assert.Equal(t, llmKeySourceNone, source)

	pinned := &LLMConfigResolution{PinnedConfigSource: "db:int-1", PinnedApiKey: "pinned-key"}
	key, source = resolveLLMApiKey("acct", "openai", "", false, pinned)
	assert.Equal(t, [2]string{"pinned-key", llmKeySourcePinned}, [2]string{key, source})

	assert.Equal(t, "tenant-key", getLLMApiKey("acct", "openai", "", false, tenant), "the wrapper returns the same key")
}

func TestLLMHealthFailureFor(t *testing.T) {
	prevProvider, prevKey := config.Config.LlmProvider, config.Config.LlmProviderApiKey
	t.Cleanup(func() { config.Config.LlmProvider, config.Config.LlmProviderApiKey = prevProvider, prevKey })
	config.Config.LlmProvider, config.Config.LlmProviderApiKey = "openai", "platform-key"

	tenantKey := func() *LLMConfigResolution {
		return &LLMConfigResolution{
			Source: "db-global", Provider: "openai", Model: "gpt-5.6-terra",
			dbConfig:      map[string]string{"llm_provider": "openai", "llm_provider_api_key": "tenant-key"},
			integrationID: "int-1", integrationVersion: testIntegrationVersion,
		}
	}
	rejected := &LLMFailure{Kind: LLMFailureInvalidKey, CustomerConfig: true, Provider: "openai"}

	t.Run("a rejected tenant key marks the main model", func(t *testing.T) {
		got, ok := llmHealthFailureFor(rejected, tenantKey(), "acct", "", false)
		require.True(t, ok)
		assert.Equal(t, "int-1", got.integrationID)
		assert.Equal(t, "AI calls are failing: the provider rejected the API key for the main model.", got.reason)
		assert.Equal(t, "main", got.slot)
		assert.Equal(t, testIntegrationVersion, got.version)
	})

	t.Run("a missing endpoint marks the integration even with no key", func(t *testing.T) {
		res := tenantKey()
		res.Provider = "azure"
		res.dbConfig = map[string]string{"llm_provider": "azure", "llm_model_name": "gpt"}
		f := &LLMFailure{Kind: LLMFailureMissingCredential, CustomerConfig: true, Provider: "azure"}
		got, ok := llmHealthFailureFor(f, res, "acct", "", false)
		require.True(t, ok)
		assert.Equal(t, "AI calls are failing: the settings for the main model are missing an endpoint or credential.", got.reason)
	})

	t.Run("a per-task key names the task", func(t *testing.T) {
		res := tenantKey()
		res.Source, res.Tier = LlmConfigSourceDBTier, ModelTierSummary
		res.dbConfig[fmt.Sprintf(LlmTierProviderFormat, "summary")] = "anthropic"
		res.dbConfig[fmt.Sprintf(LlmTierApiKeyFormat, "summary")] = "tier-key"
		f := &LLMFailure{Kind: LLMFailureOutOfCredits, CustomerConfig: true, Provider: "anthropic"}
		got, ok := llmHealthFailureFor(f, res, "acct", "", false)
		require.True(t, ok)
		assert.Equal(t, "AI calls are failing: the provider account for the summary model is out of credits or quota.", got.reason)
		assert.Equal(t, "tier:summary", got.slot)
	})

	t.Run("a pinned slot is the tenant's", func(t *testing.T) {
		res := &LLMConfigResolution{
			Source: "pinned:db:int-1:tier:summary", PinnedConfigSource: "db:int-1:tier:summary", PinnedApiKey: "k",
			integrationID: "int-1",
		}
		got, ok := llmHealthFailureFor(rejected, res, "acct", "", false)
		require.True(t, ok)
		assert.Contains(t, got.reason, "the summary model")
		assert.Equal(t, "tier:summary", got.slot)
	})

	t.Run("a rejected platform key is never blamed on the tenant", func(t *testing.T) {
		// The agent layer picks openai but stores no key for it, so our ENV key is dialled.
		res := tenantKey()
		res.Source = "db-agent"
		res.dbConfig = map[string]string{
			"llm_provider":                           "googleai",
			"llm_provider_api_key":                   "tenant-google-key",
			fmt.Sprintf(llmProviderFormat, "events"): "openai",
			fmt.Sprintf(llmModelFormat, "events"):    "gpt-5.6-terra",
		}
		_, ok := llmHealthFailureFor(rejected, res, "acct", "events", false)
		assert.False(t, ok)
	})

	notRecorded := map[string]func() (*LLMFailure, *LLMConfigResolution, bool){
		"our own config": func() (*LLMFailure, *LLMConfigResolution, bool) {
			return &LLMFailure{Kind: LLMFailureInvalidKey, Provider: "openai"}, tenantKey(), false
		},
		"a transient failure": func() (*LLMFailure, *LLMConfigResolution, bool) {
			return &LLMFailure{Kind: LLMFailureRateLimited, CustomerConfig: true, Provider: "openai"}, tenantKey(), false
		},
		"an unavailable provider": func() (*LLMFailure, *LLMConfigResolution, bool) {
			return &LLMFailure{Kind: LLMFailureUnavailable, CustomerConfig: true, Provider: "openai"}, tenantKey(), false
		},
		"a fallback on another credential ran": func() (*LLMFailure, *LLMConfigResolution, bool) {
			return rejected, tenantKey(), true
		},
		"no integration id": func() (*LLMFailure, *LLMConfigResolution, bool) {
			res := tenantKey()
			res.integrationID = ""
			return rejected, res, false
		},
	}
	for name, build := range notRecorded {
		t.Run("not recorded: "+name, func(t *testing.T) {
			f, res, other := build()
			_, ok := llmHealthFailureFor(f, res, "acct", "", other)
			assert.False(t, ok)
		})
	}
}

func TestLLMHealthRecoveryFor(t *testing.T) {
	prevProvider, prevKey := config.Config.LlmProvider, config.Config.LlmProviderApiKey
	t.Cleanup(func() { config.Config.LlmProvider, config.Config.LlmProviderApiKey = prevProvider, prevKey })
	config.Config.LlmProvider, config.Config.LlmProviderApiKey = "openai", "platform-key"

	tenantKey := func() *LLMConfigResolution {
		return &LLMConfigResolution{
			Source: "db-global", Provider: "openai", Model: "gpt-5.6-terra",
			dbConfig:      map[string]string{"llm_provider": "openai", "llm_provider_api_key": "tenant-key"},
			integrationID: "int-1", integrationVersion: testIntegrationVersion,
		}
	}

	got, ok := llmHealthRecoveryFor(tenantKey(), "acct", "", false)
	require.True(t, ok)
	assert.Equal(t, llmHealthRecovery{integrationID: "int-1", slot: "main", version: testIntegrationVersion}, got)

	t.Run("a per-agent key recovers only that agent's slot", func(t *testing.T) {
		res := tenantKey()
		res.Source = "db-agent"
		res.dbConfig[fmt.Sprintf(llmProviderFormat, "events")] = "openai"
		res.dbConfig[fmt.Sprintf(llmProviderApiKeyFormat, "events")] = "agent-key"
		got, ok := llmHealthRecoveryFor(res, "acct", "events", false)
		require.True(t, ok)
		assert.Equal(t, "agent:events", got.slot)
	})

	notCleared := map[string]func() (*LLMConfigResolution, bool){
		"a fallback on another credential ran, which may be what worked": func() (*LLMConfigResolution, bool) {
			return tenantKey(), true
		},
		"our own config": func() (*LLMConfigResolution, bool) {
			res := tenantKey()
			res.Source = "env-global"
			return res, false
		},
		"our key under the tenant's config": func() (*LLMConfigResolution, bool) {
			res := tenantKey()
			res.dbConfig = map[string]string{"llm_provider": "openai"}
			return res, false
		},
		"no integration id": func() (*LLMConfigResolution, bool) {
			res := tenantKey()
			res.integrationID = ""
			return res, false
		},
		"no resolution": func() (*LLMConfigResolution, bool) { return nil, false },
	}
	for name, build := range notCleared {
		t.Run("not cleared: "+name, func(t *testing.T) {
			res, other := build()
			_, ok := llmHealthRecoveryFor(res, "acct", "", other)
			assert.False(t, ok)
		})
	}
}

func TestLLMHealthDueRateLimitsPerKey(t *testing.T) {
	now := time.Now()
	assert.True(t, llmHealthDue("int-due-a/r1", now))
	assert.False(t, llmHealthDue("int-due-a/r1", now.Add(30*time.Second)), "the same key within a minute is skipped")
	assert.True(t, llmHealthDue("int-due-a/r2", now.Add(30*time.Second)))
	assert.True(t, llmHealthDue("int-due-b/r1", now.Add(30*time.Second)))
	assert.True(t, llmHealthDue("int-due-a/r1", now.Add(llmHealthRewriteAfter)), "due again once a minute has passed")
}

func TestLLMHealthDuePrunesExpiredEntriesAtMostOncePerInterval(t *testing.T) {
	llmHealthRecentMu.Lock()
	prevRecent, prevPrune := llmHealthRecent, llmHealthLastPrune
	llmHealthRecent = map[string]time.Time{}
	now := time.Now()
	for i := 0; i <= llmHealthRecentPruneAbove; i++ {
		llmHealthRecent[fmt.Sprintf("expired-%d", i)] = now.Add(-2 * llmHealthRewriteAfter)
	}
	llmHealthLastPrune = now.Add(-time.Second) // swept a moment ago
	llmHealthRecentMu.Unlock()
	t.Cleanup(func() {
		llmHealthRecentMu.Lock()
		llmHealthRecent, llmHealthLastPrune = prevRecent, prevPrune
		llmHealthRecentMu.Unlock()
	})

	require.True(t, llmHealthDue("int-prune-a", now))
	assert.Greater(t, len(llmHealthRecent), llmHealthRecentPruneAbove, "no second sweep within the interval")

	later := now.Add(llmHealthRewriteAfter)
	require.True(t, llmHealthDue("int-prune-b", later))
	// int-prune-a is now a full interval old too, so only the entry just written stays.
	assert.Len(t, llmHealthRecent, 1, "the sweep drops every expired entry once the interval has passed")
}

func tenantKeyResolution(id string) *LLMConfigResolution {
	return &LLMConfigResolution{
		Source: "db-global", Provider: "openai",
		dbConfig:      map[string]string{"llm_provider": "openai", "llm_provider_api_key": "tenant-key"},
		integrationID: id, integrationVersion: testIntegrationVersion,
	}
}

func TestRecordLLMIntegrationFailureWritesInTheBackgroundOncePerMinute(t *testing.T) {
	writes := make(chan llmHealthFailure, 4)
	prevStore := llmHealthStore
	t.Cleanup(func() { llmHealthStore = prevStore })
	llmHealthStore = func(_ context.Context, f llmHealthFailure, _ time.Time) (bool, error) {
		writes <- f
		return true, nil
	}
	f := &LLMFailure{Kind: LLMFailureInvalidKey, CustomerConfig: true, Provider: "openai"}

	recordLLMIntegrationFailure(f, tenantKeyResolution("int-bg-fail"), "acct", "", false)
	recordLLMIntegrationFailure(f, tenantKeyResolution("int-bg-fail"), "acct", "", false)

	select {
	case got := <-writes:
		assert.Equal(t, "int-bg-fail", got.integrationID)
		assert.Equal(t, testIntegrationVersion, got.version)
	case <-time.After(2 * time.Second):
		t.Fatal("expected a background write")
	}
	select {
	case got := <-writes:
		t.Fatalf("the same verdict was written twice within a minute: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRecordLLMIntegrationSuccessClearsInTheBackgroundOncePerMinute(t *testing.T) {
	clears := make(chan llmHealthRecovery, 4)
	prevClear := llmHealthClear
	t.Cleanup(func() { llmHealthClear = prevClear })
	llmHealthClear = func(_ context.Context, r llmHealthRecovery) (bool, error) {
		clears <- r
		return false, nil
	}

	recordLLMIntegrationSuccess(tenantKeyResolution("int-bg-ok-other"), "acct", "", true)
	recordLLMIntegrationSuccess(tenantKeyResolution("int-bg-ok"), "acct", "", false)
	recordLLMIntegrationSuccess(tenantKeyResolution("int-bg-ok"), "acct", "", false)

	select {
	case got := <-clears:
		assert.Equal(t, llmHealthRecovery{integrationID: "int-bg-ok", slot: "main", version: testIntegrationVersion}, got,
			"a success after a fallback on another credential clears nothing")
	case <-time.After(2 * time.Second):
		t.Fatal("expected a background clear")
	}
	select {
	case got := <-clears:
		t.Fatalf("cleared twice within a minute: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// argMatch adapts a predicate to sqlmock.Argument.
type argMatch func(driver.Value) bool

func (m argMatch) Match(v driver.Value) bool { return m(v) }

func useMockMetastore(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return &common.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}, nil
	})
	t.Cleanup(func() { common.RegisterDatabaseManagerHook(common.Metastore, nil) })
	return mock
}

func TestWriteLLMHealthFailureStoresTheSlotAndGuardsOnTheVersion(t *testing.T) {
	mock := useMockMetastore(t)
	entryNamesSlot := argMatch(func(v driver.Value) bool {
		s, ok := v.(string)
		return ok && strings.Contains(s, `"slot":"tier:summary"`) && strings.Contains(s, `"source":"llm_call"`)
	})
	mock.ExpectExec(`UPDATE integrations[\s\S]*COALESCE\(updated_at::text, ''\) = \$5`).
		WithArgs("int-1", "*", entryNamesSlot, "llm_call", testIntegrationVersion).
		WillReturnResult(sqlmock.NewResult(0, 1))

	written, err := writeLLMHealthFailure(context.Background(),
		llmHealthFailure{integrationID: "int-1", slot: "tier:summary", reason: "r", version: testIntegrationVersion}, time.Now())
	require.NoError(t, err)
	assert.True(t, written)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestClearLLMHealthVerdictMatchesOnlyTheSameSlotAndVersion(t *testing.T) {
	mock := useMockMetastore(t)
	mock.ExpectExec(`SET health = health - \$2::text[\s\S]*'slot' = \$4[\s\S]*COALESCE\(updated_at::text, ''\) = \$5`).
		WithArgs("int-1", "*", "llm_call", "main", testIntegrationVersion).
		WillReturnResult(sqlmock.NewResult(0, 0))

	cleared, err := clearLLMHealthVerdict(context.Background(),
		llmHealthRecovery{integrationID: "int-1", slot: "main", version: testIntegrationVersion})
	require.NoError(t, err)
	assert.False(t, cleared, "no stored verdict for that slot, so no row changed")
	require.NoError(t, mock.ExpectationsWereMet())
}

// A fallback on another credential that fails can leave its error as the final
// one; the call is then not attributed to the primary.
func TestTryFallbackModelMarksAnotherCredential(t *testing.T) {
	const acct = "acct-health-fb"
	res := seedAccount(t, acct, geminiIntegration(map[string]string{
		llmFallbackRefSourceKey: "db:int-openai-gw",
		llmFallbackRefModelKey:  "gpt-5.6-terra",
	}), openaiGateway)
	recordingSeam(t, map[string]llms.Model{
		"gemini-3-flash-preview": &fakeLLMModel{err: errors.New("legacy down")},
		"gpt-5.6-terra":          &fakeLLMModel{err: errors.New("401 invalid x-api-key")},
	})

	rc := newFallbackRC(acct, res)
	_, err := tryFallbackModel(rc, FallbackModel{Model: "gemini-3-flash-preview"}, 0)
	require.Error(t, err)
	assert.False(t, rc.otherCredentialTried, "a legacy fallback runs on the primary's own key")

	chain := fallbackChain(rc, "")
	require.NotEmpty(t, chain)
	configured := chain[len(chain)-1]
	require.NotNil(t, configured.Resolution)
	_, err = tryFallbackModel(rc, configured, 1)
	require.Error(t, err)
	assert.True(t, rc.otherCredentialTried)
}

// The settings-fix path returns the primary's own error after trying other
// credentials, so the primary keeps its attribution.
func TestHandleSettingsFixErrorKeepsThePrimaryAttribution(t *testing.T) {
	const acct = "acct-health-settings-fix"
	res := seedAccount(t, acct, map[string]string{
		"llm_provider":              "huggingface",
		"llm_model_name":            "Qwen/Qwen3.6-35B-A3B-FP8",
		"llm_provider_api_key":      "hf-key",
		"llm_provider_api_endpoint": "https://hf.example",
		llmFallbackProviderKey:      "googleai",
		llmFallbackModelKey:         "gemini-3-flash-preview",
		"llm_fallback_api_key":      "google-key",
	})
	recordingSeam(t, map[string]llms.Model{"gemini-3-flash-preview": &fakeLLMModel{err: errors.New("fallback down")}})

	rc := newFallbackRC(acct, res)
	rc.lastErr = errors.New("401 invalid x-api-key")
	_, md, err := handleSettingsFixError(rc, fallbackChain(rc, ""), LLMFailureInvalidKey)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid x-api-key", "the primary's error is returned")
	require.NotNil(t, md)
	assert.False(t, md.OtherCredentialTried)
}
