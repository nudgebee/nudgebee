// Package secretrotation re-encrypts stored secrets under the current
// NUDGEBEE_ENCRYPTION_KEY and counts what is left, so the previous key can be
// retired.
//
// Ciphertext carries no key id, so each value is classified by trying the keys:
//
//   - opens with NUDGEBEE_ENCRYPTION_KEY: done, left alone (ok_primary).
//   - opens only with NUDGEBEE_ENCRYPTION_KEY_PREVIOUS: re-encrypted under the
//     current key (previous_only, then reencrypted or cas_conflicts).
//   - opens with neither: plaintext or a value under a key this pod does not
//     hold. Left alone (neither). Those shaped like ciphertext are also counted
//     in neither_ciphertext_shaped and their ids logged: they are the rows that
//     would become unreadable, not plaintext fields.
//
// A legacy "enc:" prefix (still stripped by ticket-server) is ignored when
// classifying and dropped when the value is rewritten.
//
// A write run must name the primary key fingerprint it expects. A pod that has
// not restarted onto the new key yet would otherwise "re-encrypt" rows back
// under the old one.
//
// A decrypted value that is itself long hex is flagged suspect_nested: it may be
// ciphertext that was encrypted a second time. It is not unwrapped; the inner key
// may be one we no longer hold, so those rows need a manual look.
//
// Rows are selected by trying every non-empty value, never by the is_encrypted
// flag, which is not reliable. Each row's state is read from the row itself, so
// the job needs no tracker table: it is idempotent, and resumable by running it
// again until previous_only is zero. Writes are compare-and-swap on the old
// ciphertext, so a concurrent edit is never overwritten.
package secretrotation

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/config"

	"github.com/jmoiron/sqlx"
)

// store is one column holding ciphertext. Queries are fixed strings so no
// identifier is ever built at run time, and no key ever goes into SQL.
type store struct {
	name string
	// selectPage returns (id, value) for non-empty values with id > $1, ordered
	// by id, at most $2 rows.
	selectPage string
	// update sets $1 where id = $2 and the value is still $3.
	update string
	// jsonField, when set, names a string field inside a JSON value that holds
	// the ciphertext; the rest of the value is plaintext. Only that field is
	// classified and re-encrypted, and the JSON is written back with every
	// other field unchanged. A value without the field counts as plaintext.
	jsonField string
}

