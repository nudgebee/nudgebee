// The real client behind Cloudflare, for code that keys on a caller's address.
//
// Cloudflare appends the connecting client to any X-Forwarded-For the client
// sent, so behind it the leftmost entry is whatever the client chose to write
// (#44724: a request to prod with `X-Forwarded-For: 192.0.2.77` arrived as
// `192.0.2.77, <client>, <cloudflare edge>`). The trustworthy entries are the
// ones on the right, added by proxies that saw a real TCP peer. So: walk back
// from the right over our own infrastructure (private and loopback
// addresses), and if the first address outside it is a Cloudflare edge, the
// request came through Cloudflare and its client is the one Cloudflare names.
//
// Anything else returns undefined, and callers keep their own rule. That is
// deliberate: taking "the rightmost public address" in general would key
// every user behind a corporate proxy on the proxy's address, throttling a
// whole organisation as one caller. Only Cloudflare is recognised, because it
// is the edge we run behind and the only one whose client header we can trust.
//
// CF-Connecting-IP is trusted only on that path. A request sent around
// Cloudflare cannot make our ingress record a Cloudflare address, since it
// cannot open a TCP connection from one; and Cloudflare overwrites the header
// itself, including for Workers, whose subrequests all carry one fixed address.

import { BlockList, isIP } from 'net';

type HeaderValue = string | string[] | undefined;

export type ForwardedRequest = {
  headers?: Record<string, HeaderValue>;
  socket?: { remoteAddress?: string };
};

function rangeList(cidrs: string[]): BlockList {
  const list = new BlockList();
  for (const cidr of cidrs) {
    const [net, prefix] = cidr.split('/');
    list.addSubnet(net, Number(prefix), isIP(net) === 6 ? 'ipv6' : 'ipv4');
  }
  return list;
}

// https://www.cloudflare.com/ips/ (checked 2026-11-19). Prod's traefik trusts
// the same IPv4 list (forwardedHeaders.trustedIPs). An edge outside this list
// is not recognised, and the caller's own rule applies, as before this file.
const CLOUDFLARE = rangeList([
  '173.245.48.0/20',
  '103.21.244.0/22',
  '103.22.200.0/22',
  '103.31.4.0/22',
  '141.101.64.0/18',
  '108.162.192.0/18',
  '190.93.240.0/20',
  '188.114.96.0/20',
  '197.234.240.0/22',
  '198.41.128.0/17',
  '162.158.0.0/15',
  '104.16.0.0/13',
  '104.24.0.0/14',
  '172.64.0.0/13',
  '131.0.72.0/22',
  '2400:cb00::/32',
  '2606:4700::/32',
  '2803:f800::/32',
  '2405:b500::/32',
  '2405:8100::/32',
  '2a06:98c0::/29',
  '2c0f:f248::/32',
]);

// Addresses our own proxies (nginx sidecar, ingress, nodes, load balancers)
// have: loopback, RFC 1918, carrier-grade NAT, link-local and IPv6 ULA.
const INFRASTRUCTURE = rangeList([
  '127.0.0.0/8',
  '10.0.0.0/8',
  '172.16.0.0/12',
  '192.168.0.0/16',
  '100.64.0.0/10',
  '169.254.0.0/16',
  '::1/128',
  'fc00::/7',
  'fe80::/10',
]);

function family(address: string): 'ipv4' | 'ipv6' | null {
  const version = isIP(address);
  return version === 4 ? 'ipv4' : version === 6 ? 'ipv6' : null;
}

function inList(list: BlockList, address: string): boolean {
  const type = family(address);
  return type !== null && list.check(address, type);
}

/** Trim, drop an IPv6 zone index, and unwrap an IPv4-mapped IPv6 address. */
export function normalizeAddress(raw: string | undefined): string {
  const bare = (raw ?? '').trim().split('%')[0];
  const mapped = /^::ffff:(\d{1,3}(?:\.\d{1,3}){3})$/i.exec(bare);
  return mapped ? mapped[1] : bare;
}

function firstHeader(value: HeaderValue): string | undefined {
  return Array.isArray(value) ? value.join(',') : value;
}

/**
 * The client address Cloudflare reports, when the request reached us through
 * Cloudflare; undefined otherwise (no proxy, a private network only, or an
 * edge that is not Cloudflare's).
 */
export function cloudflareClientAddress(req: ForwardedRequest | undefined): string | undefined {
  if (!req) {
    return undefined;
  }
  const headers = req.headers ?? {};
  // Each proxy appends the peer it received the request from, so reading right
  // to left is: the peer that connected to us, then each earlier hop.
  const chain = (firstHeader(headers['x-forwarded-for']) ?? '')
    .split(',')
    .map((part) => normalizeAddress(part))
    .filter(Boolean);
  const peer = normalizeAddress(req.socket?.remoteAddress);
  if (peer) {
    chain.push(peer);
  }

  let edge = chain.length - 1;
  while (edge >= 0 && inList(INFRASTRUCTURE, chain[edge])) {
    edge--;
  }
  if (edge < 0 || !inList(CLOUDFLARE, chain[edge])) {
    return undefined;
  }

  const reported = normalizeAddress(firstHeader(headers['cf-connecting-ip']));
  if (family(reported)) {
    return reported;
  }
  // Cloudflare appended the client just before its own edge.
  const appended = edge > 0 ? chain[edge - 1] : '';
  return family(appended) ? appended : undefined;
}
