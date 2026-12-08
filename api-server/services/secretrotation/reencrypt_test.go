package secretrotation

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/config"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Key-rotation golden vectors (see common/secrets_test.go).
const (
	keyA = "1111111111111111111111111111111111111111111111111111111111111111"
	keyB = "2222222222222222222222222222222222222222222222222222222222222222"
	ctA  = "a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f"
	ctB  = "b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd"
	ptA  = "rotation-vector-old"
)

const (
	id1 = "00000000-0000-0000-0000-000000000001"
	id2 = "00000000-0000-0000-0000-000000000002"
	id3 = "00000000-0000-0000-0000-000000000003"
	id4 = "00000000-0000-0000-0000-000000000004"
	id5 = "00000000-0000-0000-0000-000000000005"
)

// Phase B: the new key is primary, the old one is decrypt-only.
func withPhaseB(t *testing.T) {
	t.Helper()
	origKey, origPrev := config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious
	config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = keyB, keyA
	t.Cleanup(func() {
		config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = origKey, origPrev
	})
}

func newMock(t *testing.T) (*sqlx.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return sqlx.NewDb(db, "postgres"), mock
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// testOptions expects the primary key withPhaseB installs (keyB).
func testOptions(censusOnly bool) Options {
	return Options{CensusOnly: censusOnly, BatchSize: 10, ExpectKeyFp: config.EncryptionKeyFingerprint(keyB)}
}

func selectFor(st store) string { return "^" + regexp.QuoteMeta(firstLine(st.selectPage)) }
func updateFor(st store) string { return "^" + regexp.QuoteMeta(st.update) + "$" }
func firstLine(s string) string { return strings.SplitN(s, "\n", 2)[0] }

// txSettingsFor matches the statement every write transaction starts with.
func txSettingsFor() string { return "^" + regexp.QuoteMeta(txSettings) + "$" }

func pageRows(rows ...[2]string) *sqlmock.Rows {
	r := sqlmock.NewRows([]string{"id", "value"})
	for _, row := range rows {
		r.AddRow(row[0], row[1])
	}
	return r
}

// expectOtherStoresEmpty expects one empty page from every store after the first.
func expectOtherStoresEmpty(mock sqlmock.Sqlmock, limit int) {
	for _, st := range stores[1:] {
		mock.ExpectQuery(selectFor(st)).WithArgs(firstID, limit).WillReturnRows(pageRows())
	}
}

// sealedUnderPrimary matches a value that only the primary key opens, to want.
type sealedUnderPrimary struct{ want string }

func (m sealedUnderPrimary) Match(v driver.Value) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	plain, slot, err := common.DecryptWithSlot(s)
	return err == nil && slot == common.KeySlotPrimary && plain == m.want
}

func mustEncrypt(t *testing.T, plaintext string) string {
	t.Helper()
	v, err := common.Encrypt(plaintext)
	require.NoError(t, err)
	return v
}

