package notification

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"nudgebee/runbook/common"
	"nudgebee/runbook/config"
	"nudgebee/runbook/services/security"
	"slices"

	"github.com/google/uuid"
)

// withActionToken attaches the optional X-ACTION-TOKEN to notifications-server
// calls when NOTIFICATION_SERVER_TOKEN is configured.
// notificationPeer names notifications-server in an error a user may read.
const notificationPeer = "notification service"

func withActionToken(headers map[string]string) map[string]string {
	if config.Config.NotificationServerToken != "" {
		headers["X-ACTION-TOKEN"] = config.Config.NotificationServerToken
	}
	return headers
}

func validatePlatform(platform string) error {
	validPlatforms := []string{"slack", "ms_teams", "google_chat"}
	if !slices.Contains(validPlatforms, platform) {
		return fmt.Errorf("unsupported platform %s", platform)
	}
	return nil
}

var webhookPlatforms = []string{"slack_webhook", "ms_teams_webhook", "google_chat_webhook"}

// IsWebhookPlatform reports whether platform is an incoming-webhook integration,
// whose channel is the integration id and which can't thread or carry buttons.
func IsWebhookPlatform(platform string) bool {
	return slices.Contains(webhookPlatforms, platform)
}

// Event types stamped on every IM notification so notification rules can
// select automation events individually. The rule source for all of them is
// SourceAutomation.
const (
	SourceAutomation = "automation"

	EventTaskCompleted     = "automation.task.completed"
	EventTaskFailed        = "automation.task.failed"
	EventTaskProgress      = "automation.task.progress"
	EventPRCreated         = "automation.pr.created"
	EventPRFailed          = "automation.pr.failed"
	EventApprovalRequested = "automation.approval.requested"

	// StatusSuppressed is notifications-server's reply when a rule dropped the
	// message; the request succeeded but nothing was posted.
	StatusSuppressed = "suppressed"
	// StatusFailed and StatusNotSent are its replies when nothing was posted
	// because the platform refused it or there was nowhere to send it; Reason
	// says which.
	StatusFailed  = "failed"
	StatusNotSent = "not_sent"
)

type SendImNotificationRequest struct {
	Platform  string `json:"platform" validate:"required"`
	Channel   string `json:"channel" validate:"required"`
	ThreadId  string `json:"thread_id"`
	TeamId    string `json:"team_id"`
	Body      string `json:"body"`
	AccountID string `json:"account_id" validate:"required"`
	// EventType is one of the Event* constants above.
	EventType  string         `json:"event_type" validate:"required,oneof=automation.task.completed automation.task.failed automation.task.progress automation.pr.created automation.pr.failed automation.approval.requested"`
	Parameters map[string]any `json:"parameters"`
}

type SendImNotificationResponse struct {
	Platform          string `json:"platform"`
	TeamId            string `json:"team_id"`
	ChannelId         string `json:"channel_id"`
	MessageTs         string `json:"message_ts"`
	Status            string `json:"status"`
	Reason            string `json:"reason"`
	RuleManagementURL string `json:"rule_management_url"`
	// Retryable is set on a failed result: whether sending again may work.
	Retryable *bool `json:"retryable"`
}

