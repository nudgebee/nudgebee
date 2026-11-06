package integrations

import (
	"context"
	"testing"
	"time"

	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/sl1client"

	"github.com/stretchr/testify/assert"
)

func sl1Values(kv ...string) []core.IntegrationConfigValue {
	out := []core.IntegrationConfigValue{}
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, core.IntegrationConfigValue{Name: kv[i], Value: kv[i+1]})
	}
	return out
}

func stubSL1Probe(t *testing.T, err error) *int {
	t.Helper()
	calls := 0
	orig, origTimer := probeSL1, sl1ProbeTimer
	probeSL1 = func(context.Context, sl1client.Config) error { calls++; return err }
	now := time.Unix(1_800_000_000, 0)
	sl1ProbeTimer = func() time.Time { return now }
	sl1ProbeMu.Lock()
	sl1ProbeOK = map[string]time.Time{}
	sl1ProbeMu.Unlock()
	t.Cleanup(func() { probeSL1, sl1ProbeTimer = orig, origTimer })
	return &calls
}

func TestScienceLogicValidateConfig_RequiredFields(t *testing.T) {
	stubSL1Probe(t, nil)
	errs := ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "https://sl1.example.com"), "")
	assert.Len(t, errs, 2, "basic auth needs username and password")

	errs = ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "https://sl1.example.com", SL1AuthTypeKey, "api_key"), "")
	assert.Len(t, errs, 1, "api_key auth needs the key")

	errs = ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "p"), "")
	assert.Len(t, errs, 1, "a URL without scheme is rejected")

	errs = ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "https://sl1.example.com", SL1AuthTypeKey, "kerberos"), "")
	assert.NotEmpty(t, errs)
}

func TestScienceLogicValidateConfig_ForagerModeSkipsEgressAndProbe(t *testing.T) {
	calls := stubSL1Probe(t, nil)
	errs := ScienceLogic{}.ValidateConfig(nil, sl1Values(SL1URLKey, "https://10.1.2.3", SL1ConnectionModeKey, SL1ConnectionModeVMAgent,
		SL1UsernameKey, "u", SL1PasswordKey, "p"), "")
	assert.Empty(t, errs)
	assert.Equal(t, 0, *calls)
}

func TestScienceLogicValidateConfig_ProbeOncePerConfig(t *testing.T) {
	calls := stubSL1Probe(t, nil)
	cfg := sl1Values(SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "p")
	for i := 0; i < 3; i++ {
		assert.Empty(t, ScienceLogic{}.ValidateConfig(nil, cfg, "acct"), "the save path validates once per linked account")
	}
	assert.Equal(t, 1, *calls)

	other := sl1Values(SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "changed")
	assert.Empty(t, ScienceLogic{}.ValidateConfig(nil, other, "acct"))
	assert.Equal(t, 2, *calls, "a different credential is probed again")
}

func TestScienceLogicValidateConfig_ProbeFailureIsNotCached(t *testing.T) {
	calls := stubSL1Probe(t, &sl1client.HTTPError{Status: 401, Msg: "SL1 rejected the credentials (401)."})
	cfg := sl1Values(SL1URLKey, "https://sl1.example.com", SL1UsernameKey, "u", SL1PasswordKey, "bad")
	errs := ScienceLogic{}.ValidateConfig(nil, cfg, "")
	assert.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "401")
	ScienceLogic{}.ValidateConfig(nil, cfg, "")
	assert.Equal(t, 2, *calls)
}

func TestScienceLogicIsNotYetAMetricsProvider(t *testing.T) {
	_, hasDefault := ScienceLogic{}.ConfigSchema().Properties[core.DefaultMetricsProvider]
	assert.False(t, hasDefault, "SL1 must not be selectable as a default metrics provider before a metrics source exists for it")
	assert.Equal(t, core.IntegrationCategoryMetrics, ScienceLogic{}.Category())
}
