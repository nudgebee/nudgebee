package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/llm/common"
)

const CacheNamespaceLlmKnowledgeCandidates = "llm_knowledge_candidates"

const MaxKnowledgeCandidateBytes = 32 * 1024
const KnowledgeExcerptBytes = 4096
const MaxKnowledgeDocumentBytes = 32 * 1024 * 1024

// MaxKnowledgeReferenceBytes bounds the page text kept on a loaded document's Additional Contexts reference.
const MaxKnowledgeReferenceBytes = 64 * 1024

// KnowledgeCandidate retains a bounded excerpt and an exact document handle.
type KnowledgeCandidate struct {
	Purpose     KnowledgeContentPurpose `json:"purpose,omitempty"`
	ID          string                  `json:"id"`
	Collection  string                  `json:"collection,omitempty"`
	DocumentID  string                  `json:"document_id,omitempty"`
	Version     string                  `json:"version,omitempty"`
	Bytes       int64                   `json:"bytes,omitempty"`
	Path        string                  `json:"path,omitempty"`
	FileSHA256  string                  `json:"file_sha256,omitempty"`
	ExcerptOnly bool                    `json:"excerpt_only,omitempty"`
	KBID        string                  `json:"kb_id,omitempty"`
	// SourceKBID is the knowledge base that owns a retrieved integration document. KBID,
	// by contrast, marks a manual knowledge base and is empty for integration documents.
	SourceKBID  string `json:"source_kb_id,omitempty"`
	ReferenceID string `json:"reference_id,omitempty"`
	Title       string `json:"title"`
	Source      string `json:"source"`
	URL         string `json:"url,omitempty"`
	Snippet     string `json:"snippet,omitempty"`
	Content     string `json:"content"`
	// MarkKey is the document's per-document mark key (DocumentKey), so a
	// cached handle can be refused once the document is excluded.
	MarkKey string `json:"mark_key,omitempty"`
}

func init() {
	common.CacheCreateNamespace(CacheNamespaceLlmKnowledgeCandidates,
		common.CacheNamespaceWithExpiration(30*time.Minute),
		common.CacheNamespaceWithMaxEntries(10000))
}

func NewKnowledgeCandidateID(accountID, conversationID, messageID, identity string) string {
	sum := sha256.Sum256([]byte(accountID + "\x00" + conversationID + "\x00" + messageID + "\x00" + identity))
	return "knowledge:" + hex.EncodeToString(sum[:8])
}

// knowledgeCandidateCacheKey is conversation-scoped: a handle from search_skills
// stays in the history, and later turns of the same conversation must still
// resolve it.
func knowledgeCandidateCacheKey(accountID, conversationID, id string) string {
	return fmt.Sprintf("candidate:%s:%s:%s", accountID, conversationID, strings.ToLower(strings.TrimSpace(id)))
}

func StoreKnowledgeCandidate(accountID, conversationID string, candidate KnowledgeCandidate) error {
	if len(candidate.Content) > KnowledgeExcerptBytes {
		return fmt.Errorf("knowledge content exceeds excerpt limit")
	}
	raw, err := common.MarshalJson(candidate)
	if err != nil {
		return err
	}
	if len(raw) > MaxKnowledgeCandidateBytes {
		return fmt.Errorf("knowledge candidate exceeds %d bytes; narrow the retrieval query", MaxKnowledgeCandidateBytes)
	}
	return common.CacheSet(CacheNamespaceLlmKnowledgeCandidates,
		knowledgeCandidateCacheKey(accountID, conversationID, candidate.ID), raw, common.CacheSetWithExpiration(30*time.Minute))
}