func SendNotification(ctx *security.RequestContext, request SendImNotificationRequest) (SendImNotificationResponse, error) {
	if IsWebhookPlatform(request.Platform) {
		if request.ThreadId != "" {
			return SendImNotificationResponse{}, fmt.Errorf("a %s can't reply in a thread; leave the message thread ID empty", PlatformName(request.Platform))
		}
	} else if err := validatePlatform(request.Platform); err != nil {
		return SendImNotificationResponse{}, err
	}

	if ctx.GetSecurityContext().GetTenantId() == "" {
		return SendImNotificationResponse{}, errors.New("notifications: tenantId is required")
	}

	if err := common.ValidateStruct(request); err != nil {
		return SendImNotificationResponse{}, err
	}

	headers := map[string]string{
		"tenant":       ctx.GetSecurityContext().GetTenantId(),
		"Content-Type": "application/json",
	}

	requestParams := map[string]any{
		"id": request.Channel,
	}
	if request.TeamId != "" {
		requestParams["team_id"] = request.TeamId
	}

	params := make(map[string]any)
	if request.Body != "" {
		params["message"] = request.Body
	}
	for k, v := range request.Parameters {
		params[k] = v
	}
	// The account id is what lets an account-scoped notification rule match.
	params["account_id"] = request.AccountID

	requestBody := map[string]any{
		"kind":       "notification",
		"type":       "generic",
		"tenant_id":  ctx.GetSecurityContext().GetTenantId(),
		"source":     SourceAutomation,
		"event_type": request.EventType,
		"parameters": params,
	}

	if request.ThreadId != "" {
		requestBody["thread"] = map[string]any{
			"platform":   request.Platform,
			"channel_id": request.Channel,
			"team_id":    request.TeamId,
			"message_ts": request.ThreadId,
		}
	} else {
		requestBody["channels"] = map[string]any{
			request.Platform: []map[string]any{
				requestParams,
			},
		}
	}

	resp, err := common.HttpPost(config.Config.NotificationServerUrl+"/api/messages/send", common.HttpWithHeaders(withActionToken(headers)), common.HttpWithJsonBody(requestBody))
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to send notifications", "error", err)
		return SendImNotificationResponse{}, errors.New("notifications: unable to send request")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to read body", "error", err)
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return SendImNotificationResponse{}, common.PeerResponseError(ctx.GetContext(), notificationPeer, resp.StatusCode, body)
	}

	responses := []SendImNotificationResponse{}
	err = json.Unmarshal(body, &responses)
	if err != nil {
		return SendImNotificationResponse{}, err
	}

	if len(responses) == 0 {
		return SendImNotificationResponse{}, errors.New("notifications: nothing was sent; the notifications service returned no result")
	}

	return responses[0], nil
}

// SendDirectMessageRequest represents a request to send a direct message to a user
type SendDirectMessageRequest struct {
	Platform  string `json:"platform" validate:"required"`
	UserID    string `json:"user_id" validate:"required"`
	Body      string `json:"body" validate:"required"`
	TeamID    string `json:"team_id"`
	AccountID string `json:"account_id" validate:"required"`
}

// SendDirectMessageResponse represents the response from sending a direct message
type SendDirectMessageResponse struct {
	Platform  string `json:"platform"`
	UserID    string `json:"user_id"`
	ChannelID string `json:"channel_id"`
	MessageTs string `json:"message_ts"`
}

