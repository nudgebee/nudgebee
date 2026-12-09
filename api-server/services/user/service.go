package user

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"nudgebee/services/audit"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/localagent"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// TokenPrefix is prepended to every newly minted Personal Access Token
// (provider_type='credentials', provider='token'). Tokens created before this
// prefix existed are raw hex and keep working — validation and the sha256
// lookup operate on the exact presented string, whatever its format.
const TokenPrefix = "sk-nb-"

// GatewayTokenPrefix marks an AI Gateway key. A distinct prefix lets the gateway tell a
// gateway key from a platform key before hashing, and lets secret scanners label a leak
// with the blast radius it actually has. Both hashes cover the whole prefixed string.
const GatewayTokenPrefix = "sk-nb-gw-"

// TokenRandomBytes is the length of the random part of a minted token, before hex
// encoding (which doubles it to len*2 characters). It's bounded by bcrypt's hard 72-byte
// input limit: HashPassword hashes the WHOLE prefixed token, so prefix + hex-encoded
// random must stay at or under 72 bytes for every prefix in use. At 28, the longest
// prefix (GatewayTokenPrefix, 9 bytes) + 56 hex chars = 65 bytes, with headroom for a
// future prefix. See TestLongestTokenFitsBcryptLimit, which guards this bound.
const TokenRandomBytes = 28

// ErrBeeAccount refuses a sign-in, invitation, onboarding or credential for a bee
// account: a bee acts only through the runs it is given, never as a logged-in user.
var ErrBeeAccount = common.ErrorUnauthorized("a bee account cannot sign in, be invited or hold credentials")

// createOrGetUser inserts a person or returns the existing user if username conflicts.
// Returns the user model and whether it was newly created. An existing bee is refused,
// so invitations and onboarding never reach a bee account.
func createOrGetUser(dbms *database.DatabaseManager, displayName, status, username string, createdBy *string) (models.User, bool, error) {
	var user models.User
	err := dbms.Db.QueryRowx(
		`INSERT INTO users (display_name, status, username, created_by, updated_by)
		VALUES ($1, $2, $3, $4, $4)
		ON CONFLICT ON CONSTRAINT users_username_key DO NOTHING
		RETURNING id, username, display_name, status, kind, created_at, updated_at, created_by, updated_by`,
		displayName, status, username, createdBy,
	).StructScan(&user)
	if err == sql.ErrNoRows {
		// User already exists, fetch it
		err = dbms.Db.QueryRowx(
			`SELECT id, username, display_name, status, kind FROM users WHERE username = $1`, username,
		).StructScan(&user)
		if err != nil {
			return models.User{}, false, err
		}
		if user.Kind == models.UserKindBee {
			return models.User{}, false, ErrBeeAccount
		}
		return user, false, nil
	}
	if err != nil {
		return models.User{}, false, err
	}
	return user, true, nil
}

// refuseBee returns ErrBeeAccount when userId is a bee account.
func refuseBee(dbms *database.DatabaseManager, userId string) error {
	var kind string
	if err := dbms.Db.Get(&kind, `SELECT kind FROM users WHERE id = $1`, userId); err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	if kind == models.UserKindBee {
		return ErrBeeAccount
	}
	return nil
}

// createUserTenant creates a tenant_users association, ignoring if already exists.
func createUserTenant(dbms *database.DatabaseManager, userId, tenantId string, createdBy *string) error {
	_, err := dbms.Db.Exec(
		`INSERT INTO tenant_users ("user", tenant, created_by, updated_by) VALUES ($1, $2, $3, $3)
		ON CONFLICT ON CONSTRAINT tenant_users_tenant_user_key DO NOTHING`,
		userId, tenantId, createdBy,
	)
	return err
}

// createUserRole creates a user role, ignoring if already exists.
func createUserRole(dbms *database.DatabaseManager, userId, role, entityType, entityId string, createdBy *string, tenantId string) error {
	_, err := dbms.Db.Exec(
		`INSERT INTO user_roles (entity_type, role, entity_id, user_id, created_by, tenant_id)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT ON CONSTRAINT user_roles_role_user_id_entity_type_entity_id_key DO NOTHING`,
		entityType, role, entityId, userId, createdBy, tenantId,
	)
	return err
}

// formatRoleLabel renders a tenant role for display in the invitation email.
// Mirrors app/src/utils/common.ts formatUserRoleName — keep both in sync.
func formatRoleLabel(role string) string {
	switch role {
	case security.AUTH_TENANT_ADMIN_ROLE:
		return "Admin"
	case security.AUTH_TENANT_READ_ADMIN_ROLE:
		return "ReadOnly Admin"
	default:
		return "Member"
	}
}

// sendTenantInvitationEmail sends an invitation email and sets the invited tenant
// as the user's default. Replaces the RPC user_tenant_onboard_email event trigger.
func sendTenantInvitationEmail(ctx *security.RequestContext, userId, tenantId, role string) {
	// Detach from HTTP request context so this goroutine survives after the response is sent
	ctx = security.NewRequestContext(context.WithoutCancel(ctx.GetContext()), ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())

	userObj, err := GetUserById(ctx, userId)
	if err != nil {
		ctx.GetLogger().Error("invitation: user not found", "error", err, "user_id", userId)
		return
	}
	tenantObj, err := tenant.GetTenant(ctx, tenantId)
	if err != nil {
		ctx.GetLogger().Error("invitation: tenant not found", "error", err, "tenant_id", tenantId)
		return
	}

	// Set the newly invited tenant as the user's default so they land on it after login
	manager, dbErr := database.GetDatabaseManager(database.Metastore)
	if dbErr != nil {
		ctx.GetLogger().Error("invitation: error getting database manager", "error", dbErr)
	} else {
		tx, txErr := manager.Db.Beginx()
		if txErr != nil {
			ctx.GetLogger().Error("invitation: error starting transaction", "error", txErr)
		} else {
			if _, err := tx.Exec(`UPDATE tenant_users SET is_default = false WHERE tenant != $1 AND "user" = $2`, tenantObj.Id, userObj.Id); err != nil {
				database.LogRollback(tx, ctx.GetLogger())
				ctx.GetLogger().Error("invitation: error clearing default tenant", "error", err)
				return
			}
			if _, err := tx.Exec(`UPDATE tenant_users SET is_default = true WHERE tenant = $1 AND "user" = $2`, tenantObj.Id, userObj.Id); err != nil {
				database.LogRollback(tx, ctx.GetLogger())
				ctx.GetLogger().Error("invitation: error setting default tenant", "error", err)
				return
			}
			if err := tx.Commit(); err != nil {
				ctx.GetLogger().Error("invitation: error committing default tenant update", "error", err)
			}
		}
	}

	// Tenant-targeted invite link so an already-logged-in user lands on the
	// invited tenant rather than whichever tenant their session is currently on.
	// The frontend /accept-invite page reads ?tenant=<name> and switches the
	// active tenant. We key on the tenant name (the app's client-facing
	// identifier; tenant ids are never exposed in URLs) and encode spaces as
	// %20 so Next's query parser round-trips names with spaces/special chars.
	inviteLink := fmt.Sprintf("%s/accept-invite?tenant=%s",
		strings.TrimRight(config.Config.BaseUrl, "/"),
		strings.ReplaceAll(url.QueryEscape(tenantObj.Name), "+", "%20"))

	inviterName := ctx.GetSecurityContext().GetDisplayName()
	roleLabel := formatRoleLabel(role)

	subject := fmt.Sprintf("You were added to %s on %s", tenantObj.Name, config.Config.BrandingName)
	if inviterName != "" {
		subject = fmt.Sprintf("%s added you to %s on %s", inviterName, tenantObj.Name, config.Config.BrandingName)
	}

	message := map[string]any{
		"kind":      "email",
		"email":     []string{userObj.Username},
		"subject":   subject,
		"tenant_id": tenantObj.Id,
		"type":      "invite",
		"parameters": map[string]any{
			"inviter_name":  inviterName,
			"invitee_email": userObj.Username,
			"role":          roleLabel,
			"texts": map[string]any{
				"organization": map[string]any{
					"id":   tenantObj.Id,
					"name": tenantObj.Name,
				},
			},
			"links": map[string]any{
				"login_button": inviteLink,
			},
		},
	}
	if pubErr := common.MqPublish(config.Config.RabbitMqNotificationsExchange, config.Config.RabbitMqNotificationsQueue, message, common.MqPublishWithContext(ctx.GetContext())); pubErr != nil {
		ctx.GetLogger().Error("invitation: error publishing message to queue", "error", pubErr)
	}
}