var stores = []store{
	{
		name: "integration_config_values",
		selectPage: `SELECT id::text, value FROM integration_config_values
			WHERE id > $1::uuid AND value IS NOT NULL AND value <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE integration_config_values SET value = $1 WHERE id = $2::uuid AND value = $3`,
	},
	{
		name: "cloud_accounts",
		selectPage: `SELECT id::text, access_secret FROM cloud_accounts
			WHERE id > $1::uuid AND access_secret IS NOT NULL AND access_secret <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE cloud_accounts SET access_secret = $1 WHERE id = $2::uuid AND access_secret = $3`,
	},
	{
		name: "configs",
		selectPage: `SELECT id::text, value FROM configs
			WHERE id > $1::uuid AND type = 'secret' AND value IS NOT NULL AND value <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE configs SET value = $1 WHERE id = $2::uuid AND type = 'secret' AND value = $3`,
	},
	{
		name: "messaging_platforms",
		selectPage: `SELECT id::text, token FROM messaging_platforms
			WHERE id > $1::uuid AND token IS NOT NULL AND token <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE messaging_platforms SET token = $1 WHERE id = $2::uuid AND token = $3`,
	},
	{
		name: "cloud_account_onboarding_errors",
		selectPage: `SELECT id::text, config FROM cloud_account_onboarding_errors
			WHERE id > $1::uuid AND config IS NOT NULL AND config <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE cloud_account_onboarding_errors SET config = $1 WHERE id = $2::uuid AND config = $3`,
	},
	// Legacy columns no code reads any more but that still hold ciphertext:
	// rewrite them too, so retiring the old key leaves nothing it can open.
	{
		name: "jira_configurations",
		selectPage: `SELECT id::text, password FROM jira_configurations
			WHERE id > $1::uuid AND password IS NOT NULL AND password <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE jira_configurations SET password = $1 WHERE id = $2::uuid AND password = $3`,
	},
	{
		name: "cloud_accounts.agent_access_secret",
		selectPage: `SELECT id::text, agent_access_secret FROM cloud_accounts
			WHERE id > $1::uuid AND agent_access_secret IS NOT NULL AND agent_access_secret <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE cloud_accounts SET agent_access_secret = $1 WHERE id = $2::uuid AND agent_access_secret = $3`,
	},
	{
		// Agent secrets from before the hashed access_secret_v2.
		name: "agent.access_secret",
		selectPage: `SELECT id::text, access_secret FROM agent
			WHERE id > $1::uuid AND access_secret IS NOT NULL AND access_secret <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE agent SET access_secret = $1 WHERE id = $2::uuid AND access_secret = $3`,
	},
	{
		// API tokens stored encrypted before token_sha256 replaced them. Other
		// providers keep hashes here, which never decrypt, so they are left out.
		name: "user_auths.credential",
		selectPage: `SELECT id::text, credential FROM user_auths
			WHERE id > $1::uuid AND provider = 'token' AND credential IS NOT NULL AND credential <> ''
			ORDER BY id LIMIT $2`,
		update: `UPDATE user_auths SET credential = $1 WHERE id = $2::uuid AND provider = 'token' AND credential = $3`,
	},
	{
		// A forager datasource is JSON; with credential sealing off its "creds"
		// field is ciphertext under this key (integrations/core/forager_seal.go).
		// The integration_config_values store sees the whole value as plaintext.
		name: "integration_config_values.forager_datasource",
		selectPage: `SELECT id::text, value FROM integration_config_values
			WHERE id > $1::uuid AND name = 'forager_datasource' AND value IS NOT NULL AND value <> ''
			ORDER BY id LIMIT $2`,
		update:    `UPDATE integration_config_values SET value = $1 WHERE id = $2::uuid AND name = 'forager_datasource' AND value = $3`,
		jsonField: "creds",
	},
}

// txSettings runs first in every write transaction.
//   - nudgebee.reencrypt: the integration health-reset trigger skips rows this
//     job rewrites (V1138), since their plaintext is unchanged. Without it the
//     trigger would clear health and lock each integrations row, in the reverse
//     order of a user's save.
//   - lock_timeout: a row held by another session (an idle transaction, say)
//     fails this page after 5s instead of waiting with the page's other rows
//     locked. A rerun resumes.
const txSettings = `SET LOCAL nudgebee.reencrypt = 'on'; SET LOCAL lock_timeout = '5s'`

// The lowest uuid; keyset pagination starts after it.
const firstID = "00000000-0000-0000-0000-000000000000"

// Options tunes a run. The zero value is not usable; start from DefaultOptions.
type Options struct {
	// CensusOnly counts and writes nothing.
	CensusOnly bool
	// BatchSize is the rows read per page, and written per transaction.
	BatchSize int
	// Pause is the wait between pages, to keep load on the database low.
	Pause time.Duration
	// ExpectKeyFp is the fingerprint of NUDGEBEE_ENCRYPTION_KEY the caller
	// expects this pod to hold. Required unless CensusOnly.
	ExpectKeyFp string
}

// legacyPrefix is an old marker some rows still carry in front of the hex.
const legacyPrefix = "enc:"

// progressEvery is how many pages pass between progress log lines.
const progressEvery = 25

// DefaultOptions is what the internal endpoint runs with.
func DefaultOptions() Options {
	return Options{BatchSize: 200, Pause: 100 * time.Millisecond}
}

// StoreCounts is one store's tally. previous_only counts every row that only
// the previous key opened; each such row then ends up in reencrypted or in
// cas_conflicts (census-only runs leave both at zero). suspect_nested overlaps
// ok_primary and previous_only.
type StoreCounts struct {
	Scanned      int `json:"scanned"`
	OkPrimary    int `json:"ok_primary"`
	PreviousOnly int `json:"previous_only"`
	Reencrypted  int `json:"reencrypted"`
	CasConflicts int `json:"cas_conflicts"`
	Neither      int `json:"neither"`
	// NeitherCiphertextShaped is the part of Neither that looks like
	// ciphertext: values no configured key opens. Plaintext hex (a sha256, a hex
	// token) has the same shape, so compare it with the baseline taken before the
	// rotation: it must not have grown when a key is retired.
	NeitherCiphertextShaped int `json:"neither_ciphertext_shaped"`
	SuspectNested           int `json:"suspect_nested"`
}

