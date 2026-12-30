import { cloudflareClientAddress } from '@lib/cloudflareClient';

// Header shapes are the ones prod's app actually receives (#44724): Cloudflare
// appends the client, traefik appends the Cloudflare edge it connected from,
// the nginx sidecar appends traefik's pod address, and Next sees nginx on
// loopback.
function req(xff: string | undefined, extra: Record<string, string> = {}, peer = '127.0.0.1') {
  return { headers: { ...(xff === undefined ? {} : { 'x-forwarded-for': xff }), ...extra }, socket: { remoteAddress: peer } };
}

describe('cloudflareClientAddress', () => {
  it('takes the client Cloudflare reports, ignoring what the client wrote', () => {
    const forged = req('192.0.2.77, 203.0.113.9, 162.158.235.10, 172.31.39.9', { 'cf-connecting-ip': '203.0.113.9' });
    expect(cloudflareClientAddress(forged)).toBe('203.0.113.9');
  });

  it('falls back to the entry Cloudflare appended when its header is missing or bad', () => {
    expect(cloudflareClientAddress(req('192.0.2.77, 203.0.113.9, 162.158.235.10, 172.31.39.9'))).toBe('203.0.113.9');
    expect(cloudflareClientAddress(req('203.0.113.9, 162.158.235.10, 172.31.39.9', { 'cf-connecting-ip': 'not-an-ip' }))).toBe('203.0.113.9');
  });

  it('handles IPv6 clients and IPv6 Cloudflare edges', () => {
    expect(cloudflareClientAddress(req('2409:4081:2e09:ff00::6acb, 162.158.1.1, 172.31.1.1'))).toBe('2409:4081:2e09:ff00::6acb');
    expect(cloudflareClientAddress(req('203.0.113.9, 2606:4700::1, 10.0.0.5'))).toBe('203.0.113.9');
  });

  // A Worker can send any X-Forwarded-For, but Cloudflare sets
  // CF-Connecting-IP to one fixed address for every Worker subrequest.
  it('keys every Cloudflare Worker on the address Cloudflare gives it', () => {
    const worker = req('192.0.2.1, 2a06:98c0:3600::103, 162.158.1.1, 172.31.1.1', { 'cf-connecting-ip': '2a06:98c0:3600::103' });
    expect(cloudflareClientAddress(worker)).toBe('2a06:98c0:3600::103');
  });

  // Sent straight to the load balancer, traefik replaces the header with the
  // real peer. A forged Cloudflare header must not be believed there.
  it('ignores Cloudflare headers on a request that did not come through Cloudflare', () => {
    expect(cloudflareClientAddress(req('198.51.100.4, 172.31.39.9', { 'cf-connecting-ip': '203.0.113.200' }))).toBeUndefined();
    // Nor does a Cloudflare address the client wrote further left count.
    expect(cloudflareClientAddress(req('162.158.0.1, 198.51.100.4, 172.31.39.9', { 'cf-connecting-ip': '203.0.113.200' }))).toBeUndefined();
  });

  it('leaves every other topology to the caller', () => {
    expect(cloudflareClientAddress(req('10.128.0.5, 10.4.1.2'))).toBeUndefined(); // SNAT'd load balancer, private network only
    expect(cloudflareClientAddress(req(undefined))).toBeUndefined(); // local, no proxy
    expect(cloudflareClientAddress(req('unknown, 172.31.1.1'))).toBeUndefined(); // junk where the edge should be
    expect(cloudflareClientAddress(req('203.0.113.9, 198.51.100.1, 10.0.0.5'))).toBeUndefined(); // another CDN or proxy
    expect(cloudflareClientAddress(undefined)).toBeUndefined();
  });

  it('reads the edge from the socket when there is no proxy header at all', () => {
    expect(cloudflareClientAddress(req(undefined, { 'cf-connecting-ip': '203.0.113.9' }, '::ffff:162.158.1.1'))).toBe('203.0.113.9');
  });
});