// SendDirectMessage sends a direct message to a user
func SendDirectMessage(ctx *security.RequestContext, request SendDirectMessageRequest) (SendDirectMessageResponse, error) {
	if err := validatePlatform(request.Platform); err != nil {
		return SendDirectMessageResponse{}, err
	}
	if request.Platform == "ms_teams" {
		return SendDirectMessageResponse{}, errors.New("notifications: direct messages aren't supported for Microsoft Teams yet")
	}

	if ctx.GetSecurityContext().GetTenantId() == "" {
		return SendDirectMessageResponse{}, errors.New("notifications: tenantId is required")
	}

	if err := common.ValidateStruct(request); err != nil {
		return SendDirectMessageResponse{}, err
	}

	headers := map[string]string{
		"tenant":       ctx.GetSecurityContext().GetTenantId(),
		"Content-Type": "application/json",
	}

	requestBody := map[string]any{
		"platform": request.Platform,
		"user_id":  request.UserID,
		"text":     request.Body,
	}

	if request.TeamID != "" {
		requestBody["team_id"] = request.TeamID
	}

	resp, err := common.HttpPost(config.Config.NotificationServerUrl+"/api/users/send", common.HttpWithHeaders(withActionToken(headers)), common.HttpWithJsonBody(requestBody))
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to send direct message", "error", err)
		return SendDirectMessageResponse{}, errors.New("notifications: unable to send request")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to read body", "error", err)
		return SendDirectMessageResponse{}, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return SendDirectMessageResponse{}, common.PeerResponseError(ctx.GetContext(), notificationPeer, resp.StatusCode, body)
	}

	var response struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			UserID    string `json:"user_id"`
			ChannelID string `json:"channel_id"`
			MessageTs string `json:"message_ts"`
			Platform  string `json:"platform"`
		} `json:"data"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	err = json.Unmarshal(body, &response)
	if err != nil {
		return SendDirectMessageResponse{}, err
	}

	if !response.Success {
		return SendDirectMessageResponse{}, fmt.Errorf("notifications: %s", response.Error.Message)
	}

	return SendDirectMessageResponse{
		Platform:  response.Data.Platform,
		UserID:    response.Data.UserID,
		ChannelID: response.Data.ChannelID,
		MessageTs: response.Data.MessageTs,
	}, nil
}

type JoinChannelRequest struct {
	Platform  string `json:"platform" validate:"required"`
	ChannelID string `json:"channel_id" validate:"required"`
	AccountID string `json:"account_id" validate:"required"`
	TeamID    string `json:"team_id,omitempty"`
	Text      string `json:"text,omitempty"`
	// BindAccount permanently binds this channel to AccountID so future @mentions
	// skip the account picker. Opt-in — most join_channel callers don't want this.
	BindAccount bool `json:"bind_account,omitempty"`
	// BindSessionID keys the Redis session and, with BindAccount, the durable
	// conversation binding too. Pass {{ event.fingerprint }} to keep future
	// @mentions in the same investigation conversation. Empty falls back to a
	// generated UUID for Redis only — never forwarded as bind_session_id.
	BindSessionID string `json:"-"`
}

// GetThreadMessagesRequest represents a request to read thread messages
type GetThreadMessagesRequest struct {
	ChannelID string `json:"channel_id" validate:"required"`
	ThreadTs  string `json:"thread_ts" validate:"required"`
	TeamID    string `json:"team_id,omitempty"`
}

// ReactionInfo represents a reaction on a message
type ReactionInfo struct {
	Name  string   `json:"name"`
	Count int      `json:"count"`
	Users []string `json:"users"`
}

// UserInfo represents user information
type UserInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	RealName    string `json:"real_name,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	IsBot       bool   `json:"is_bot"`
}

// ThreadMessage represents a single message in a thread
type ThreadMessage struct {
	Ts         string         `json:"ts"`
	Text       string         `json:"text"`
	UserID     string         `json:"user_id,omitempty"`
	User       *UserInfo      `json:"user,omitempty"`
	Reactions  []ReactionInfo `json:"reactions"`
	IsParent   bool           `json:"is_parent"`
	ReplyCount int            `json:"reply_count,omitempty"`
}

// GetThreadMessagesResponse represents the response from reading thread messages
type GetThreadMessagesResponse struct {
	Success   bool            `json:"success"`
	ChannelID string          `json:"channel_id"`
	ThreadTs  string          `json:"thread_ts"`
	Messages  []ThreadMessage `json:"messages"`
	HasMore   bool            `json:"has_more"`
	Error     string          `json:"error,omitempty"`
}

