import axios, { type AxiosInstance } from 'axios';
import { getGqlString } from '@lib/datetime';
import { reportAccessDeniedForOperation } from '@lib/accessDenied';
import { reportClientError } from '@lib/clientErrorReporter';
import { getTabTenantId, isTenantChangedResponse, reportSessionTenant, TAB_TENANT_HEADER, tenantFromChangedResponse } from '@lib/tabTenant';
import crypto from 'crypto';
//import { loadProgressBar } from 'axios-progress-bar';

const Axios: AxiosInstance = axios.create();

// Every browser request carries the tenant this tab pinned, so the gateway can
// refuse one from a tab whose tenant was switched away in another tab (see
// @lib/tabTenant). A refusal raises the tab's "reload" banner.
if (typeof window !== 'undefined') {
  Axios.interceptors.request.use((config) => {
    const tabTenantId = getTabTenantId();
    if (tabTenantId) config.headers.set(TAB_TENANT_HEADER, tabTenantId);
    return config;
  });
  Axios.interceptors.response.use(undefined, (error) => {
    if (isTenantChangedResponse(error?.response?.status, error?.response?.data)) {
      reportSessionTenant(tenantFromChangedResponse(error.response.data));
    }
    return Promise.reject(error);
  });
}

export const getClient = () => Axios;

function isServer() {
  return typeof window === 'undefined' ? true : false;
}