func TestRunReencryptsRowsOnlyThePreviousKeyOpens(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)
	icv := stores[0]
	// A decrypted value that is itself ciphertext-shaped: flagged, not unwrapped.
	nested := mustEncrypt(t, strings.Repeat("ab", 40))

	mock.ExpectQuery(selectFor(icv)).WithArgs(firstID, 10).WillReturnRows(pageRows(
		[2]string{id1, ctB},
		[2]string{id2, ctA},
		[2]string{id3, ctA},
		[2]string{id4, "https://plain.example"},
		[2]string{id5, nested},
	))
	mock.ExpectBegin()
	// The health-reset trigger is told to skip these rows, and no row lock
	// waits longer than lock_timeout.
	mock.ExpectExec(txSettingsFor()).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(updateFor(icv)).
		WithArgs(sealedUnderPrimary{ptA}, id2, ctA).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// A user saved this row between the read and the write: the compare-and-swap
	// matches nothing and the user's value stands.
	mock.ExpectExec(updateFor(icv)).
		WithArgs(sealedUnderPrimary{ptA}, id3, ctA).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	expectOtherStoresEmpty(mock, 10)

	result, err := Run(context.Background(), db, quietLogger(), testOptions(false))

	require.NoError(t, err)
	assert.Equal(t, StoreCounts{
		Scanned:       5,
		OkPrimary:     2,
		PreviousOnly:  2,
		Reencrypted:   1,
		CasConflicts:  1,
		Neither:       1,
		SuspectNested: 1,
	}, result.Stores["integration_config_values"])
	assert.Equal(t, StoreCounts{}, result.Stores["cloud_accounts"])
	assert.Len(t, result.Stores, len(stores))
	assert.Equal(t, "9f72ea0c", result.EncryptionKeyFp)
	assert.Equal(t, "02d449a3", result.EncryptionKeyPreviousFp)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRunCensusOnlyWritesNothing(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)
	icv := stores[0]

	mock.ExpectQuery(selectFor(icv)).WithArgs(firstID, 10).WillReturnRows(pageRows(
		[2]string{id1, ctB},
		[2]string{id2, ctA},
		[2]string{id3, "plain"},
	))
	expectOtherStoresEmpty(mock, 10)
	// No ExpectBegin / ExpectExec: sqlmock fails the run on any write.

	result, err := Run(context.Background(), db, quietLogger(), testOptions(true))

	require.NoError(t, err)
	assert.True(t, result.CensusOnly)
	assert.Equal(t, StoreCounts{Scanned: 3, OkPrimary: 1, PreviousOnly: 1, Neither: 1},
		result.Stores["integration_config_values"])
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRunSecondPassReencryptsNothing(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)
	icv := stores[0]
	// The table as the first pass left it: every secret under the primary key.
	reencrypted := mustEncrypt(t, ptA)

	mock.ExpectQuery(selectFor(icv)).WithArgs(firstID, 10).WillReturnRows(pageRows(
		[2]string{id1, ctB},
		[2]string{id2, reencrypted},
		[2]string{id4, "https://plain.example"},
	))
	expectOtherStoresEmpty(mock, 10)

	result, err := Run(context.Background(), db, quietLogger(), testOptions(false))

	require.NoError(t, err)
	assert.Equal(t, StoreCounts{Scanned: 3, OkPrimary: 2, Neither: 1}, result.Stores["integration_config_values"])
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRunPagesByIDAcrossStores(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)
	opts := Options{BatchSize: 2, ExpectKeyFp: config.EncryptionKeyFingerprint(keyB)}

	// A full page means there may be more: the next page starts after its last id.
	mock.ExpectQuery(selectFor(stores[0])).WithArgs(firstID, 2).
		WillReturnRows(pageRows([2]string{id1, ctB}, [2]string{id2, ctB}))
	mock.ExpectQuery(selectFor(stores[0])).WithArgs(id2, 2).
		WillReturnRows(pageRows([2]string{id3, ctB}))
	mock.ExpectQuery(selectFor(stores[1])).WithArgs(firstID, 2).WillReturnRows(pageRows())
	// runbook configs: only type='secret' rows are selected, and its CAS keeps
	// the type filter.
	mock.ExpectQuery(selectFor(stores[2])).WithArgs(firstID, 2).
		WillReturnRows(pageRows([2]string{id4, ctA}))
	mock.ExpectBegin()
	mock.ExpectExec(txSettingsFor()).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(updateFor(stores[2])).WithArgs(sealedUnderPrimary{ptA}, id4, ctA).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery(selectFor(stores[3])).WithArgs(firstID, 2).WillReturnRows(pageRows())
	mock.ExpectQuery(selectFor(stores[4])).WithArgs(firstID, 2).WillReturnRows(pageRows())
	// Legacy jira_configurations.password ciphertext is rewritten like the rest.
	mock.ExpectQuery(selectFor(stores[5])).WithArgs(firstID, 2).
		WillReturnRows(pageRows([2]string{id5, ctA}))
	mock.ExpectBegin()
	mock.ExpectExec(txSettingsFor()).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(updateFor(stores[5])).WithArgs(sealedUnderPrimary{ptA}, id5, ctA).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery(selectFor(stores[6])).WithArgs(firstID, 2).WillReturnRows(pageRows())
	mock.ExpectQuery(selectFor(stores[7])).WithArgs(firstID, 2).WillReturnRows(pageRows())
	mock.ExpectQuery(selectFor(stores[8])).WithArgs(firstID, 2).WillReturnRows(pageRows())
	mock.ExpectQuery(selectFor(stores[9])).WithArgs(firstID, 2).WillReturnRows(pageRows())

	result, err := Run(context.Background(), db, quietLogger(), opts)

	require.NoError(t, err)
	assert.Equal(t, 3, result.Stores["integration_config_values"].OkPrimary)
	assert.Equal(t, StoreCounts{Scanned: 1, PreviousOnly: 1, Reencrypted: 1}, result.Stores["configs"])
	assert.Equal(t, StoreCounts{Scanned: 1, PreviousOnly: 1, Reencrypted: 1}, result.Stores["jira_configurations"])
	assert.Contains(t, stores[8].selectPage, "provider = 'token'", "only API tokens are ciphertext in user_auths")
	assert.Contains(t, stores[8].update, "provider = 'token'")
	assert.Contains(t, stores[2].selectPage, "type = 'secret'")
	assert.Contains(t, stores[2].update, "type = 'secret'")
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRunRollsBackAFailedBatch(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)
	icv := stores[0]

	mock.ExpectQuery(selectFor(icv)).WithArgs(firstID, 10).WillReturnRows(pageRows([2]string{id2, ctA}))
	mock.ExpectBegin()
	mock.ExpectExec(txSettingsFor()).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(updateFor(icv)).WithArgs(sealedUnderPrimary{ptA}, id2, ctA).
		WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()

	result, err := Run(context.Background(), db, quietLogger(), testOptions(false))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "integration_config_values")
	// Counts cover committed batches only; the rerun picks the row up again.
	assert.Equal(t, StoreCounts{}, result.Stores["integration_config_values"])
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRunRefusesAnUnusablePrimaryKey(t *testing.T) {
	origKey, origPrev := config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious
	config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = "", keyA
	t.Cleanup(func() {
		config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = origKey, origPrev
	})
	db, mock := newMock(t)

	_, err := Run(context.Background(), db, quietLogger(), testOptions(true))

	require.Error(t, err)
	assert.NoError(t, mock.ExpectationsWereMet(), "no query may run without a usable key")
}