func CreateUser(context *security.RequestContext, userRequest UserCreateRequest) (UserCreateResponse, error) {
	err := common.ValidateStruct(userRequest)
	if err != nil {
		return UserCreateResponse{}, err
	}

	if !context.GetSecurityContext().IsSuperAdmin() {
		if context.GetSecurityContext().GetUserId() == "" {
			return UserCreateResponse{}, fmt.Errorf("unauthorized")
		}

		if context.GetSecurityContext().GetTenantId() == "" {
			return UserCreateResponse{}, fmt.Errorf("unauthorized")
		}

		// This handler had no role gate of its own — actions.yaml restricted the
		// action to tenant_admin, so the gateway was the only check. A users:Write
		// custom grant now also reaches it, which makes the gate load-bearing:
		// without it any grant holder could create a user, and `role` below writes
		// user_roles, so they could mint a tenant_admin.
		//
		// Every authorization decision is made here, before the first write: a
		// users:Write holder may create a user and add them to this tenant, but
		// any tenant role in `role` (tenant_admin, tenant_admin_readonly — the
		// only roles IsValidTenantRole admits, both tenant-wide privilege) needs a
		// real tenant admin.
		if !canAdministerUsers(context.GetSecurityContext()) {
			return UserCreateResponse{}, common.ErrorUnauthorized("Not Allowed")
		}
		if userRequest.Role != "" && !mayAssignTenantRole(context.GetSecurityContext()) {
			return UserCreateResponse{}, common.ErrorUnauthorized("Assigning a tenant role requires a tenant admin")
		}
	}

	if !common.IsValidUserEmail(userRequest.Username) {
		return UserCreateResponse{}, fmt.Errorf("user: not a valid username")
	}

	displayName := userRequest.Firstname
	if userRequest.Lastname != "" {
		displayName = userRequest.Firstname + " " + userRequest.Lastname
	}

	role := userRequest.Role
	if role != "" && !security.IsValidTenantRole(role) {
		return UserCreateResponse{}, fmt.Errorf("user: not a valid Role")
	}

	context.GetLogger().Info("CreateUser", "username", userRequest.Username, "displayName", displayName)
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserCreateResponse{}, err
	}

	var createdBy *string
	if context.GetSecurityContext().GetUserId() != "" {
		uid := context.GetSecurityContext().GetUserId()
		createdBy = &uid
	}

	userModel, isNew, err := createOrGetUser(dbms, displayName, "inactive", userRequest.Username, createdBy)
	if err != nil {
		return UserCreateResponse{}, err
	}
	if !isNew {
		context.GetLogger().Info("user already exists", "username", userRequest.Username)
	} else {
		audit.LogChange(context, audit.ChangeInput{
			EventCategory: audit.EventCategoryUser,
			EventType:     audit.EventTypeUserCreate,
			EventAction:   audit.EventActionCreate,
			TargetID:      userModel.Id,
			TableName:     "users",
			NewData:       map[string]any{"id": userModel.Id, "username": userRequest.Username, "display_name": displayName, "status": "inactive"},
		})
	}
	context.GetLogger().Info("CreateUserResponse", "userId", userModel.Id)

	var userTenantId string
	if context.GetSecurityContext().GetTenantId() != "" {
		context.GetLogger().Info("AssignUser to tenant", "userId", userModel.Id, "tenantId", context.GetSecurityContext().GetTenantId())
		err = createUserTenant(dbms, userModel.Id, context.GetSecurityContext().GetTenantId(), createdBy)
		if err != nil {
			return UserCreateResponse{}, err
		}
		audit.LogChange(context, audit.ChangeInput{
			EventCategory: audit.EventCategoryTenant,
			EventType:     audit.EventTypeTenantUserCreate,
			EventAction:   audit.EventActionCreate,
			TargetID:      userModel.Id,
			TableName:     "tenant_users",
			NewData:       map[string]any{"user": userModel.Id, "tenant": context.GetSecurityContext().GetTenantId()},
		})

		// assign role to user
		if role != "" {
			createdById := context.GetSecurityContext().GetUserId()
			err = createUserRole(dbms, userModel.Id, role, "tenant", context.GetSecurityContext().GetTenantId(), &createdById, context.GetSecurityContext().GetTenantId())
			context.GetLogger().Info("CreateUserRole", "userId", userModel.Id, "role", role)
			if err != nil {
				return UserCreateResponse{}, err
			}
			audit.LogChange(context, audit.ChangeInput{
				EventCategory: audit.EventCategoryRole,
				EventType:     audit.EventTypeRoleUserCreate,
				EventAction:   audit.EventActionCreate,
				TargetID:      userModel.Id,
				TableName:     "user_roles",
				NewData:       map[string]any{"user_id": userModel.Id, "role": role, "entity_type": "tenant", "entity_id": context.GetSecurityContext().GetTenantId()},
			})
		}
		userTenantId = context.GetSecurityContext().GetTenantId()

		// Send invitation email (replaces RPC user_tenant_onboard_email trigger)
		go sendTenantInvitationEmail(context, userModel.Id, userTenantId, role)
	} else if context.GetSecurityContext().IsSuperAdmin() && userRequest.Tenantname != "" {
		// create and assign user to new tenant
		resp, err := tenant.CreateTenant(context, tenant.TenantCreateRequest{
			TenantName: userRequest.Tenantname,
			UserId:     userModel.Id,
		})
		if err != nil {
			context.GetLogger().Error("Error creating tenant", "error", err)
		}
		userTenantId = resp.Id
	}

	return UserCreateResponse{
		Id:       userModel.Id,
		Status:   "Ok",
		Message:  "User created successfully",
		TenantId: userTenantId,
	}, nil

}

func DeleteUser(context *security.RequestContext, userId string) (UserDeleteResponse, error) {

	if userId == "" {
		return UserDeleteResponse{}, common.ErrorBadRequest("User id is required")
	}

	if context.GetSecurityContext().GetUserId() != "" && context.GetSecurityContext().GetTenantId() != "" {
		context.GetLogger().Info(fmt.Sprintf(`Deleting user %s by %s tenant %s`, userId, context.GetSecurityContext().GetUserId(), context.GetSecurityContext().GetTenantId()))
	} else if context.GetSecurityContext().IsSuperAdmin() {
		context.GetLogger().Info(fmt.Sprintf(`Deleting user %s by admin`, userId))
	} else {
		return UserDeleteResponse{}, common.ErrorUnauthorized("Unauthorized")
	}

	// remove all in single transaction
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserDeleteResponse{}, err
	}

	tx, err := databaseManager.Db.Begin()
	if err != nil {
		return UserDeleteResponse{}, err
	}

	context.GetLogger().Info("Deleting tenant user mapping", "delete_user", userId)
	_, err = tx.Exec("delete from tenant_users tu where tu.user = $1", userId)
	if err != nil {
		context.GetLogger().Error("Error deleting tenant_users", "error", err)
		err = tx.Rollback()
		if err != nil {
			context.GetLogger().Error("Error rolling back transaction", "error", err)
		}
		return UserDeleteResponse{}, err
	}

	context.GetLogger().Info("Deleting user auths", "delete_user", userId)
	_, err = tx.Exec("delete from user_auths ua where ua.user  = $1", userId)
	if err != nil {
		context.GetLogger().Error("Error deleting user_auths", "error", err)
		err = tx.Rollback()
		if err != nil {
			context.GetLogger().Error("Error rolling back transaction", "error", err)
		}
		return UserDeleteResponse{}, err
	}

	// The user's API keys take their AI Gateway access policies with them.
	if _, err := tx.Exec("delete from llm_gateway_access_policies where user_id = $1::uuid::text", userId); err != nil {
		context.GetLogger().Error("Error deleting llm_gateway_access_policies", "error", err)
		if rbErr := tx.Rollback(); rbErr != nil {
			context.GetLogger().Error("Error rolling back transaction", "error", rbErr)
		}
		return UserDeleteResponse{}, err
	}

	context.GetLogger().Info("Deleting user roles", "delete_user", userId)
	_, err = tx.Exec("delete from user_roles ur where ur.user_id = $1", userId)
	if err != nil {
		context.GetLogger().Error("Error deleting user_roles", "error", err)
		err = tx.Rollback()
		if err != nil {
			context.GetLogger().Error("Error rolling back transaction", "error", err)
		}
		return UserDeleteResponse{}, err
	}

	context.GetLogger().Info("Deleting user groups", "delete_user", userId)
	_, err = tx.Exec("delete from usergroup_users ugu where ugu.user  =  $1", userId)
	if err != nil {
		context.GetLogger().Error("Error deleting usergroup_users", "error", err)
		err = tx.Rollback()
		if err != nil {
			context.GetLogger().Error("Error rolling back transaction", "error", err)
		}
		return UserDeleteResponse{}, err
	}

	// review other mappings and move to another admin user

	err = tx.Commit()
	if err != nil {
		return UserDeleteResponse{}, err
	}

	// Audit cascade deletions and the user itself
	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryTenant,
		EventType:     audit.EventTypeTenantUserDelete,
		EventAction:   audit.EventActionDelete,
		TargetID:      userId,
		TableName:     "tenant_users",
		OldData:       map[string]any{"user": userId},
	})
	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryUser,
		EventType:     audit.EventTypeUserLoginDelete,
		EventAction:   audit.EventActionDelete,
		TargetID:      userId,
		TableName:     "user_auths",
		OldData:       map[string]any{"user": userId},
	})
	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryRole,
		EventType:     audit.EventTypeRoleUserDelete,
		EventAction:   audit.EventActionDelete,
		TargetID:      userId,
		TableName:     "user_roles",
		OldData:       map[string]any{"user_id": userId},
	})
	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryGroup,
		EventType:     audit.EventTypeGroupUserDelete,
		EventAction:   audit.EventActionDelete,
		TargetID:      userId,
		TableName:     "usergroup_users",
		OldData:       map[string]any{"user": userId},
	})
	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryUser,
		EventType:     audit.EventTypeUserDelete,
		EventAction:   audit.EventActionDelete,
		TargetID:      userId,
		TableName:     "users",
		OldData:       map[string]any{"id": userId},
	})

	return UserDeleteResponse{
		Id: userId,
	}, nil
}