// Result is a run's outcome. The fingerprints say which keys the pod that ran
// it holds; they are never the keys.
type Result struct {
	CensusOnly              bool                   `json:"census_only"`
	EncryptionKeyFp         string                 `json:"encryption_key_fp"`
	EncryptionKeyPreviousFp string                 `json:"encryption_key_previous_fp"`
	Stores                  map[string]StoreCounts `json:"stores"`
}

// Run walks every store. On error it returns the counts of the pages already
// committed; running again picks up where it stopped.
func Run(ctx context.Context, db *sqlx.DB, logger *slog.Logger, opts Options) (Result, error) {
	result := Result{
		CensusOnly:              opts.CensusOnly,
		EncryptionKeyFp:         config.EncryptionKeyFingerprint(config.Config.NudgebeeEncryptionKey),
		EncryptionKeyPreviousFp: config.EncryptionKeyFingerprint(config.Config.NudgebeeEncryptionKeyPrevious),
		Stores:                  make(map[string]StoreCounts, len(stores)),
	}
	if opts.BatchSize <= 0 {
		return result, fmt.Errorf("secretrotation: batch size must be positive")
	}
	// Without a usable primary key every row would count as "neither" and the
	// census would mislead; refuse instead.
	if _, err := common.Encrypt(""); err != nil {
		return result, fmt.Errorf("secretrotation: NUDGEBEE_ENCRYPTION_KEY is not usable: %w", err)
	}
	if !opts.CensusOnly && opts.ExpectKeyFp != result.EncryptionKeyFp {
		return result, fmt.Errorf("secretrotation: this pod's primary key fingerprint is %q, the request expects %q; "+
			"a write run must name the expected fingerprint, and the pod may not have restarted onto the new key yet",
			result.EncryptionKeyFp, opts.ExpectKeyFp)
	}
	for _, st := range stores {
		counts, err := runStore(ctx, db, logger, st, opts)
		result.Stores[st.name] = counts
		if err != nil {
			return result, fmt.Errorf("secretrotation: %s: %w", st.name, err)
		}
		logger.Info("secretrotation: store done", "store", st.name, "census_only", opts.CensusOnly,
			"scanned", counts.Scanned, "ok_primary", counts.OkPrimary, "previous_only", counts.PreviousOnly,
			"reencrypted", counts.Reencrypted, "cas_conflicts", counts.CasConflicts,
			"neither", counts.Neither, "neither_ciphertext_shaped", counts.NeitherCiphertextShaped,
			"suspect_nested", counts.SuspectNested)
	}
	return result, nil
}

type row struct {
	id    string
	value string
}

type rewrite struct {
	id, oldValue, newValue string
}

