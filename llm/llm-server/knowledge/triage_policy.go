package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"nudgebee/llm/common"
)

// The triage policy (#44040) is the customer's own definition of which alerts are
// Critical, High, Medium or Low, written in the knowledge base. Alert triage reads
// it whole — every line of it is a candidate for any alert — so it is never
// searched: it is loaded as text and passed to one classification call.
//
// A knowledge base is part of an account's policy when it is mapped to the alert
// triage agent for that account: its own knowledge base, or an organisation one it
// can see. The mapping is an ordinary agent mapping (llm_kb_agent_mappings), made
// by the knowledge-base form's "Use as triage severity policy" checkbox.
//
// Only enabled, user-written text knowledge bases count: the text is read from the
// row, so a PDF (stored as base64) or an integration KB (no text on the row)
// cannot be a policy.

// TriageAgentName is the alert triage agent: the agent both triage AI calls run
// as, and the one a policy knowledge base is mapped to.
const TriageAgentName = "event_triage"

// TriagePolicyMaxChars caps an account's whole policy. The policy is in the
// prompt of every check, so it is kept to a document a person maintains, not a
// corpus.
const TriagePolicyMaxChars = 30000

var (
	errTriagePolicyKind    = errors.New("only a knowledge base you wrote as text can be a triage policy (not a PDF or an integration)")
	errTriagePolicyTooLong = fmt.Errorf("the triage policy would be longer than %d characters; shorten it first", TriagePolicyMaxChars)
)

// IsTriagePolicyRuleError reports a refused policy change (wrong kind, too long):
// a caller error, not a fault.
func IsTriagePolicyRuleError(err error) bool {
	return errors.Is(err, errTriagePolicyKind) || errors.Is(err, errTriagePolicyTooLong)
}

// triagePolicyEligible reports why a knowledge base cannot be part of a policy, or nil.
func triagePolicyEligible(kbType, dataFormat string) error {
	if kbType != KBTypeManual || dataFormat == string(KBFormatPDF) {
		return errTriagePolicyKind
	}
	return nil
}

// TriagePolicyDoc is one knowledge base in an account's policy.
type TriagePolicyDoc struct {
	ID        string    `db:"id"`
	Name      string    `db:"name"`
	Data      string    `db:"data"`
	UpdatedAt time.Time `db:"updated_at"`
}

// TriagePolicy is an account's policy: its documents, their text as one prompt
// section, and a version that changes whenever the set or any text changes.
type TriagePolicy struct {
	Docs    []TriagePolicyDoc
	Text    string
	Version string
}

// Chars is the policy's length in characters.
func (p TriagePolicy) Chars() int { return utf8.RuneCountInString(p.Text) }

// Empty reports an account without a policy.
func (p TriagePolicy) Empty() bool { return len(p.Docs) == 0 }

// DocContaining returns the document whose text contains line, so a decision can
// name the knowledge base it came from.
func (p TriagePolicy) DocContaining(line string) (TriagePolicyDoc, bool) {
	needle := normalizePolicyLine(line)
	if needle == "" {
		return TriagePolicyDoc{}, false
	}
	for _, d := range p.Docs {
		if strings.Contains(normalizePolicyLine(d.Data), needle) {
			return d, true
		}
	}
	return TriagePolicyDoc{}, false
}

// buildTriagePolicy orders the documents (the query already does) and renders the
// prompt section and version from them.
func buildTriagePolicy(docs []TriagePolicyDoc) TriagePolicy {
	if len(docs) == 0 {
		return TriagePolicy{}
	}
	var text strings.Builder
	h := sha256.New()
	for _, d := range docs {
		fmt.Fprintf(&text, "### %s\n%s\n\n", d.Name, strings.TrimSpace(d.Data))
		// The id, name and text: a rename, a new document or an edit each move it.
		// hash.Hash.Write never returns an error.
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00", d.ID, d.Name, d.Data)
	}
	return TriagePolicy{
		Docs:    docs,
		Text:    strings.TrimSpace(text.String()),
		Version: hex.EncodeToString(h.Sum(nil))[:16],
	}
}