func GetUserById(context *security.RequestContext, id string) (models.User, error) {
	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return models.User{}, err
	}
	row := manager.Db.QueryRowx("SELECT id, username, display_name, status, kind, created_at, updated_at, created_by, updated_by FROM users WHERE id = $1", id)
	if row.Err() != nil {
		return models.User{}, row.Err()
	}
	tenant := models.User{}
	err = row.StructScan(&tenant)
	if err != nil {
		return models.User{}, err
	}
	return tenant, nil
}

// GetUserByTenant returns the tenant's active people (report recipients); bees are left out.
func GetUserByTenant(context *security.RequestContext, tenantId string) ([]models.User, error) {
	users := []models.User{}
	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return users, err
	}
	rows, err := manager.Db.Queryx(`
        SELECT u.id, u.username, u.display_name, u.status, u.kind, u.created_at, u.updated_at, u.created_by, u.updated_by
        FROM users u
        WHERE u.status = 'active'
        AND u.kind = 'person'
        AND u.id IN (
            SELECT tu.user
            FROM tenant_users tu
            WHERE tu.tenant = $1
        )`, tenantId)
	if err != nil {
		context.GetLogger().Error("error getting users by tenant", "tenantId", tenantId, "error", err)
		return users, err
	}
	defer func() {
		err := rows.Close()
		if err != nil {
			context.GetLogger().Error("error closing rows", "error", err)
		}
	}()

	for rows.Next() {
		u := models.User{}
		err = rows.StructScan(&u)
		if err != nil {
			context.GetLogger().Error("error scanning user row", "tenantId", tenantId, "error", err)
			return users, err
		}
		users = append(users, u)
	}
	return users, nil
}

// loadLimitCeilings returns the tenant/user ceiling rows an owner's limits must not
// exceed: rows with no key and no model, at tenant scope (”) or this user's scope.
func loadLimitCeilings(databaseManager *database.DatabaseManager, tenantId, userId string) ([]TokenLimit, error) {
	var ceilings []TokenLimit
	err := databaseManager.Db.Select(&ceilings,
		`SELECT metric, period, limit_value AS value, '' AS model
		   FROM llm_gateway_rate_limits
		  WHERE tenant_id = $1 AND api_key_id = '' AND model = '' AND enabled = true
		    AND (user_id = '' OR user_id = $2)`,
		tenantId, userId)
	return ceilings, err
}