func runStore(ctx context.Context, db *sqlx.DB, logger *slog.Logger, st store, opts Options) (StoreCounts, error) {
	var total StoreCounts
	lastID := firstID
	for pages := 1; ; pages++ {
		page, err := readPage(ctx, db, st, lastID, opts.BatchSize)
		if err != nil {
			return total, err
		}
		if len(page) == 0 {
			return total, nil
		}
		lastID = page[len(page)-1].id

		var batch StoreCounts
		var rewrites []rewrite
		for _, r := range page {
			batch.Scanned++
			value := strings.TrimPrefix(r.value, legacyPrefix)
			if st.jsonField != "" {
				inner, ok := jsonStringField(r.value, st.jsonField)
				if !ok {
					batch.Neither++
					continue
				}
				value = inner
			}
			plaintext, slot, _ := common.DecryptWithSlot(value)
			switch slot {
			case common.KeySlotPrimary:
				batch.OkPrimary++
			case common.KeySlotPrevious:
				batch.PreviousOnly++
				if !opts.CensusOnly {
					sealed, err := common.Encrypt(plaintext)
					if err != nil {
						return total, err
					}
					if st.jsonField != "" {
						if sealed, err = setJSONStringField(r.value, st.jsonField, sealed); err != nil {
							return total, err
						}
					}
					rewrites = append(rewrites, rewrite{id: r.id, oldValue: r.value, newValue: sealed})
				}
			default:
				batch.Neither++
				// Most of these are plaintext (integration_config_values holds every
				// non-secret field too). Name only the ones shaped like ciphertext:
				// those are under a key this pod does not hold.
				if looksLikeCiphertext(value) {
					batch.NeitherCiphertextShaped++
					logger.Warn("secretrotation: ciphertext-shaped value opens with no configured key", "store", st.name, "id", r.id)
				}
				continue
			}
			if looksLikeCiphertext(plaintext) {
				batch.SuspectNested++
				logger.Warn("secretrotation: decrypted value looks like ciphertext (suspect nested)", "store", st.name, "id", r.id)
			}
		}

		if len(rewrites) > 0 {
			written, conflicts, err := writeBatch(ctx, db, st, rewrites)
			if err != nil {
				return total, err
			}
			batch.Reencrypted, batch.CasConflicts = written, conflicts
		}
		total = add(total, batch)
		if pages%progressEvery == 0 {
			logger.Info("secretrotation: progress", "store", st.name, "last_id", lastID,
				"scanned", total.Scanned, "previous_only", total.PreviousOnly, "reencrypted", total.Reencrypted)
		}

		if len(page) < opts.BatchSize {
			return total, nil
		}
		if err := sleep(ctx, opts.Pause); err != nil {
			return total, err
		}
	}
}

func readPage(ctx context.Context, db *sqlx.DB, st store, afterID string, limit int) ([]row, error) {
	rows, err := db.QueryContext(ctx, st.selectPage, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var page []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.value); err != nil {
			return nil, err
		}
		page = append(page, r)
	}
	return page, rows.Err()
}

// writeBatch applies the rewrites in one transaction. A row whose value changed
// since it was read matches nothing and counts as a conflict; the next run
// classifies it afresh.
func writeBatch(ctx context.Context, db *sqlx.DB, st store, rewrites []rewrite) (written, conflicts int, err error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, txSettings); err != nil {
		return 0, 0, err
	}
	for _, rw := range rewrites {
		var res sql.Result
		res, err = tx.ExecContext(ctx, st.update, rw.newValue, rw.id, rw.oldValue)
		if err != nil {
			return 0, 0, err
		}
		var n int64
		n, err = res.RowsAffected()
		if err != nil {
			return 0, 0, err
		}
		if n == 0 {
			conflicts++
		} else {
			written++
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	return written, conflicts, nil
}

// jsonStringField returns the string field of a JSON object, and false when the
// value is not a JSON object or the field is missing, empty or not a string.
func jsonStringField(value, field string) (string, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &obj); err != nil {
		return "", false
	}
	raw, ok := obj[field]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || s == "" {
		return "", false
	}
	return s, true
}

// setJSONStringField returns value with field set to s. The other fields keep
// their JSON values; key order may change, which readers do not depend on.
func setJSONStringField(value, field, s string) (string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &obj); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	obj[field] = encoded
	out, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// looksLikeCiphertext reports whether s is hex of at least 28 bytes, the
// minimum size of a value produced by common.Encrypt.
func looksLikeCiphertext(s string) bool {
	if len(s) < 56 || len(s)%2 != 0 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func add(a, b StoreCounts) StoreCounts {
	return StoreCounts{
		Scanned:       a.Scanned + b.Scanned,
		OkPrimary:     a.OkPrimary + b.OkPrimary,
		PreviousOnly:  a.PreviousOnly + b.PreviousOnly,
		Reencrypted:   a.Reencrypted + b.Reencrypted,
		CasConflicts:  a.CasConflicts + b.CasConflicts,
		Neither:       a.Neither + b.Neither,
		SuspectNested: a.SuspectNested + b.SuspectNested,

		NeitherCiphertextShaped: a.NeitherCiphertextShaped + b.NeitherCiphertextShaped,
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
