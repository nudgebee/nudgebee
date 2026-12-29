import type { NextApiRequest, NextApiResponse } from 'next';
import crypto from 'crypto';
import { context, propagation, trace, SpanStatusCode } from '@opentelemetry/api';
import {
  authenticateRequest,
  buildSessionVariables,
  forwardAction,
  NO_TENANT_ROLE_MESSAGE,
  staleTabTenant,
  tokenScopeDeniedMessage,
  traceIdFromTraceparent,
} from '@lib/rpcGateway';
import { TENANT_CHANGED_CODE, TENANT_CHANGED_MESSAGE } from '@lib/tabTenant';
import { clientGone, jwtSubject } from '@lib/graphqlGatewayHandler';
import { checkIdentityRateLimit, checkPreAuthRateLimit } from '@lib/rateLimitHooks';

// JSON-RPC 2.0 gateway. Thin protocol shell — auth, route lookup, envelope
// construction and upstream forwarding live in @lib/rpcGateway, shared with
// /api/graphql.

// JSON-RPC 2.0 reserved error codes (subset we emit)
const RPC_INVALID_REQUEST = -32600;
const RPC_METHOD_NOT_FOUND = -32601;
const RPC_INTERNAL_ERROR = -32603;
// Application errors use -32000 to -32099 (server errors range)
const RPC_AUTH_ERROR = -32001;
const RPC_UPSTREAM_ERROR = -32002;
const RPC_FORBIDDEN = -32003;
const RPC_TENANT_CHANGED = -32004;
const RPC_RATE_LIMITED = -32005;

const SLOW_THRESHOLD_MS = 500;

function rpcError(id: unknown, code: number, message: string, data?: unknown) {
  const err: { code: number; message: string; data?: unknown } = { code, message };
  if (data !== undefined) err.data = data;
  return { jsonrpc: '2.0', id: id ?? null, error: err };
}
function rpcResult(id: unknown, result: unknown) {
  return { jsonrpc: '2.0', id: id ?? null, result };
}

// 429 with Retry-After, so a script that reads status codes can back off. The
// budgets are EE (see @lib/rateLimitHooks); an OSS build never reaches this.
function sendRateLimited(res: NextApiResponse, id: unknown, retryAfterSec: number) {
  res.setHeader('Retry-After', String(retryAfterSec));
  res.status(429).json(rpcError(id, RPC_RATE_LIMITED, 'rate_limited', { retry_after_sec: retryAfterSec }));
}

// bodyParser sizeLimit kept in sync with /api/graphql so non-browser callers
// (nbctl, external API) can invoke the same actions — notably
// `ai_execute_investigation` with base64-inlined image attachments. If you
// raise/lower one, raise/lower the other.
export const config = {
  api: {
    responseLimit: false,
    bodyParser: {
      sizeLimit: '12mb',
    },
  },
};