// GetThreadMessages reads messages and reactions from a thread
func GetThreadMessages(ctx *security.RequestContext, request GetThreadMessagesRequest) (GetThreadMessagesResponse, error) {
	if ctx.GetSecurityContext().GetTenantId() == "" {
		return GetThreadMessagesResponse{}, errors.New("notifications: tenantId is required")
	}

	if err := common.ValidateStruct(request); err != nil {
		return GetThreadMessagesResponse{}, err
	}

	headers := map[string]string{
		"tenant":       ctx.GetSecurityContext().GetTenantId(),
		"Content-Type": "application/json",
	}

	requestBody := map[string]any{
		"tenant_id":  ctx.GetSecurityContext().GetTenantId(),
		"channel_id": request.ChannelID,
		"thread_ts":  request.ThreadTs,
	}

	if request.TeamID != "" {
		requestBody["team_id"] = request.TeamID
	}

	resp, err := common.HttpPost(config.Config.NotificationServerUrl+"/api/threads/messages", common.HttpWithHeaders(withActionToken(headers)), common.HttpWithJsonBody(requestBody))
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to get thread messages", "error", err)
		return GetThreadMessagesResponse{}, errors.New("notifications: unable to send request")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to read body", "error", err)
		return GetThreadMessagesResponse{}, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return GetThreadMessagesResponse{}, common.PeerResponseError(ctx.GetContext(), notificationPeer, resp.StatusCode, body)
	}

	var response GetThreadMessagesResponse
	err = json.Unmarshal(body, &response)
	if err != nil {
		return GetThreadMessagesResponse{}, err
	}

	return response, nil
}

// SendEmailRequest represents a request to send an email.
// Either Body or Template must be provided.
//
// Recipients acts as the To addresses. CC and BCC are optional. When CC or
// BCC is non-empty, the notifications-server sends a single combined message
// with To/Cc headers; BCC addresses receive the message but never appear in
// the sent message's headers.
type SendEmailRequest struct {
	Recipients     []string       `json:"recipients" validate:"required"`
	CC             []string       `json:"cc,omitempty"`
	BCC            []string       `json:"bcc,omitempty"`
	Subject        string         `json:"subject" validate:"required"`
	Body           string         `json:"body,omitempty"`
	BodyFormat     string         `json:"body_format,omitempty"`
	Template       string         `json:"template,omitempty"`
	TemplateParams map[string]any `json:"template_params,omitempty"`
	ReplyTo        string         `json:"reply_to,omitempty"`
}

// SendEmailResponse represents the response from sending an email
type SendEmailResponse struct {
	Success bool     `json:"success"`
	SentTo  []string `json:"sent_to,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// SendEmail sends an email to one or more recipients
func SendEmail(ctx *security.RequestContext, request SendEmailRequest) (SendEmailResponse, error) {
	if err := common.ValidateStruct(request); err != nil {
		return SendEmailResponse{Success: false, Error: err.Error()}, err
	}

	if len(request.Recipients) == 0 {
		return SendEmailResponse{Success: false, Error: "recipients is required"}, errors.New("notifications: recipients is required")
	}

	if request.Body == "" && request.Template == "" {
		return SendEmailResponse{Success: false, Error: "body or template is required"}, errors.New("notifications: body or template is required")
	}

	headers := map[string]string{
		"Content-Type": "application/json",
	}

	// Add tenant header if available
	if ctx.GetSecurityContext().GetTenantId() != "" {
		headers["tenant"] = ctx.GetSecurityContext().GetTenantId()
	}

	requestBody := map[string]any{
		"recipients": request.Recipients,
		"subject":    request.Subject,
	}

	if len(request.CC) > 0 {
		requestBody["cc"] = request.CC
	}

	if len(request.BCC) > 0 {
		requestBody["bcc"] = request.BCC
	}

	if request.Body != "" {
		requestBody["body"] = request.Body
	}

	if request.BodyFormat != "" {
		requestBody["body_format"] = request.BodyFormat
	}

	if request.Template != "" {
		requestBody["template"] = request.Template
	}

	if request.TemplateParams != nil {
		requestBody["template_params"] = request.TemplateParams
	}

	if request.ReplyTo != "" {
		requestBody["reply_to"] = request.ReplyTo
	}

	resp, err := common.HttpPost(config.Config.NotificationServerUrl+"/api/emails/send", common.HttpWithHeaders(withActionToken(headers)), common.HttpWithJsonBody(requestBody))
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to send email", "error", err)
		return SendEmailResponse{Success: false, Error: "unable to send request"}, errors.New("notifications: unable to send email")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to read body", "error", err)
		return SendEmailResponse{Success: false, Error: "unable to read response"}, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return SendEmailResponse{Success: false, Error: "the notification service could not send the email"}, common.PeerResponseError(ctx.GetContext(), notificationPeer, resp.StatusCode, body)
	}

	var response SendEmailResponse
	err = json.Unmarshal(body, &response)
	if err != nil {
		return SendEmailResponse{Success: false, Error: "unable to parse response"}, err
	}

	// A 200 with success=false shouldn't be silently treated as a success;
	// surface it as an error so the automation step fails instead of
	// reporting every recipient as sent.
	if !response.Success {
		errMsg := response.Error
		if errMsg == "" {
			errMsg = "unknown error"
		}
		return response, fmt.Errorf("notifications: unable to send email - %s", errMsg)
	}

	return response, nil
}

// AddReactionRequest represents a request to add a reaction to a message
type AddReactionRequest struct {
	Platform  string `json:"platform" validate:"required"`
	ChannelID string `json:"channel_id" validate:"required"`
	MessageID string `json:"message_id" validate:"required"`
	Emoji     string `json:"emoji" validate:"required"`
	TeamID    string `json:"team_id,omitempty"`
}

// AddReactionResponse represents the response from adding a reaction
type AddReactionResponse struct {
	Success   bool   `json:"success"`
	Provider  string `json:"provider"`
	ChannelID string `json:"channel_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Reaction  string `json:"reaction,omitempty"`
	Error     string `json:"error,omitempty"`
}