func CreateUserAuthToken(context *security.RequestContext, tokenCreateRequest UserTokenCreateRequest) (UserTokenCreateResponse, error) {
	// validate if user has access to tenant, user is active
	if context.GetSecurityContext().GetUserId() == "" || context.GetSecurityContext().GetTenantId() == "" {
		return UserTokenCreateResponse{}, common.ErrorUnauthorized("Unauthorized")
	}

	if tokenCreateRequest.Name == "" {
		return UserTokenCreateResponse{}, common.ErrorBadRequest("Name is required")
	}

	user, err := GetUserById(context, context.GetSecurityContext().GetUserId())
	if err != nil {
		return UserTokenCreateResponse{}, err
	}

	if user.Status != "active" {
		return UserTokenCreateResponse{}, common.ErrorUnauthorized("User is not active")
	}
	if user.Kind == models.UserKindBee {
		return UserTokenCreateResponse{}, ErrBeeAccount
	}

	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserTokenCreateResponse{}, err
	}

	kind, err := normalizeKind(tokenCreateRequest.Kind)
	if err != nil {
		return UserTokenCreateResponse{}, err
	}
	if err := validateLimitsForKind(kind, tokenCreateRequest.Limits); err != nil {
		return UserTokenCreateResponse{}, err
	}
	scopes, err := normalizeScopes(kind, tokenCreateRequest.Scopes)
	if err != nil {
		return UserTokenCreateResponse{}, err
	}
	gatewayPolicy, err := normalizeGatewayPolicy(kind, scopes != nil, tokenCreateRequest.GatewayPolicy)
	if err != nil {
		return UserTokenCreateResponse{}, err
	}

	// if token with same name and kind exists return error. Scoped by kind (not just
	// name/provider) because the unique index is (user, name, provider, kind) — a user
	// may hold the same name as both a platform key and a gateway key.
	var existingId string
	err = databaseManager.Db.QueryRowx(`SELECT id FROM user_auths WHERE name = $1 AND tenant_id = $2 AND "user" = $3 and provider_type = 'credentials' and provider = 'token' and kind = $4`, tokenCreateRequest.Name, context.GetSecurityContext().GetTenantId(), context.GetSecurityContext().GetUserId(), kind).Scan(&existingId)
	if err != nil && err != sql.ErrNoRows {
		return UserTokenCreateResponse{}, err
	}
	if existingId != "" {
		return UserTokenCreateResponse{}, common.ErrorConflict("Token with same name already exists")
	}

	// generate random string token && store hashed value.
	// TokenPrefix marks the value as an NB Personal Access Token: it lets secret
	// scanners detect a leaked key and lets the gateway cheaply tell a static
	// bearer apart from a JWT before hashing. Both hashes below cover the full
	// prefixed string, and the gateway hashes the whole presented bearer, so the
	// prefix is part of the token value end to end.
	random, err := common.GenerateRandomHexString(TokenRandomBytes)
	if err != nil {
		return UserTokenCreateResponse{}, err
	}
	prefix := TokenPrefix
	if kind == KindGateway {
		prefix = GatewayTokenPrefix
	}
	token := prefix + random
	hashedToken, err := common.HashPassword(token)
	if err != nil {
		return UserTokenCreateResponse{}, err
	}
	// sha256 alongside bcrypt: bcrypt is salted and cannot be looked up by value, so the
	// gateway resolves a raw bearer token via token_sha256. Same hex encoding the gateway
	// and token.ts backfill compute (sha256 of the token string, lowercase hex).
	tokenSha256 := common.HashTextFast(token)

	var expiresAt *time.Time
	if tokenCreateRequest.ExpiresAt != nil && *tokenCreateRequest.ExpiresAt != "" {
		parsed, perr := time.Parse(time.RFC3339, *tokenCreateRequest.ExpiresAt)
		if perr != nil {
			return UserTokenCreateResponse{}, common.ErrorBadRequest("expires_at must be an RFC3339 timestamp")
		}
		if !parsed.After(time.Now()) {
			return UserTokenCreateResponse{}, common.ErrorBadRequest("expires_at must be in the future")
		}
		expiresAt = &parsed
	}

	// An owner may only tighten what an admin configured.
	if len(tokenCreateRequest.Limits) > 0 {
		ceilings, err := loadLimitCeilings(databaseManager, context.GetSecurityContext().GetTenantId(), context.GetSecurityContext().GetUserId())
		if err != nil {
			return UserTokenCreateResponse{}, err
		}
		if err := validateLimitsAgainstCeilings(ceilings, tokenCreateRequest.Limits); err != nil {
			return UserTokenCreateResponse{}, err
		}
	}

	tx, err := databaseManager.Db.Beginx()
	if err != nil {
		return UserTokenCreateResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var key keyScope
	if err := tx.QueryRowx(
		`INSERT INTO user_auths ("user", tenant_id, name, credential, token_sha256, provider_type, provider, status, kind, accessed_at, expires_at, scopes, token_suffix)
		 VALUES ($1, $2, $3, $4, $5, 'credentials', 'token', 'active', $6, NULL, $7, $8, $9) RETURNING `+keyScopeColumns,
		context.GetSecurityContext().GetUserId(), context.GetSecurityContext().GetTenantId(),
		tokenCreateRequest.Name, hashedToken, tokenSha256, kind, expiresAt, scopesColumn(scopes), tokenSuffix(token)).Scan(key.scanTargets()...); err != nil {
		return UserTokenCreateResponse{}, err
	}
	if err := replaceKeyGatewayPolicy(tx, key, gatewayPolicy); err != nil {
		return UserTokenCreateResponse{}, err
	}

	for _, l := range tokenCreateRequest.Limits {
		if _, err := tx.Exec(
			`INSERT INTO llm_gateway_rate_limits (tenant_id, user_id, api_key_id, model, metric, period, limit_value, enabled, soft_pct)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`,
			context.GetSecurityContext().GetTenantId(), context.GetSecurityContext().GetUserId(),
			key.KeyID, l.Model, l.Metric, l.Period, l.Value, l.SoftPct); err != nil {
			return UserTokenCreateResponse{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return UserTokenCreateResponse{}, err
	}

	audit.LogChange(context, keyAuditInput(context.GetSecurityContext().GetUserId(), audit.EventTypeUserLoginCreate,
		audit.EventActionCreate, key, auditViaOwner, map[string]any{"name": tokenCreateRequest.Name,
			"provider_type": "credentials", "provider": "token", "kind": kind, "expires_at": tokenCreateRequest.ExpiresAt,
			"scopes": scopes, "gateway_policy": gatewayPolicy}))

	// return token
	return UserTokenCreateResponse{
		Token:         token,
		Name:          tokenCreateRequest.Name,
		Kind:          kind,
		ExpiresAt:     tokenCreateRequest.ExpiresAt,
		Scopes:        scopes,
		GatewayPolicy: gatewayPolicy,
	}, nil
}

// scopesColumn maps "no scopes" to SQL NULL, which is what the gateway reads as full access.
// An empty array would read as a key that may call nothing.
func scopesColumn(scopes []string) any {
	if len(scopes) == 0 {
		return nil
	}
	return pq.StringArray(scopes)
}

func DeleteUserAuthToken(context *security.RequestContext, tokenDeleteRequest UserTokenDeleteRequest) (UserTokenDeleteResponse, error) {
	if context.GetSecurityContext().GetUserId() == "" || context.GetSecurityContext().GetTenantId() == "" {
		return UserTokenDeleteResponse{}, common.ErrorUnauthorized("Unauthorized")
	}

	if err := validateDeleteRequest(tokenDeleteRequest); err != nil {
		return UserTokenDeleteResponse{}, err
	}

	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserTokenDeleteResponse{}, err
	}

	tx, err := databaseManager.Db.Beginx()
	if err != nil {
		return UserTokenDeleteResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	deleteID := tokenDeleteRequest.Id
	if deleteID == "" {
		// A name may match more than one key since Task 1 (a user can hold the same name
		// as both a platform key and a gateway key), so resolve it to exactly one id
		// before deleting — a bare DELETE ... WHERE name = $1 with no kind filter would
		// silently delete every matching row while RETURNING only captures one id.
		var matchingIDs []string
		if err := tx.Select(&matchingIDs,
			`SELECT id::text FROM user_auths WHERE name = $1 AND tenant_id = $2 AND "user" = $3
			   AND provider_type = 'credentials' AND provider = 'token'`,
			tokenDeleteRequest.Name, context.GetSecurityContext().GetTenantId(),
			context.GetSecurityContext().GetUserId()); err != nil {
			return UserTokenDeleteResponse{}, err
		}
		resolvedID, resolveErr := resolveDeleteID(matchingIDs)
		if resolveErr != nil {
			return UserTokenDeleteResponse{}, resolveErr
		}
		deleteID = resolvedID
	}

	var deleted keyScope
	var deletedName, deletedKind string
	err = tx.QueryRowx(
		`DELETE FROM user_auths WHERE id = $1 AND tenant_id = $2 AND "user" = $3
		   AND provider_type = 'credentials' AND provider = 'token' RETURNING `+keyScopeColumns+`, name, kind`,
		deleteID, context.GetSecurityContext().GetTenantId(),
		context.GetSecurityContext().GetUserId()).Scan(append(deleted.scanTargets(), &deletedName, &deletedKind)...)
	if err == sql.ErrNoRows {
		return UserTokenDeleteResponse{}, common.ErrorBadRequest("token not found")
	}
	if err != nil {
		return UserTokenDeleteResponse{}, err
	}

	// A revoked key must not leave quota or policy rows behind.
	if err := clearKeyRows(tx, deleted); err != nil {
		return UserTokenDeleteResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return UserTokenDeleteResponse{}, err
	}

	audit.LogChange(context, keyAuditInput(context.GetSecurityContext().GetUserId(), audit.EventTypeUserLoginDelete,
		audit.EventActionDelete, deleted, auditViaOwner, map[string]any{"name": deletedName, "kind": deletedKind,
			"provider_type": "credentials", "provider": "token"}))

	return UserTokenDeleteResponse{Name: tokenDeleteRequest.Name, Status: "deleted"}, nil
}

// UpdateUserAuthToken edits a key's expiry and limits. The secret is never re-issued —
// rotating a key means creating a new one and revoking this one.
func UpdateUserAuthToken(context *security.RequestContext, request UserTokenUpdateRequest) (UserTokenUpdateResponse, error) {
	if context.GetSecurityContext().GetUserId() == "" || context.GetSecurityContext().GetTenantId() == "" {
		return UserTokenUpdateResponse{}, common.ErrorUnauthorized("Unauthorized")
	}
	if request.Id == "" {
		return UserTokenUpdateResponse{}, common.ErrorBadRequest("id is required")
	}

	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserTokenUpdateResponse{}, err
	}

	var kind, name string
	var scopes pq.StringArray
	if err := databaseManager.Db.QueryRowx(
		`SELECT kind, scopes, name FROM user_auths WHERE id = $1 AND tenant_id = $2 AND "user" = $3
		   AND provider_type = 'credentials' AND provider = 'token'`,
		request.Id, context.GetSecurityContext().GetTenantId(),
		context.GetSecurityContext().GetUserId()).Scan(&kind, &scopes, &name); err != nil {
		if err == sql.ErrNoRows {
			return UserTokenUpdateResponse{}, common.ErrorBadRequest("token not found")
		}
		return UserTokenUpdateResponse{}, err
	}
	if err := validateLimitsForKind(kind, request.Limits); err != nil {
		return UserTokenUpdateResponse{}, err
	}
	gatewayPolicy, err := normalizeGatewayPolicy(kind, len(scopes) > 0, request.GatewayPolicy)
	if err != nil {
		return UserTokenUpdateResponse{}, err
	}
	// An owner may only tighten what an admin configured — same ceiling rule as create,
	// so a key cannot be widened past its ceiling by an update after the fact.
	if len(request.Limits) > 0 {
		ceilings, err := loadLimitCeilings(databaseManager, context.GetSecurityContext().GetTenantId(), context.GetSecurityContext().GetUserId())
		if err != nil {
			return UserTokenUpdateResponse{}, err
		}
		if err := validateLimitsAgainstCeilings(ceilings, request.Limits); err != nil {
			return UserTokenUpdateResponse{}, err
		}
	}

	// Omitted (nil) leaves the expiry alone; "" clears it (never expires).
	var expiresAt *time.Time
	if request.ExpiresAt != nil && *request.ExpiresAt != "" {
		parsed, perr := time.Parse(time.RFC3339, *request.ExpiresAt)
		if perr != nil {
			return UserTokenUpdateResponse{}, common.ErrorBadRequest("expires_at must be an RFC3339 timestamp")
		}
		if !parsed.After(time.Now()) {
			return UserTokenUpdateResponse{}, common.ErrorBadRequest("expires_at must be in the future")
		}
		expiresAt = &parsed
	}

	tx, err := databaseManager.Db.Beginx()
	if err != nil {
		return UserTokenUpdateResponse{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Hold the key's row for the rest of the transaction, so a concurrent edit cannot merge
	// its policy or limits with this one, and key the rows by the id as stored.
	key, err := lockKeyForUpdate(tx, request.Id, context.GetSecurityContext().GetTenantId(),
		context.GetSecurityContext().GetUserId())
	if err == sql.ErrNoRows {
		return UserTokenUpdateResponse{}, common.ErrorBadRequest("token not found")
	}
	if err != nil {
		return UserTokenUpdateResponse{}, err
	}

	if request.ExpiresAt != nil {
		if _, err := tx.Exec(`UPDATE user_auths SET expires_at = $1, updated_at = now() WHERE id = $2 AND tenant_id = $3 AND "user" = $4`,
			expiresAt, key.KeyID, context.GetSecurityContext().GetTenantId(), context.GetSecurityContext().GetUserId()); err != nil {
			return UserTokenUpdateResponse{}, err
		}
	}
	// Omitted (nil) leaves the policy alone; a present one replaces all three lists, so a
	// policy with no lists clears the key back to unrestricted. The gateway reads the rows on
	// every request, so the change binds on the key's next call.
	if request.GatewayPolicy != nil {
		if err := replaceKeyGatewayPolicy(tx, key, gatewayPolicy); err != nil {
			return UserTokenUpdateResponse{}, err
		}
	}
	// Omitted (nil) leaves the limits alone; a present list, even [], replaces them all.
	if request.Limits != nil {
		if err := replaceKeyLimits(tx, context.GetSecurityContext().GetTenantId(), context.GetSecurityContext().GetUserId(),
			key.KeyID, request.Limits); err != nil {
			return UserTokenUpdateResponse{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return UserTokenUpdateResponse{}, err
	}

	audit.LogChange(context, keyAuditInput(context.GetSecurityContext().GetUserId(), audit.EventTypeUserUpdate,
		audit.EventActionUpdate, key, auditViaOwner, map[string]any{"name": name, "kind": kind, "expires_at": request.ExpiresAt,
			"limits": request.Limits, "gateway_policy": gatewayPolicy}))

	return UserTokenUpdateResponse{Id: request.Id, Status: "updated"}, nil
}

func ListUserTenantRoles(context *security.RequestContext, request UserTenantRolesRequest) (UserTenantRolesResponse, error) {
	t, err := tenant.GetTenant(context, request.TenantId)
	if err != nil {
		return UserTenantRolesResponse{}, fmt.Errorf("tenant not found: %s", request.TenantId)
	}

	// Verify caller has authority over this tenant
	if !context.GetSecurityContext().IsSuperAdmin() && context.GetSecurityContext().GetTenantId() != t.Id {
		return UserTenantRolesResponse{}, fmt.Errorf("unauthorized: caller does not have access to tenant %s", request.TenantId)
	}

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserTenantRolesResponse{}, err
	}

	var roles []UserTenantRole
	err = manager.Db.Select(&roles, `
		SELECT ur.entity_id, ur.entity_type, ur.role
		FROM user_roles ur
		JOIN users u ON ur.user_id = u.id
		WHERE u.username = $1 AND ur.tenant_id = $2
	`, request.Username, t.Id)
	if err != nil {
		return UserTenantRolesResponse{}, err
	}

	var groupRoles []UserTenantRole
	err = manager.Db.Select(&groupRoles, `
		SELECT gr.entity_id, gr.entity_type, gr.role
		FROM group_roles gr
		JOIN user_groups ug ON gr.group_id = ug.id
		JOIN usergroup_users ugu ON ugu."group" = ug.id
		JOIN users u ON ugu."user" = u.id
		WHERE u.username = $1 AND ug.tenant = $2
	`, request.Username, t.Id)
	if err != nil {
		return UserTenantRolesResponse{}, err
	}

	roles = append(roles, groupRoles...)

	for i := range roles {
		if roles[i].EntityType == "tenant" {
			roles[i].EntityId = ""
		}
	}

	return UserTenantRolesResponse{
		Roles:      roles,
		TenantName: t.Name,
	}, nil
}

func SyncUserRoles(context *security.RequestContext, request UserSyncRolesRequest) (UserSyncRolesResponse, error) {
	// 1. Resolve tenant by id
	t, err := tenant.GetTenant(context, request.TenantId)
	if err != nil {
		return UserSyncRolesResponse{}, fmt.Errorf("tenant not found: %s", request.TenantId)
	}

	// Verify caller has authority over this tenant
	if !context.GetSecurityContext().IsSuperAdmin() && context.GetSecurityContext().GetTenantId() != t.Id {
		return UserSyncRolesResponse{}, fmt.Errorf("unauthorized: caller does not have access to tenant %s", request.TenantId)
	}

	// Membership in the tenant is NOT enough to hand out tenant roles. This
	// handler writes user_roles rows from request.TargetRoles, so
	// anyone who reaches it can mint themselves `tenant_admin` — a
	// self-escalation. Two callers were able to:
	//   - a dynamic-RBAC holder of `userroles:Execute` (userroles_sync classifies
	//     to that), whose grant the gateway admits;
	//   - any of the five non-admin built-in roles still listed in the action's
	//     `permissions:` block (a pre-existing hole, e.g. account_admin_readonly).
	// Role assignment is privilege administration, so it stays tenant-admin-only —
	// the same gate CreateUser/UpdateUserProfile use for the `role` field.
	// SAML group→role sync is unaffected: it runs server-side through
	// bypassGraphQLAsServer's super-admin JWT, which IsSuperAdmin() admits above.
	if !mayAssignTenantRole(context.GetSecurityContext()) {
		return UserSyncRolesResponse{}, common.ErrorUnauthorized("Assigning tenant roles requires a tenant admin")
	}

	// Being a tenant admin is not enough either: the roles table also holds
	// super_admin, and every self sign-up is a tenant admin. Refuse anything a
	// tenant admin may not hand out before writing a row.
	for _, role := range request.TargetRoles {
		if !syncableRole(role) {
			return UserSyncRolesResponse{}, common.ErrorBadRequest(fmt.Sprintf("Role %q cannot be assigned through role sync", role))
		}
	}

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserSyncRolesResponse{}, err
	}

	// 2. Resolve user by username
	var userId string
	err = manager.Db.Get(&userId, "SELECT id FROM users WHERE username = $1", request.Username)
	if err != nil {
		return UserSyncRolesResponse{}, fmt.Errorf("user not found: %s", request.Username)
	}

	// 3. Fetch current tenant-entity roles
	type currentRole struct {
		Id   string `db:"id"`
		Role string `db:"role"`
	}
	var currentRoles []currentRole
	err = manager.Db.Select(&currentRoles,
		`SELECT id, role FROM user_roles WHERE user_id = $1 AND tenant_id = $2 AND entity_type = 'tenant'`,
		userId, t.Id)
	if err != nil {
		return UserSyncRolesResponse{}, err
	}

	// 4. Diff: compute roles to add and roles to remove
	currentRoleNames := make(map[string]string) // role name → role id
	for _, r := range currentRoles {
		currentRoleNames[r.Role] = r.Id
	}

	var rolesToAdd []string
	for _, r := range request.TargetRoles {
		if _, exists := currentRoleNames[r]; !exists {
			rolesToAdd = append(rolesToAdd, r)
		}
	}

	var roleIdsToRemove []string
	if request.RemoveOldRoles {
		targetSet := make(map[string]bool)
		for _, r := range request.TargetRoles {
			targetSet[r] = true
		}
		for _, r := range currentRoles {
			if !targetSet[r.Role] {
				roleIdsToRemove = append(roleIdsToRemove, r.Id)
			}
		}
	}

	// 5. Execute inserts and deletes in a single transaction
	tx, err := manager.Db.Beginx()
	if err != nil {
		return UserSyncRolesResponse{}, err
	}

	added := 0
	for _, role := range rolesToAdd {
		_, err := tx.Exec(
			`INSERT INTO user_roles (user_id, role, entity_type, entity_id, created_by, tenant_id)
			 VALUES ($1, $2, 'tenant', $3, $4, $5)
			 ON CONFLICT (role, user_id, entity_type, entity_id) DO NOTHING`,
			userId, role, t.Id, userId, t.Id)
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				slog.Error("failed to rollback transaction", "error", rbErr)
			}
			return UserSyncRolesResponse{}, fmt.Errorf("failed to add role %s: %w", role, err)
		}
		added++
	}

	removed := 0
	if len(roleIdsToRemove) > 0 {
		query, args, err := sqlx.In("DELETE FROM user_roles WHERE id IN (?)", roleIdsToRemove)
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				slog.Error("failed to rollback transaction", "error", rbErr)
			}
			return UserSyncRolesResponse{}, err
		}
		query = tx.Rebind(query)
		result, err := tx.Exec(query, args...)
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				slog.Error("failed to rollback transaction", "error", rbErr)
			}
			return UserSyncRolesResponse{}, err
		}
		rowsAffected, _ := result.RowsAffected()
		removed = int(rowsAffected)
	}

	if err := tx.Commit(); err != nil {
		return UserSyncRolesResponse{}, err
	}

	// Drop the user's cached security context, or the old roles stay in force for its 30m TTL.
	if added > 0 || removed > 0 {
		if err := security.InvalidateCacheForUser(userId); err != nil {
			context.GetLogger().Error("Error invalidating cache", "error", err, "user_id", userId)
		}
	}

	for _, role := range rolesToAdd {
		audit.LogChange(context, audit.ChangeInput{
			EventCategory: audit.EventCategoryRole,
			EventType:     audit.EventTypeRoleUserCreate,
			EventAction:   audit.EventActionCreate,
			TargetID:      userId,
			TableName:     "user_roles",
			NewData:       map[string]any{"user_id": userId, "role": role, "entity_type": "tenant", "entity_id": t.Id},
		})
	}
	for _, roleId := range roleIdsToRemove {
		audit.LogChange(context, audit.ChangeInput{
			EventCategory: audit.EventCategoryRole,
			EventType:     audit.EventTypeRoleUserDelete,
			EventAction:   audit.EventActionDelete,
			TargetID:      userId,
			TableName:     "user_roles",
			OldData:       map[string]any{"id": roleId, "user_id": userId},
		})
	}

	return UserSyncRolesResponse{
		Added:   added,
		Removed: removed,
	}, nil
}

