package events

import (
	"context"
	"crypto/sha1" //nolint:gosec // a short, stable name suffix, not a security use
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"

	"nudgebee/llm/knowledge"
)

// An alert's playbook is one row of llm_knowledgebases with kb_type alert_playbook, per account and alert key.
// It is written and read here only, by its exact name: never through the knowledge-base service, so it is never
// embedded, and the knowledge-base reads leave the type out. Its data is the playbook as JSON, whose "version" a
// writer must still hold for its update to land.

// KBTypeAlertPlaybook is the knowledge-base type of an alert's playbook row (defined with the other types).
const KBTypeAlertPlaybook = knowledge.KBTypeAlertPlaybook

const (
	playbookNamePrefix = "_alert_playbook/"
	playbookKeyMaxLen  = 200
)

// PlaybookName is the row name of the playbook for a key (see PlaybookKey). The prefix cannot be typed as a
// knowledge-base name by a person, so it never collides with one; a very long key is cut and suffixed with a hash so
// it stays unique and fits the column.
func PlaybookName(key string) string {
	if len(key) <= playbookKeyMaxLen {
		return playbookNamePrefix + key
	}
	sum := sha1.Sum([]byte(key)) //nolint:gosec // see import
	cut := playbookKeyMaxLen
	for cut > 0 && !utf8.RuneStart(key[cut]) {
		cut-- // never split a character: the name must stay valid UTF-8
	}
	return playbookNamePrefix + key[:cut] + "#" + hex.EncodeToString(sum[:])[:8]
}

// PlaybookDoc is a stored playbook: its JSON and the version inside it.
type PlaybookDoc struct {
	Id      string
	Version int
	Data    []byte
}

// GetPlaybookDoc is the account's playbook for key, or nil when there is none.
func GetPlaybookDoc(ctx context.Context, db sqlx.QueryerContext, accountId, key string) (*PlaybookDoc, error) {
	var row struct {
		Id   string `db:"id"`
		Data string `db:"data"`
	}
	err := sqlx.GetContext(ctx, db, &row, `SELECT id::text AS id, data FROM llm_knowledgebases
		 WHERE account_id = $1::uuid AND kb_type = 'alert_playbook' AND name = $2`, accountId, PlaybookName(key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("GetPlaybookDoc: %w", err)
	}
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal([]byte(row.Data), &head); err != nil {
		return nil, fmt.Errorf("GetPlaybookDoc: playbook %s is not valid JSON: %w", row.Id, err)
	}
	return &PlaybookDoc{Id: row.Id, Version: head.Version, Data: []byte(row.Data)}, nil
}

// WritePlaybookDoc stores data (a playbook whose version is one past expectedVersion) only while the stored
// playbook is still at expectedVersion; expectedVersion 0 means none is stored yet. It reports false when another
// writer got there first, which leaves the caller's transaction usable: the caller must then write nothing else.
func WritePlaybookDoc(ctx context.Context, tx sqlx.ExtContext, accountId, key string, expectedVersion int, data []byte) (bool, error) {
	if expectedVersion == 0 {
		res, err := tx.ExecContext(ctx, `INSERT INTO llm_knowledgebases
			  (tenant_id, account_id, name, description, data, data_format, data_filename, status, kb_type, enabled, visibility)
			SELECT ca.tenant, ca.id, $2, 'Learned by event investigations; not shown in the knowledge base.', $3, 'json', '', 'active', 'alert_playbook', FALSE, 'account'
			  FROM cloud_accounts ca WHERE ca.id = $1::uuid
			ON CONFLICT (account_id, name) DO NOTHING`, accountId, PlaybookName(key), string(data))
		n, err := affected(res, err)
		if err != nil {
			return false, fmt.Errorf("WritePlaybookDoc: insert: %w", err)
		}
		return n == 1, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE llm_knowledgebases SET data = $4, updated_at = NOW()
		 WHERE account_id = $1::uuid AND kb_type = 'alert_playbook' AND name = $2
		   AND (CASE WHEN kb_type = 'alert_playbook' THEN ((data::jsonb) ->> 'version')::int END) = $3`, accountId, PlaybookName(key), expectedVersion, string(data))
	n, err := affected(res, err)
	if err != nil {
		return false, fmt.Errorf("WritePlaybookDoc: update: %w", err)
	}
	return n == 1, nil
}

// ListPlaybookDocs is an account's playbooks, most recently changed first (at most limit).
func ListPlaybookDocs(ctx context.Context, db sqlx.QueryerContext, accountId string, limit int) ([]PlaybookDoc, error) {
	var rows []struct {
		Id   string `db:"id"`
		Data string `db:"data"`
	}
	if err := sqlx.SelectContext(ctx, db, &rows, `SELECT id::text AS id, data FROM llm_knowledgebases
		 WHERE account_id = $1::uuid AND kb_type = 'alert_playbook' ORDER BY updated_at DESC LIMIT $2`, accountId, limit); err != nil {
		return nil, fmt.Errorf("ListPlaybookDocs: %w", err)
	}
	out := make([]PlaybookDoc, 0, len(rows))
	for _, r := range rows {
		out = append(out, PlaybookDoc{Id: r.Id, Data: []byte(r.Data)})
	}
	return out, nil
}
