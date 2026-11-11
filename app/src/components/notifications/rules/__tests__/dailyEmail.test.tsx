import React from 'react';
import { render, screen } from '@testing-library/react';
import { RuleSentence } from '../RuleParts';
import { newRule } from '../model';
import { cleanSubjectPrefix, dailyEmailOff, dailyEmailRecipients, hourOptions, nextSendLabel } from '../dailyEmail';

const DAY = 24 * 3600e3;
const daily = (patch = {}) => newRule({ types: ['daily_recap'], ...patch });

describe('dailyEmailOff', () => {
  const now = Date.parse('2026-11-11T12:00:00Z');
  it('is on with no rule, a Send rule, or a turned-off rule', () => {
    expect(dailyEmailOff(undefined, now)).toBe(false);
    expect(dailyEmailOff(daily(), now)).toBe(false);
    expect(dailyEmailOff(daily({ action: 'drop', active: false }), now)).toBe(false);
  });
  it('is off while Don’t send applies, and on again once its date has passed', () => {
    expect(dailyEmailOff(daily({ action: 'drop' }), now)).toBe(true);
    expect(dailyEmailOff(daily({ action: 'drop', until: new Date(now + DAY).toISOString() }), now)).toBe(true);
    expect(dailyEmailOff(daily({ action: 'drop', until: new Date(now - DAY).toISOString() }), now)).toBe(false);
  });
  it('is off while a Send rule is paused', () => {
    expect(dailyEmailOff(daily({ until: new Date(now + DAY).toISOString() }), now)).toBe(true);
  });
});

describe('dailyEmailRecipients', () => {
  it('reads the extra address and the left-out users', () => {
    const rule = daily({ mappings: [{ platform: 'email', channels: { emails: ['ops@x.com'], exclusion_emails: ['a@x.com'] } }] });
    expect(dailyEmailRecipients(rule)).toEqual({ also: ['ops@x.com'], excluded: ['a@x.com'] });
    expect(dailyEmailRecipients(undefined)).toEqual({ also: [], excluded: [] });
    const gaps = daily({ mappings: [{ platform: 'email', channels: { emails: ['', 'ops@x.com'], exclusion_emails: [null, 'a@x.com'] } }] });
    expect(dailyEmailRecipients(gaps)).toEqual({ also: ['ops@x.com'], excluded: ['a@x.com'] });
  });
});

describe('cleanSubjectPrefix', () => {
  it('drops line breaks and caps at 20 characters', () => {
    expect(cleanSubjectPrefix('[Prod]\r\nBcc: x')).toBe('[Prod]Bcc: x');
    expect(Array.from(cleanSubjectPrefix('é'.repeat(25)))).toHaveLength(20);
  });
});

describe('send hours', () => {
  it('offers all 24 hours, once each', () => {
    const values = hourOptions().map((o) => Number(o.value));
    expect(values).toHaveLength(24);
    expect(new Set(values).size).toBe(24);
  });
  it('names the next occurrence', () => {
    expect(nextSendLabel(5, new Date('2026-11-11T12:00:00Z'))).toMatch(/^(today|tomorrow), /);
  });
});

describe('RuleSentence for the daily email', () => {
  it('ends with the send time, after the channel badge', () => {
    const rule = daily({ mappings: [{ platform: 'email', channels: { emails: ['ops@x.com'], exclusion_emails: [] } }] });
    const { container } = render(<RuleSentence rule={rule} accountName={() => ''} dailyTime='10:30 AM' />);
    expect(screen.getByText('every day at 10:30 AM')).toBeInTheDocument();
    expect(container.textContent).toMatch(/every day at 10:30 AM\.$/);
  });
  it('says nothing about time for other rules or a Don’t send rule', () => {
    const { container: other } = render(<RuleSentence rule={newRule()} accountName={() => ''} dailyTime='10:30 AM' />);
    expect(other.textContent).not.toMatch(/every day/);
    const { container: off } = render(<RuleSentence rule={daily({ action: 'drop' })} accountName={() => ''} dailyTime='10:30 AM' />);
    expect(off.textContent).not.toMatch(/every day/);
  });
});
