import type { NextApiRequest, NextApiResponse } from 'next';
import { normalizeSignInEmail, throttleEmailSignIn } from '@lib/signInThrottle';
import { registerGatewayRateLimiter, resetGatewayRateLimiter } from '@lib/rateLimitHooks';

function makeRes() {
  const res = {
    statusCode: 200,
    setHeader: jest.fn(() => res),
    status: jest.fn((code: number) => {
      res.statusCode = code;
      return res;
    }),
    json: jest.fn(() => res),
    end: jest.fn(() => res),
  };
  return res;
}

const signInRequest = { method: 'POST', url: '/api/auth/signin/email', headers: {}, socket: {}, body: { email: 'a@example.com', json: 'true' } };

describe('throttleEmailSignIn without an EE limiter', () => {
  afterEach(() => {
    resetGatewayRateLimiter();
    jest.restoreAllMocks();
  });

  // The OSS build registers no limiter; magic-link sign-in must keep working.
  it('admits every request when nothing is registered', async () => {
    const res = makeRes();
    for (let i = 0; i < 50; i++) {
      await expect(throttleEmailSignIn(signInRequest as unknown as NextApiRequest, res as unknown as NextApiResponse)).resolves.toBe(false);
    }
    expect(res.status).not.toHaveBeenCalled();
  });

  // A limiter fault (a bug, a Redis client that throws) must not take down
  // sign-in: losing the throttle for a while is the lesser failure.
  it('fails open when the limiter throws', async () => {
    jest.spyOn(console, 'error').mockImplementation(() => {});
    registerGatewayRateLimiter({
      preAuth: async () => {
        throw new Error('boom');
      },
    });
    const res = makeRes();

    await expect(throttleEmailSignIn(signInRequest as unknown as NextApiRequest, res as unknown as NextApiResponse)).resolves.toBe(false);
    expect(res.status).not.toHaveBeenCalled();
  });

  it('never consults the limiter for other NextAuth requests', async () => {
    const preAuth = jest.fn(async () => ({ allowed: false, retryAfterSec: 60 }));
    registerGatewayRateLimiter({ preAuth });
    const others = [
      { ...signInRequest, method: 'GET' },
      { ...signInRequest, url: '/api/auth/signin/google' },
      { ...signInRequest, url: '/api/auth/callback/email?token=t&email=a%40example.com' },
      { ...signInRequest, url: '/api/auth/session' },
    ];
    for (const req of others) {
      await expect(throttleEmailSignIn(req as unknown as NextApiRequest, makeRes() as unknown as NextApiResponse)).resolves.toBe(false);
    }
    expect(preAuth).not.toHaveBeenCalled();
  });
});

describe('normalizeSignInEmail', () => {
  // Every variant here reaches the same inbox through NextAuth, so all of
  // them must spend the same per-address budget.
  it.each(['victim@example.com', ' Victim@Example.COM ', 'victim@example.com,attacker.com', 'VICTIM@EXAMPLE.COM,x'])(
    'maps %p to the address NextAuth sends to',
    (raw) => {
      expect(normalizeSignInEmail(raw)).toBe('victim@example.com');
    }
  );

  it.each([undefined, '', 'no-at-sign', 'a@b@c.com', '"quoted"@example.com', 'a@localhost', 42])(
    'returns empty for %p, which NextAuth rejects',
    (raw) => {
      expect(normalizeSignInEmail(raw)).toBe('');
    }
  );
});