// AddReaction adds a reaction to a message on any supported platform
func AddReaction(ctx *security.RequestContext, request AddReactionRequest) (AddReactionResponse, error) {
	if err := validatePlatform(request.Platform); err != nil {
		return AddReactionResponse{Success: false, Error: err.Error()}, err
	}
	if request.Platform == "ms_teams" {
		err := errors.New("notifications: adding reactions isn't supported for Microsoft Teams")
		return AddReactionResponse{Success: false, Error: err.Error()}, err
	}

	if ctx.GetSecurityContext().GetTenantId() == "" {
		return AddReactionResponse{Success: false, Error: "tenantId is required"}, errors.New("notifications: tenantId is required")
	}

	if err := common.ValidateStruct(request); err != nil {
		return AddReactionResponse{Success: false, Error: err.Error()}, err
	}

	headers := map[string]string{
		"tenant":       ctx.GetSecurityContext().GetTenantId(),
		"Content-Type": "application/json",
	}

	requestBody := map[string]any{
		"platform":   request.Platform,
		"tenant_id":  ctx.GetSecurityContext().GetTenantId(),
		"channel_id": request.ChannelID,
		"message_id": request.MessageID,
		"emoji":      request.Emoji,
	}

	if request.TeamID != "" {
		requestBody["team_id"] = request.TeamID
	}

	resp, err := common.HttpPost(config.Config.NotificationServerUrl+"/api/reactions/add", common.HttpWithHeaders(withActionToken(headers)), common.HttpWithJsonBody(requestBody))
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to add reaction", "error", err)
		return AddReactionResponse{Success: false, Error: "unable to send request"}, errors.New("notifications: unable to add reaction")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to read body", "error", err)
		return AddReactionResponse{Success: false, Error: "unable to read response"}, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return AddReactionResponse{Success: false, Error: "the notification service could not add the reaction"}, common.PeerResponseError(ctx.GetContext(), notificationPeer, resp.StatusCode, body)
	}

	var response AddReactionResponse
	err = json.Unmarshal(body, &response)
	if err != nil {
		return AddReactionResponse{Success: false, Error: "unable to parse response"}, err
	}

	return response, nil
}

