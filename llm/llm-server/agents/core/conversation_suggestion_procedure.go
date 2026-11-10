package core

import (
	"context"
	"fmt"
	"html"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"nudgebee/llm/config"
	"nudgebee/llm/knowledge"
	"nudgebee/llm/security"
)

// Follow-up suggestions are written by a summary-tier call that otherwise sees only the
// question, the answer and the agent list. When the answer used a procedure (a runbook or
// SOP), this gives that call the procedure's outline so the first suggestions can continue
// it instead of being generic.
//
// Everything here fails open: any problem reading a procedure leaves the suggestion prompt
// exactly as it was before.

const (
	// suggestionProcedureMaxDocs bounds how many referenced procedures are read for one message.
	suggestionProcedureMaxDocs = 2
	// suggestionOutlineMaxLines bounds the outline of one procedure.
	suggestionOutlineMaxLines = 24
	// suggestionOutlineLineRunes bounds one outline line.
	suggestionOutlineLineRunes = 110
	// suggestionProcedureTimeout bounds the document reads, so a slow read cannot hold up suggestions.
	suggestionProcedureTimeout = 4 * time.Second
	// suggestionProcedureMaxBytes skips a document too large to be a runbook, such as an encoded
	// PDF, so it is never parsed for an outline.
	suggestionProcedureMaxBytes = 1 << 20
	// suggestionReferenceLimit bounds how many reference rows are read for the message.
	suggestionReferenceLimit = 100
	// referenceViaLoadSkills marks a reference the agent recorded by loading the document itself.
	referenceViaLoadSkills = "load_skills"
)

var (
	htmlHeadingRe = regexp.MustCompile(`(?is)<h([1-4])\b[^>]*>(.*?)</h[1-4]>`)
	// htmlCodeRe matches pre, script and style blocks up to their closing tag or, when it is
	// missing, to the end of the page. Inline code is left alone so a heading keeps its words.
	htmlCodeRe  = regexp.MustCompile(`(?is)<(pre|script|style)\b[^>]*>.*?(?:</(?:pre|script|style)\s*>|$)`)
	htmlBreakRe = regexp.MustCompile(`(?i)</(p|li|ul|ol|div|tr|table)>|<br\s*/?>`)
	htmlTagRe   = regexp.MustCompile(`(?s)<[^>]*>`)
	mdHeadingRe = regexp.MustCompile(`^#{1,4}\s+(.+)$`)
	// markdownHeadingLineRe finds a markdown heading line anywhere in a text.
	markdownHeadingLineRe = regexp.MustCompile(`(?m)^#{1,4}\s+\S`)
	// stepLineRe matches "Step 3", "- Step 3", "**Step 3**" and similar.
	stepLineRe = regexp.MustCompile(`(?i)^(?:[-*+]\s+)?(?:\*\*|__)?step\s*\d+(?:\D.*)?$`)
	// procedureClosingTag matches a closing tag in any case or spacing, so a document cannot
	// close the block that wraps it.
	procedureClosingTag = regexp.MustCompile(`(?i)<\s*/\s*procedure\s*>`)
)

// procedureRef identifies one referenced procedure document.
type procedureRef struct {
	KBID       string
	DocumentID string
	Name       string
	// rank is the retrieval order the pre-step recorded; unset (MaxInt) for other rows.
	rank int
	// Content is the page text the agent's own read saved on the reference, set only for a
	// loaded retrieved document whose saved text is the whole page. When empty the document is
	// read again.
	Content string
}

// procedureDocument is what is read of one procedure document.
type procedureDocument struct {
	Title       string
	Content     string
	ContentType string
}

// procedureFetcher reads one document.
type procedureFetcher func(kbID, documentID string) (procedureDocument, error)

// cleanOutlineLine makes one outline line safe and short: invisible and control characters
// become spaces, whitespace is collapsed, and the length is bounded.
func cleanOutlineLine(raw string) string {
	text := strings.Map(func(r rune) rune {
		switch {
		case r == 0x200b || r == 0x200c || r == 0x200d || r == 0xfeff || r == 0xa0:
			return ' ' // zero-width characters, byte order mark, no-break space
		case r < 0x20 || r == 0x2028 || r == 0x2029:
			return ' '
		case (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069):
			return ' ' // bidirectional controls can reorder the text a reader sees
		case r == 0x2060 || r == 0xad || (r >= 0xe0000 && r <= 0xe007f):
			return -1 // word joiner, soft hyphen and tag characters: invisible, so dropped
		}
		return r
	}, raw)
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > suggestionOutlineLineRunes {
		text = string(runes[:suggestionOutlineLineRunes])
	}
	return text
}

// htmlToOutlineText turns an HTML page into plain lines in which h1 to h4 headings are written
// as markdown headings. Code blocks are removed first, so a shell comment inside one cannot be
// read as a heading.
func htmlToOutlineText(content string) string {
	text := htmlCodeRe.ReplaceAllString(content, "\n")
	text = htmlHeadingRe.ReplaceAllStringFunc(text, func(match string) string {
		parts := htmlHeadingRe.FindStringSubmatch(match)
		inner := strings.Join(strings.Fields(htmlTagRe.ReplaceAllString(parts[2], " ")), " ")
		return "\n" + strings.Repeat("#", int(parts[1][0]-'0')) + " " + inner + "\n"
	})
	text = htmlBreakRe.ReplaceAllString(text, "\n")
	text = htmlTagRe.ReplaceAllString(text, " ")
	return html.UnescapeString(text)
}

