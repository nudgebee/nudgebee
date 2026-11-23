package tools

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"nudgebee/llm/knowledge"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
)

// The existing JSON save API buffers each body. Bound concurrent materialization.
var knowledgeSaveSlots = make(chan struct{}, 2)

// headBuffer keeps the first limit bytes written to it and discards the rest.
type headBuffer struct {
	strings.Builder
	limit int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room > 0 {
		b.Builder.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// expiredKnowledgeHandle tells the model how to recover a handle the cache no
// longer holds: the document's title sits next to the handle in the earlier
// search result, so one search by that title issues a fresh handle.
const expiredKnowledgeHandle = "knowledge handle %s has expired (handles last 30 minutes after the search that listed them). Call search_skills with the document's title or topic from that earlier result to get a fresh handle, then load_skills with it"

func knowledgeFailure(err error) (core.NBToolResponse, error) {
	return core.NBToolResponse{Status: core.NBToolResponseStatusError, Type: core.NBToolResponseTypeText, Data: fmt.Sprintf("Knowledge read failed: %s. No complete document was loaded.", common.TruncateHead(err.Error(), 1024))}, nil
}

func (m LoadSkillsTool) callWorkspaceKnowledge(ctx core.NbToolContext, input core.NBToolCallRequest, name string) (core.NBToolResponse, error) {
	names := m.parseSkillNames(name)
	if len(names) != 1 {
		return knowledgeFailure(fmt.Errorf("select exactly one skill name or candidate ID"))
	}
	name = names[0]
	keyword, start, startByte, err := parseKnowledgeReadArgs(input)
	if err != nil {
		return knowledgeFailure(err)
	}
	deadline, cancel := context.WithTimeout(ctx.Ctx.GetContext(), 90*time.Second)
	defer cancel()
	ctx.Ctx = security.NewRequestContext(deadline, ctx.Ctx.GetSecurityContext(), ctx.Ctx.GetLogger(), ctx.Ctx.GetTracer(), ctx.Ctx.GetMeter())
	c, found := knowledge.LoadKnowledgeCandidate(ctx.Ctx.GetContext(), ctx.AccountId, ctx.ConversationId, name)
	if strings.HasPrefix(name, "knowledge:") && !found {
		return knowledgeFailure(fmt.Errorf(expiredKnowledgeHandle, name))
	}
	if !found || c.KBID != "" {
		selected, kbType, err := knowledge.ResolveKnowledgeSelection(ctx.Ctx, ctx.AccountId, name, c.KBID)
		if err != nil {
			return knowledgeFailure(err)
		}
		if kbType == "integration" || kbType == knowledge.KnowledgeKindIndexedOnly {
			searchCtx, traceID := knowledge.WithRetrievalTraceID(deadline)
			// load_skills names a document but states no search intent, so the
			// turn's task prompt was being embedded. Prefer the model's own
			// keyword; else build from the subject. Falls back to ctx.Query.
			searchQuery := knowledge.BuildRetrievalQuery(keyword, ctx.QueryConfig, ctx.Query)
			if searchQuery == "" {
				searchQuery = ctx.Query
			}
			// A PDF was named exactly; its search only finds a handle into it, so
			// neither the reranker's cutoff nor the judge may drop the hit.
			search := knowledge.QueryRAGCollectionReranked
			if kbType == knowledge.KnowledgeKindIndexedOnly {
				search = knowledge.QueryRAGCollectionUnranked
			}
			docs := search(searchCtx, ctx.UserId, ctx.AccountId, searchQuery, ragKBModule, selected.Collection, ragSkillTopK, ctx.ConversationId, ctx.MessageId, "", false)
			if kbType == knowledge.KBTypeIntegration {
				docs = knowledge.JudgeKBResults(ctx.Ctx, ctx.AccountId, ctx.UserId, ctx.ConversationId, ctx.MessageId, searchQuery, docs, traceID)
			}
			var scoped knowledge.RAGSearchResults
			for _, doc := range docs {
				if collection, _ := doc.Metadata["collection"].(string); collection == selected.Collection {
					scoped = append(scoped, doc)
				}
			}
			// PDF chunks need their account-owned category before handles are cached.
			scoped = knowledge.ResolveManualKnowledge(ctx.Ctx, ctx.AccountId, scoped)
			menu, ids := cacheKnowledgeCandidates(ctx, scoped)
			if len(menu) == 0 {
				return knowledgeFailure(fmt.Errorf("no indexed documents found in this knowledge base"))
			}
			// A PDF is indexed as one document, so a single hit is that document:
			// read it whole through its handle instead of offering a menu of one.
			if kbType == knowledge.KnowledgeKindIndexedOnly && len(ids) == 1 {
				return m.callWorkspaceKnowledge(ctx, input, ids[0])
			}
			data := "Select an exact indexed document with load_skills:\n" + withSearchGuidance(menu, "\n")
			if note := searchSkillsOverflowNote(ragSkillUsable(scoped), false); note != "" {
				data += "\n" + note
			}
			return core.NBToolResponse{Status: core.NBToolResponseStatusSuccess, Type: core.NBToolResponseTypeText, Data: data}, nil
		}
		if c.FileSHA256 != "" && selected.Version != c.Version {
			return knowledgeFailure(fmt.Errorf("manual knowledge changed; select its name again"))
		}
		selected.Path, selected.FileSHA256, selected.ID = c.Path, c.FileSHA256, c.ID
		c = selected
	}
	if c.ID == "" {
		c.ID = knowledge.NewKnowledgeCandidateID(ctx.AccountId, ctx.ConversationId, ctx.MessageId, c.Collection+":"+c.KBID+":"+c.Version)
	}
	wm := workspace.NewWorkspaceManagerWithTimeout(90 * time.Second)
	if c.Path == "" {
		if err := materializeKnowledge(ctx, wm, &c); err != nil {
			return knowledgeFailure(err)
		}
	} else if c.KBID == "" {
		validation, err := knowledge.OpenKnowledgeDocument(deadline, ctx.AccountId, c, true)
		if err != nil {
			return knowledgeFailure(err)
		}
		_ = validation.Close()
	}
	if err := knowledge.StoreKnowledgeCandidate(ctx.AccountId, ctx.ConversationId, c); err != nil {
		return knowledgeFailure(err)
	}
	var reader io.ReadCloser
	if c.Path != "" {
		var err error
		reader, err = wm.ReadFileStream(ctx.Ctx, ctx.AccountId, ctx.ConversationId, c.Path)
		// A cached handle's Path may belong to a different run directory (or a
		// workspace pod that restarted since materialization). Re-materialize
		// into the current run scope before failing with a 404.
		if err != nil && isWorkspaceFileMissingError(err) && canRematerializeKnowledge(c) {
			c.Path = ""
			if matErr := materializeKnowledge(ctx, wm, &c); matErr != nil {
				return knowledgeFailure(matErr)
			}
			if storeErr := knowledge.StoreKnowledgeCandidate(ctx.AccountId, ctx.ConversationId, c); storeErr != nil {
				return knowledgeFailure(storeErr)
			}
			if c.Path != "" {
				reader, err = wm.ReadFileStream(ctx.Ctx, ctx.AccountId, ctx.ConversationId, c.Path)
			} else {
				reader, err = io.NopCloser(strings.NewReader(c.Content)), nil
			}
		}
		if err != nil {
			return knowledgeFailure(fmt.Errorf("workspace file unavailable; search and select again: %w", err))
		}
	} else {
		reader = io.NopCloser(strings.NewReader(c.Content))
	}
	defer func() { _ = reader.Close() }()
	// The panel shows the page itself, not this call's numbered read window.
	page := &headBuffer{limit: knowledge.MaxKnowledgeReferenceBytes}
	text, err := readKnowledgeLinesFromByte(io.TeeReader(reader, page), c.FileSHA256, keyword, start, startByte, c.Purpose)
	if err != nil {
		return knowledgeFailure(err)
	}
	refs := []core.NBToolResponseReference{knowledgeDocumentReference(c, strings.ToValidUTF8(page.String(), ""))}
	result := fmt.Sprintf("%s\nTitle: %s\nHandle: %s\nSize: %d bytes. Use load_skills with this handle and keyword or start_line for selective reads.\n%s", knowledge.KnowledgePurposeGuidance(c.Purpose), c.Title, c.ID, c.Bytes, text)
	if c.Path != "" {
		refs = append(refs, core.NBToolResponseReference{Text: c.Title, Url: c.Path, Type: "file", Query: c.ID, Description: knowledge.KnowledgePurposeGuidance(c.Purpose) + " Read through load_skills using " + c.ID})
		result = "Saved knowledge document to workspace: " + c.Path + "\nUse shell_execute on this exact path and bound both rows and width (e.g. grep -n -o for known text or sed -n for a line range, piped through head -n 20 and cut -c1-200). Avoid cat on large files. Use load_skills for hash-checked continuation.\n" + result
	}
	return core.NBToolResponse{Status: core.NBToolResponseStatusSuccess, Type: core.NBToolResponseTypeText, Data: result, References: refs}, nil
}

// parseKnowledgeReadArgs reads load_skills' paging arguments: keyword,
// start_line (from 1) and start_byte (not combinable with the other two).
func parseKnowledgeReadArgs(input core.NBToolCallRequest) (string, int, int64, error) {
	keyword, _ := input.Arguments["keyword"].(string)
	if len(keyword) > 256 {
		return "", 0, 0, fmt.Errorf("keyword exceeds 256 bytes")
	}
	_, hasKeyword := input.Arguments["keyword"]
	rawStartLine, hasStartLine := input.Arguments["start_line"]
	rawStartByte, hasStartByte := input.Arguments["start_byte"]
	if hasStartByte && (hasKeyword || hasStartLine) {
		return "", 0, 0, fmt.Errorf("start_byte cannot be combined with keyword or start_line")
	}
	start := 1
	if hasStartLine {
		value, err := strconv.Atoi(fmt.Sprint(rawStartLine))
		if err != nil || value < 1 {
			return "", 0, 0, fmt.Errorf("start_line must be a positive integer")
		}
		start = value
	}
	var startByte int64
	if hasStartByte {
		if value, ok := rawStartByte.(float64); ok {
			// Tool JSON numbers arrive as float64. Formatting large values can
			// produce exponent notation, which ParseInt would reject.
			if value < 0 || value > float64(knowledge.MaxKnowledgeDocumentBytes) || value != float64(int64(value)) {
				return "", 0, 0, fmt.Errorf("start_byte must be a non-negative integer within the document limit")
			}
			startByte = int64(value)
		} else {
			value, err := strconv.ParseInt(fmt.Sprint(rawStartByte), 10, 64)
			if err != nil || value < 0 || value > knowledge.MaxKnowledgeDocumentBytes {
				return "", 0, 0, fmt.Errorf("start_byte must be a non-negative integer within the document limit")
			}
			startByte = value
		}
	}
	return keyword, start, startByte, nil
}

func materializeKnowledge(ctx core.NbToolContext, wm workspace.WorkspaceManager, c *knowledge.KnowledgeCandidate) error {
	select {
	case knowledgeSaveSlots <- struct{}{}:
		defer func() { <-knowledgeSaveSlots }()
	case <-ctx.Ctx.GetContext().Done():
		return ctx.Ctx.GetContext().Err()
	}
	if c.Bytes > knowledge.MaxKnowledgeDocumentBytes {
		return fmt.Errorf("document exceeds the 32 MiB transfer limit")
	}
	if ctx.AccountId == "" || ctx.ConversationId == "" {
		return fmt.Errorf("account and conversation are required")
	}
	temp, err := os.CreateTemp("", "knowledge-*")
	if err != nil {
		return fmt.Errorf("create temporary knowledge file: %w", err)
	}
	defer func() { _ = temp.Close(); _ = os.Remove(temp.Name()) }()
	digest := sha256.New()
	out := io.MultiWriter(temp, digest)
	wholeDocument, wholeSHA256 := false, ""
	if c.KBID != "" {
		err = knowledge.WriteManualKnowledge(ctx.Ctx, ctx.AccountId, *c, out)
	} else {
		var source *knowledge.KnowledgeDocumentStream
		source, err = knowledge.OpenKnowledgeDocument(ctx.Ctx.GetContext(), ctx.AccountId, *c, false)
		if err == nil {
			var n int64
			n, err = io.Copy(out, io.LimitReader(source, knowledge.MaxKnowledgeDocumentBytes+1))
			_ = source.Close()
			if n > knowledge.MaxKnowledgeDocumentBytes {
				err = fmt.Errorf("document exceeds transfer limit")
			}
			if err == nil && n != source.Bytes {
				err = fmt.Errorf("incomplete indexed document")
			}
			// The handle described one chunk. Once the whole page arrives, the
			// size, and the hash the file is verified against, describe the page.
			if err == nil && source.Scope == knowledge.KnowledgeScopeDocument {
				wholeDocument, wholeSHA256 = true, source.SHA256
				c.Bytes = source.Bytes
			}
		}
	}
	if err != nil {
		return fmt.Errorf("materialize knowledge: %w", err)
	}
	c.FileSHA256 = hex.EncodeToString(digest.Sum(nil))
	expectedSHA256 := c.Version
	if wholeDocument {
		expectedSHA256 = wholeSHA256
	}
	if c.KBID == "" && c.FileSHA256 != expectedSHA256 {
		return fmt.Errorf("indexed document content version mismatch")
	}
	if _, err = temp.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind knowledge file: %w", err)
	}
	if c.Bytes <= knowledge.KnowledgeExcerptBytes {
		data, err := io.ReadAll(io.LimitReader(temp, knowledge.KnowledgeExcerptBytes+1))
		if err != nil {
			return fmt.Errorf("read small knowledge: %w", err)
		}
		c.Content = string(data)
		c.ExcerptOnly = false
		return nil
	}
	identity := sha256.Sum256([]byte(ctx.AccountId + "\x00" + ctx.ConversationId + "\x00" + c.Collection + "\x00" + c.DocumentID + "\x00" + c.FileSHA256))
	path := fmt.Sprintf("knowledge/%x.txt", identity)
	// A skill goes to its own folder, where copying the skill for its scripts
	// ("<skill>/") writes the same SKILL.md: one copy, one place. Other
	// knowledge, and a skill whose name can't be a folder, keep the hashed path.
	if dir := skillDirName(c.Title); c.KBID != "" && skillDirNameRe.MatchString(dir) {
		path = "skills/" + dir + "/" + knowledge.SkillMarkdown
	}
	data, err := io.ReadAll(io.LimitReader(temp, knowledge.MaxKnowledgeDocumentBytes+1))
	if err != nil {
		return fmt.Errorf("read knowledge for workspace save: %w", err)
	}
	if int64(len(data)) != c.Bytes {
		return fmt.Errorf("knowledge content size changed")
	}
	savePath := workspace.ScopedPath(ctx.Ctx.GetContext(), path)
	_, err = wm.CallAPIOrLazyCreate(ctx.Ctx, ctx.AccountId, "POST", "/api/v1/files/save", nil, map[string]string{"path": savePath, "conversation_id": ctx.ConversationId, "content": string(data)})
	if err != nil {
		return fmt.Errorf("save knowledge workspace file: %w", err)
	}
	c.Path = path
	c.Content = ""
	return nil
}

func isWorkspaceFileMissingError(err error) bool {
	if err == nil {
		return false
	}
	if k8serrors.IsNotFound(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "status 404") ||
		strings.Contains(msg, "404:") ||
		strings.Contains(msg, "404 not found") ||
		strings.Contains(msg, "file not found") ||
		strings.Contains(msg, "the server could not find the requested resource") ||
		(strings.Contains(msg, "failed to get pod info") && strings.Contains(msg, "not found"))
}

func canRematerializeKnowledge(c knowledge.KnowledgeCandidate) bool {
	return c.KBID != "" || (c.Collection != "" && c.DocumentID != "")
}

// Scan to EOF to verify integrity before releasing excerpts. Memory and output
// are bounded independently of the document, including when the answer is last.
func readKnowledgeLines(source io.Reader, version, keyword string, start int) (string, error) {
	return readKnowledgeLinesForPurpose(source, version, keyword, start, knowledge.KnowledgePurposeReference)
}

func readKnowledgeLinesForPurpose(source io.Reader, version, keyword string, start int, purpose knowledge.KnowledgeContentPurpose) (string, error) {
	return readKnowledgeLinesFromByte(source, version, keyword, start, 0, purpose)
}

const minKnowledgeReadBytes = 1024

func readKnowledgeLinesFromByte(source io.Reader, version, keyword string, start int, startByte int64, purpose knowledge.KnowledgeContentPurpose) (string, error) {
	// Below the 128-byte reserve for the footer every read would come back empty.
	readBytes := max(config.Config.LlmServerKnowledgeReadBytes, minKnowledgeReadBytes)
	digest := sha256.New()
	limited := &io.LimitedReader{R: source, N: knowledge.MaxKnowledgeDocumentBytes + 1}
	reader := bufio.NewReaderSize(io.TeeReader(limited, digest), 32*1024)
	var output strings.Builder
	line, matches := 1, 0
	matcher := regexp.MustCompile("(?i)" + regexp.QuoteMeta(keyword))
	truncated := false
	tail := ""
	var scanned, nextByte int64
	continuation := false
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(fragment) > 0 {
			fragmentStart := scanned
			scanned += int64(len(fragment))
			text := string(fragment)
			search := tail + text
			location := matcher.FindStringIndex(search)
			matching := keyword == "" || location != nil
			if line >= start && matching && scanned > startByte {
				effectiveStart := fragmentStart
				if startByte > fragmentStart {
					effectiveStart = startByte
					text = text[int(startByte-fragmentStart):]
				}
				if (matches >= 100 && (purpose != knowledge.KnowledgePurposeProcedure || keyword != "")) || output.Len() >= readBytes-128 {
					truncated = true
					if keyword == "" && !continuation {
						nextByte, continuation = effectiveStart, true
					}
				} else {
					// Include a boundary-spanning match without retaining the whole line.
					if keyword != "" {
						if location != nil {
							text = strings.ToValidUTF8(search[max(0, location[0]-120):], "")
						}
					}
					prefix := fmt.Sprintf("%d: ", line)
					available := readBytes - 128 - output.Len() - len(prefix)
					if len(text) > available {
						text = common.TruncateHead(text, available)
						truncated = true
						if keyword == "" && !continuation {
							nextByte, continuation = effectiveStart+int64(len(text)), true
						}
					}
					output.WriteString(prefix)
					output.WriteString(strings.ToValidUTF8(strings.TrimSuffix(text, "\n"), ""))
					output.WriteByte('\n')
					matches++
				}
			}
			if err == bufio.ErrBufferFull {
				tail = string(fragment[max(0, len(fragment)-256):])
			} else {
				tail = ""
				line++
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil && err != bufio.ErrBufferFull {
			return "", fmt.Errorf("knowledge line read failed: %w", err)
		}
	}

	if limited.N == 0 {
		return "", fmt.Errorf("knowledge read exceeds transfer limit")
	}
	if hex.EncodeToString(digest.Sum(nil)) != version {
		return "", fmt.Errorf("workspace document changed or is incomplete; search and select again")
	}
	if output.Len() == 0 {
		return "No matching lines found in this indexed document.", nil
	}
	if truncated {
		if continuation {
			fmt.Fprintf(&output, "\n[Read output limited. Continue this document with start_byte=%d; unread content remains.]\n", nextByte)
		} else {
			fmt.Fprintf(&output, "\n[Read output limited. Refine keyword or use start_line after the last shown line.]\n")
		}
	}
	return output.String(), nil
}

// knowledgeDocumentReference is the reference recorded when a retrieved knowledge document is read.
// It carries the document's identity so the document can be read again after the turn-scoped
// handle that loaded it has expired.
func knowledgeDocumentReference(c knowledge.KnowledgeCandidate, snippet string) core.NBToolResponseReference {
	kbID, documentID := c.SourceKBID, c.DocumentID
	if kbID == "" && c.KBID != "" {
		// A manual knowledge base is its own document.
		kbID, documentID = c.KBID, c.KBID
	}
	return core.NBToolResponseReference{
		Text:        c.Title,
		Url:         c.ReferenceID,
		Type:        "knowledge_base",
		Description: knowledge.KnowledgePurposeGuidance(c.Purpose),
		Snippet:     snippet,
		KBID:        kbID,
		DocumentID:  documentID,
		Purpose:     string(c.Purpose),
		Handle:      c.ID,
		SourceUrl:   c.URL,
	}
}
