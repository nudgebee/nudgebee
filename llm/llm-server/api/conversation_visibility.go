package api

import (
	"errors"
	"log/slog"
	"net/http"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/security"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// errConversationVisibilityCheck is what a caller sees when the check itself
// fails: the request is still refused, without the database error.
var errConversationVisibilityCheck = errors.New("unable to check access to this conversation")

// refuseHiddenConversation answers a write on a conversation sc may not see with
// the same 403 as an account mismatch, and reports whether it did. The check sits
// here, per handler, rather than in core: event and remediation runs reach core
// with a person's context on a system conversation and must not be refused.
func refuseHiddenConversation(c *gin.Context, sc *security.SecurityContext, conversationId string) bool {
	visible, err := core.ConversationVisibleTo(sc, conversationId)
	if err != nil {
		slog.Error("api: unable to check conversation visibility", "error", err, "conversation_id", conversationId)
		c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{errConversationVisibilityCheck}))
		return true
	}
	if !visible {
		c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
		return true
	}
	return false
}

// refuseHiddenSession is refuseHiddenConversation for a handler that continues
// the session's conversation without resolving it first.
func refuseHiddenSession(c *gin.Context, sc *security.SecurityContext, accountId, sessionId string) bool {
	if core.ConversationVisibilityFor(sc) == nil {
		return false
	}
	conversation, err := core.GetConversationDao().GetConversationBySession(accountId, sessionId)
	if err != nil {
		slog.Error("api: unable to load conversation for visibility check", "error", err, "session_id", sessionId)
		c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{errConversationVisibilityCheck}))
		return true
	}
	return conversation.ID != uuid.Nil && refuseHiddenConversation(c, sc, conversation.ID.String())
}

// refuseHiddenReference is for a handler whose request may name a conversation,
// a session, both or neither: a new conversation names neither that exists, and
// the query handlers use one id as both.
func refuseHiddenReference(c *gin.Context, sc *security.SecurityContext, accountId, conversationId, sessionId string) bool {
	if uuid.Validate(conversationId) == nil && refuseHiddenConversation(c, sc, conversationId) {
		return true
	}
	return sessionId != "" && refuseHiddenSession(c, sc, accountId, sessionId)
}

// sessionsVisible reports whether sc may see the conversation of every session.
// A session with no conversation hides nothing.
func sessionsVisible(sc *security.SecurityContext, accountId string, sessionIds []string) (bool, error) {
	if core.ConversationVisibilityFor(sc) == nil {
		return true, nil
	}
	dao := core.GetConversationDao()
	if dao == nil {
		return false, errors.New("conversation dao is not initialized")
	}
	for _, sessionId := range sessionIds {
		conversation, err := dao.GetConversationBySession(accountId, sessionId)
		if err != nil {
			return false, err
		}
		if conversation.ID == uuid.Nil {
			continue
		}
		visible, err := core.ConversationVisibleTo(sc, conversation.ID.String())
		if err != nil || !visible {
			return false, err
		}
	}
	return true, nil
}

// answerHiddenSessions is for a read keyed by an event rather than a
// conversation: when one of the sessions' conversations is hidden from sc it
// answers with notFound, the handler's answer for a wrong id, and reports that
// it answered.
func answerHiddenSessions(c *gin.Context, sc *security.SecurityContext, accountId string, sessionIds []string, notFound func()) bool {
	visible, err := sessionsVisible(sc, accountId, sessionIds)
	if err != nil {
		slog.Error("api: unable to check event conversation visibility", "error", err, "account_id", accountId)
		c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{errConversationVisibilityCheck}))
		return true
	}
	if !visible {
		notFound()
		return true
	}
	return false
}

// visibleReferences keeps the references of the conversations sc may see.
func visibleReferences(sc *security.SecurityContext, references []core.ConversationReference) ([]core.ConversationReference, error) {
	if core.ConversationVisibilityFor(sc) == nil {
		return references, nil
	}
	visible := map[string]bool{}
	kept := make([]core.ConversationReference, 0, len(references))
	for _, ref := range references {
		seen, checked := visible[ref.ConversationID]
		if !checked {
			var err error
			if seen, err = core.ConversationVisibleTo(sc, ref.ConversationID); err != nil {
				return nil, err
			}
			visible[ref.ConversationID] = seen
		}
		if seen {
			kept = append(kept, ref)
		}
	}
	return kept, nil
}
