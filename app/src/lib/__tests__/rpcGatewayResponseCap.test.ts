/**
 * @jest-environment node
 *
 * The gateway must refuse an upstream body over the byte cap instead of
 * buffering it: a 165 MB ai_get_conversation_v3 response OOM-killed the app pod.
 */
jest.mock('next-auth/jwt', () => ({ getToken: jest.fn() }));
jest.mock('@lib/internal', () => ({ decodeSessionJWT: jest.fn(), decrypt: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn() }));

import { forwardAction, readUpstreamBodyCapped } from '@lib/rpcGateway';

function chunkedResponse(chunks: string[], headers: Record<string, string> = {}) {
  const enc = new TextEncoder();
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      chunks.forEach((c) => controller.enqueue(enc.encode(c)));
      controller.close();
    },
  });
  return new Response(body, { headers: { 'content-type': 'application/json', ...headers } });
}

describe('readUpstreamBodyCapped', () => {
  it('returns the body when it fits', async () => {
    expect(await readUpstreamBodyCapped(chunkedResponse(['{"a":', '1}']), 100)).toBe('{"a":1}');
  });

  it('stops reading once a streamed body passes the cap', async () => {
    expect(await readUpstreamBodyCapped(chunkedResponse(['x'.repeat(60), 'y'.repeat(60)]), 100)).toBeNull();
  });

  it('refuses up front when content-length is over the cap', async () => {
    expect(await readUpstreamBodyCapped(chunkedResponse(['{}'], { 'content-length': '1000' }), 100)).toBeNull();
  });

  it('decodes multi-byte characters split across chunks', async () => {
    const bytes = new TextEncoder().encode('"é"');
    const body = new ReadableStream<Uint8Array>({
      start(c) {
        c.enqueue(bytes.slice(0, 2));
        c.enqueue(bytes.slice(2));
        c.close();
      },
    });
    expect(await readUpstreamBodyCapped(new Response(body), 100)).toBe('"é"');
  });
});

describe('forwardAction with an oversized upstream body', () => {
  const originalFetch = global.fetch;
  beforeEach(() => {
    process.env.SERVICE_API_SERVER_URL = 'http://api-server';
    process.env.RPC_MAX_UPSTREAM_RESPONSE_BYTES = '100';
  });
  afterEach(() => {
    global.fetch = originalFetch;
    delete process.env.RPC_MAX_UPSTREAM_RESPONSE_BYTES;
  });

  it('fails the request with a 502 instead of buffering it', async () => {
    global.fetch = jest.fn().mockResolvedValue(chunkedResponse(['x'.repeat(200)])) as any;
    const r = await forwardAction({
      method: 'ai_get_conversation_v3',
      params: {},
      sessionVariables: { role: 'super_admin', allowed_roles: ['super_admin'], permissions: [], user_id: 'u1', tenant_id: 't1' },
      tenantId: 't1',
      userId: 'u1',
      traceparent: '00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01',
      requestId: 'r1',
    } as any);
    expect(r.ok).toBe(false);
    expect(r.ok === false && r.error.kind === 'upstream_error' && r.error.status).toBe(502);
  });
});
