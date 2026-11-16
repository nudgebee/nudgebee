package egressfilter

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/config"
)

// All secrets below are synthetic.

var placeholderPattern = regexp.MustCompile(`\[REDACTED:[a-z0-9-]+\]`)

const plainMarker = "[REDACTED]"

// redactPlain redacts with no tenant and folds every placeholder to
// [REDACTED], so cases read the same whatever rule fired.
func redactPlain(in string) string {
	return placeholderPattern.ReplaceAllString(redactToolOutput(context.Background(), "test_tool", in), plainMarker)
}

func TestRedactToolOutput(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"db url in env", "APP_DATABASE_URL=postgresql://postgres:s3cr3t-Value@10.0.0.5:5432/appdb",
			"APP_DATABASE_URL=postgresql://postgres:[REDACTED]@10.0.0.5:5432/appdb"},
		{"db url in a log line", `INFO dbms: opening connection url="postgresql://app:p%40ss%24word@db.example.com:5432/x?connect_timeout=10"`,
			`INFO dbms: opening connection url="postgresql://app:[REDACTED]@db.example.com:5432/x?connect_timeout=10"`},
		{"masked url kept", "url=postgresql://postgres:xxxxx@10.0.0.5:5432/appdb", "url=postgresql://postgres:xxxxx@10.0.0.5:5432/appdb"},
		{"env secret", "GOOGLE_CLIENT_SECRET=abcdEFGH1234ijkl\nBASE_URL=https://app.example.com",
			"GOOGLE_CLIENT_SECRET=[REDACTED]\nBASE_URL=https://app.example.com"},
		{"env token and password", "SLACK_BOT_TOKEN=fake-token-value-1\nREDIS_USER_PASSWORD=fakepass99",
			"SLACK_BOT_TOKEN=[REDACTED]\nREDIS_USER_PASSWORD=[REDACTED]"},
		{"json secret", `{"client_secret": "abcd1234efgh", "client_id": "app-123"}`,
			`{"client_secret": "[REDACTED]", "client_id": "app-123"}`},
		{"yaml secret", "password: hunter2hunter2\nusername: admin", "password: [REDACTED]\nusername: admin"},
		{"k8s env entry", "- name: DB_PASSWORD\n  value: plain-text-pass\n- name: DB_HOST\n  value: db.local",
			"- name: DB_PASSWORD\n  value: [REDACTED]\n- name: DB_HOST\n  value: db.local"},
		{"secret reference kept", "- name: DB_PASSWORD\n  valueFrom:\n    secretKeyRef:\n      name: app-secrets",
			"- name: DB_PASSWORD\n  valueFrom:\n    secretKeyRef:\n      name: app-secrets"},
		{"names that only mention secret kept", "secretName: app-tls\nLLM_SERVER_TOKEN_HEADER=Authorization\ntokenUrl: https://auth.example.com/token",
			"secretName: app-tls\nLLM_SERVER_TOKEN_HEADER=Authorization\ntokenUrl: https://auth.example.com/token"},
		{"references and placeholders kept", "PGPASSWORD=$DB_PASS\nAPI_KEY=${API_KEY}\npassword: <your-password>\ntoken: true",
			"PGPASSWORD=$DB_PASS\nAPI_KEY=${API_KEY}\npassword: <your-password>\ntoken: true"},
		{"erlang cookie in env", "RABBITMQ_ERL_COOKIE=FAKEcookie0123456789abcdefABCDEF\nRABBITMQ_USERNAME=user",
			"RABBITMQ_ERL_COOKIE=[REDACTED]\nRABBITMQ_USERNAME=user"},
		{"erlang cookie in kubectl describe", "      RABBITMQ_ERL_COOKIE:        FAKEcookie0123456789abcdefABCDEF\n      RABBITMQ_LOAD_DEFINITIONS:  no",
			"      RABBITMQ_ERL_COOKIE:        [REDACTED]\n      RABBITMQ_LOAD_DEFINITIONS:  no"},
		{"cookie k8s env entry", "- name: SESSION_COOKIE\n  value: fakeSessionCookie42",
			"- name: SESSION_COOKIE\n  value: [REDACTED]"},
		{"passphrase in env", "SSH_KEY_PASSPHRASE=fake-Pass-Phrase-9", "SSH_KEY_PASSPHRASE=[REDACTED]"},
		{"aws key", "found AKIAABCDEFGHIJKLMNOP in config", "found [REDACTED] in config"},
		{"google oauth secret", "x GOCSPX-Abcdefghijklmnopqrstuvw y", "x [REDACTED] y"},
		{"bearer header", "Authorization: Bearer abc.def.ghi-123456", "Authorization: Bearer [REDACTED]"},
		{"upper-case bearer header", "AUTHORIZATION: Bearer abc.def.ghi-123456", "AUTHORIZATION: Bearer [REDACTED]"},
		{"jwt as a flag value", "kubectl get pods --token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2lnbmF0dXJlX3BhcnQ -n shop",
			"kubectl get pods --token [REDACTED] -n shop"},
		{"private key", "-----BEGIN RSA PRIVATE KEY-----\nMIIEfake\n-----END RSA PRIVATE KEY-----", "[REDACTED]"},
		{"aws presigned url", "Location: https://bkt.s3.amazonaws.com/o?X-Amz-Security-Token=IQoJsess%2Fion%2Bvalue&X-Amz-Credential=ASIAEXAMPLE1234567%2F20261110%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Signature=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789&X-Amz-Date=20261110T120000Z",
			"Location: https://bkt.s3.amazonaws.com/o?X-Amz-Security-Token=[REDACTED]&X-Amz-Credential=[REDACTED]&X-Amz-Signature=[REDACTED]&X-Amz-Date=20261110T120000Z"},
		{"gcp presigned signature", "url?X-Goog-Signature=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789&x=1",
			"url?X-Goog-Signature=[REDACTED]&x=1"},
		{"lowercase aws signature", "url?x-amz-signature=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789&x=1",
			"url?x-amz-signature=[REDACTED]&x=1"},
		{"lowercase gcp signature", "url?x-goog-signature=ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef0123456789&x=1",
			"url?x-goog-signature=[REDACTED]&x=1"},
		{"long gcp rsa signature fully redacted", "url?X-Goog-Signature=" + strings.Repeat("ab", 256) + "&x=1",
			"url?X-Goog-Signature=[REDACTED]&x=1"},
		{"signed headers kept", "X-Amz-SignedHeaders=host;x-amz-date", "X-Amz-SignedHeaders=host;x-amz-date"},
		{"bare 64 hex kept", "commit abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789 tree", "commit abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789 tree"},
		{"plain text untouched", "pod/api-0 Running 3 restarts; see https://example.com/docs", "pod/api-0 Running 3 restarts; see https://example.com/docs"},
		{"k8s env entry as json", `{"env":[{"name":"DB_PASSWORD","value":"plain-text-pass"},{"name":"DB_HOST","value":"db.local"}]}`,
			`{"env":[{"name":"DB_PASSWORD","value":"[REDACTED]"},{"name":"DB_HOST","value":"db.local"}]}`},
		{"k8s env entry as pretty json", "{\n  \"name\": \"DB_PASSWORD\",\n  \"value\": \"plain-text-pass\"\n}",
			"{\n  \"name\": \"DB_PASSWORD\",\n  \"value\": \"[REDACTED]\"\n}"},
		{"k8s env entry as escaped json", `{"last-applied":"{\"env\":[{\"name\":\"DB_PASSWORD\",\"value\":\"plain-text-pass\"}]}"}`,
			`{"last-applied":"{\"env\":[{\"name\":\"DB_PASSWORD\",\"value\":\"[REDACTED]\"}]}"}`},
		{"escaped json secret", `{"body":"{\"headers\":{\"X-ACTION-TOKEN\":\"a12BcD_3xy\"}}"}`,
			`{"body":"{\"headers\":{\"X-ACTION-TOKEN\":\"[REDACTED]\"}}"}`},
		{"lower-case header token", "curl -H 'X-Action-Token: abcdefghijklmnop' http://svc", "curl -H 'X-Action-Token: [REDACTED]' http://svc"},
		{"env value that reads like a name", "CLICKHOUSE_PASSWORD=aBcDeFgHij\nDB_PASSWORD=dev_db_pass",
			"CLICKHOUSE_PASSWORD=[REDACTED]\nDB_PASSWORD=[REDACTED]"},
		{"url password that reads like a name", "postgres://app:dev_db_pass@db:5432/x", "postgres://app:[REDACTED]@db:5432/x"},
		{"vault client token", `{"auth":{"client_token":"hvs.CAESIfakeToken123"}}`, `{"auth":{"client_token":"[REDACTED]"}}`},
		{"rails secret key base", "SECRET_KEY_BASE=fake0123456789abcdef0123456789abcdef\n- name: SECRET_KEY_BASE\n  value: fake0123456789abcdef0123456789abcdef",
			"SECRET_KEY_BASE=[REDACTED]\n- name: SECRET_KEY_BASE\n  value: [REDACTED]"},
		{"rails secret key base as json", `{"name":"SECRET_KEY_BASE","value":"fake0123456789abcdef0123456789abcdef"}`,
			`{"name":"SECRET_KEY_BASE","value":"[REDACTED]"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, redactPlain(tc.in))
		})
	}
}

// The placeholder names the rule, so disabled_rules and support triage can
// use it.
func TestRedactToolOutputPlaceholderNamesRule(t *testing.T) {
	cases := map[string]string{
		"APP_DATABASE_URL=postgresql://u:s3cr3t-Value@h/db":                                  "APP_DATABASE_URL=postgresql://u:[REDACTED:url-password]@h/db",
		"DB_PASSWORD=fakepass99":                                                             "DB_PASSWORD=[REDACTED:secret-assignment]",
		"- name: DB_PASSWORD\n  value: plain-text-pass":                                      "- name: DB_PASSWORD\n  value: [REDACTED:k8s-env-secret]",
		"key AKIAABCDEFGHIJKLMNOP":                                                           "key [REDACTED:aws-access-key-id]",
		"Authorization: Bearer abc.def.ghi-123456":                                           "Authorization: Bearer [REDACTED:authorization-header]",
		"x GOCSPX-Abcdefghijklmnopqrstuvw":                                                   "x [REDACTED:google-oauth-client-secret]",
		"o?X-Amz-Signature=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789": "o?X-Amz-Signature=[REDACTED:presigned-url-signature]",
		"-----BEGIN PRIVATE KEY-----\nMIIfake\n-----END PRIVATE KEY-----":                    "[REDACTED:private-key-block]",
	}
	for in, want := range cases {
		assert.Equal(t, want, redactToolOutput(context.Background(), "t", in), in)
	}
}

func TestRedactToolOutputIsIdempotent(t *testing.T) {
	in := "APP_DATABASE_URL=postgresql://postgres:s3cr3t-Value@10.0.0.5/db\nGOOGLE_CLIENT_SECRET=abcdEFGH1234\n- name: DB_PASSWORD\n  value: plain-text-pass"
	once := redactToolOutput(context.Background(), "t", in)
	assert.Equal(t, once, redactToolOutput(context.Background(), "t", once))
	assert.False(t, strings.Contains(once, "s3cr3t") || strings.Contains(once, "abcdEFGH1234") || strings.Contains(once, "plain-text-pass"))
}

// The redacted output is fed to the outbound scan on the next LLM call; the
// placeholders must not be reported again as secrets.
func TestRedactToolOutputPlaceholdersDoNotTripOutboundScan(t *testing.T) {
	in := "APP_DATABASE_URL=postgresql://u:s3cr3t-Value@h/db\nDB_PASSWORD=fakepass99\nAuthorization: Bearer abc.def.ghi-123456\nkey AKIAABCDEFGHIJKLMNOP"
	out := redactToolOutput(context.Background(), "t", in)
	assert.Empty(t, Scan(out).Hits, out)
}

// Redaction runs on JSON tool output (tables, event evidence), which callers
// still parse afterwards.
func TestRedactToolOutputKeepsJSONValid(t *testing.T) {
	in := `[{"log":"PASSWORD=ab\"cd and APP_DATABASE_URL=postgresql://u:p4ss\"w0rd@h/db","env":{"API_KEY":"k3y-value-1","name":"x"},"msg":"Authorization: Bearer abc.def.ghi-123456"}]`
	out := redactToolOutput(context.Background(), "t", in)
	var parsed []map[string]any
	assert.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
	assert.NotContains(t, out, "k3y-value-1")
	assert.NotContains(t, out, "abc.def.ghi-123456")
}

// A diff evidence carries the manifest as a YAML string, where the key's END
// marker is line-folded, next to the same key as a JSON value.
func TestRedactToolOutputPrivateKeyStaysInsideItsJSONString(t *testing.T) {
	in := `[{"new":"value: '-----BEGIN PRIVATE KEY-----\\nMIIfold\\n-----END\n    PRIVATE KEY-----\\n'\n","updated_values":[{"new":{"value":"-----BEGIN PRIVATE KEY-----\nMIIjson\n-----END PRIVATE KEY-----\n"},"path":"env[3]"}]}]`
	out := redactToolOutput(context.Background(), "t", in)
	var parsed []map[string]any
	assert.NoError(t, json.Unmarshal([]byte(out), &parsed), out)
	assert.NotContains(t, out, "MIIfold")
	assert.NotContains(t, out, "MIIjson")
}

// Shapes that look like secret settings but are not, taken from real tool
// output (values are synthetic).
func TestRedactToolOutputKeepsNonSecrets(t *testing.T) {
	for _, in := range []string{
		"failed to decrypt pagerduty token: cipher: message authentication failed",
		"get identity: get credentials: failed to refresh cached credentials",
		"INFO license: valid until 2027",
		"api_secret = os.environ['API_SECRET']",
		"GET https://proxy.golang.org:443/github.com/acme/lib/@v/list",
		"PWD=/home/appuser/workspace\nOLDPWD=/tmp",
		"client = Client(api_key=api_key, token=self.token)",
		"\t\tClientSecret:   clientSecret,\n\t\tAccessSecret:  account.Config.AccessKey,",
		"password=os.getenv(\"DB_PASSWORD\")",
		"api_key=secrets[name]",
		"GOOGLE_APPLICATION_CREDENTIALS: /var/run/secrets/gcp/key.json",
		"token: GITHUB_TOKEN_KEY",
		"COOKIE_DOMAIN=.example.com\nSESSION_COOKIE_SECURE=true",
		"cookie_name: app_session",
		// Page and retry markers named like tokens (AWS, CloudWatch, GCP).
		`{"Items":[],"NextToken":"AAEAAbCdEf123xyz"}`,
		`{"ClientToken":"a1b2c3d4-e5f6-7890-abcd-ef1234567890"}`,
		`{"events":[],"nextForwardToken":"f/37126354Ab","nextPageToken":"CgwIABCDEF12"}`,
		`{"out":"{\"NextToken\":\"AAEAAbCdEf123xyz\"}"}`,
		"NextToken: AAEAAbCdEf123xyz",
		`[{"name":"ALLOW_EMPTY_PASSWORD","value":"no"},{"name":"RABBITMQ_SECURE_PASSWORD","value":"yes"}]`,
		`{"name":"DB_PASSWORD","valueFrom":{"secretKeyRef":{"name":"app-secrets","key":"password"}}}`,
		"header x-api-key: required",
	} {
		assert.Equal(t, in, redactToolOutput(context.Background(), "t", in), in)
	}
}

// Large single-line JSON (logs with escaped newlines) is redacted in bounded
// segments, with the same results.
func TestRedactToolOutputEscapedNewlinesAndLongLines(t *testing.T) {
	in := `{"logs":"line one\nAPP_DATABASE_URL=postgresql://u:s3cr3t-Value@h/db\n- name: DB_PASSWORD\n  value: plain-text-pass\n-----BEGIN PRIVATE KEY-----\nMIIfake\n-----END PRIVATE KEY-----"}`
	out := redactPlain(in)
	assert.NotContains(t, out, "s3cr3t-Value")
	assert.NotContains(t, out, "plain-text-pass")
	assert.NotContains(t, out, "MIIfake")

	long := strings.Repeat("ok, ", 20000) + "GOOGLE_CLIENT_SECRET=abcdEFGH1234 " + strings.Repeat("ok, ", 20000)
	assert.Equal(t, strings.Replace(long, "abcdEFGH1234", plainMarker, 1), redactPlain(long))

	// Quotes escaped inside a JSON string are kept and the JSON stays valid.
	for _, in := range []string{
		`{"log":"DB_PASSWORD=\"hunter2hunter2\" started"}`,
		`{"log":"db:\n  password: \"hunter2hunter2\"\n"}`,
		`{"log":"- name: DB_PASSWORD\n  value: \"hunter2hunter2\""}`,
	} {
		out := redactPlain(in)
		assert.Equal(t, strings.Replace(in, "hunter2hunter2", plainMarker, 1), out)
		assert.True(t, json.Valid([]byte(out)), out)
	}

	// A value longer than the scan window is redacted whole, not cut.
	longValue := strings.Repeat("Ab3", 1500)
	for _, in := range []string{"SIGNING_KEY=" + longValue + " next", `{"signing_key":"` + longValue + `"}`} {
		assert.Equal(t, strings.Replace(in, longValue, plainMarker, 1), redactPlain(in))
	}
}

// Runes whose lower case is longer must not shift offsets (this panicked when
// the windows were found in strings.ToLower output).
func TestRedactToolOutputNonASCIIBeforeSecret(t *testing.T) {
	for _, prefix := range []string{strings.Repeat("\u023a", 300), strings.Repeat("\u212a", 3000)} {
		in := prefix + " password=Fakepass99xyz"
		assert.Equal(t, prefix+" password=[REDACTED:secret-assignment]", redactToolOutput(context.Background(), "t", in))
	}
}

// The egress filter's settings govern tool-output redaction.
func TestRedactToolOutputFollowsSettings(t *testing.T) {
	const in = "DB_PASSWORD=fakepass99 url=postgresql://u:s3cr3t-Value@h/db"
	tenant := uuid.New()
	ctx := WithTenantID(context.Background(), tenant)
	withTenant := func(cfg *TenantConfig) {
		installFakeLoaderForTest(t, func(context.Context, uuid.UUID) (*TenantConfig, error) { return cfg, nil })
	}

	withTenant(&TenantConfig{TenantID: tenant, Enabled: false})
	assert.Equal(t, in, redactToolOutput(ctx, "t", in), "tenant enabled=false")

	withTenant(&TenantConfig{TenantID: tenant, Enabled: true, DisabledAgents: []string{"k8s_orchestrator"}})
	assert.Equal(t, in, redactToolOutput(WithAgentName(ctx, "k8s_orchestrator"), "t", in), "agent excluded")
	assert.NotEqual(t, in, redactToolOutput(WithAgentName(ctx, "logs"), "t", in), "other agent")

	withTenant(&TenantConfig{TenantID: tenant, Enabled: true, DisabledRules: []string{RuleIDURLPassword}})
	assert.Equal(t, "DB_PASSWORD=[REDACTED:secret-assignment] url=postgresql://u:s3cr3t-Value@h/db", redactToolOutput(ctx, "t", in), "disabled rule")

	withTenant(&TenantConfig{TenantID: tenant, Enabled: true, Allowlist: []string{"fakepass99"}})
	assert.Equal(t, "DB_PASSWORD=fakepass99 url=postgresql://u:[REDACTED:url-password]@h/db", redactToolOutput(ctx, "t", in), "allowlisted value")

	// The mode governs the outbound request only: detect still redacts.
	withTenant(&TenantConfig{TenantID: tenant, Enabled: true, Mode: ModeDetect})
	assert.NotContains(t, redactToolOutput(ctx, "t", in), "fakepass99")
}

func TestRedactToolOutputSwitches(t *testing.T) {
	const in = "DB_PASSWORD=fakepass99"
	prev := config.Config
	t.Cleanup(func() { config.Config = prev })
	set := func(master, secrets, toolOutput bool) {
		config.Config.LlmServerEgressFilterEnabled = master
		config.Config.LlmServerEgressFilterSecretsEnabled = secrets
		config.Config.LlmServerEgressFilterToolOutputRedactEnabled = toolOutput
	}

	set(true, true, true)
	assert.Equal(t, "DB_PASSWORD=[REDACTED:secret-assignment]", RedactToolOutput(nil, "", "t", in))
	for _, off := range [][3]bool{{false, true, true}, {true, false, true}, {true, true, false}} {
		set(off[0], off[1], off[2])
		assert.Equal(t, in, RedactToolOutput(nil, "", "t", in), off)
	}
}

// Each redaction is reported like an outbound hit, with the tool as source.
func TestRedactToolOutputReportsEvent(t *testing.T) {
	var events []FilterEvent
	ctx := WithFilterEventReporter(WithAgentName(context.Background(), "logs"), func(e FilterEvent) { events = append(events, e) })
	redactToolOutput(ctx, "kubectl_execute", "DB_PASSWORD=fakepass99\nurl=postgresql://u:s3cr3t-Value@h/db")
	require.Len(t, events, 1)
	e := events[0]
	assert.Equal(t, ModeRedact, e.Mode)
	assert.Equal(t, "logs", e.AgentName)
	assert.ElementsMatch(t, []string{RuleIDSecretAssignment, RuleIDURLPassword}, e.RuleIDs)
	assert.Equal(t, []Source{SourceToolResult}, e.HitSources)
	require.Len(t, e.Redactions, 2)
	assert.Equal(t, "[REDACTED:secret-assignment]", e.Redactions[0].Placeholder)
	for _, h := range e.Hits {
		assert.Equal(t, "kubectl_execute", h.Tool)
		assert.Empty(t, h.Value, "raw values are never reported")
	}
}

// A large log-like output: realistic lines with an occasional secret.
func BenchmarkRedactToolOutput1MB(b *testing.B) {
	line := `2026-10-02T06:07:35Z INFO handler: request served path=/api/v1/items status=200 duration_ms=12 user=svc-account region=us-east-1` + "\n"
	secret := `APP_DATABASE_URL=postgresql://app:s3cr3t-Value@10.0.0.5:5432/appdb` + "\n"
	var sb strings.Builder
	for sb.Len() < 1<<20 {
		sb.WriteString(line)
		if sb.Len()%50000 < len(line) {
			sb.WriteString(secret)
		}
	}
	input := sb.String()
	b.SetBytes(int64(len(input)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		redactToolOutput(context.Background(), "t", input)
	}
}

// Log masking follows the tool-output redaction switches: off leaves the
// logged value as it was.
func TestRedactForLogFollowsTheSwitch(t *testing.T) {
	in := `PGPASSWORD=s3cr3tValue9 psql -h db`
	c := &config.Config
	saved := [3]bool{c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled}
	t.Cleanup(func() {
		c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled = saved[0], saved[1], saved[2]
	})

	config.Config.LlmServerEgressFilterEnabled = true
	config.Config.LlmServerEgressFilterSecretsEnabled = true
	config.Config.LlmServerEgressFilterToolOutputRedactEnabled = true
	if got := RedactForLog(in); got == in {
		t.Errorf("switch on: not redacted: %s", got)
	}
	config.Config.LlmServerEgressFilterToolOutputRedactEnabled = false
	if got := RedactForLog(in); got != in {
		t.Errorf("switch off: redacted anyway: %s", got)
	}
}

func TestRedactForStorageFollowsTheSwitch(t *testing.T) {
	in := `PGPASSWORD=s3cr3tValue9 psql -h db`
	c := &config.Config
	saved := [3]bool{c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled}
	t.Cleanup(func() {
		c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled = saved[0], saved[1], saved[2]
	})

	c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled = true, true, true
	got := RedactForStorage(in)
	if got == in {
		t.Errorf("switch on: not redacted: %s", got)
	}
	if again := RedactForStorage(got); again != got {
		t.Errorf("masking stored text twice changed it: %s", again)
	}
	c.LlmServerEgressFilterToolOutputRedactEnabled = false
	if got := RedactForStorage(in); got != in {
		t.Errorf("switch off: redacted anyway: %s", got)
	}
}

// A credential that crosses the cut is masked whole, and text past the window
// is never scanned.
func TestRedactForLogPrefix(t *testing.T) {
	c := &config.Config
	saved := [3]bool{c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled}
	t.Cleanup(func() {
		c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled = saved[0], saved[1], saved[2]
	})
	c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled = true, true, true

	in := strings.Repeat("a", 60) + ` psql "postgresql://postgres:s3cr3tValue9@10.0.0.1:5432/app"` + strings.Repeat(" x", 50000)
	got := RedactForLogPrefix(in, 100)
	if len(got) > 100 {
		t.Fatalf("longer than keep: %d", len(got))
	}
	if strings.Contains(got, "s3cr") {
		t.Errorf("password prefix left in the log: %q", got)
	}
	if got := RedactForLogPrefix("kubectl get pods", 100); got != "kubectl get pods" {
		t.Errorf("short input changed: %q", got)
	}
	short := `PGPASSWORD=s3cr3tValue9 psql -h db -c 'select 1' --set ON_ERROR_STOP=1 -q -A -t`
	if got := RedactForLogPrefix(short, 100); strings.Contains(got, "s3cr3t") || !strings.HasSuffix(got, "-q -A -t") {
		t.Errorf("short input masked but cut: %q", got)
	}
}

// LazyRedact masks when the record is written, and not at all for a level that
// is off.
func TestLazyRedact(t *testing.T) {
	c := &config.Config
	saved := [3]bool{c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled}
	t.Cleanup(func() {
		c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled = saved[0], saved[1], saved[2]
	})
	c.LlmServerEgressFilterEnabled, c.LlmServerEgressFilterSecretsEnabled, c.LlmServerEgressFilterToolOutputRedactEnabled = true, true, true

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logger.Info("m", "request", LazyRedact(`PGPASSWORD=s3cr3tValue9 psql`))
	if strings.Contains(buf.String(), "s3cr3t") || !strings.Contains(buf.String(), "[REDACTED:") {
		t.Errorf("not masked: %s", buf.String())
	}
	buf.Reset()
	logger.Debug("m", "request", LazyRedact(`PGPASSWORD=s3cr3tValue9 psql`))
	if buf.Len() != 0 {
		t.Errorf("debug written at info level: %s", buf.String())
	}
}
