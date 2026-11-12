const brands: Record<string, { title?: string; colorTokens?: Record<string, string> }> = {
  'acme.example.com': { title: 'Acme <Ops>', colorTokens: { '--nb-bg-brand-button': '#A4CE4E' } },
  'house.example.com': { title: 'Nudgebee' },
};

jest.mock('@lib/serverBranding', () => ({
  resolveServerBranding: (host?: string | null) => (host ? brands[host] ?? null : null),
}));

import { brandingStyleBlock, getErrorHtml, marketplaceTitle, pageTitle } from '@lib/marketplaceCallbackHtml';

describe('marketplace callback branding', () => {
  const env = process.env.DEFAULT_TITLE;
  afterEach(() => {
    process.env.DEFAULT_TITLE = env;
  });

  it("names the request host's brand, HTML-escaped", () => {
    expect(marketplaceTitle('acme.example.com')).toBe('Acme &#60;Ops&#62;');
    expect(pageTitle('Welcome', 'acme.example.com')).toBe('Welcome - Acme &#60;Ops&#62;');
  });

  it('keeps the house title on the house host', () => {
    expect(pageTitle('Success', 'house.example.com')).toBe('Success - Nudgebee');
  });

  it('falls back to DEFAULT_TITLE, then to the house name, never to no name', () => {
    process.env.DEFAULT_TITLE = 'Fallback';
    expect(marketplaceTitle('unknown.example.com')).toBe('Fallback');
    delete process.env.DEFAULT_TITLE;
    expect(pageTitle('Failed', 'unknown.example.com')).toBe('Failed - Nudgebee');
  });

  it("inlines the host's colour tokens into the page", () => {
    expect(brandingStyleBlock('acme.example.com')).toContain('--nb-bg-brand-button: #A4CE4E;');
    expect(getErrorHtml('acme.example.com')).toContain('<title>Failed - Acme &#60;Ops&#62;</title>');
  });
});