// Best-effort extraction of the GraphQL root field (≈ upstream action) from the
// operation document, e.g. `query GetPods { k8s_pods_v2(...) }` → "k8s_pods_v2".
function extractAction(doc: string): string | undefined {
  return doc.match(/\{\s*([A-Za-z_][A-Za-z0-9_]*)/)?.[1];
}

export function getGQLEndpoint() {
  // Browser only. Server-side callers go through the in-process gateway
  // registered on globalThis by instrumentation.ts (see queryGraphQL below).
  return '/api/graphql';
}

// Server-side GraphQL gateway entry point registered by instrumentation.ts
// on boot. Stashed on globalThis so this isomorphic file can call it without
// a static import (which would pull rpcGateway → rpcRoutes → fs/bcrypt into
// the browser bundle). Always present on the server post-boot; undefined on
// the client.
type ServerGateway = (opts: {
  query: string;
  variables: Record<string, unknown> | undefined;
  traceparent: string;
  requestId: string;
  // Trusted server-side override for the bypass's effective tenant context.
  // Honored only on the in-process server bypass path (never HTTP). Callers
  // MUST source this from a trusted server-only value (e.g. license.tenantId)
  // — NEVER from a client-supplied header or request-derived field, since
  // the bypass sidesteps the cookie-JWT tenant binding.
  tenantOverride?: string;
  signal?: AbortSignal;
}) => Promise<{ handled: true; status: number; body: any } | { handled: false; reason: string }>;

export function getRelayServerEndpoint() {
  return isServer() ? process.env.RELAY_SERVER_ENDPOINT || 'http://localhost:52832' : '/api/proxy/relay';
}

function getTraceHeaders(existingHeaders?: Record<string, string>): Record<string, string> {
  let traceParent = '';
  let requestId = '';
  if (existingHeaders && existingHeaders['traceparent']) {
    traceParent = existingHeaders['traceparent'];
  }
  if (existingHeaders && existingHeaders['x-request-id']) {
    requestId = existingHeaders['x-request-id'];
  }
  if (!traceParent) {
    const version = Buffer.alloc(1).toString('hex');
    const traceId = crypto.randomBytes(16).toString('hex');
    const id = crypto.randomBytes(8).toString('hex');
    const flags = '01';
    traceParent = `${version}-${traceId}-${id}-${flags}`;
  }
  if (!requestId) {
    requestId = traceParent;
  }

  return {
    traceparent: traceParent,
    'X-Request-ID': requestId,
  };
}

function getGQLDefaultHeaders(existingHeaders?: Record<string, string>) {
  const headers: Record<string, string> = getTraceHeaders(existingHeaders);
  // Merge any additional custom headers (e.g. x-tenant-id) that aren't trace or default headers
  if (existingHeaders) {
    for (const [key, value] of Object.entries(existingHeaders)) {
      if (!(key in headers)) {
        headers[key] = value;
      }
    }
  }
  headers['Content-Type'] = 'application/json';
  return headers;
}

export const queryGraphQL = async (
  operationsDoc: string,
  operationName: string,
  variables?: any,
  headers?: Record<string, string>,
  signal?: AbortSignal,
  // Typed, server-only override for the bypass's effective tenant. Honored
  // only on the in-process server gateway path; ignored on the HTTP path
  // (cookie-JWT remains authoritative there). Source from a trusted
  // server-only value — see ServerGateway.tenantOverride for the rule.
  serverTenantOverride?: string
) => {
  // Declared in function scope (not inside try) so the catch below can include
  // it in the API-failure report.
  const updatedVariables: any = {};
  try {
    if (variables) {
      for (const [k, v] of Object.entries(variables)) {
        if (v instanceof Date) {
          updatedVariables[k] = getGqlString(v);
        } else {
          updatedVariables[k] = v;
        }
      }
    }

    // Server-side callers (NextAuth callbacks, server-only API routes) go
    // through the in-process GraphQL gateway. The function is registered on
    // globalThis from instrumentation.ts at server boot. Falling back to an
    // HTTP request from inside the same process would just loop back through
    // /api/graphql to the same gateway, so we surface a clear error instead
    // if it's missing.
    if (isServer()) {
      const serverGateway = (globalThis as { __nbBypassGraphQLAsServer?: ServerGateway }).__nbBypassGraphQLAsServer;
      if (!serverGateway) {
        const msg = `[queryGraphQL] server gateway not registered for operation ${operationName}`;
        console.error(msg);
        return { data: { errors: [{ message: 'server_gateway_unavailable' }] }, status: 503 } as any;
      }
      const traceHdrs = getTraceHeaders(headers);
      const result = await serverGateway({
        query: operationsDoc,
        variables: updatedVariables,
        traceparent: traceHdrs.traceparent,
        requestId: traceHdrs['X-Request-ID'],
        tenantOverride: serverTenantOverride,
        signal,
      });
      if (result.handled) {
        if (result.body?.errors?.length) {
          console.log('[queryGraphQL] server gateway returned errors for', operationName, JSON.stringify(result.body.errors));
        }
        return { data: result.body, status: result.status } as any;
      }
      return { data: { errors: [{ message: `server_gateway_unhandled:${result.reason}` }] }, status: 502 } as any;
    }

    const result = await getClient().post(
      getGQLEndpoint(),
      {
        query: operationsDoc,
        variables: updatedVariables,
        operationName,
      },
      {
        headers: getGQLDefaultHeaders(headers),
        signal,
      }
    );

    if (result.status == 401 && !isServer()) {
      window.location.href = '/api/auth/signin';
    } else if (result.status == 500 && !isServer()) {
      if (result.data.errors && result.data.errors[0].extensions && result.data.errors[0].extensions.code == 'invalid-jwt') {
        window.location.href = '/api/auth/signin';
      }
    } else if (!isServer()) {
      // Surface a consolidated "access denied" toast naming the section that
      // failed to load when this operation 403s (GraphQL errors resolve with
      // status 200, so a denial otherwise renders as a silent empty section).
      reportAccessDeniedForOperation(operationName, result);
    }

    // Report GraphQL errors returned on a non-thrown response — the gateway
    // answers HTTP 200 with an `errors` array for most backend failures, which
    // the catch below never sees. Skip the invalid-jwt case (handled as a
    // redirect above) and 401.
    if (!isServer() && result?.data?.errors?.length && result.status !== 401) {
      const isInvalidJwt = result.data.errors[0]?.extensions?.code === 'invalid-jwt';
      if (!isInvalidJwt) {
        reportClientError({
          kind: 'api-failure',
          message: result.data.errors[0]?.message ?? 'graphql error',
          source: operationName,
          action: extractAction(operationsDoc),
          status: result.status,
          errors: result.data.errors,
          variables: updatedVariables,
          responseBody: result.data,
        });
      }
    }

    return result;
  } catch (error) {
    const e = error as any;
    const status = e?.response?.status;
    // A caller-initiated cancellation (the `signal` argument) is not a failure —
    // the consumer navigated away or superseded the request. Reporting it would
    // file a fake api-failure on every such navigation, and the fall-through
    // below would hand back a bare XHR as if it were a response. Rethrow so the
    // caller's own catch can ignore it.
    if (axios.isCancel(e)) {
      throw e;
    }
    console.error('error on api call', status ?? e?.code ?? 'unknown', e?.message);
    // Report genuine breaks (network failures, 4xx, 5xx) to Loki — 4xx like 403/422
    // are strong signals in real sessions (permission gaps, schema mismatches).
    // Skip 401 — that's the expected auth-expiry redirect below, not a failure.
    // Skip a stale-tab refusal too: the tab's banner handles it, and a stale tab
    // left polling would otherwise file one report per poll.
    if (!isServer() && status !== 401 && status !== 429 && !isTenantChangedResponse(status, e?.response?.data)) {
      reportClientError({
        kind: 'api-failure',
        message: e?.message ?? 'api call failed',
        stack: e?.stack,
        source: operationName,
        action: extractAction(operationsDoc),
        status,
        errors: e?.response?.data?.errors,
        variables: updatedVariables,
        responseBody: e?.response?.data,
      });
    }
    if (e.response?.status == 401 && !isServer()) {
      window.location.href = '/api/auth/signin';
    } else if (e.response?.status == 500 && !isServer()) {
      if (e.response?.data?.errors && e.response?.data?.errors[0].extensions && e.response?.data?.errors[0].extensions.code == 'invalid-jwt') {
        window.location.href = '/api/auth/signin';
      }
      // Hand the 500 back like any other failure, so the caller shows its message
      // rather than "no response" from an undefined result.
      return e.response;
    } else {
      return e.response || e.request;
    }
  }
};

// queryGraphQL RESOLVES (never rejects) on a GraphQL-level error — it returns
// { data: { data: null, errors: [...] } }. A caller that reads response.data.data
// straight through therefore turns a rejected mutation into a silent success (or
// a generic "failed" message with the real reason discarded). Route mutation/
// query results through this so the upstream message propagates as a thrown
// Error. Returns response.data.data for convenient chaining on the happy path.
export function unwrapGraphQL(response: any, fallback: string) {
  const errors = response?.data?.errors;
  if (errors?.length) throw new Error(errors[0]?.message || fallback);
  return response?.data?.data;
}

export type ParallelQueryConfig = {
  query: string;
  operationName: string;
  variables?: any;
  headers?: Record<string, string>;
  signal?: AbortSignal;
};

/**
 * Runs multiple GraphQL queries in parallel and merges their `data.data` fields
 * into a single response with the same shape as a regular `queryGraphQL` call.
 * Failed individual queries are silently skipped (their keys are absent from the result).
 */
export const queryGraphQLParallel = async (
  queries: ParallelQueryConfig[],
  acceptPartialData = true
): Promise<{ data: { data: Record<string, any>; errors?: any[] } }> => {
  const results = await Promise.allSettled(
    queries.map(({ query, operationName, variables, headers, signal }) => queryGraphQL(query, operationName, variables, headers, signal))
  );

  const mergedData: Record<string, any> = {};
  const allErrors: any[] = [];
  let firstError: any = null;

  for (let i = 0; i < results.length; i++) {
    const result = results[i];
    const opName = queries[i].operationName;
    if (result.status === 'fulfilled' && result.value?.data?.data) {
      Object.assign(mergedData, result.value.data.data);
      if (result.value?.data?.errors) allErrors.push(...result.value.data.errors);
    } else if (result.status === 'fulfilled' && result.value?.data?.errors) {
      console.error('[queryGraphQLParallel] GraphQL error', { opName, errors: result.value.data.errors });
      allErrors.push(...result.value.data.errors);
      if (!firstError) firstError = result.value;
    } else if (result.status === 'rejected') {
      console.error('[queryGraphQLParallel] Network error', { opName, reason: result.reason });
      if (!firstError) firstError = result.reason;
    }
  }

  if (firstError && !acceptPartialData) {
    return firstError;
  }

  const response: { data: { data: Record<string, any>; errors?: any[] } } = { data: { data: mergedData } };
  if (allErrors.length > 0) response.data.errors = allErrors;
  return response;
};

function parseQueryHeader(query: string): {
  variablesDecl: string;
  bodyStart: number;
  bodyEnd: number;
} | null {
  const opMatch = query.match(/^(query|mutation|subscription)\s+\w+/);
  if (!opMatch) return null;

  let pos = opMatch[0].length;
  while (pos < query.length && /\s/.test(query[pos])) pos++;

  let variablesDecl = '';
  if (query[pos] === '(') {
    let depth = 0;
    const start = pos;
    while (pos < query.length) {
      if (query[pos] === '(') depth++;
      else if (query[pos] === ')') {
        depth--;
        if (depth === 0) {
          pos++;
          break;
        }
      }
      pos++;
    }
    variablesDecl = query.slice(start, pos);
  }

  while (pos < query.length && /\s/.test(query[pos])) pos++;
  if (query[pos] !== '{') return null;

  return { variablesDecl, bodyStart: pos + 1, bodyEnd: query.lastIndexOf('}') };
}

function extractTopLevelFields(body: string): string[] {
  const fields: string[] = [];
  let braceDepth = 0;
  let parenDepth = 0;
  let fieldStart = -1;

  for (let i = 0; i < body.length; i++) {
    const ch = body[i];
    if (ch === '(') parenDepth++;
    else if (ch === ')') parenDepth--;
    else if (ch === '{' && parenDepth === 0) braceDepth++;
    else if (ch === '}' && parenDepth === 0) {
      braceDepth--;
      if (braceDepth === 0 && fieldStart !== -1) {
        fields.push(body.slice(fieldStart, i + 1).trim());
        fieldStart = -1;
      }
    } else if (braceDepth === 0 && parenDepth === 0) {
      if (fieldStart === -1 && /\S/.test(ch)) {
        fieldStart = i;
      } else if (fieldStart !== -1 && /\s/.test(ch)) {
        // Scalar field: peek ahead — flush only when no `{`, `(`, or `:` follows,
        // and the accumulated content doesn't end with `:` (alias prefix).
        let j = i + 1;
        while (j < body.length && /\s/.test(body[j])) j++;
        const nextCh = j < body.length ? body[j] : '';
        const currentToken = body.slice(fieldStart, i).trim();
        if (!currentToken.endsWith(':') && nextCh !== '{' && nextCh !== '(' && nextCh !== ':') {
          fields.push(currentToken);
          fieldStart = -1;
        }
      }
    }
  }

  // Flush any trailing scalar field
  if (fieldStart !== -1) {
    const remaining = body.slice(fieldStart).trim();
    if (remaining) fields.push(remaining);
  }

  return fields;
}

function parseVariableDeclarations(variablesDecl: string): Array<{ name: string; decl: string }> {
  if (!variablesDecl) return [];
  const inner = variablesDecl.slice(1, -1).trim();
  if (!inner) return [];
  const vars: Array<{ name: string; decl: string }> = [];
  let depth = 0;
  let start = 0;
  for (let i = 0; i <= inner.length; i++) {
    const ch = inner[i];
    if (ch === '[' || ch === '(') depth++;
    else if (ch === ']' || ch === ')') depth--;
    else if ((ch === ',' || i === inner.length) && depth === 0) {
      const part = inner.slice(start, i).trim();
      const m = part.match(/^\$(\w+)/);
      if (m) vars.push({ name: m[1], decl: part });
      start = i + 1;
    }
  }
  return vars;
}

/**
 * Drop-in replacement for `queryGraphQL` that auto-splits a multi-field query
 * into one request per top-level field, fires them all in parallel, and returns
 * a merged response with the same shape (`response.data.data.fieldName`).
 * Falls back to a single request if the query has only one field or cannot be parsed.
 */
export const splitAndParallelQuery = async (
  combinedQuery: string,
  operationName: string,
  variables?: any,
  headers?: Record<string, string>,
  signal?: AbortSignal
): Promise<{ data: { data: Record<string, any>; errors?: any[] } }> => {
  const trimmed = combinedQuery.trim();
  const header = parseQueryHeader(trimmed);

  if (!header) {
    return queryGraphQL(combinedQuery, operationName, variables, headers, signal);
  }

  const { variablesDecl, bodyStart, bodyEnd } = header;
  const fields = extractTopLevelFields(trimmed.slice(bodyStart, bodyEnd));

  if (fields.length <= 1) {
    return queryGraphQL(combinedQuery, operationName, variables, headers, signal);
  }

  const allVars = parseVariableDeclarations(variablesDecl);

  const queries: ParallelQueryConfig[] = fields.map((field, i) => {
    const alias = field.match(/^(\w+)/)?.[1] ?? `field${i}`;
    const opName = `${operationName}_${alias}`;
    const usedVars = allVars.filter((v) => new RegExp(`\\$${v.name}\\b`).test(field));
    const usedVarsDecl = usedVars.map((v) => v.decl).join(', ');
    const varsStr = usedVarsDecl ? `(${usedVarsDecl})` : '';
    const filteredVariables = variables ? Object.fromEntries(usedVars.map((v) => [v.name, variables[v.name]])) : undefined;
    return {
      query: `query ${opName}${varsStr} {\n  ${field}\n}`,
      operationName: opName,
      variables: filteredVariables,
      headers,
      signal,
    };
  });

  return queryGraphQLParallel(queries);
};

// GraphQL Name production: /[_A-Za-z][_0-9A-Za-z]*/ (covers Hasura operators
// like `_eq`, which lead with `_`). Keys outside it cannot be inlined.
const GRAPHQL_NAME = /^[_A-Za-z][_0-9A-Za-z]*$/;

export function gqlStringify(obj_from_json: any, enums: string[] = [], pkey = ''): string {
  if (typeof obj_from_json !== 'object') {
    if (enums && enums.indexOf(pkey) >= 0) {
      return obj_from_json;
    }
    return JSON.stringify(obj_from_json);
  }

  if (Array.isArray(obj_from_json)) {
    return `[${obj_from_json.map((o) => gqlStringify(o, enums, pkey)).join(',')}]`;
  }

  const ops = [
    '_eq',
    '_ne',
    '_lt',
    '_gt',
    '_le',
    '_ge',
    '_neq',
    '_in',
    '_nin',
    '_like',
    '_nlike',
    '_ilike',
    '_nilike',
    '_similar',
    '_nsimilar',
    '_is_null',
    '_is_null',
  ];
  const props = Object.keys(obj_from_json || {})
    .map((key) => {
      // Inlining emits `key:value` as a GraphQL object literal, whose keys must
      // be valid GraphQL Name tokens. A map keyed by something like
      // `app.kubernetes.io/name` produces invalid syntax and makes the gateway
      // reject the whole operation with a cryptic parse error (#40696). Such a
      // map belongs in a GraphQL *variable*, not inlined — fail loud in dev/test
      // so the next caller catches it here instead of as a 502 in production.
      if (process.env.NODE_ENV !== 'production' && !GRAPHQL_NAME.test(key)) {
        throw new Error(
          `gqlStringify: "${key}" is not a valid GraphQL object-literal key. ` + `Pass this object as a GraphQL variable instead of inlining it.`
        );
      }
      if (ops.indexOf(key) >= 0) {
        return `${key}:${gqlStringify(obj_from_json[key], enums, pkey)}`;
      }
      return `${key}:${gqlStringify(obj_from_json[key], enums, key)}`;
    })
    .join(',');
  return `{${props}}`;
}

// Escape a user-typed search term so SQL LIKE/ILIKE matches it literally instead of
// treating it as a pattern. `%`, `_` and the escape char `\` are special to ILIKE, so a
// typed `%` wrapped as `%…%` becomes `%%%` and matches every row (#40558). Callers wrap
// the result with their own `%…%`; this only escapes the literal part. Escaping `\` first
// (it is the escape char) is handled by the single-pass regex over the source string.
export function escapeLikePattern(value: string): string {
  return value.replace(/[\\%_]/g, '\\$&');
}
