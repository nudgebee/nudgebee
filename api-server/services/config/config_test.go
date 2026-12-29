package config

import (
	"os"
	"slices"
	"testing"

	"github.com/spf13/viper"
)

// The API/worker split hangs entirely off this predicate: it decides whether a
// pod starts the RabbitMQ consumers (common.MqConsume) and the EE background
// goroutines (api.RunEEStartupHooks). Getting it wrong in the "false" direction
// on every pod means queues fill with nobody draining them, and — because the
// queues are non-durable — a broker restart then discards the backlog silently.
// So it fails open: only the one explicit opt-out value disables background
// jobs, and anything unrecognised keeps them running.
func TestRunsBackgroundJobs(t *testing.T) {
	original := Config.ServerRole
	t.Cleanup(func() { Config.ServerRole = original })

	tests := []struct {
		name string
		role string
		want bool
	}{
		{"all runs background jobs", ServerRoleAll, true},
		{"worker runs background jobs", ServerRoleWorker, true},
		{"api does not", ServerRoleAPI, false},
		{"empty fails open", "", true},
		{"typo fails open", "apu", true},
		{"case mismatch fails open", "API", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			Config.ServerRole = tt.role
			if got := RunsBackgroundJobs(); got != tt.want {
				t.Errorf("RunsBackgroundJobs() with SERVER_ROLE=%q = %v, want %v", tt.role, got, tt.want)
			}
		})
	}
}