func TestLooksLikeCiphertext(t *testing.T) {
	assert.True(t, looksLikeCiphertext(ctA))
	assert.True(t, looksLikeCiphertext(strings.Repeat("ab", 28)))
	assert.False(t, looksLikeCiphertext(strings.Repeat("ab", 27)), "27 bytes is shorter than any sealed value")
	assert.False(t, looksLikeCiphertext(strings.Repeat("ab", 28)+"a"), "odd length")
	assert.False(t, looksLikeCiphertext("sk-"+strings.Repeat("ab", 40)))
}

func TestRunRefusesAWriteRunOnAPodWithAnotherPrimaryKey(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)

	for _, expect := range []string{"", config.EncryptionKeyFingerprint(keyA)} {
		opts := testOptions(false)
		opts.ExpectKeyFp = expect
		_, err := Run(context.Background(), db, quietLogger(), opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "fingerprint")
	}
	// No query ran: the check comes before any page is read.
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRunCensusOnlyNeedsNoExpectedFingerprint(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)
	for _, st := range stores {
		mock.ExpectQuery(selectFor(st)).WithArgs(firstID, 10).WillReturnRows(pageRows())
	}

	_, err := Run(context.Background(), db, quietLogger(), Options{CensusOnly: true, BatchSize: 10})

	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRunStripsLegacyPrefixAndCountsUnopenableCiphertext(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)
	unopenable := strings.Repeat("ab", 40) // hex, long enough, no key opens it

	mock.ExpectQuery(selectFor(stores[0])).WithArgs(firstID, 10).
		WillReturnRows(pageRows([2]string{id1, "enc:" + ctA}, [2]string{id2, unopenable}, [2]string{id3, "plain"}))
	mock.ExpectBegin()
	mock.ExpectExec(txSettingsFor()).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(updateFor(stores[0])).
		WithArgs(sqlmock.AnyArg(), id1, "enc:"+ctA).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	for _, st := range stores[1:] {
		mock.ExpectQuery(selectFor(st)).WithArgs(firstID, 10).WillReturnRows(pageRows())
	}

	result, err := Run(context.Background(), db, quietLogger(), testOptions(false))

	require.NoError(t, err)
	got := result.Stores[stores[0].name]
	assert.Equal(t, 1, got.PreviousOnly)
	assert.Equal(t, 1, got.Reencrypted)
	assert.Equal(t, 2, got.Neither)
	assert.Equal(t, 1, got.NeitherCiphertextShaped)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// The job relies on the health-reset trigger honouring nudgebee.reencrypt