export default async function handler(req: NextApiRequest, res: NextApiResponse) {
  const t0 = performance.now();
  const tracer = trace.getTracer('rpc-api');

  // --- Trace context ---
  let traceParent: string;
  const tpHeader = req.headers['traceparent'];
  if (tpHeader && tpHeader.length > 0) {
    traceParent = Array.isArray(tpHeader) ? tpHeader[0] : tpHeader;
  } else {
    const version = Buffer.alloc(1).toString('hex');
    const traceId = crypto.randomBytes(16).toString('hex');
    const id = crypto.randomBytes(8).toString('hex');
    traceParent = `${version}-${traceId}-${id}-01`;
  }
  const parentCtx = propagation.extract(context.active(), { traceparent: traceParent });
  const span = tracer.startSpan('rpc-handler', undefined, parentCtx);

  await context.with(trace.setSpan(context.active(), span), async () => {
    const requestId =
      Array.isArray(req.headers['x-request-id']) && req.headers['x-request-id'].length > 0
        ? req.headers['x-request-id'][0]
        : (req.headers['x-request-id'] as string) || traceParent;

    const timing: Record<string, number> = {};
    let methodForLog = 'unknown';
    let rpcId: unknown = null;
    // Who made the call, for the per-request log line: lets an alert count
    // calls per user or tenant, and shows which calls came from an API key.
    let authKind = 'none';
    let userIdForLog = '';
    let tenantIdForLog = '';

    res.setHeader('traceparent', traceParent);
    res.setHeader('X-Request-ID', requestId);

    try {
      if (req.method !== 'POST') {
        res.status(405).json(rpcError(null, RPC_INVALID_REQUEST, 'Only POST is supported'));
        return;
      }

      // --- Parse JSON-RPC envelope ---
      const body = req.body;
      if (!body || typeof body !== 'object' || Array.isArray(body)) {
        // Batch requests not supported yet
        res.status(400).json(rpcError(null, RPC_INVALID_REQUEST, 'Expected a single JSON-RPC request object'));
        return;
      }
      if (body.jsonrpc !== '2.0' || typeof body.method !== 'string') {
        res.status(400).json(rpcError(body.id ?? null, RPC_INVALID_REQUEST, 'Invalid JSON-RPC 2.0 envelope'));
        return;
      }
      rpcId = body.id ?? null;
      const method = body.method as string;
      methodForLog = method;
      const params = (body.params as Record<string, unknown> | undefined) || {};
      // Optional passthrough of the GraphQL selection string for handlers that
      // still parse `request_query` to determine which columns to return.
      const requestQuery = typeof body._query === 'string' ? (body._query as string) : '';

      // --- Throttle before authentication ---
      // authenticateRequest hashes and looks up a bearer token on every call,
      // so an unauthenticated flood should not get that far.
      const preAuthCheck = await checkPreAuthRateLimit(req, 'rpc');
      if (!preAuthCheck.allowed) {
        span.setAttribute('ratelimit.denied', preAuthCheck.deniedBy ?? 'preauth');
        sendRateLimited(res, rpcId, preAuthCheck.retryAfterSec);
        return;
      }

      // --- Authenticate ---
      const authSpan = tracer.startSpan('authenticateUser', undefined, trace.setSpan(context.active(), span));
      const tAuth = performance.now();
      let auth;
      try {
        auth = await authenticateRequest(req);
        timing.auth_ms = Math.round(performance.now() - tAuth);
      } catch (e: any) {
        authSpan.recordException(e);
        authSpan.setStatus({ code: SpanStatusCode.ERROR, message: e.message });
        authSpan.end();
        if (e?.name === 'AuthUnavailableError') {
          res.setHeader('Retry-After', '5');
          res.status(503).json(rpcError(rpcId, RPC_UPSTREAM_ERROR, 'service_unavailable'));
          return;
        }
        res.status(401).json(rpcError(rpcId, RPC_AUTH_ERROR, 'invalid_token'));
        return;
      }
      if (!auth) {
        authSpan.setStatus({ code: SpanStatusCode.ERROR, message: 'User not authenticated' });
        authSpan.end();
        res.status(401).json(rpcError(rpcId, RPC_AUTH_ERROR, 'not_authenticated'));
        return;
      }
      authSpan.setStatus({ code: SpanStatusCode.OK });
      authSpan.end();

      // session_variables require a JWT. authenticateRequest synthesizes one
      // from the bearer token in the Bearer-only flow (see
      // synthesizeJwtFromBearer in rpcGateway.ts), so the only way to land
      // here with auth.jwt null would be a verifiable failure that
      // authenticateRequest already converted to a null return. Keep this
      // guard as defense in depth.
      if (!auth.jwt) {
        res.status(401).json(rpcError(rpcId, RPC_AUTH_ERROR, 'not_authenticated'));
        return;
      }
      // A bearer is only ever an `sk-nb-` API key here; the browser sends a cookie.
      authKind = auth.token ? 'api_key' : 'session';
      const sessionVariables = buildSessionVariables(auth.jwt);
      const tenantId = sessionVariables.tenant_id;
      const userId = sessionVariables.user_id;
      userIdForLog = userId;
      tenantIdForLog = tenantId;

      // --- Per-caller budget ---
      const userCheck = await checkIdentityRateLimit(req, jwtSubject(auth.jwt), 'rpc');
      if (!userCheck.allowed) {
        span.setAttribute('ratelimit.denied', userCheck.deniedBy ?? 'user');
        sendRateLimited(res, rpcId, userCheck.retryAfterSec);
        return;
      }

      // A tab left on a tenant that another tab switched away from: refuse
      // rather than act for the cookie's tenant on the old tenant's ids.
      const staleTenant = staleTabTenant(req, auth.jwt);
      if (staleTenant) {
        res.status(409).json(rpcError(rpcId, RPC_TENANT_CHANGED, TENANT_CHANGED_MESSAGE, { code: TENANT_CHANGED_CODE, tenant: staleTenant }));
        return;
      }
      // --- Forward to upstream ---
      const fetchSpan = tracer.startSpan('rpc-upstream', undefined, trace.setSpan(context.active(), span));
      const tFetch = performance.now();
      const result = await forwardAction({
        method,
        params,
        requestQuery,
        sessionVariables,
        tenantId,
        userId,
        // Forward the Bearer token (for nbctl/automation callers only — empty
        // for browser-cookie flow). Upstreams gated by `forward_client_headers:
        // true` in actions.yaml receive this as `Authorization: Bearer …`.
        clientAuthorization: auth.token ? `Bearer ${auth.token}` : undefined,
        traceparent: traceParent,
        requestId,
        signal: clientGone(res),
      });
      timing.upstream_ms = Math.round(performance.now() - tFetch);

      if (!result.ok) {
        fetchSpan.setStatus({ code: SpanStatusCode.ERROR, message: result.error.kind });
        fetchSpan.end();
        switch (result.error.kind) {
          case 'method_not_found':
            res.status(404).json(rpcError(rpcId, RPC_METHOD_NOT_FOUND, `Method not found: ${method}`));
            return;
          case 'handler_unresolved':
            console.error(
              '%s',
              `[rpc-proxy] handler_unresolved method=${method} handler=${result.error.handler} missingEnv=${result.error.missingEnv.join(',')}`
            );
            res.status(500).json(rpcError(rpcId, RPC_INTERNAL_ERROR, `Handler URL unresolved for ${method}`));
            return;
          case 'no_tenant_role':
            res.status(403).json(rpcError(rpcId, RPC_FORBIDDEN, NO_TENANT_ROLE_MESSAGE, { code: 'NO_TENANT_ROLE' }));
            return;
          case 'forbidden':
            res.status(403).json(
              rpcError(
                rpcId,
                RPC_FORBIDDEN,
                // A grants-only caller (custom roles, no built-in role) has no role to
                // name; same wording as the GraphQL path (rpcGateway forwardErrorMessage).
                result.error.role
                  ? `Role '${result.error.role}' is not permitted to invoke '${method}'`
                  : `Your permissions do not allow '${method}'`,
                {
                  role: result.error.role,
                  allowedRoles: result.error.allowedRoles,
                }
              )
            );
            return;
          case 'token_scope_denied':
            res.status(403).json(rpcError(rpcId, RPC_FORBIDDEN, tokenScopeDeniedMessage(method), { code: 'TOKEN_SCOPE_DENIED' }));
            return;
          case 'upstream_unreachable':
            console.error(
              '%s',
              `[rpc-proxy] upstream_unreachable method=${result.error.method} url=${result.error.url} detail=${result.error.detail}`
            );
            res.status(502).json(rpcError(rpcId, RPC_UPSTREAM_ERROR, 'upstream_unreachable', { method: result.error.method }));
            return;
          case 'client_disconnected':
            // The socket is gone; there is nobody to answer.
            console.log('%s', `[rpc-proxy] client_disconnected method=${result.error.method} url=${result.error.url}`);
            res.end();
            return;
          case 'upstream_parse_failed':
            console.error(
              '%s',
              `[rpc-proxy] upstream_parse_failed method=${result.error.method} url=${result.error.url} detail=${result.error.detail}`
            );
            res.status(502).json(rpcError(rpcId, RPC_UPSTREAM_ERROR, 'upstream_parse_failed', { method: result.error.method }));
            return;
          case 'upstream_error':
            console.error('%s', `[rpc-proxy] upstream_error method=${result.error.method} url=${result.error.url} status=${result.error.status}`);
            res.status(result.error.status).json(
              rpcError(rpcId, RPC_UPSTREAM_ERROR, `upstream_${result.error.status}`, {
                method: result.error.method,
                trace_id: traceIdFromTraceparent(traceParent),
                payload: result.error.payload,
              })
            );
            return;
        }
      }

      fetchSpan.setStatus({ code: SpanStatusCode.OK });
      fetchSpan.end();
      res.status(200).json(rpcResult(rpcId, result.payload));
      span.setStatus({ code: SpanStatusCode.OK });
    } catch (err: any) {
      console.error('%s', `[rpc-proxy] unhandled error method=${methodForLog}`, err);
      span.recordException(err);
      span.setStatus({ code: SpanStatusCode.ERROR, message: err.message });
      if (!res.headersSent) {
        res.status(500).json(rpcError(rpcId, RPC_INTERNAL_ERROR, 'Internal server error'));
      } else if (!res.writableEnded) {
        res.end();
      }
    } finally {
      timing.total_ms = Math.round(performance.now() - t0);
      const totalMs = timing.total_ms;
      const logFn = totalMs > SLOW_THRESHOLD_MS ? console.warn : console.log;
      // trace_id from the forwarded traceparent (00-<trace_id>-<span_id>-<flags>)
      // so this line joins the backend services' logs for the same request in Loki.
      const traceId = traceParent.split('-')[1] || '';
      logFn(
        '%s',
        `[rpc-proxy] ${methodForLog} ${totalMs}ms trace_id=${traceId} status=${res.statusCode} auth=${authKind} user_id=${userIdForLog} tenant_id=${tenantIdForLog}`,
        JSON.stringify(timing)
      );
      span.end();
    }
  });
}