// procedureOutline returns up to maxLines heading and step lines from a document, in order.
// Headings are h1 to h4 in HTML (a scraped Confluence page is stored as HTML) or one to four
// hashes in markdown; a line that starts with "Step <n>" counts too. Lines inside fenced code
// blocks are ignored.
func procedureOutline(content, contentType string, maxLines int) []string {
	if maxLines <= 0 || strings.TrimSpace(content) == "" {
		return nil
	}
	if strings.Contains(strings.ToLower(contentType), "html") {
		content = htmlToOutlineText(content)
	}
	var raw []string
	inFence := false
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if match := mdHeadingRe.FindStringSubmatch(line); match != nil {
			raw = append(raw, match[1])
		} else if stepLineRe.MatchString(line) {
			raw = append(raw, line)
		}
	}
	seen := make(map[string]struct{}, len(raw))
	outline := make([]string, 0, maxLines)
	for _, item := range raw {
		line := cleanOutlineLine(item)
		if line == "" {
			continue
		}
		if _, dup := seen[line]; dup {
			continue
		}
		seen[line] = struct{}{}
		outline = append(outline, line)
		if len(outline) == maxLines {
			break
		}
	}
	if len(outline) == 0 {
		return nil
	}
	return outline
}

// selectProcedureRefs picks the referenced documents that are procedures and carry what is
// needed to read them again: the owning knowledge base and the document id. Documents the agent
// loaded itself are preferred, since those are the ones its answer followed, and are returned in
// the order they were loaded (the references arrive newest first). When it loaded none, the
// best-ranked document the pre-step recorded is used. Duplicates are dropped.
func selectProcedureRefs(refs []ConversationReference, maxDocs int) []procedureRef {
	loaded, injected := splitProcedureRefs(refs)
	if len(loaded) > 0 {
		if len(loaded) > maxDocs {
			loaded = loaded[:maxDocs]
		}
		return loaded
	}
	// Several rows saved in one transaction share a timestamp, so the order they come back in
	// means nothing; the rank recorded when they were saved is the retrieval order.
	sort.SliceStable(injected, func(i, j int) bool { return injected[i].rank < injected[j].rank })
	if len(injected) > 1 {
		injected = injected[:1]
	}
	return injected
}

// splitProcedureRefs sorts the procedure documents among refs into the ones the agent loaded
// with load_skills, in the order it loaded them (by the load_order saved on each row), and the
// ones the pre-step only offered. A document counts once, by knowledge base and document id, and
// a row without both is dropped because it cannot be read again.
func splitProcedureRefs(refs []ConversationReference) (loaded, injected []procedureRef) {
	type loadedRow struct {
		ref   procedureRef
		order int64
	}
	var rows []loadedRow
	seen := map[string]struct{}{}
	for _, ref := range refs {
		if ref.Type != AgentReferenceTypeKB {
			continue
		}
		// A manual knowledge base loaded by load_skills is recorded as a skill whose id is the
		// knowledge base; it carries kb_id and document_id like a retrieved document does.
		kind, _ := ref.Metadata["kind"].(string)
		if kind != AgentReferenceKindKBDocument && kind != AgentReferenceKindSkill {
			continue
		}
		if purpose, _ := ref.Metadata["purpose"].(string); purpose != string(knowledge.KnowledgePurposeProcedure) {
			continue
		}
		kbID, _ := ref.Metadata["kb_id"].(string)
		documentID, _ := ref.Metadata["document_id"].(string)
		if kbID == "" || documentID == "" {
			continue
		}
		key := kbID + "\x00" + documentID
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		name, _ := ref.Metadata["name"].(string)
		candidate := procedureRef{KBID: kbID, DocumentID: documentID, Name: name, rank: metadataRank(ref.Metadata)}
		if via, _ := ref.Metadata["via"].(string); via == referenceViaLoadSkills {
			candidate.Content = wholePageContent(kind, ref.Metadata)
			// A row saved before load_order existed sorts first, in the order it arrived reversed
			// (arrival is newest first), which is what this did before.
			order := int64(math.MinInt64/2) - int64(len(rows))
			if v, ok := metadataInt64(ref.Metadata, "load_order"); ok {
				order = v
			}
			rows = append(rows, loadedRow{ref: candidate, order: order})
		} else {
			injected = append(injected, candidate)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].order < rows[j].order })
	for _, row := range rows {
		loaded = append(loaded, row.ref)
	}
	return loaded, injected
}

// wholePageContent returns the page text a load_skills read saved on its reference when that
// text is the whole page: a retrieved document's text is kept up to MaxKnowledgeReferenceBytes,
// while a manual knowledge base's is a short snippet, and a text at the cap may be cut short.
func wholePageContent(kind string, metadata map[string]any) string {
	if kind != AgentReferenceKindKBDocument {
		return ""
	}
	content, _ := metadata["content"].(string)
	if len(content) >= knowledge.MaxKnowledgeReferenceBytes {
		return ""
	}
	return content
}

