import type { NextApiRequest, NextApiResponse } from 'next';
import crypto from 'crypto';
import { context, propagation, trace, SpanStatusCode } from '@opentelemetry/api';
import { authenticateRequest, buildSessionVariables, staleTabTenant, tryBypassGraphQL } from '@lib/rpcGateway';
import { TENANT_CHANGED_CODE, TENANT_CHANGED_MESSAGE } from '@lib/tabTenant';
import { checkIdentityRateLimit, checkPreAuthRateLimit } from '@lib/rateLimitHooks';

const SLOW_THRESHOLD_MS = 500;

// Rate limiting is an EE feature. The budgets, the key derivation and the
// shared counters all live in `@ee/ratelimit`, which registers itself through
// `@lib/rateLimitHooks` at server boot. With nothing registered — an OSS
// build, where the EE tree is removed — both checks below admit every
// request and this gateway is unthrottled by design.

const THROTTLED_MESSAGE = 'Too many requests. Please retry in a moment.';

// GraphQL clients expect an `errors` array; keep the 429 and Retry-After so a
// caller that reads status codes can back off properly.
function sendThrottled(res: NextApiResponse, retryAfterSec: number) {
  res.setHeader('Retry-After', String(retryAfterSec));
  res.status(429).json({ errors: [{ message: THROTTLED_MESSAGE }] });
}

// NextAuth puts the user id in `sub`; bearer-synthesized JWTs carry the same
// shape. Fall back through the fields that identify a caller, and return an
// empty string when none is present — the limiter decides the fallback.
export function jwtSubject(jwt: Record<string, unknown> | null | undefined): string {
  if (!jwt) {
    return '';
  }
  const candidate = jwt.sub ?? jwt.email ?? jwt.userId;
  return typeof candidate === 'string' ? candidate : '';
}

export type GatewayHandlerOptions = {
  // OpenTelemetry tracer name + log prefix.
  tracerName: string;
  logPrefix: string;
};

// Shared GraphQL→RPC gateway request handler used by /api/graphql.
/**
 * A signal that aborts when the client stops waiting: the browser cancelled
 * (a panel's 30s deadline), or nginx cut the upstream read at its timeout.
 * `res` closes in both cases; `writableFinished` separates them from the
 * normal close that follows a sent response.
 */
export function clientGone(res: NextApiResponse): AbortSignal {
  const controller = new AbortController();
  // Already gone (left during auth or rate limiting): 'close' has fired and
  // will not fire again, so abort now.
  if (res.destroyed) controller.abort();
  else
    res.on('close', () => {
      if (!res.writableFinished) controller.abort();
    });
  return controller.signal;
}