// (V1138). V1085 once replaced that function and silently dropped V1081's
// exemptions; this fails if a later migration drops this check the same way.
func TestLatestHealthResetTriggerHonoursReencrypt(t *testing.T) {
	files, err := filepath.Glob("../../migrations/migrations/app/*.up.sql")
	require.NoError(t, err)
	sort.Strings(files)
	latest := ""
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		if strings.Contains(string(b), "FUNCTION fn_integration_config_values_reset_health()") {
			latest = f
		}
	}
	require.NotEmpty(t, latest, "no migration defines fn_integration_config_values_reset_health")
	b, err := os.ReadFile(latest)
	require.NoError(t, err)
	assert.Contains(t, string(b), "current_setting('nudgebee.reencrypt', true) = 'on'",
		"%s replaces the health-reset trigger without the re-encrypt check", filepath.Base(latest))
	assert.Contains(t, txSettings, "SET LOCAL nudgebee.reencrypt = 'on'")
}

// jsonCredsSealedUnderPrimary matches a forager datasource whose "creds" only
// the primary key opens, to want, and whose "config" is unchanged.
type jsonCredsSealedUnderPrimary struct{ want, config string }

func (m jsonCredsSealedUnderPrimary) Match(v driver.Value) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &obj) != nil || string(obj["config"]) != m.config {
		return false
	}
	var creds string
	if json.Unmarshal(obj["creds"], &creds) != nil {
		return false
	}
	plain, slot, err := common.DecryptWithSlot(creds)
	return err == nil && slot == common.KeySlotPrimary && plain == m.want
}

// A forager datasource keeps its credentials as ciphertext inside JSON. The
// whole value is not ciphertext, so only the "creds" field is re-encrypted.
func TestRunReencryptsForagerDatasourceCreds(t *testing.T) {
	withPhaseB(t)
	db, mock := newMock(t)
	forager := stores[len(stores)-1]
	require.Equal(t, "creds", forager.jsonField)

	cfg := `{"base_url":"https://es.example:9200","auth_type":"basic"}`
	underOld := `{"config":` + cfg + `,"creds":"` + ctA + `"}`
	underNew := `{"config":` + cfg + `,"creds":"` + ctB + `"}`
	sealedPerAccount := `{"config":` + cfg + `,"accounts":{"acc-1":{"box":"x"}}}`
	unopenable := `{"config":` + cfg + `,"creds":"` + strings.Repeat("ab", 40) + `"}`

	for _, st := range stores[:len(stores)-1] {
		mock.ExpectQuery(selectFor(st)).WithArgs(firstID, 10).WillReturnRows(pageRows())
	}
	mock.ExpectQuery(selectFor(forager)).WithArgs(firstID, 10).WillReturnRows(pageRows(
		[2]string{id1, underOld},
		[2]string{id2, underNew},
		[2]string{id3, sealedPerAccount},
		[2]string{id4, unopenable},
	))
	mock.ExpectBegin()
	mock.ExpectExec(txSettingsFor()).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(updateFor(forager)).
		WithArgs(jsonCredsSealedUnderPrimary{want: ptA, config: cfg}, id1, underOld).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	result, err := Run(context.Background(), db, quietLogger(), testOptions(false))

	require.NoError(t, err)
	assert.Equal(t, StoreCounts{
		Scanned: 4, OkPrimary: 1, PreviousOnly: 1, Reencrypted: 1,
		Neither: 2, NeitherCiphertextShaped: 1,
	}, result.Stores[forager.name])
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestJSONStringField(t *testing.T) {
	v, ok := jsonStringField(`{"creds":"abc","n":1}`, "creds")
	assert.True(t, ok)
	assert.Equal(t, "abc", v)
	for _, in := range []string{`not json`, `{"n":1}`, `{"creds":""}`, `{"creds":5}`, `[]`} {
		_, ok := jsonStringField(in, "creds")
		assert.False(t, ok, in)
	}

	out, err := setJSONStringField(`{"config":{"a":1},"creds":"old"}`, "creds", "new")
	require.NoError(t, err)
	assert.JSONEq(t, `{"config":{"a":1},"creds":"new"}`, out)
}
