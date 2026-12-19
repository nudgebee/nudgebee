package user

import (
	"context"
	"fmt"
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Server-side session JWT denylist, stored in public.session_revocations.
// NextAuth uses a stateless JWT strategy, so a captured token survives logout
// until natural expiry unless the revocation is recorded server-side. Two
// revocation shapes share the table, keyed differently:
//
//   - per-jti key (`jti:<jti>`): revokes exactly one token. No writer since
//     the Bearer-logout route was removed; the read path stays because rows
//     written before then are still honoured. Presence == revoked.
//   - user-wide key (`user:<user_id>`): revokes every token whose iat is
//     earlier than `revoked_at` for that user. Written by NextAuth's signOut
//     event. Comparing against the token's iat is how a session that was
//     revoked is told apart from a fresh login after the revocation.
//
// Postgres is the only store (#43454). These rows used to live only in the
// Redis cache, so a Redis outage read every token as not revoked and a wipe
// forgot every logout. A Redis cache in front was rejected: the app stops
// waiting for this check after 1s, before a Redis-error fallback could answer,
// and the check is already an HTTP round trip, so one indexed lookup costs
// little. See docs/session-revocation-durable-spec.md.

// sessionRevocationQueryTimeout bounds the check's query so a saturated
// Metastore pool fails fast, well inside the app's 1s budget for the whole
// check (app/src/lib/sessionRevocation.ts). An error here is a skipped check
// in the app, which lets the request through, as it always has.
const sessionRevocationQueryTimeout = 300 * time.Millisecond

// sessionRevocationWriteTimeout bounds a logout's write and cleanup.
const sessionRevocationWriteTimeout = 5 * time.Second

// sessionRevocationPruneBatch caps how many expired rows one logout deletes.
const sessionRevocationPruneBatch = 1000

const (
	revocationUserKeyPrefix = "user:"
	revocationJtiKeyPrefix  = "jti:"
)

type AuthDeleteSessionRequest struct {
	UserId string `json:"user_id" mapstructure:"user_id" validate:"required"`
	// Empty = user-wide revocation. Non-empty = revoke exactly this jti.
	Jti string `json:"jti" mapstructure:"jti"`
	// Unix seconds. Token's `exp` claim for per-jti, or now+max-session-TTL
	// for user-wide. Past this point the token would naturally expire, so
	// the revocation row can be deleted.
	ExpiresAt int64 `json:"expires_at" mapstructure:"expires_at" validate:"required"`
}

type AuthDeleteSessionResponse struct {
	Revoked bool `json:"revoked"`
}

type AuthCheckSessionRequest struct {
	UserId string `json:"user_id" mapstructure:"user_id" validate:"required"`
	// Optional. If empty, only user-wide revocations are considered.
	Jti string `json:"jti" mapstructure:"jti"`
	// Unix seconds — the token's `iat` claim. Compared against the stored
	// user-wide `revoked_at` to decide whether the token predates a logout.
	Iat int64 `json:"iat" mapstructure:"iat" validate:"required"`
}

type AuthCheckSessionResponse struct {
	Revoked bool `json:"revoked"`
}

func requestContext(ctx *security.RequestContext) context.Context {
	if ctx != nil {
		if c := ctx.GetContext(); c != nil {
			return c
		}
	}
	return context.Background()
}

func DeleteSession(ctx *security.RequestContext, request AuthDeleteSessionRequest) (AuthDeleteSessionResponse, error) {
	if err := common.ValidateStruct(request); err != nil {
		return AuthDeleteSessionResponse{}, err
	}

	now := time.Now()
	// Clamp: if expires_at is already in the past (clock skew, bad input),
	// keep the row a minute rather than writing one that is already dead, so
	// an immediate replay of the in-flight request is still caught.
	expiresAt := time.Unix(request.ExpiresAt, 0)
	if expiresAt.Before(now.Add(time.Minute)) {
		expiresAt = now.Add(time.Minute)
	}

	key := revocationUserKeyPrefix + request.UserId
	if request.Jti != "" {
		key = revocationJtiKeyPrefix + request.Jti
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AuthDeleteSessionResponse{}, fmt.Errorf("session revocation: %w", err)
	}
	c, cancel := context.WithTimeout(requestContext(ctx), sessionRevocationWriteTimeout)
	defer cancel()

	// A repeated logout keeps the later revoked_at (every token issued before
	// it is revoked) and the later expiry.
	if _, err := dbms.Db.ExecContext(c, `
		INSERT INTO public.session_revocations (key, revoked_at, expires_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE SET
			revoked_at = GREATEST(session_revocations.revoked_at, EXCLUDED.revoked_at),
			expires_at = GREATEST(session_revocations.expires_at, EXCLUDED.expires_at)`,
		key, now.Unix(), expiresAt); err != nil {
		return AuthDeleteSessionResponse{}, fmt.Errorf("session revocation: recording %s: %w", strings.SplitN(key, ":", 2)[0], err)
	}

	// Best effort, outside the upsert: SKIP LOCKED so concurrent logouts never
	// wait on each other's cleanup, and a failure only delays it.
	if _, err := dbms.Db.ExecContext(c, `
		DELETE FROM public.session_revocations
		WHERE key IN (
			SELECT key FROM public.session_revocations
			WHERE expires_at < now()
			LIMIT $1
			FOR UPDATE SKIP LOCKED)`, sessionRevocationPruneBatch); err != nil {
		slog.Warn("session revocation: pruning expired rows failed", "error", err)
	}

	return AuthDeleteSessionResponse{Revoked: true}, nil
}

func CheckSession(ctx *security.RequestContext, request AuthCheckSessionRequest) (AuthCheckSessionResponse, error) {
	if err := common.ValidateStruct(request); err != nil {
		return AuthCheckSessionResponse{}, err
	}

	keys := []string{revocationUserKeyPrefix + request.UserId}
	if request.Jti != "" {
		keys = append(keys, revocationJtiKeyPrefix+request.Jti)
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AuthCheckSessionResponse{}, fmt.Errorf("session revocation: %w", err)
	}
	c, cancel := context.WithTimeout(requestContext(ctx), sessionRevocationQueryTimeout)
	defer cancel()

	rows, err := dbms.Db.QueryContext(c, `
		SELECT key, revoked_at FROM public.session_revocations
		WHERE key = ANY($1) AND expires_at > now()`, pq.Array(keys))
	if err != nil {
		return AuthCheckSessionResponse{}, fmt.Errorf("session revocation: checking: %w", err)
	}
	defer func() { _ = rows.Close() }()

	found := map[string]int64{}
	for rows.Next() {
		var key string
		var revokedAt int64
		if err := rows.Scan(&key, &revokedAt); err != nil {
			return AuthCheckSessionResponse{}, fmt.Errorf("session revocation: checking: %w", err)
		}
		found[key] = revokedAt
	}
	if err := rows.Err(); err != nil {
		return AuthCheckSessionResponse{}, fmt.Errorf("session revocation: checking: %w", err)
	}

	return AuthCheckSessionResponse{Revoked: isRevoked(found, request)}, nil
}

// isRevoked decides from the live rows found for the request's keys.
func isRevoked(found map[string]int64, request AuthCheckSessionRequest) bool {
	// User-wide: every token issued before the logout. A token issued after
	// it is a fresh login and stays valid.
	if revokedAt, ok := found[revocationUserKeyPrefix+request.UserId]; ok && revokedAt > request.Iat {
		return true
	}
	if request.Jti != "" {
		if _, ok := found[revocationJtiKeyPrefix+request.Jti]; ok {
			return true
		}
	}
	return false
}