// triagePolicyQuery selects the policy documents for account $1. $2 is the alert
// triage agent name; the organisation KB ids the account can see, when there are
// any, follow at $3.
func triagePolicyQuery(orgIDs []string) (string, []any) {
	scope, scopeArgs := KBAccountScope("kb", 1, 3, orgIDs)
	q := `
		SELECT kb.id, kb.name, COALESCE(kb.data, '') AS data, kb.updated_at
		FROM llm_knowledgebases kb
		WHERE EXISTS (
		          SELECT 1 FROM llm_kb_agent_mappings m
		          WHERE m.kb_id = kb.id AND m.account_id = $1 AND m.agent_id = $2)
		  AND kb.enabled
		  AND COALESCE(kb.kb_type, 'manual') = '` + KBTypeManual + `'
		  AND COALESCE(kb.data_format, '') <> '` + string(KBFormatPDF) + `'
		  AND ` + scope + `
		ORDER BY kb.name, kb.id`
	return q, scopeArgs
}

// LoadTriagePolicy reads accountId's policy. An account with none gets an empty
// policy and no error.
func LoadTriagePolicy(ctx context.Context, accountId string) (TriagePolicy, error) {
	if accountId == "" {
		return TriagePolicy{}, errors.New(errKBAccountIDRequired)
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return TriagePolicy{}, fmt.Errorf("triage policy: database: %w", err)
	}
	q, scopeArgs := triagePolicyQuery(VisibleOrgKnowledgebaseIDs(ctx, accountId))
	var docs []TriagePolicyDoc
	if err := dbms.Db.SelectContext(ctx, &docs, q, append([]any{accountId, TriageAgentName}, scopeArgs...)...); err != nil {
		return TriagePolicy{}, fmt.Errorf("triage policy: read: %w", err)
	}
	return buildTriagePolicy(docs), nil
}

// validateTriagePolicyAddition refuses making kbId part of accountId's policy when
// it is the wrong kind or the policy would grow past the cap.
func validateTriagePolicyAddition(ctx context.Context, dbms *common.DatabaseManager, accountId, kbId string) error {
	var kb struct {
		Name       string `db:"name"`
		KBType     string `db:"kb_type"`
		DataFormat string `db:"data_format"`
		Data       string `db:"data"`
	}
	err := dbms.Db.GetContext(ctx, &kb, `
		SELECT name, COALESCE(kb_type, 'manual') AS kb_type, COALESCE(data_format, '') AS data_format,
		       CASE WHEN data_format = 'pdf' THEN '' ELSE COALESCE(data, '') END AS data
		FROM llm_knowledgebases WHERE id = $1 AND COALESCE(kb_type, 'manual') <> '`+KBTypeAlertPlaybook+`'`, kbId)
	if err != nil {
		return fmt.Errorf("triage policy: failed to read knowledge base: %w", err)
	}
	if err := triagePolicyEligible(kb.KBType, kb.DataFormat); err != nil {
		return err
	}
	current, err := LoadTriagePolicy(ctx, accountId)
	if err != nil {
		return err
	}
	docs := make([]TriagePolicyDoc, 0, len(current.Docs)+1)
	for _, d := range current.Docs {
		if d.ID != kbId {
			docs = append(docs, d)
		}
	}
	docs = append(docs, TriagePolicyDoc{ID: kbId, Name: kb.Name, Data: kb.Data})
	if buildTriagePolicy(docs).Chars() > TriagePolicyMaxChars {
		return errTriagePolicyTooLong
	}
	return nil
}

// validateTriagePolicyEdit refuses an edit that would make a knowledge base that
// is part of some policy ineligible: turned into a PDF, or alone longer than the
// cap. The cap on the whole policy is enforced where documents join it (mapping,
// flagging) and again by every check, which reports an over-long policy as failed.
func validateTriagePolicyEdit(dbms *common.DatabaseManager, kbId, kbType, dataFormat, data string) error {
	var inPolicy bool
	err := dbms.Db.Get(&inPolicy, `
		SELECT EXISTS(SELECT 1 FROM llm_kb_agent_mappings WHERE kb_id = $1 AND agent_id = $2)`, kbId, TriageAgentName)
	if err != nil {
		return fmt.Errorf("triage policy: failed to read policy links: %w", err)
	}
	if !inPolicy {
		return nil
	}
	if err := triagePolicyEligible(kbType, dataFormat); err != nil {
		return fmt.Errorf("this knowledge base is part of a triage policy: %w", err)
	}
	if utf8.RuneCountInString(strings.TrimSpace(data)) > TriagePolicyMaxChars {
		return fmt.Errorf("this knowledge base is part of a triage policy: %w", errTriagePolicyTooLong)
	}
	return nil
}

// normalizePolicyLine makes a quoted line comparable with the policy text: the
// model may drop a list marker, quotes or line breaks around what it copied.
func normalizePolicyLine(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "\"'`“”‘’")
	s = strings.TrimLeft(s, "-*• \t")
	return strings.Join(strings.Fields(s), " ")
}
