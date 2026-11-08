/**
 * The gateway must not hand a raw database-driver error back to the browser —
 * those leak schema, SQL and sometimes row data. It redacts a message to a
 * generic one (with a correlation ref) only when a driver signature is present,
 * and leaves ordinary validation messages alone.
 */
// rpcGateway transitively imports @lib/internal (jose ESM); mock it and its
// peers so the module loads under jest, as the sibling rpcGateway tests do.
jest.mock('next-auth/jwt', () => ({ getToken: jest.fn() }));
jest.mock('@lib/internal', () => ({ decodeSessionJWT: jest.fn(), decrypt: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn() }));

import { sanitizeErrorMessage, sanitizeUpstreamErrorPayload } from '@lib/rpcGateway';

describe('sanitizeErrorMessage', () => {
  const dbErrors = [
    'pq: duplicate key value violates unique constraint "users_pkey"',
    'ERROR: relation "knowledge_base" does not exist (SQLSTATE 42P01)',
    'Code: 47. DB::Exception: Unknown identifier: tenant_id',
    'sql: no rows in result set',
    'pgx: failed to connect',
    'syntax error at or near "SELECT"',
  ];
  it.each(dbErrors)('redacts driver error: %s', (msg) => {
    expect(sanitizeErrorMessage(msg, 'req-1')).toBe('A database error occurred on the server (ref: req-1).');
  });

  it('redacts without a ref when none is given', () => {
    expect(sanitizeErrorMessage('pq: boom')).toBe('A database error occurred on the server.');
  });

  const plainMessages = [
    'account_id is required',
    'You do not have permission to perform this action.',
    'Rate limit exceeded. Please retry shortly.',
    'invalid date unit "foo"',
  ];
  it.each(plainMessages)('passes through non-driver message: %s', (msg) => {
    expect(sanitizeErrorMessage(msg, 'req-1')).toBe(msg);
  });
});

describe('sanitizeUpstreamErrorPayload', () => {
  it('redacts {message}', () => {
    expect(sanitizeUpstreamErrorPayload({ message: 'pq: bad' }, 'r9')).toEqual({
      message: 'A database error occurred on the server (ref: r9).',
    });
  });

  it('redacts {errors:[{message}]} and keeps other fields', () => {
    expect(sanitizeUpstreamErrorPayload({ code: 123, errors: [{ message: 'SQLSTATE 23505', field: 'x' }] }, 'r9')).toEqual({
      code: 123,
      errors: [{ message: 'A database error occurred on the server (ref: r9).', field: 'x' }],
    });
  });

  it('redacts [{message}] array envelope', () => {
    expect(sanitizeUpstreamErrorPayload([{ message: 'DB::Exception: nope' }], 'r9')).toEqual([
      { message: 'A database error occurred on the server (ref: r9).' },
    ]);
  });

  it('redacts a bare string payload', () => {
    expect(sanitizeUpstreamErrorPayload('sql: no rows in result set', 'r9')).toBe('A database error occurred on the server (ref: r9).');
  });

  it('passes a validation envelope through unchanged', () => {
    const payload = { message: 'account_id is required' };
    expect(sanitizeUpstreamErrorPayload(payload, 'r9')).toEqual({ message: 'account_id is required' });
  });
});