func ListUserAuthTokens(context *security.RequestContext) (UserAuthTokenResponse, error) {
	if context.GetSecurityContext().GetUserId() == "" || context.GetSecurityContext().GetTenantId() == "" {
		return UserAuthTokenResponse{}, common.ErrorUnauthorized("Unauthorized")
	}

	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserAuthTokenResponse{}, err
	}
	tokens, err := listTokens(databaseManager.Db, tokenFilter{
		TenantID: context.GetSecurityContext().GetTenantId(), OwnerID: context.GetSecurityContext().GetUserId()})
	if err != nil {
		return UserAuthTokenResponse{}, err
	}
	return UserAuthTokenResponse{Tokens: tokens}, nil
}

func createTenantWithId(db *sqlx.DB, tenantId, name, userId string) error {
	tx, err := db.Beginx()
	if err != nil {
		return err
	}

	_, err = tx.Exec(
		`INSERT INTO tenant (id, name, created_by, updated_by) VALUES ($1, $2, $3, $4) ON CONFLICT (id) DO NOTHING`,
		tenantId, name, userId, userId)
	if err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			slog.Error("failed to rollback transaction", "error", rbErr)
		}
		return err
	}

	_, err = tx.Exec(
		`INSERT INTO tenant_users (tenant, "user", is_owner, is_default, created_by, updated_by) VALUES ($1, $2, true, true, $3, $4)
		 ON CONFLICT ON CONSTRAINT tenant_users_tenant_user_key DO NOTHING`,
		tenantId, userId, userId, userId)
	if err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			slog.Error("failed to rollback transaction", "error", rbErr)
		}
		return err
	}

	return tx.Commit()
}