// LoadKnowledgeCandidate reports a candidate whose document was marked excluded
// after it was cached as missing, so no tool can read it from its cached handle.
func LoadKnowledgeCandidate(ctx context.Context, accountID, conversationID, id string) (KnowledgeCandidate, bool) {
	raw, ok := common.CacheGet(CacheNamespaceLlmKnowledgeCandidates,
		knowledgeCandidateCacheKey(accountID, conversationID, id))
	if !ok {
		return KnowledgeCandidate{}, false
	}
	var candidate KnowledgeCandidate
	if err := common.UnmarshalJson(raw, &candidate); err != nil {
		return KnowledgeCandidate{}, false
	}
	if candidate.MarkKey != "" {
		byKey, err := kbDocumentCategories(ctx, accountID, []string{candidate.MarkKey})
		if err != nil {
			common.TraceLogger(ctx).Warn("knowledge: unable to read excluded documents", "error", err)
		} else if byKey[candidate.MarkKey] == KBNoteCategoryExcluded {
			return KnowledgeCandidate{}, false
		}
	}
	return candidate, true
}

// SetKnowledgeDocumentHandle strips large bodies even when an older RAG server
// ignores the excerpt request. Such results must be labelled excerpt-only.
func SetKnowledgeDocumentHandle(candidate *KnowledgeCandidate, doc RAGSearchResult) {
	var byTitle bool
	candidate.Purpose, byTitle = knowledgeDocumentPurpose(doc)
	if byTitle && firstTitleRulePromotion(doc) {
		slog.Info("knowledge: page treated as a procedure because its title names it a runbook",
			"title", hitPageTitle(doc), "collection", doc.Metadata["collection"], "retrieval_id", doc.Metadata["retrieval_id"])
	}
	candidate.Collection, _ = doc.Metadata["collection"].(string)
	candidate.MarkKey = documentKeyFromMetadata(doc)
	candidate.DocumentID, _ = doc.Metadata["retrieval_id"].(string)
	candidate.Version, _ = doc.Metadata["content_sha256"].(string)
	if size, ok := doc.Metadata["content_bytes"].(float64); ok {
		candidate.Bytes = int64(size)
	}
	candidate.ExcerptOnly = len(candidate.Content) > KnowledgeExcerptBytes || candidate.Bytes > int64(len(candidate.Content))
	candidate.Content = common.TruncateHead(candidate.Content, KnowledgeExcerptBytes)
}

func KnowledgeDocumentIdentity(doc RAGSearchResult) string {
	if id := ManualKnowledgeID(doc); id != "" {
		return "manual:" + id
	}
	collection, _ := doc.Metadata["collection"].(string)
	id, _ := doc.Metadata["retrieval_id"].(string)
	version, _ := doc.Metadata["content_sha256"].(string)
	if collection != "" && id != "" {
		return collection + "\x00" + id + "\x00" + version
	}
	return ""
}

// ManualKnowledgeID accepts the canonical manual collection identity, never a
// similarly named metadata field attached to an external document.
// KnowledgeDescriptionKey holds a manual knowledge base's description (an
// Agent Skills "description": what the skill is for and when to use it).
const KnowledgeDescriptionKey = "kb_description"

// KnowledgeSnippetText is what a candidate menu previews for a document: a
// skill's description when it has one, which says what it is for, otherwise
// the content itself.
func KnowledgeSnippetText(doc RAGSearchResult, content string) string {
	if d, _ := doc.Metadata[KnowledgeDescriptionKey].(string); strings.TrimSpace(d) != "" {
		return d
	}
	return content
}

func ManualKnowledgeID(doc RAGSearchResult) string {
	collection, _ := doc.Metadata["collection"].(string)
	id, _ := doc.Metadata["kb_id"].(string)
	if id != "" && collection == "kb_"+id {
		return id
	}
	return ""
}

// pdfKnowledgeIDKey marks a resolved page or figure chunk of a PDF knowledge
// base. It is kept apart from kb_id on purpose: kb_id routes a hit into the
// manual path, which serves the data column, and a PDF's data column is base64.
const pdfKnowledgeIDKey = "pdf_kb_id"

// pdfKnowledgeID is ManualKnowledgeID for PDF chunks: the marker counts only on
// a document from that knowledge base's own collection.
func pdfKnowledgeID(doc RAGSearchResult) string {
	collection, _ := doc.Metadata["collection"].(string)
	id, _ := doc.Metadata[pdfKnowledgeIDKey].(string)
	if id != "" && collection == "kb_"+id {
		return id
	}
	return ""
}