export async function handleGatewayRequest(req: NextApiRequest, res: NextApiResponse, opts: GatewayHandlerOptions) {
  const t0 = performance.now();
  const tracer = trace.getTracer(opts.tracerName);
  const operationName = req.body?.operationName || 'unknown';

  // --- Extract or create traceparent ---
  let traceParent: string;
  const requestIds = req.headers['traceparent'];
  if (requestIds && requestIds.length > 0) {
    traceParent = Array.isArray(requestIds) ? requestIds[0] : requestIds;
  } else {
    const version = Buffer.alloc(1).toString('hex');
    const traceId = crypto.randomBytes(16).toString('hex');
    const id = crypto.randomBytes(8).toString('hex');
    const flags = '01';
    traceParent = `${version}-${traceId}-${id}-${flags}`;
  }

  const parentCtx = propagation.extract(context.active(), { traceparent: traceParent });
  const span = tracer.startSpan(`${opts.logPrefix}-handler`, undefined, parentCtx);

  await context.with(trace.setSpan(context.active(), span), async () => {
    const requestId =
      Array.isArray(req.headers['x-request-id']) && req.headers['x-request-id'].length > 0
        ? req.headers['x-request-id'][0]
        : (req.headers['x-request-id'] as string) || traceParent;

    const timing: Record<string, number> = {};
    // Who made the call, for the per-request log line: lets an alert count
    // calls per user or tenant, and shows which calls came from an API key.
    const caller = { auth: 'none', user_id: '', tenant_id: '' };

    try {
      const body = req.body;

      // --- Step 0: Throttle before authentication ---
      // authenticateRequest decrypts a bearer token or verifies a session
      // cookie on every call; an unauthenticated flood should not get that far.
      const preAuthCheck = await checkPreAuthRateLimit(req, 'graphql');
      if (!preAuthCheck.allowed) {
        span.setAttribute('ratelimit.denied', preAuthCheck.deniedBy ?? 'preauth');
        sendThrottled(res, preAuthCheck.retryAfterSec);
        return;
      }

      // --- Step 1: Authentication (NextAuth cookie OR Bearer token) ---
      // Two callers in practice: browser frontend (NextAuth session cookie)
      // and non-browser callers presenting a raw `sk-nb-…` API token as a
      // Bearer. authenticateRequest resolves both flows to the same shape.
      const authSpan = tracer.startSpan('authenticateUser', undefined, trace.setSpan(context.active(), span));
      const tGetToken = performance.now();
      let auth;
      try {
        auth = await authenticateRequest(req);
      } catch (e: any) {
        if (e?.name === 'AuthUnavailableError') {
          authSpan.recordException(e);
          authSpan.setStatus({ code: SpanStatusCode.ERROR, message: e.message });
          authSpan.end();
          res.setHeader('Retry-After', '5');
          res.status(503).json({
            errors: [{ message: 'Metastore unavailable', extensions: { code: 'SERVICE_UNAVAILABLE' } }],
          });
          return;
        }
        throw e;
      }
      timing.getToken_ms = Math.round(performance.now() - tGetToken);

      if (!auth || !auth.jwt) {
        authSpan.setStatus({ code: SpanStatusCode.ERROR, message: 'User not authenticated' });
        authSpan.end();
        res.status(401).json({
          error: 'not_authenticated',
          description: 'The user does not have an active session',
        });
        return;
      }
      authSpan.setStatus({ code: SpanStatusCode.OK });
      authSpan.end();
      timing.auth_total_ms = Math.round(performance.now() - t0);
      // A bearer is only ever an `sk-nb-` API key here; the browser sends a cookie.
      caller.auth = auth.token ? 'api_key' : 'session';
      const sessionVariables = buildSessionVariables(auth.jwt);
      caller.user_id = sessionVariables.user_id;
      caller.tenant_id = sessionVariables.tenant_id;

      // --- Step 1b: Per-caller budget ---
      // Passes the authenticated subject and lets the registered limiter
      // decide what to key on (and what to fall back to when there is none),
      // so no identity derivation lives on this side of the hook.
      const userCheck = await checkIdentityRateLimit(req, jwtSubject(auth.jwt), 'graphql');
      if (!userCheck.allowed) {
        span.setAttribute('ratelimit.denied', userCheck.deniedBy ?? 'user');
        sendThrottled(res, userCheck.retryAfterSec);
        return;
      }

      const jwtSessionToken = auth.jwt;
      const token = auth.token;

      // --- Step 1c: Stale tab ---
      // The tab pinned a tenant that another tab has since switched away from.
      // Refuse rather than act for the cookie's tenant on the old tenant's ids.
      const staleTenant = staleTabTenant(req, jwtSessionToken);
      if (staleTenant) {
        res
          .status(409)
          .setHeader('traceparent', traceParent)
          .setHeader('X-Request-ID', requestId)
          .json({ errors: [{ message: TENANT_CHANGED_MESSAGE, extensions: { code: TENANT_CHANGED_CODE, tenant: staleTenant } }] });
        return;
      }

      // --- Step 2: Forward to upstream services via the RPC gateway ---
      if (typeof body?.query !== 'string') {
        res
          .status(400)
          .setHeader('traceparent', traceParent)
          .setHeader('X-Request-ID', requestId)
          .json({ errors: [{ message: 'missing query body' }] });
        return;
      }

      const gatewaySpan = tracer.startSpan('rpcGateway', undefined, trace.setSpan(context.active(), span));
      const tGateway = performance.now();
      const result = await tryBypassGraphQL({
        query: body.query,
        variables: body.variables,
        jwt: jwtSessionToken,
        clientAuthorization: token ? `Bearer ${token}` : undefined,
        traceparent: traceParent,
        requestId,
        signal: clientGone(res),
      });
      timing.gateway_ms = Math.round(performance.now() - tGateway);

      if (result.handled) {
        gatewaySpan.setStatus({ code: SpanStatusCode.OK });
        gatewaySpan.end();
        res.status(result.status).setHeader('traceparent', traceParent).setHeader('X-Request-ID', requestId).json(result.body);
        return;
      }

      gatewaySpan.setAttribute('gateway.unhandled_reason', result.reason);
      gatewaySpan.setStatus({ code: SpanStatusCode.ERROR, message: `unhandled:${result.reason}` });
      gatewaySpan.end();
      res
        .status(502)
        .setHeader('traceparent', traceParent)
        .setHeader('X-Request-ID', requestId)
        .json({ errors: [{ message: `RPC gateway could not handle the operation: ${result.reason}` }] });

      span.setStatus({ code: SpanStatusCode.OK });
    } catch (error: any) {
      span.recordException(error);
      span.setStatus({ code: SpanStatusCode.ERROR, message: error.message });
      if (res.headersSent) {
        if (!res.writableEnded) res.end();
        return;
      }
      console.error('GraphQL gateway error:', error);
      res.status(500).setHeader('traceparent', traceParent).setHeader('X-Request-ID', requestId).json({
        code: error.code,
        error: error.message,
      });
    } finally {
      timing.total_ms = Math.round(performance.now() - t0);
      const totalMs = timing.total_ms;
      // trace_id from the forwarded traceparent (00-<trace_id>-<span_id>-<flags>)
      // so this line joins the backend services' logs for the same request in Loki.
      const traceId = traceParent.split('-')[1] || '';
      if (totalMs > SLOW_THRESHOLD_MS) {
        console.warn(
          '%s',
          JSON.stringify({
            severity: 'warn',
            prefix: opts.logPrefix,
            operationName,
            totalMs,
            trace_id: traceId,
            status: res.statusCode,
            ...caller,
            timing,
          })
        );
      } else {
        console.log(
          '%s',
          JSON.stringify({
            severity: 'info',
            prefix: opts.logPrefix,
            operationName,
            totalMs,
            trace_id: traceId,
            status: res.statusCode,
            ...caller,
            timing,
          })
        );
      }
      span.end();
    }
  });
}