func getGroupIdByNameAndTenant(db *sqlx.DB, groupName, tenantId string) (string, error) {
	var groupId string
	err := db.Get(&groupId, `SELECT id FROM user_groups WHERE name = $1 AND tenant = $2`, groupName, tenantId)
	if err != nil {
		return "", err
	}
	return groupId, nil
}

func addUserToGroup(db *sqlx.DB, userId, groupId string) error {
	_, err := db.Exec(
		`INSERT INTO usergroup_users ("user", "group", created_by, updated_by) VALUES ($1, $2, $3, $4)
		 ON CONFLICT DO NOTHING`,
		userId, groupId, userId, userId)
	return err
}

// GeneratedOrgName exposes the tenant-naming rule to install-time
// provisioning, which has to pass a tenant name explicitly to get
// get-or-create-by-name semantics. Exported rather than duplicated so a
// deployment provisioned at boot and one provisioned at first login end up
// with the same tenant name for the same admin.
func GeneratedOrgName(displayName, username string) string {
	return generateOrgName(displayName, username)
}

func generateOrgName(displayName, username string) string {
	if displayName != "" {
		return strings.Split(displayName, " ")[0] + "'s Org"
	}
	if username != "" {
		return strings.Split(username, "@")[0] + "'s Org"
	}
	return "New Org"
}

func CreateUserAuth(context *security.RequestContext, request UserCreateAuthRequest) (UserCreateAuthResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return UserCreateAuthResponse{}, err
	}

	// A user_auths row is a way to sign in as its user: an OAuth row resolves a
	// login by (provider, account_id) alone, so a row written onto someone else's
	// user signs its author in as them. Only NextAuth's server-side callbacks
	// write rows for an arbitrary user; anyone else may only add their own.
	// Ids compare case-insensitively: a session may carry them upper-cased.
	sc := context.GetSecurityContext()
	if sc == nil || (!sc.IsServerInternal() && !strings.EqualFold(request.UserId, sc.GetUserId())) {
		return UserCreateAuthResponse{}, common.ErrorUnauthorized("A login can only be added to your own account")
	}

	if !context.GetSecurityContext().IsSuperAdmin() {
		if context.GetSecurityContext().GetUserId() == "" {
			return UserCreateAuthResponse{}, fmt.Errorf("unauthorized")
		}
		if context.GetSecurityContext().GetTenantId() == "" {
			return UserCreateAuthResponse{}, fmt.Errorf("unauthorized")
		}
	}

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserCreateAuthResponse{}, err
	}

	if err := refuseBee(manager, request.UserId); err != nil {
		return UserCreateAuthResponse{}, err
	}

	tenantId := context.GetSecurityContext().GetTenantId()

	var authId string
	err = manager.Db.QueryRowx(
		`INSERT INTO user_auths ("user", tenant_id, provider, provider_type, account_id, name, credential, status, accessed_at, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING id`,
		request.UserId, sql.NullString{String: tenantId, Valid: tenantId != ""},
		request.Provider, request.ProviderType, request.AccountId,
		request.Name, request.Credential, request.Status,
		sql.NullString{String: request.AccessedAt, Valid: request.AccessedAt != ""},
		sql.NullString{String: request.ExpiresAt, Valid: request.ExpiresAt != ""},
	).Scan(&authId)
	if err != nil {
		return UserCreateAuthResponse{}, err
	}

	var userStatus string
	err = manager.Db.Get(&userStatus, `SELECT status FROM users WHERE id = $1`, request.UserId)
	if err != nil {
		return UserCreateAuthResponse{}, err
	}

	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryUser,
		EventType:     audit.EventTypeUserLoginCreate,
		EventAction:   audit.EventActionCreate,
		TargetID:      authId,
		UserID:        request.UserId,
		TableName:     "user_auths",
		NewData:       map[string]any{"id": authId, "user": request.UserId, "provider": request.Provider, "provider_type": request.ProviderType, "name": request.Name},
	})

	return UserCreateAuthResponse{
		Id:         authId,
		Name:       request.Name,
		UserStatus: userStatus,
		UserID:     request.UserId,
	}, nil
}

func UpdateUserStatus(context *security.RequestContext, request UserUpdateStatusRequest) (UserUpdateStatusResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return UserUpdateStatusResponse{}, err
	}

	if !context.GetSecurityContext().IsSuperAdmin() {
		if context.GetSecurityContext().GetUserId() == "" {
			return UserUpdateStatusResponse{}, fmt.Errorf("unauthorized")
		}
		if context.GetSecurityContext().GetTenantId() == "" {
			return UserUpdateStatusResponse{}, fmt.Errorf("unauthorized")
		}
		// Deactivating a user is user administration, but this handler had no gate
		// of its own and users_update_status is granted to all six built-in roles —
		// so account_admin_readonly (and every other non-admin role) could lock any
		// user in the tenant out, including the tenant admin. Same gate as its
		// sibling UpdateUserProfile: tenant_admin or a users:Write custom grant.
		if !canAdministerUsers(context.GetSecurityContext()) {
			return UserUpdateStatusResponse{}, common.ErrorUnauthorized("Not Allowed")
		}
	}

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserUpdateStatusResponse{}, err
	}

	allowed, err := maySuspend(context.GetSecurityContext(), manager, context.GetSecurityContext().GetTenantId(), request.UserId, request.Status)
	if err != nil {
		context.GetLogger().Error("Error checking the user's tenant role", "error", err)
		return UserUpdateStatusResponse{}, common.ErrorInternal("Error updating user status")
	}
	if !allowed {
		return UserUpdateStatusResponse{}, common.ErrorUnauthorized("Suspending a tenant admin requires a tenant admin")
	}
	if !context.GetSecurityContext().IsSuperAdmin() {
		shared, err := statusChangeReachesOtherTenants(manager, context.GetSecurityContext().GetTenantId(), request.UserId, request.Status)
		if err != nil {
			context.GetLogger().Error("Error checking the user's other organisations", "error", err)
			return UserUpdateStatusResponse{}, common.ErrorInternal("Error updating user status")
		}
		if shared {
			return UserUpdateStatusResponse{}, errSharedAccountStatus
		}
	}

	// Scope the write to the caller's tenant. `WHERE id = $1` alone is global, so
	// any role that reaches this handler — and actions.yaml grants users_update_status
	// to all six built-in roles — could deactivate a user in another tenant by id.
	// Super admins are cross-tenant by design and carry no tenant id.
	if context.GetSecurityContext().IsSuperAdmin() {
		_, err = manager.Db.Exec(`UPDATE users SET status = $1 WHERE id = $2`, request.Status, request.UserId)
	} else {
		var result sql.Result
		result, err = manager.Db.Exec(
			`UPDATE users SET status = $1 WHERE id = $2 AND id IN (SELECT "user" FROM tenant_users WHERE tenant = $3)`,
			request.Status, request.UserId, context.GetSecurityContext().GetTenantId(),
		)
		if err == nil {
			if affected, aerr := result.RowsAffected(); aerr == nil && affected == 0 {
				return UserUpdateStatusResponse{}, common.ErrorBadRequest("User not found in tenant")
			}
		}
	}
	if err != nil {
		return UserUpdateStatusResponse{}, err
	}

	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryUser,
		EventType:     audit.EventTypeUserUpdate,
		EventAction:   audit.EventActionUpdate,
		TargetID:      request.UserId,
		TableName:     "users",
		NewData:       map[string]any{"id": request.UserId, "status": request.Status},
	})

	if err := endSessionsIfSuspended(context, request.UserId, request.Status); err != nil {
		context.GetLogger().Error("Suspended user's sessions were not ended", "error", err, "user_id", request.UserId)
		return UserUpdateStatusResponse{}, common.ErrorInternal("The user is suspended, but their open sessions could not be ended. Save again to retry.")
	}

	return UserUpdateStatusResponse{Id: request.UserId}, nil
}

