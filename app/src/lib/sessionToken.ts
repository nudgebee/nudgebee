import { type JWT } from 'next-auth/jwt';
import type { NextApiRequest } from 'next';
import { authenticateRequest, AuthorizationUnavailableError, type AuthContext } from '@lib/rpcGateway';
import { readSessionToken } from '@lib/sessionCookie';

// Kept as the name the OAuth-integration routes already import. The implementation
// moved to @lib/sessionCookie so `rpcGateway` can use it too without a require cycle
// (this module imports rpcGateway).
export async function getSessionTokenResilient(req: NextApiRequest): Promise<JWT | null> {
  return readSessionToken(req);
}

// These routes call backends directly, not through forwardAction, so a scoped API key's
// scopes would never be checked here. Such a key is treated as unauthenticated.
function isScopedKey(auth: AuthContext | null): boolean {
  return !!auth && Array.isArray(auth.jwt.tokenScopes);
}

// authenticateRequest also loads the caller's grant set from the api-server and
// throws AuthorizationUnavailableError when it can't. These callers need
// identity only (tenant id / email), so an unreachable api-server falls back to
// the plain cookie rather than breaking an OAuth install midway. Any grant set
// an older cookie still carries is cleared: it is not current, so a route that
// also gates on roles (canManageMessagingPlatforms) refuses until the api-server
// is back. Any other failure — e.g. an API key that could not be checked —
// still propagates.
async function authenticateForIdentity(req: NextApiRequest): Promise<AuthContext | null> {
  try {
    return await authenticateRequest(req);
  } catch (e) {
    if (!(e instanceof AuthorizationUnavailableError)) throw e;
    const jwt = await getSessionTokenResilient(req);
    return jwt ? { token: '', jwt: { ...jwt, roles: [], permissions: [] } } : null;
  }
}

// Identity for integration OAuth routes: session cookie or encrypted bearer, plus the resilient cookie read.
export async function resolveRequestJwt(req: NextApiRequest): Promise<JWT | null> {
  const auth = await authenticateForIdentity(req);
  if (isScopedKey(auth)) return null;
  if (auth?.jwt) return auth.jwt;
  return getSessionTokenResilient(req);
}

// Like resolveRequestJwt but returns the full AuthContext ({ token, jwt }) for callers
// that also need the bearer (e.g. GitHub callback's clientAuthorization). The resilient
// fallback yields an empty token, which those callers treat as "no bearer to forward".
export async function resolveRequestAuth(req: NextApiRequest): Promise<AuthContext | null> {
  const auth = await authenticateForIdentity(req);
  if (isScopedKey(auth)) return null;
  if (auth?.jwt) return auth;
  const jwt = await getSessionTokenResilient(req);
  return jwt ? { token: '', jwt } : null;
}
