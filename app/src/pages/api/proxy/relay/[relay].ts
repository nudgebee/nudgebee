import { readSessionToken } from '@lib/sessionCookie';
import { getServerSession } from 'next-auth/next';
import type { NextApiRequest, NextApiResponse } from 'next';
import { authOptions } from '@pages/api/auth/[...nextauth]';
import { decrypt, decodeSessionJWT } from '@lib/internal';
import { queryGraphQL } from '@lib/HttpService';
import { hasAccountAccess } from '@lib/accountAccess';
import { ALLOWED_RELAY_ENDPOINTS, relayForwardBody, resolveRelayAccountId } from '@lib/relayEndpoints';
import crypto from 'crypto';
import { context, propagation, trace, SpanStatusCode } from '@opentelemetry/api';

const relayEndpoint = process.env.RELAY_SERVER_ENDPOINT ?? 'http://localhost:52832';
const secretKey = process.env.RELAY_SERVER_SECRET_KEY ?? '';

export default async function handler(req: NextApiRequest, res: NextApiResponse) {
  const tracer = trace.getTracer('relay-api');
  const { relay } = req.query;

  // Validate the dynamic segment against the allowlist before doing any work, so
  // untrusted input never reaches the span name or the upstream fetch URL.
  const relaySegment = Array.isArray(relay) ? relay[0] : relay;
  if (!relaySegment || !ALLOWED_RELAY_ENDPOINTS.has(relaySegment)) {
    res.status(400).json({ error: 'invalid_relay_endpoint', description: 'Unknown relay endpoint' });
    return;
  }

  // --- Traceparent setup ---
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
  const span = tracer.startSpan(`relay-handler-${relaySegment}`, undefined, parentCtx);

  try {
    await context.with(trace.setSpan(context.active(), span), async () => {
      const requestId =
        Array.isArray(req.headers['x-request-id']) && req.headers['x-request-id'].length > 0
          ? req.headers['x-request-id'][0]
          : (req.headers['x-request-id'] as string) || traceParent;

      let token: string | null = null;
      const userDetails = { userId: '', tenantId: '' };

      // --- Step 1: Auth ---
      const authSpan = tracer.startSpan('authenticateUser', undefined, trace.setSpan(context.active(), span));
      try {
        if (req.headers.authorization) {
          const splits = req.headers.authorization.split(' ');
          if (splits.length > 1) {
            token = await decrypt(splits[1]);
          }
        }

        if (!token) {
          const session = await getServerSession(req, res, authOptions);
          if (session?.user) {
            const jwtToken = await readSessionToken(req);
            if (jwtToken) {
              userDetails.userId = jwtToken?.sub as string;
              userDetails.tenantId = (jwtToken?.tenant as any)?.id as string;
            }
            token = (jwtToken?.idToken as string) || null;
          }
        } else {
          const parsedToken = await decodeSessionJWT(token);
          const p = parsedToken.payload as Record<string, unknown>;
          // A scoped API key is limited to the RPC actions its scopes cover. This
          // proxy reaches the cluster directly (pod shell, kubectl) with no action
          // to match a scope against, so a scoped key is refused outright.
          if (Array.isArray(p.token_scopes)) {
            authSpan.setStatus({ code: SpanStatusCode.ERROR, message: 'Scoped API key' });
            res.status(403).json({ error: 'token_scope_denied', description: "A scoped API key can't use the relay proxy; use a full-access key" });
            return;
          }
          userDetails.userId = (p.user_id as string) || '';
          userDetails.tenantId = (p.tenant_id as string) || '';
        }

        if (!token) {
          authSpan.setStatus({ code: SpanStatusCode.ERROR, message: 'Unauthenticated' });
          res.status(401).json({ error: 'not_authenticated' });
          return;
        }

        authSpan.setStatus({ code: SpanStatusCode.OK });
      } catch (e: any) {
        authSpan.recordException(e);
        authSpan.setStatus({ code: SpanStatusCode.ERROR, message: e.message });
        res.status(401).json({ error: 'invalid_token' });
        return;
      } finally {
        authSpan.end();
      }

      // --- Step 2: Account Access Validation ---
      // Authorise exactly the account id the relay endpoint will act on; see
      // resolveRelayAccountId for which field each endpoint reads.
      const resolved = resolveRelayAccountId(relaySegment, req.body);
      if (!resolved.ok) {
        span.setStatus({ code: SpanStatusCode.ERROR, message: 'Invalid account_id' });
        res.status(400).json({ error: 'invalid_account_id', description: resolved.error });
        return;
      }
      const accountId = resolved.accountId ?? '';
      // Write access, for every `ws` action (start, exec, read, close): the pod shell
      // runs any command in the pod, `read` returns a session's output and `close`
      // ends it. The UI shows the terminal only to users with write access
      // (hasWriteAccess); read access let a read-only user open it anyway (#43742).
      if (!(await hasAccountAccess(userDetails.userId, userDetails.tenantId, accountId, traceParent, 'update'))) {
        span.setStatus({ code: SpanStatusCode.ERROR, message: 'Access denied' });
        res.status(403).json({ error: 'forbidden', description: 'Access denied' });
        return;
      }

      // --- Step 3: Relay request ---
      const forwardBody = JSON.stringify(relayForwardBody(relaySegment, req.body));
      const relaySpan = tracer.startSpan('relayFetch', undefined, trace.setSpan(context.active(), span));
      const headers: Record<string, string> = {
        'Content-Type': 'application/json',
        traceparent: traceParent,
        'X-Request-ID': requestId,
        'X-SECRET-KEY': secretKey,
        'X-USER-ID': userDetails.userId,
        'X-TENANT-ID': userDetails.tenantId,
      };

      let status = 'SUCCESS';
      const startDate = new Date();
      let success = false;

      try {
        let attempt = 3;
        while (attempt > 0 && !success) {
          const response = await fetch(`${relayEndpoint}/${relaySegment}`, {
            headers,
            body: forwardBody,
            method: 'post',
          });

          if (response.ok) {
            const data = await response.json();
            relaySpan.setStatus({ code: SpanStatusCode.OK });
            res.status(200).setHeader('traceparent', traceParent).setHeader('X-Request-ID', requestId).json(data);
            success = true;
          } else {
            const error = await response.json();
            if (error['code'] === 'ECONNRESET') {
              attempt--;
              continue;
            } else {
              relaySpan.setStatus({
                code: SpanStatusCode.ERROR,
                message: `Relay error ${response.status}`,
              });
              status = 'FAILURE';
              res.status(response.status).json(error);
              return;
            }
          }
        }

        if (!success) {
          status = 'FAILURE';
          relaySpan.setStatus({ code: SpanStatusCode.ERROR, message: 'Retries exhausted' });
          res.status(500).json({ error: 'InternalServerError' });
        }
      } catch (err: any) {
        relaySpan.recordException(err);
        relaySpan.setStatus({ code: SpanStatusCode.ERROR, message: err.message });
        status = 'FAILURE';
        res.status(500).json({ error: 'internal_error' });
      } finally {
        relaySpan.end();
      }

      // --- Step 4: Post-processing (Audit / History) ---
      const diff = new Date().getTime() - startDate.getTime();
      const postSpan = tracer.startSpan('postProcessing', undefined, trace.setSpan(context.active(), span));
      try {
        if (req.body.track_history) {
          await queryGraphQL(
            `mutation UserHistory($request: UserHistoryInput!) {
              users_create_history(request: $request) {
                status
              }
            }`,
            'UserHistory',
            {
              request: {
                account_id: req.body.body?.account_id,
                module: req.body.body?.action_name || 'relay_action',
                data: JSON.stringify(req.body.body),
                duration: diff,
                status,
              },
            },
            {
              traceParent,
              'x-request-id': requestId,
            }
          );
          postSpan.setStatus({ code: SpanStatusCode.OK });
        }
      } catch (e: any) {
        postSpan.recordException(e);
        postSpan.setStatus({ code: SpanStatusCode.ERROR, message: e.message });
      } finally {
        postSpan.end();
      }

      if (status === 'SUCCESS') {
        span.setStatus({ code: SpanStatusCode.OK });
      } else {
        span.setStatus({ code: SpanStatusCode.ERROR, message: 'Relay flow failed' });
      }
    });
  } catch (error: any) {
    span.recordException(error);
    span.setStatus({ code: SpanStatusCode.ERROR, message: error.message });
    res.status(500).json({ error: 'internal_server_error' });
  } finally {
    span.end();
  }
}