// metadataInt64 reads a whole number saved in reference metadata, which comes back from JSON as
// a float64.
func metadataInt64(metadata map[string]any, key string) (int64, bool) {
	switch v := metadata[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	}
	return 0, false
}

// metadataRank reads the retrieval rank saved on a reference; a row without one sorts last.
func metadataRank(metadata map[string]any) int {
	switch v := metadata["rank"].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return math.MaxInt
}

// wrapUntrustedProcedure marks procedure text as data. A document is written by users or
// scraped from a site, so it must not be able to end the block that holds it.
func wrapUntrustedProcedure(text string) string {
	return "<procedure>\n" + procedureClosingTag.ReplaceAllString(text, "</ procedure>") + "\n</procedure>"
}

// sniffContentType guesses the type of page text saved without one: HTML when it has HTML
// headings and no markdown heading line, otherwise markdown. A scraped Confluence page is HTML.
func sniffContentType(content string) string {
	if content != "" && htmlHeadingRe.MatchString(content) && !markdownHeadingLineRe.MatchString(content) {
		return "text/html"
	}
	return "text/markdown"
}

// buildProcedureBlock reads each procedure (from the text its reference saved when that is the
// whole page, else through fetch) and returns its outline as one wrapped block, or ""
// when nothing could be read. A document that cannot be read is skipped.
func buildProcedureBlock(refs []procedureRef, fetch procedureFetcher) string {
	var sb strings.Builder
	for _, ref := range refs {
		doc := procedureDocument{Title: ref.Name, Content: ref.Content, ContentType: sniffContentType(ref.Content)}
		if ref.Content == "" {
			var err error
			if doc, err = fetch(ref.KBID, ref.DocumentID); err != nil {
				continue
			}
		}
		if len(doc.Content) > suggestionProcedureMaxBytes {
			continue
		}
		outline := procedureOutline(doc.Content, doc.ContentType, suggestionOutlineMaxLines)
		if len(outline) == 0 {
			continue
		}
		title := doc.Title
		if strings.TrimSpace(title) == "" {
			title = ref.Name
		}
		fmt.Fprintf(&sb, "procedure: %s\n", cleanOutlineLine(title))
		for _, line := range outline {
			fmt.Fprintf(&sb, "- %s\n", line)
		}
	}
	if sb.Len() == 0 {
		return ""
	}
	return wrapUntrustedProcedure(strings.TrimRight(sb.String(), "\n"))
}

// The reads below are package variables so tests can replace them.
var (
	readKBDocumentFn      = knowledge.GetKBDocument
	listAgentReferencesFn = func(accountID, conversationID, messageID string) ([]ConversationReference, error) {
		return GetConversationDao().ListAgentReferences(accountID, conversationID, []string{messageID}, "", suggestionReferenceLimit)
	}
)

// procedureContextForSuggestion returns the outline block for the procedures the message's
// answer used, or "" when the feature is off, no procedure was referenced, or anything fails.
func procedureContextForSuggestion(ctx *security.RequestContext, request ConversationSuggestionRequest) (block string) {
	if !config.Config.ConversationSuggestionProcedureEnabled {
		return ""
	}
	defer func() {
		if r := recover(); r != nil {
			ctx.GetLogger().Error("suggestions: procedure context failed, continuing without it", "panic", r)
			block = ""
		}
	}()
	refs, err := listAgentReferencesFn(request.AccountId, request.ConversationId, request.MessageId)
	if err != nil {
		ctx.GetLogger().Warn("suggestions: unable to list references, continuing without procedure context", "error", err)
		return ""
	}
	selected := selectProcedureRefs(refs, suggestionProcedureMaxDocs)
	if len(selected) == 0 {
		return ""
	}
	readCtx, cancel := context.WithTimeout(ctx.GetContext(), suggestionProcedureTimeout)
	defer cancel()
	readRC := security.NewRequestContext(readCtx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
	block = buildProcedureBlock(selected, func(kbID, documentID string) (procedureDocument, error) {
		doc, err := readKBDocumentFn(readRC, request.AccountId, kbID, documentID)
		if err != nil {
			ctx.GetLogger().Warn("suggestions: unable to read procedure document", "kb_id", kbID, "document_id", documentID, "error", err)
			return procedureDocument{}, fmt.Errorf("suggestions: read procedure document: %w", err)
		}
		if doc == nil || doc.Content == nil {
			return procedureDocument{}, fmt.Errorf("suggestions: procedure document has no content")
		}
		result := procedureDocument{Title: doc.Title, Content: *doc.Content, ContentType: sniffContentType(*doc.Content)}
		if doc.ContentType != nil && *doc.ContentType != "" {
			result.ContentType = *doc.ContentType
		}
		return result, nil
	})
	if block != "" {
		ctx.GetLogger().Info("suggestions: procedure context applied", "documents", len(selected), "bytes", len(block))
	}
	return block
}
