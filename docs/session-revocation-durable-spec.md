# Durable session revocations (#43454)

## Problem

A logout is recorded only in Redis.
- **Redis unreachable:** the check reads every token as not revoked.
- **Redis wiped:** every revocation is lost. A revoked browser cookie then works until it idles out (1h), and a revoked API/bearer JWT works for up to 24h.
- **Redis write fails at logout:** the NextAuth `signOut` event logs the error and the user sees a normal logout, but nothing was recorded.

Rejecting tokens whenever the check fails is not an option. The NextAuth `jwt` callback re-encodes a "revoked" session as empty, so a failure would log out every user, and they would stay logged out after it.

## Goal

A revocation recorded at logout keeps the token revoked whatever Redis does, including a single-node (in-memory cache) restart. The check lets a token through only when Postgres is unreachable, as it does today when its backend errors.

## Design: Postgres only

Redis in front of Postgres was considered and rejected (see the [design note on #43454](https://github.com/nudgebee/nudgebee-enterprise/issues/43454#issuecomment-6685435254)):
- the app stops waiting for the check after 1s, before a Redis-error fallback to Postgres could answer;
- detecting a wiped cache needs a marker key and a reload protocol, which adds concurrency windows to security code;
- the check is already an HTTP round trip with a 247ms p99, so a ~1ms primary-key lookup costs little.

1. **Table** `public.session_revocations` (new migration, plain DDL, new table so no lock concerns):
   - `key text primary key`: `user:<user_id>` or `jti:<jti>`, the same keys the cache uses today
   - `revoked_at bigint not null`: unix seconds
   - `expires_at timestamptz not null`
   - index on `expires_at`
2. **Write** (`DeleteSession`):
   - Upsert with `revoked_at = GREATEST(existing, new)` and `expires_at = GREATEST(existing, new)`.
   - An error returns to the caller.
   - Then, as a separate best-effort statement, delete up to 1000 expired rows, selected with `FOR UPDATE SKIP LOCKED`, so concurrent logouts never wait on each other's cleanup. A cleanup error is only logged.
3. **Read** (`CheckSession`): one query, `SELECT key, revoked_at FROM session_revocations WHERE key = ANY($1) AND expires_at > now()`. Return `Revoked: true` when either:
   - the `user:` row's `revoked_at > iat`, or
   - the `jti:` row is present.

   The query runs under its own 300ms timeout, so a saturated Metastore pool fails fast, inside the app's 1s budget. A query error returns an error. The app already treats that as a skipped check and lets the request through.
4. **Cache:** stop reading and writing the `session_revocations` cache namespace. Keys left in Redis expire on their own TTL, so no cleanup is needed.
5. **Rollout:** revocations made before deploy exist only in Redis.
   - The read checks Postgres only, so those logouts stop being honoured at deploy.
   - Worst case, a token revoked in the 24h before deploy works again until it expires.
   - Accepted: it is the same exposure a Redis wipe causes today, it is one-time, and dual-reading for 24h would need the cache code this change removes.
6. **App (separate follow-up PR):**
   - The `signOut` event's failure log becomes a fixed, countable `[sessionRevocation] session_revoke_failed` line, like `session_check_skipped`.
   - Correct the stale "Postgres table" comment in `sessionRevocation.ts`.
   - No change to the check itself.

   It is split out because any `app/src/` change needs an uploaded screenshot to pass `label-prs`, and this one has nothing visual.

## Acceptance criteria

Shown on dev, using the token the user held before logging out:

1. Logging out writes a `session_revocations` row.
2. **Redis wiped** (`FLUSHDB`): the old token is rejected (cookie: the session is cleared; bearer: 401).
3. **Redis unreachable** (NetworkPolicy blocking Redis): the old token is rejected, and the check's latency is unchanged from normal (it no longer touches Redis).
4. **Postgres unreachable:** requests with valid tokens still go through, and each logs `session_check_skipped`. No user is logged out.
5. Logging back in after a logout works (`iat > revoked_at`).
6. A failed write at logout logs `session_revoke_failed` (follow-up app PR).
7. `auth_check_session` p99 on dev is no worse than before (baseline 247ms).
8. Unit tests cover:
   - user-wide revoked (`revoked_at > iat`);
   - a fresh login after a revocation (`revoked_at <= iat`);
   - a `jti` hit;
   - no rows;
   - an expired row ignored;
   - an upsert keeping the greater `revoked_at`;
   - a query error returned.

## Out of scope

- Rejecting tokens when the check fails.
- Shortening the 24h bearer-token lifetime.
- Moving other cache namespaces to Postgres.