func UpdateUserProfile(ctx *security.RequestContext, request UserUpdateProfileRequest) (UserUpdateProfileResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return UserUpdateProfileResponse{}, err
	}

	sc := ctx.GetSecurityContext()
	if !canAdministerUsers(sc) {
		return UserUpdateProfileResponse{}, common.ErrorUnauthorized("Not Allowed")
	}

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserUpdateProfileResponse{}, err
	}

	target, found, err := lookupTenantUser(manager, sc.GetTenantId(), request.Username)
	if err != nil {
		ctx.GetLogger().Error("Error resolving user", "error", err)
		return UserUpdateProfileResponse{}, common.ErrorInternal("Error updating user profile")
	}
	if !found {
		return UserUpdateProfileResponse{}, common.ErrorBadRequest("User not found: " + request.Username)
	}
	// A grant-admitted caller may edit the profile but not the privilege. Compared
	// against the current role, not field presence — the modal always posts `role`.
	roleChanged := request.Role != nil && target.changesTenantRole(*request.Role)
	if roleChanged && !mayAssignTenantRole(sc) {
		return UserUpdateProfileResponse{}, common.ErrorUnauthorized("Changing a user's role requires a tenant admin")
	}
	allowed, err := maySuspend(sc, manager, sc.GetTenantId(), target.id, request.Status)
	if err != nil {
		ctx.GetLogger().Error("Error checking the user's tenant role", "error", err)
		return UserUpdateProfileResponse{}, common.ErrorInternal("Error updating user profile")
	}
	if !allowed {
		return UserUpdateProfileResponse{}, common.ErrorUnauthorized("Suspending a tenant admin requires a tenant admin")
	}
	if !sc.IsSuperAdmin() {
		shared, err := statusChangeReachesOtherTenants(manager, sc.GetTenantId(), target.id, request.Status)
		if err != nil {
			ctx.GetLogger().Error("Error checking the user's other organisations", "error", err)
			return UserUpdateProfileResponse{}, common.ErrorInternal("Error updating user profile")
		}
		if shared {
			return UserUpdateProfileResponse{}, errSharedAccountStatus
		}
	}

	// Update display_name and status. Scoped by the id resolved within the tenant
	// above — `WHERE username = $1` alone reaches every tenant.
	_, err = manager.Db.Exec(
		`UPDATE users SET display_name = $1, status = $2 WHERE id = $3`,
		request.DisplayName, request.Status, target.id,
	)
	if err != nil {
		ctx.GetLogger().Error("Error updating user profile", "error", err)
		return UserUpdateProfileResponse{}, common.ErrorInternal("Error updating user profile")
	}

	audit.LogChange(ctx, audit.ChangeInput{
		EventCategory: audit.EventCategoryUser,
		EventType:     audit.EventTypeUserUpdate,
		EventAction:   audit.EventActionUpdate,
		TargetID:      request.Username,
		TableName:     "users",
		NewData:       map[string]any{"username": request.Username, "display_name": request.DisplayName, "status": request.Status},
	})

	if err := endSessionsIfSuspended(ctx, target.id, request.Status); err != nil {
		ctx.GetLogger().Error("Suspended user's sessions were not ended", "error", err, "user_id", target.id)
		return UserUpdateProfileResponse{}, common.ErrorInternal("The user is suspended, but their open sessions could not be ended. Save again to retry.")
	}

	// Sync the tenant role only when the caller actually sent the field AND it
	// differs from what the user already holds. A nil pointer means "role omitted
	// — leave it untouched" (partial update); an explicit empty string means
	// "remove the user's direct tenant role" — UpsertTenantUserRole's empty branch
	// DELETEs the row. Skipping the no-op case matters twice over: the modal posts
	// `role` on every save, and UpsertTenantUserRole is tenant-admin-only, so a
	// grant-admitted caller would otherwise be refused on an edit that changes
	// nothing about the role. It also spares an audit entry and a security-context
	// cache bust per unrelated profile edit.
	if roleChanged {
		_, err = tenant.UpsertTenantUserRole(ctx, tenant.TenantUserRoleUpsertRequest{
			Username: request.Username,
			Role:     *request.Role,
		})
		if err != nil {
			ctx.GetLogger().Error("Error updating user role", "error", err)
			return UserUpdateProfileResponse{}, common.ErrorInternal("Error updating user role")
		}
	}

	return UserUpdateProfileResponse{
		Status:  "success",
		Message: "User profile updated successfully",
	}, nil
}

func DeleteUserAuth(context *security.RequestContext, request UserDeleteAuthRequest) (UserDeleteAuthResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return UserDeleteAuthResponse{}, err
	}

	// The row is deleted by id alone, whoever it belongs to, so only NextAuth's
	// server-side callbacks may call this; a session could lock someone else out
	// of their account. API keys are revoked through the token actions.
	if sc := context.GetSecurityContext(); sc == nil || !sc.IsServerInternal() {
		return UserDeleteAuthResponse{}, common.ErrorUnauthorized("Logins are removed only by the sign-in service")
	}

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserDeleteAuthResponse{}, err
	}

	_, err = manager.Db.Exec(`DELETE FROM user_auths WHERE id = $1`, request.Id)
	if err != nil {
		return UserDeleteAuthResponse{}, err
	}
	// A deleted API key takes its AI Gateway access policy with it.
	if _, err := manager.Db.Exec(`DELETE FROM llm_gateway_access_policies WHERE api_key_id = $1::uuid::text`, request.Id); err != nil {
		return UserDeleteAuthResponse{}, err
	}

	audit.LogChange(context, audit.ChangeInput{
		EventCategory: audit.EventCategoryUser,
		EventType:     audit.EventTypeUserLoginDelete,
		EventAction:   audit.EventActionDelete,
		TargetID:      request.Id,
		TableName:     "user_auths",
		OldData:       map[string]any{"id": request.Id},
	})

	return UserDeleteAuthResponse(request), nil
}

func UpdateDefaultTenant(context *security.RequestContext, request UserUpdateDefaultTenantRequest) (UserUpdateDefaultTenantResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return UserUpdateDefaultTenantResponse{}, err
	}

	if !context.GetSecurityContext().IsSuperAdmin() {
		if context.GetSecurityContext().GetUserId() == "" {
			return UserUpdateDefaultTenantResponse{}, fmt.Errorf("unauthorized")
		}
		if context.GetSecurityContext().GetTenantId() == "" {
			return UserUpdateDefaultTenantResponse{}, fmt.Errorf("unauthorized")
		}
	}

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserUpdateDefaultTenantResponse{}, err
	}

	// Non-super-admins can only flip THEIR OWN default tenant. Otherwise
	// any authenticated user could move another user's default tenant by
	// sending that user's username in the request body.
	if !context.GetSecurityContext().IsSuperAdmin() {
		var targetUserId string
		err = manager.Db.Get(&targetUserId,
			`SELECT id FROM users WHERE username = $1`,
			request.Username)
		if err != nil {
			return UserUpdateDefaultTenantResponse{}, fmt.Errorf("unauthorized")
		}
		if targetUserId != context.GetSecurityContext().GetUserId() {
			return UserUpdateDefaultTenantResponse{}, fmt.Errorf("unauthorized: cannot update default tenant for another user")
		}
	}

	// Verify user is a member of the target tenant before changing defaults
	var exists bool
	err = manager.Db.Get(&exists,
		`SELECT EXISTS(SELECT 1 FROM tenant_users WHERE tenant = $1 AND "user" IN (SELECT id FROM users WHERE username = $2))`,
		request.TenantId, request.Username)
	if err != nil {
		return UserUpdateDefaultTenantResponse{}, err
	}
	if !exists {
		return UserUpdateDefaultTenantResponse{}, fmt.Errorf("user %s is not a member of tenant %s", request.Username, request.TenantId)
	}

	tx, err := manager.Db.Beginx()
	if err != nil {
		return UserUpdateDefaultTenantResponse{}, err
	}

	_, err = tx.Exec(
		`UPDATE tenant_users SET is_default = false WHERE tenant != $1 AND "user" IN (SELECT id FROM users WHERE username = $2)`,
		request.TenantId, request.Username)
	if err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			slog.Error("failed to rollback transaction", "error", rbErr)
		}
		return UserUpdateDefaultTenantResponse{}, err
	}

	result, err := tx.Exec(
		`UPDATE tenant_users SET is_default = true WHERE tenant = $1 AND "user" IN (SELECT id FROM users WHERE username = $2)`,
		request.TenantId, request.Username)
	if err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			slog.Error("failed to rollback transaction", "error", rbErr)
		}
		return UserUpdateDefaultTenantResponse{}, err
	}

	if err := tx.Commit(); err != nil {
		return UserUpdateDefaultTenantResponse{}, err
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected > 0 {
		audit.LogChange(context, audit.ChangeInput{
			EventCategory: audit.EventCategoryTenant,
			EventType:     audit.EventTypeTenantUserUpdate,
			EventAction:   audit.EventActionUpdate,
			TargetID:      request.Username,
			TenantID:      request.TenantId,
			TableName:     "tenant_users",
			NewData:       map[string]any{"tenant": request.TenantId, "username": request.Username, "is_default": true},
		})
	}
	return UserUpdateDefaultTenantResponse{Updated: int(rowsAffected)}, nil
}

