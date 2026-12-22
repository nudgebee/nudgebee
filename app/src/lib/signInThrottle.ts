// Throttle for magic-link sign-in requests (POST /api/auth/signin/email).
//
// Runs in the NextAuth route before NextAuth itself, so a refused request
// writes no verification token and sends no email. The budgets are EE and
// registered through `@lib/rateLimitHooks` (scope `signin_email`); with
// nothing registered, as in an OSS build, every request is admitted.
//
// Two budgets: per client address, and per email address. The second is the
// one that matters, because it stops anyone flooding a single inbox with
// sign-in links (on 2026-11-04 an attacker requested links for staff
// addresses from a pool of 89 proxy IPs, so a per-IP budget alone would not
// have bounded it).

import type { NextApiRequest, NextApiResponse } from 'next';
import { checkIdentityRateLimit, checkPreAuthRateLimit } from '@lib/rateLimitHooks';

/** Error code the sign-in page and /auth/error show a "wait and retry" message for. */
export const SIGNIN_THROTTLED_ERROR = 'TooManyRequests';

const ERROR_PATH = `/auth/error?error=${SIGNIN_THROTTLED_ERROR}`;

// Reads the route the way NextAuth does (next-auth/next/index.js): the first two
// decoded path segments, ignoring the rest. Matching on req.url instead lets
// /signin/email/x and /signin/%65mail send a link without being counted.
function isEmailSignInRequest(req: NextApiRequest): boolean {
  const route = req.query?.nextauth;
  return req.method === 'POST' && route?.[0] === 'signin' && route[1] === 'email';
}

/**
 * Longest address RFC 5321 allows (64 + "@" + 255). Anyone can post up to 1 MB as a
 * sign-in email, and Unicode normalisation or an email pattern on that much text
 * blocks the process for seconds, so check the length before either.
 */
export const MAX_EMAIL_LENGTH = 320;

/**
 * The address NextAuth will send the link to, normalised the way next-auth's
 * default `normalizeIdentifier` does it (next-auth/core/routes/signin.js).
 * Case, surrounding whitespace and a ",anything" after the domain all reach
 * the same inbox, so they must share one budget. Returns '' for an address
 * NextAuth would reject anyway; only the per-IP budget applies to those.
 */
export function normalizeSignInEmail(raw: unknown): string {
  if (typeof raw !== 'string' || raw.length > MAX_EMAIL_LENGTH) {
    return '';
  }
  const trimmed = raw.normalize('NFKC').trim();
  if ((trimmed.match(/@/g) ?? []).length !== 1 || trimmed.includes('"')) {
    return '';
  }
  const [local, domainPart] = trimmed.toLowerCase().split('@');
  const domain = domainPart.split(',')[0];
  if (!local || !domain || !domain.includes('.')) {
    return '';
  }
  return `${local}@${domain}`;
}

/**
 * The email provider's `normalizeIdentifier`. Replaces next-auth's default, which
 * has no length check, and keeps the address it sends to the one counted above.
 */
export function requireSignInEmail(raw: string): string {
  const email = normalizeSignInEmail(raw);
  if (!email) {
    throw new Error('Invalid email address format.');
  }
  return email;
}

async function refusedFor(req: NextApiRequest): Promise<number | null> {
  const ipCheck = await checkPreAuthRateLimit(req, 'signin_email');
  if (!ipCheck.allowed) {
    return ipCheck.retryAfterSec;
  }
  const email = normalizeSignInEmail(req.body?.email);
  if (!email) {
    return null;
  }
  const addressCheck = await checkIdentityRateLimit(req, email, 'signin_email');
  return addressCheck.allowed ? null : addressCheck.retryAfterSec;
}

/**
 * Answers a throttled magic-link request and returns true; returns false, and
 * writes nothing, for any other request.
 *
 * Fails open: an error from the limiter admits the request. Losing the
 * throttle for a while is better than nobody being able to sign in.
 */
export async function throttleEmailSignIn(req: NextApiRequest, res: NextApiResponse): Promise<boolean> {
  if (!isEmailSignInRequest(req)) {
    return false;
  }
  let retryAfterSec: number | null;
  try {
    retryAfterSec = await refusedFor(req);
  } catch (err: any) {
    console.error('[signin-throttle] rate limit check failed; admitting the request', err?.message ?? String(err));
    return false;
  }
  if (retryAfterSec === null) {
    return false;
  }

  res.setHeader('Retry-After', String(retryAfterSec));
  // Same reply shape as NextAuth's own errors (next-auth/next/index.js): the
  // client's signIn() posts json=true and reads the error code from an
  // absolute `url`; a plain form post gets a redirect to the error page.
  if (req.body?.json === 'true') {
    res.status(429).json({ url: absoluteUrl(ERROR_PATH) });
  } else {
    res.status(302).setHeader('Location', ERROR_PATH);
    res.end();
  }
  return true;
}

// signIn() only parses the URL to read `error`, so the origin just has to be
// valid; NEXTAUTH_URL is the deployment's own when it is set.
function absoluteUrl(path: string): string {
  try {
    return new URL(path, process.env.NEXTAUTH_URL).toString();
  } catch {
    return new URL(path, 'http://localhost').toString();
  }
}