func JoinChannel(ctx *security.RequestContext, request JoinChannelRequest) (map[string]any, error) {
	if err := validatePlatform(request.Platform); err != nil {
		return nil, err
	}

	if ctx.GetSecurityContext().GetTenantId() == "" {
		return nil, errors.New("notifications: tenantId is required")
	}

	if err := common.ValidateStruct(request); err != nil {
		return nil, err
	}

	headers := map[string]string{
		"tenant":       ctx.GetSecurityContext().GetTenantId(),
		"Content-Type": "application/json",
	}

	sessionID := request.BindSessionID
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	requestBody := map[string]any{
		"platform":     request.Platform,
		"account_id":   request.AccountID,
		"tenant_id":    ctx.GetSecurityContext().GetTenantId(),
		"channel_id":   request.ChannelID,
		"session_id":   sessionID,
		"bind_account": request.BindAccount,
	}
	if request.BindSessionID != "" {
		// Never the generated fallback above — lets notifications-server tell a
		// real conversation key apart from an opaque UUID.
		requestBody["bind_session_id"] = request.BindSessionID
	}

	if request.TeamID != "" {
		requestBody["team_id"] = request.TeamID
	}
	if request.Text != "" {
		requestBody["text"] = request.Text
	}

	resp, err := common.HttpPost(config.Config.NotificationServerUrl+"/api/channels/join", common.HttpWithHeaders(withActionToken(headers)), common.HttpWithJsonBody(requestBody))
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to join channel", "error", err)
		return nil, errors.New("notifications: unable to join channel request")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to read body", "error", err)
		return nil, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return nil, common.PeerResponseError(ctx.GetContext(), notificationPeer, resp.StatusCode, body)
	}

	var response map[string]any
	err = json.Unmarshal(body, &response)
	if err != nil {
		return nil, err
	}

	return response, nil
}

// CreateChannelRequest represents a find-or-create request for a channel/space.
type CreateChannelRequest struct {
	Platform    string `json:"platform" validate:"required"`
	Name        string `json:"name" validate:"required"`
	IsPrivate   bool   `json:"is_private,omitempty"`
	Description string `json:"description,omitempty"`
	TeamID      string `json:"team_id,omitempty"`
	AccountID   string `json:"account_id" validate:"required"`
}

// CreateChannelResponse represents the channel returned by the create endpoint.
type CreateChannelResponse struct {
	ChannelID string `json:"channel_id"`
	Name      string `json:"name"`
	TeamID    string `json:"team_id"`
	URL       string `json:"url"`
	Platform  string `json:"platform"`
	Created   bool   `json:"created"`
}