func UpdateUserAccessed(context *security.RequestContext, request UserUpdateAccessedRequest) (UserUpdateAccessedResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return UserUpdateAccessedResponse{}, err
	}

	if request.AuthId == "" && request.Username == "" {
		return UserUpdateAccessedResponse{}, common.ErrorBadRequest("at least one of auth_id or username must be provided")
	}

	if !context.GetSecurityContext().IsSuperAdmin() {
		return UserUpdateAccessedResponse{}, fmt.Errorf("unauthorized: requires admin access")
	}

	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserUpdateAccessedResponse{}, err
	}

	var result sql.Result
	// API keys (provider 'token') keep the tenant they were created in; moving them made them
	// spend, bill and obey rules in whichever tenant their owner last opened (#40623).
	if request.AuthId != "" {
		// Lazily backfill token_sha256 for tokens created before the column existed.
		// NULLIF('' -> NULL) + COALESCE keeps the existing hash, so this writes only
		// when still NULL and is a plain accessed-update when no hash is supplied. The
		// caller (token.ts login, super_admin via server bypass) has the plaintext token
		// and computes the same lowercase-hex sha256 the gateway resolves by.
		result, err = manager.Db.Exec(
			`UPDATE user_auths SET accessed_at = NOW(), tenant_id = CASE WHEN provider = 'token' THEN tenant_id ELSE $1 END, token_sha256 = COALESCE(token_sha256, NULLIF($2, '')) WHERE id = $3`,
			request.TenantId, request.TokenSha256, request.AuthId)
	} else {
		// API keys (provider 'token') keep the tenant they were created in; moving them made them
		// spend, bill and obey rules in whichever tenant their owner last opened (#40623).
		result, err = manager.Db.Exec(
			`UPDATE user_auths SET accessed_at = NOW(), tenant_id = $1 WHERE "user" IN (SELECT id FROM users WHERE username = $2) AND provider <> 'token'`,
			request.TenantId, request.Username)
	}
	if err != nil {
		return UserUpdateAccessedResponse{}, err
	}

	rowsAffected, _ := result.RowsAffected()
	return UserUpdateAccessedResponse{Updated: int(rowsAffected)}, nil
}

func OnboardUser(context *security.RequestContext, request UserOnboardRequest) (UserOnboardResponse, error) {
	err := common.ValidateStruct(request)
	if err != nil {
		return UserOnboardResponse{}, err
	}

	if !context.GetSecurityContext().IsSuperAdmin() {
		return UserOnboardResponse{}, fmt.Errorf("unauthorized: requires admin access")
	}

	if !common.IsValidUserEmail(request.Username) {
		return UserOnboardResponse{}, fmt.Errorf("user: not a valid username/email")
	}

	if request.Role != "" && !security.IsValidTenantRole(request.Role) {
		return UserOnboardResponse{}, fmt.Errorf("user: not a valid role: %s", request.Role)
	}

	if request.Status == "" {
		request.Status = "active"
	}

	// 1. Create or resolve existing user
	var userId string
	if request.ExistingUserId != "" {
		dbms, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			return UserOnboardResponse{}, err
		}
		if err := refuseBee(dbms, request.ExistingUserId); err != nil {
			return UserOnboardResponse{}, err
		}
		userId = request.ExistingUserId
	} else {
		nameParts := strings.SplitN(request.DisplayName, " ", 2)
		firstname := nameParts[0]
		if firstname == "" {
			firstname = request.Username
		}
		displayName := firstname
		if len(nameParts) > 1 && nameParts[1] != "" {
			displayName = firstname + " " + nameParts[1]
		}

		dbms, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			return UserOnboardResponse{}, err
		}

		userModel, _, err := createOrGetUser(dbms, displayName, request.Status, request.Username, nil)
		if err != nil {
			return UserOnboardResponse{}, err
		}
		userId = userModel.Id
	}

	// 2. Resolve or create tenant
	var tenantId string

	onboardDbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return UserOnboardResponse{}, err
	}

	if request.TenantName != "" {
		t, err := tenant.GetTenantByName(context, request.TenantName)
		if err == nil {
			tenantId = t.Id
			err = createUserTenant(onboardDbms, userId, tenantId, &userId)
			if err != nil {
				return UserOnboardResponse{}, err
			}
		} else {
			resp, err := tenant.CreateTenant(context, tenant.TenantCreateRequest{
				TenantName: request.TenantName,
				UserId:     userId,
			})
			if err != nil {
				return UserOnboardResponse{}, fmt.Errorf("error creating tenant: %w", err)
			}
			tenantId = resp.Id
		}
	} else if request.TenantId != "" {
		t, err := tenant.GetTenant(context, request.TenantId)
		if err == nil {
			tenantId = t.Id
			err = createUserTenant(onboardDbms, userId, tenantId, &userId)
			if err != nil {
				return UserOnboardResponse{}, err
			}
		} else {
			orgName := generateOrgName(request.DisplayName, request.Username)
			err = createTenantWithId(onboardDbms.Db, request.TenantId, orgName, userId)
			if err != nil {
				return UserOnboardResponse{}, err
			}
			tenantId = request.TenantId

			err = createUserRole(onboardDbms, userId, security.AUTH_TENANT_ADMIN_ROLE, "tenant", tenantId, &userId, tenantId)
			if err != nil {
				context.GetLogger().Error("Error creating tenant admin role", "error", err)
			}
		}
	} else {
		orgName := generateOrgName(request.DisplayName, request.Username)
		resp, err := tenant.CreateTenant(context, tenant.TenantCreateRequest{
			TenantName: orgName,
			UserId:     userId,
		})
		if err != nil {
			return UserOnboardResponse{}, fmt.Errorf("error creating tenant: %w", err)
		}
		tenantId = resp.Id
	}

	// 2b. Register the bundled in-cluster agent, if this install ships one.
	// This is the first point where both a tenant and a user exist, and
	// cloud_accounts needs both. Inert unless the chart set LOCAL_AGENT_*.
	// Logged and continued like the steps below — a failure here must not fail
	// the login that triggered it.
	if tenantId != "" && userId != "" {
		if err := localagent.ReconcileForTenant(context.GetContext(), context.GetLogger(), tenantId, userId); err != nil {
			context.GetLogger().Error("local agent registration failed; the bundled cluster will not appear until this is resolved", "error", err)
		}
	}

	// 3. Assign role (if provided)
	if request.Role != "" && tenantId != "" {
		err := createUserRole(onboardDbms, userId, request.Role, "tenant", tenantId, &userId, tenantId)
		if err != nil {
			context.GetLogger().Error("Error creating user role", "error", err)
		}
	}

	// 4. Add to groups (if provided)
	if len(request.Groups) > 0 && tenantId != "" {
		manager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			context.GetLogger().Error("Error getting database manager for groups", "error", err)
		} else {
			for _, groupName := range request.Groups {
				groupId, err := getGroupIdByNameAndTenant(manager.Db, groupName, tenantId)
				if err != nil {
					context.GetLogger().Warn("Group not found, skipping", "group", groupName)
					continue
				}

				err = addUserToGroup(manager.Db, userId, groupId)
				if err != nil {
					context.GetLogger().Error("Error adding user to group", "error", err, "group", groupName)
				} else {
					audit.LogChange(context, audit.ChangeInput{
						EventCategory: audit.EventCategoryGroup,
						EventType:     audit.EventTypeGroupUserCreate,
						EventAction:   audit.EventActionCreate,
						TargetID:      userId,
						TableName:     "usergroup_users",
						NewData:       map[string]any{"user": userId, "group": groupId},
					})
				}
			}
		}
	}

	// 5. Invalidate security cache
	_ = security.InvalidateCacheForUser(userId)

	return UserOnboardResponse{
		Id:      userId,
		Status:  "Ok",
		Message: "User onboarded successfully",
	}, nil
}

// replaceKeyLimits swaps a key's quota rows for limits. A row whose metric, period, model,
// value and warn level are unchanged keeps its budget-alert state (alerted_window/_pct), so
// re-saving the key does not resend this window's alerts; a changed row may alert again.
func replaceKeyLimits(tx *sqlx.Tx, tenantID, userID, keyID string, limits []TokenLimit) error {
	type alertState struct {
		Metric        string     `db:"metric"`
		Period        string     `db:"period"`
		Model         string     `db:"model"`
		Value         float64    `db:"limit_value"`
		SoftPct       *int       `db:"soft_pct"`
		AlertedWindow *time.Time `db:"alerted_window"`
		AlertedPct    *int       `db:"alerted_pct"`
	}
	var old []alertState
	if err := tx.Select(&old,
		`DELETE FROM llm_gateway_rate_limits WHERE api_key_id = $1 AND tenant_id = $2
		 RETURNING metric, period, model, limit_value, soft_pct, alerted_window, alerted_pct`, keyID, tenantID); err != nil {
		return err
	}
	samePct := func(a, b *int) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
	for _, l := range limits {
		var kept alertState
		for _, o := range old {
			if o.Metric == l.Metric && o.Period == l.Period && o.Model == l.Model && o.Value == l.Value && samePct(o.SoftPct, l.SoftPct) {
				kept = o
				break
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO llm_gateway_rate_limits (tenant_id, user_id, api_key_id, model, metric, period, limit_value, enabled,
			     soft_pct, alerted_window, alerted_pct)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8, $9, $10)`,
			tenantID, userID, keyID, l.Model, l.Metric, l.Period, l.Value, l.SoftPct, kept.AlertedWindow, kept.AlertedPct); err != nil {
			return err
		}
	}
	return nil
}
