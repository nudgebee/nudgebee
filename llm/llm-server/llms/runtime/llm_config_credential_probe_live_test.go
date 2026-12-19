//go:build live

package runtime

// Live credential probes against the real providers. Opt-in twice: the `live`
// build tag and a key in the environment — each test skips when its variable
// is unset, so nothing here runs in CI. Keys are read from the environment
// only and never logged.
//
//	LIVE_GEMINI_KEY=…    go test -tags live ./llms/runtime/ -run TestLiveCredentialProbe -v -count=1
//	LIVE_OPENAI_KEY=…, LIVE_ANTHROPIC_KEY=…, and for Bedrock LIVE_AWS_ACCESS_KEY + LIVE_AWS_SECRET_KEY + LIVE_AWS_REGION
//
// Each probe is one model-listing / identity call — no generation, nothing billed.

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func liveEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s not set", name)
	}
	return v
}

// expectPassAndBogusFail runs the probe with the real credential (must pass)
// and with an obviously wrong one (must fail), logging the failure text the
// UI would receive after api-server humanizes it.
func expectPassAndBogusFail(t *testing.T, good, bogus map[string]string) {
	t.Helper()
	res := probeCredential(context.Background(), good)
	assert.True(t, res.OK, "the real credential must be accepted: %s", res.Error)
	assert.False(t, res.Untestable, "the real credential must be verified, not skipped")

	res = probeCredential(context.Background(), bogus)
	assert.False(t, res.OK, "a bogus credential must be rejected")
	t.Logf("bogus credential → %s", res.Error)
}

func TestLiveCredentialProbe_GoogleAI(t *testing.T) {
	key := liveEnv(t, "LIVE_GEMINI_KEY")
	expectPassAndBogusFail(t,
		map[string]string{cfgKeyProvider: "googleai", cfgKeyAPIKey: key},
		map[string]string{cfgKeyProvider: "googleai", cfgKeyAPIKey: "AIza-not-a-real-key"},
	)
}

func TestLiveCredentialProbe_OpenAI(t *testing.T) {
	key := liveEnv(t, "LIVE_OPENAI_KEY")
	expectPassAndBogusFail(t,
		map[string]string{cfgKeyProvider: "openai", cfgKeyAPIKey: key},
		map[string]string{cfgKeyProvider: "openai", cfgKeyAPIKey: "sk-not-a-real-key"},
	)
}

func TestLiveCredentialProbe_Anthropic(t *testing.T) {
	key := liveEnv(t, "LIVE_ANTHROPIC_KEY")
	expectPassAndBogusFail(t,
		map[string]string{cfgKeyProvider: "anthropic", cfgKeyAPIKey: key},
		map[string]string{cfgKeyProvider: "anthropic", cfgKeyAPIKey: "sk-ant-not-a-real-key"},
	)
}

func TestLiveCredentialProbe_Bedrock(t *testing.T) {
	access := liveEnv(t, "LIVE_AWS_ACCESS_KEY")
	secret := liveEnv(t, "LIVE_AWS_SECRET_KEY")
	region := liveEnv(t, "LIVE_AWS_REGION")
	expectPassAndBogusFail(t,
		map[string]string{cfgKeyProvider: "bedrock", cfgKeyAccessKey: access, cfgKeySecretKey: secret, cfgKeyRegion: region},
		map[string]string{cfgKeyProvider: "bedrock", cfgKeyAccessKey: access, cfgKeySecretKey: "not-the-real-secret", cfgKeyRegion: region},
	)
}