// CreateChannel find-or-creates a channel/space on the given platform via the
// notifications-server. Returns the existing channel when one with a matching
// name is found, otherwise the newly created one.
func CreateChannel(ctx *security.RequestContext, request CreateChannelRequest) (CreateChannelResponse, error) {
	if err := validatePlatform(request.Platform); err != nil {
		return CreateChannelResponse{}, err
	}

	if ctx.GetSecurityContext().GetTenantId() == "" {
		return CreateChannelResponse{}, errors.New("notifications: tenantId is required")
	}

	if err := common.ValidateStruct(request); err != nil {
		return CreateChannelResponse{}, err
	}

	if request.Platform == "ms_teams" {
		return CreateChannelResponse{}, errors.New("notifications: creating channels isn't supported for Microsoft Teams")
	}

	headers := map[string]string{
		"tenant":       ctx.GetSecurityContext().GetTenantId(),
		"Content-Type": "application/json",
	}

	requestBody := map[string]any{
		"platform":   request.Platform,
		"name":       request.Name,
		"is_private": request.IsPrivate,
		"account_id": request.AccountID,
	}
	if request.Description != "" {
		requestBody["description"] = request.Description
	}
	if request.TeamID != "" {
		requestBody["team_id"] = request.TeamID
	}

	resp, err := common.HttpPost(config.Config.NotificationServerUrl+"/api/channels/create", common.HttpWithHeaders(withActionToken(headers)), common.HttpWithJsonBody(requestBody))
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to create channel", "error", err)
		return CreateChannelResponse{}, errors.New("notifications: unable to create channel request")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to read body", "error", err)
		return CreateChannelResponse{}, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return CreateChannelResponse{}, common.PeerResponseError(ctx.GetContext(), notificationPeer, resp.StatusCode, body)
	}

	var response struct {
		Success bool                  `json:"success"`
		Created bool                  `json:"created"`
		Data    CreateChannelResponse `json:"data"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return CreateChannelResponse{}, err
	}

	result := response.Data
	result.Created = response.Created
	return result, nil
}

// AddChannelMembersRequest represents a request to add users to a channel/space.
type AddChannelMembersRequest struct {
	Platform  string   `json:"platform" validate:"required"`
	ChannelID string   `json:"channel_id" validate:"required"`
	UserIDs   []string `json:"user_ids" validate:"required"`
	TeamID    string   `json:"team_id,omitempty"`
	AccountID string   `json:"account_id" validate:"required"`
}

// AddMemberFailure describes a single user that could not be added.
type AddMemberFailure struct {
	UserID string `json:"user_id"`
	Error  string `json:"error"`
}

// AddChannelMembersResponse represents the per-user result of an add-members call.
type AddChannelMembersResponse struct {
	Platform       string             `json:"platform"`
	ChannelID      string             `json:"channel_id"`
	TeamID         string             `json:"team_id"`
	Added          []string           `json:"added"`
	AlreadyMembers []string           `json:"already_members"`
	Failed         []AddMemberFailure `json:"failed"`
}

// AddChannelMembers adds one or more users to a channel/space on the given
// platform via the notifications-server. Adding a user who is already a member
// is idempotent — such users are reported under AlreadyMembers, not Failed.
func AddChannelMembers(ctx *security.RequestContext, request AddChannelMembersRequest) (AddChannelMembersResponse, error) {
	if err := validatePlatform(request.Platform); err != nil {
		return AddChannelMembersResponse{}, err
	}

	if ctx.GetSecurityContext().GetTenantId() == "" {
		return AddChannelMembersResponse{}, errors.New("notifications: tenantId is required")
	}

	if err := common.ValidateStruct(request); err != nil {
		return AddChannelMembersResponse{}, err
	}

	if len(request.UserIDs) == 0 {
		return AddChannelMembersResponse{}, errors.New("notifications: at least one user is required")
	}

	if request.Platform == "ms_teams" {
		return AddChannelMembersResponse{}, errors.New("notifications: adding members isn't supported for Microsoft Teams")
	}

	headers := map[string]string{
		"tenant":       ctx.GetSecurityContext().GetTenantId(),
		"Content-Type": "application/json",
	}

	requestBody := map[string]any{
		"platform":   request.Platform,
		"channel_id": request.ChannelID,
		"user_ids":   request.UserIDs,
	}
	if request.TeamID != "" {
		requestBody["team_id"] = request.TeamID
	}

	resp, err := common.HttpPost(config.Config.NotificationServerUrl+"/api/channels/members/add", common.HttpWithHeaders(withActionToken(headers)), common.HttpWithJsonBody(requestBody))
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to add members", "error", err)
		return AddChannelMembersResponse{}, errors.New("notifications: unable to add members request")
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to read body", "error", err)
		return AddChannelMembersResponse{}, err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return AddChannelMembersResponse{}, common.PeerResponseError(ctx.GetContext(), notificationPeer, resp.StatusCode, body)
	}

	var response struct {
		Success bool                      `json:"success"`
		Data    AddChannelMembersResponse `json:"data"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return AddChannelMembersResponse{}, err
	}

	// A 200 with success=false shouldn't be silently treated as a success with
	// empty data; surface it as an error so structured failures propagate.
	if !response.Success {
		return AddChannelMembersResponse{}, errors.New("notifications: unable to add members")
	}

	return response.Data, nil
}
