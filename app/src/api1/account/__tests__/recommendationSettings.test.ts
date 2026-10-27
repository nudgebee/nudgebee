import {
  buildAbandonedResourceValue,
  buildCertificateExpiryValue,
  parseAbandonedResource,
  parseCertificateExpiry,
} from '@api1/account/recommendationSettings';

describe('certificate expiry setting', () => {
  it('saves a blank or zero field as blank so the default applies again', () => {
    expect(buildCertificateExpiryValue('')).toBe('');
    expect(buildCertificateExpiryValue('0')).toBe('');
    expect(buildCertificateExpiryValue('  ')).toBe('');
  });

  it('saves a positive whole number of days', () => {
    expect(buildCertificateExpiryValue('60')).toBe('60');
  });

  it('shows nothing stored, blank or zero as an empty field', () => {
    expect(parseCertificateExpiry(undefined)).toBe('');
    expect(parseCertificateExpiry('')).toBe('');
    expect(parseCertificateExpiry('0')).toBe('');
  });

  it('shows a stored value whether it is text or a number', () => {
    expect(parseCertificateExpiry('45')).toBe('45');
    expect(parseCertificateExpiry(45)).toBe('45');
  });
});

describe('abandoned app setting', () => {
  it('saves {} when both fields are cleared', () => {
    expect(buildAbandonedResourceValue({ networkThreshold: '', observationDays: '0' })).toBe('{}');
  });

  it('keeps a filled field when the other one is cleared', () => {
    expect(JSON.parse(buildAbandonedResourceValue({ networkThreshold: '', observationDays: '14' }))).toEqual({ observation_days: 14 });
    expect(JSON.parse(buildAbandonedResourceValue({ networkThreshold: '8000', observationDays: '' }))).toEqual({ network_threshold: 8000 });
  });

  it('reads stored numbers and numeric strings, and leaves missing fields empty', () => {
    expect(parseAbandonedResource('{"network_threshold":"8000","observation_days":14}')).toEqual({
      networkThreshold: '8000',
      observationDays: '14',
    });
    expect(parseAbandonedResource('{}')).toEqual({ networkThreshold: '', observationDays: '' });
    expect(parseAbandonedResource(undefined)).toEqual({ networkThreshold: '', observationDays: '' });
  });
});