// The default must keep every single-replica, OSS and on-prem install on the
// historical single-deployment behaviour: one process doing both halves.
//
// Config is populated by this package's init(), which has already run by the
// time any test body executes — so t.Setenv cannot make this hermetic, and an
// ambient SERVER_ROLE would make it assert against the environment rather than
// against the default. Skip in that case instead of failing on someone's shell.
func TestServerRoleDefaultsToAll(t *testing.T) {
	if v, ok := os.LookupEnv("SERVER_ROLE"); ok {
		t.Skipf("SERVER_ROLE=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if Config.ServerRole != ServerRoleAll {
		t.Errorf("default SERVER_ROLE = %q, want %q", Config.ServerRole, ServerRoleAll)
	}
}

// ServerName names this pod in RabbitMQ consumer tags and replica broadcast
// senders. Its hostname default was once set after Unmarshal, so it never
// applied and every pod reported an empty name (#40807).
func TestServerNameDefaultsToHostname(t *testing.T) {
	if v, ok := os.LookupEnv("SERVICES_SERVER_NAME"); ok {
		t.Skipf("SERVICES_SERVER_NAME=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	hostName, err := os.Hostname()
	if err != nil {
		t.Skipf("hostname unavailable: %v", err)
	}
	if Config.ServerName != hostName {
		t.Errorf("default ServerName = %q, want hostname %q", Config.ServerName, hostName)
	}
}

// Per-resource knowledge-graph updates are on unless an environment explicitly
// turns them off. They shipped off, and two days on dev showed the detector
// publishing refs that never reached the patch path — so the comparison the
// switch was waiting for could not happen. This pins the default; flipping it
// back to false silently would stop per-resource updates everywhere again.
func TestResourcePatchEnabledByDefault(t *testing.T) {
	if v, ok := os.LookupEnv("KG_RESOURCE_PATCH_ENABLED"); ok {
		t.Skipf("KG_RESOURCE_PATCH_ENABLED=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if !Config.KGResourcePatchEnabled {
		t.Error("default kg_resource_patch_enabled = false, want true")
	}
}

// Event-driven graph updates are opt-in. This is the api-server half of the
// pair: the detector that re-derives changes from the inventory tables every 10
// minutes, alongside the collectors' KG_UPDATE_NOTIFICATIONS_ENABLED. With both
// off the graph is driven only by the hourly build_knowledge_graph cron, so
// flipping this default back on silently would resume that traffic everywhere.
func TestInventoryChangeDetectionDisabledByDefault(t *testing.T) {
	if v, ok := os.LookupEnv("KG_INVENTORY_CHANGE_DETECTION_ENABLED"); ok {
		t.Skipf("KG_INVENTORY_CHANGE_DETECTION_ENABLED=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if Config.KGInventoryChangeDetectionEnabled {
		t.Error("default kg_inventory_change_detection_enabled = true, want false")
	}
}

// Announcing a returned anomaly is opt-in, and the switch has to be reachable.
// viper's Unmarshal only fills keys it knows, and AutomaticEnv does not make a
// key known: a flag with no default is never read from the environment, so it
// could not be turned on at all.
func TestAnomalyReturnedDigestIsOffByDefaultAndReadFromTheEnvironment(t *testing.T) {
	if !slices.Contains(viper.AllKeys(), "feature_anomaly_returned_digest_enabled") {
		t.Error("feature_anomaly_returned_digest_enabled has no viper default, so FEATURE_ANOMALY_RETURNED_DIGEST_ENABLED is ignored")
	}
	if v, ok := os.LookupEnv("FEATURE_ANOMALY_RETURNED_DIGEST_ENABLED"); ok {
		t.Skipf("FEATURE_ANOMALY_RETURNED_DIGEST_ENABLED=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if Config.FeatureAnomalyReturnedDigestEnabled {
		t.Error("default feature_anomaly_returned_digest_enabled = true, want false")
	}
}

// Announcing a recovered SLO in the SLO digest is opt-in: an environment turns
// it on only once its notifications-server lists resolved items. On by default,
// a notifications-server a release behind would show every recovery as one more
// breaching SLO.
func TestSLOResolvedDigestDisabledByDefault(t *testing.T) {
	if v, ok := os.LookupEnv("FEATURE_SLO_RESOLVED_DIGEST_ENABLED"); ok {
		t.Skipf("FEATURE_SLO_RESOLVED_DIGEST_ENABLED=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if Config.FeatureSLOResolvedDigestEnabled {
		t.Error("default feature_slo_resolved_digest_enabled = true, want false")
	}
}

// Provider health alerts are opt-in, and the switch has to be reachable from
// the environment: an environment turns them on once its notifications-server
// knows the integration_health message type.
func TestProviderHealthAlertsAreOffByDefaultAndReadFromTheEnvironment(t *testing.T) {
	if !slices.Contains(viper.AllKeys(), "feature_provider_health_alerts_enabled") {
		t.Error("feature_provider_health_alerts_enabled has no viper default, so FEATURE_PROVIDER_HEALTH_ALERTS_ENABLED is ignored")
	}
	if v, ok := os.LookupEnv("FEATURE_PROVIDER_HEALTH_ALERTS_ENABLED"); ok {
		t.Skipf("FEATURE_PROVIDER_HEALTH_ALERTS_ENABLED=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if Config.FeatureProviderHealthAlertsEnabled {
		t.Error("default feature_provider_health_alerts_enabled = true, want false")
	}
}

// Re-running workflows on a scheduled job's re-detection is opt-in, and the
// switch has to be reachable from the environment.
func TestScheduledAlertWorkflowRefireIsOffByDefaultAndReadFromTheEnvironment(t *testing.T) {
	if !slices.Contains(viper.AllKeys(), "feature_scheduled_alert_workflow_refire_enabled") {
		t.Error("feature_scheduled_alert_workflow_refire_enabled has no viper default, so FEATURE_SCHEDULED_ALERT_WORKFLOW_REFIRE_ENABLED is ignored")
	}
	if v, ok := os.LookupEnv("FEATURE_SCHEDULED_ALERT_WORKFLOW_REFIRE_ENABLED"); ok {
		t.Skipf("FEATURE_SCHEDULED_ALERT_WORKFLOW_REFIRE_ENABLED=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if Config.FeatureScheduledAlertWorkflowRefireEnabled {
		t.Error("default feature_scheduled_alert_workflow_refire_enabled = true, want false")
	}
}

// Holding an anomaly's close is opt-in, and both settings have to be reachable
// from the environment.
func TestAnomalyStableCloseIsOffByDefaultAndReadFromTheEnvironment(t *testing.T) {
	for _, key := range []string{"feature_anomaly_stable_close_enabled", "nb_anomaly_close_stable_hours"} {
		if !slices.Contains(viper.AllKeys(), key) {
			t.Errorf("%s has no viper default, so its environment variable is ignored", key)
		}
	}
	if v, ok := os.LookupEnv("FEATURE_ANOMALY_STABLE_CLOSE_ENABLED"); ok {
		t.Skipf("FEATURE_ANOMALY_STABLE_CLOSE_ENABLED=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if Config.FeatureAnomalyStableCloseEnabled {
		t.Error("default feature_anomaly_stable_close_enabled = true, want false")
	}
}

// NUDGEBEE_ENCRYPTION_KEY_PREVIOUS is the decrypt-only key during a rotation.
// Without a viper default the env var would be silently ignored, and every row
// under the other key would stop decrypting.
func TestEncryptionKeyPreviousIsReadFromTheEnvironment(t *testing.T) {
	if !slices.Contains(viper.AllKeys(), "nudgebee_encryption_key_previous") {
		t.Error("nudgebee_encryption_key_previous has no viper default, so NUDGEBEE_ENCRYPTION_KEY_PREVIOUS is ignored")
	}
}

func TestValidateEncryptionKeyPrevious(t *testing.T) {
	valid := []string{
		"",
		"2222222222222222222222222222222222222222222222222222222222222222",
		"0123456789abcdefABCDEF0123456789abcdef0123456789abcdef0123456789",
	}
	for _, v := range valid {
		if err := validateEncryptionKeyPrevious(v); err != nil {
			t.Errorf("validateEncryptionKeyPrevious(%q) = %v, want nil", v, err)
		}
	}
	invalid := []string{
		"22222222222222222222222222222222",                                 // 16-byte key: AES accepts it, the contract does not
		"222222222222222222222222222222222222222222222222222222222222222",  // 63 chars
		"zz22222222222222222222222222222222222222222222222222222222222222", // not hex
		"__REPLACE__",
	}
	for _, v := range invalid {
		if err := validateEncryptionKeyPrevious(v); err == nil {
			t.Errorf("validateEncryptionKeyPrevious(%q) = nil, want an error", v)
		}
	}
}

func TestEncryptionKeyFingerprint(t *testing.T) {
	cases := map[string]string{
		"1111111111111111111111111111111111111111111111111111111111111111": "02d449a3",
		"2222222222222222222222222222222222222222222222222222222222222222": "9f72ea0c",
		"":            "",
		"not-hex-key": "invalid",
	}
	for key, want := range cases {
		if got := EncryptionKeyFingerprint(key); got != want {
			t.Errorf("EncryptionKeyFingerprint(%q) = %q, want %q", key, got, want)
		}
	}
}

// The read-only metastore pool (database.MetastoreReadOnly) is capped separately
// from the metastore pool; docs/sizing-and-tiers.md counts both in the connection
// budget.
func TestReadOnlyMetastorePoolIsCappedAtTenAndReadFromTheEnvironment(t *testing.T) {
	if !slices.Contains(viper.AllKeys(), "app_database_readonly_max_connection") {
		t.Error("app_database_readonly_max_connection has no viper default, so APP_DATABASE_READONLY_MAX_CONNECTION is ignored")
	}
	if v, ok := os.LookupEnv("APP_DATABASE_READONLY_MAX_CONNECTION"); ok {
		t.Skipf("APP_DATABASE_READONLY_MAX_CONNECTION=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if Config.ServiceDBReadOnlyMaxConnection != 10 {
		t.Errorf("default app_database_readonly_max_connection = %d, want 10", Config.ServiceDBReadOnlyMaxConnection)
	}
}

// Triage scoring calibration (#44723) is on by default and can be switched off from the
// environment: without a viper default the kill switch would never be read.
func TestTriageScoringCalibrationIsOnByDefaultAndReadFromTheEnvironment(t *testing.T) {
	if !slices.Contains(viper.AllKeys(), "feature_triage_scoring_calibration_enabled") {
		t.Error("feature_triage_scoring_calibration_enabled has no viper default, so FEATURE_TRIAGE_SCORING_CALIBRATION_ENABLED is ignored")
	}
	if v, ok := os.LookupEnv("FEATURE_TRIAGE_SCORING_CALIBRATION_ENABLED"); ok {
		t.Skipf("FEATURE_TRIAGE_SCORING_CALIBRATION_ENABLED=%q is set in the environment; the compiled-in default is not observable here", v)
	}
	if !Config.FeatureTriageScoringCalibrationEnabled {
		t.Error("default feature_triage_scoring_calibration_enabled = false, want true")
	}
}
