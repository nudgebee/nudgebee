import { eventLabelsClause, eventSearchClause, formatLabelFilter, parseLabelFilter } from '@lib/eventSearch';

// The events search box must find a cloud alert by its alarm name or resource,
// not only by its title: a CloudWatch title carries just the instance id, so a
// search for the host name in the alarm returned nothing (#41158).
describe('eventSearchClause', () => {
  it('matches title, resource and alert name', () => {
    expect(eventSearchClause('web-01')).toEqual({
      _or: [{ title: { _ilike: '%web-01%' } }, { subject_name: { _ilike: '%web-01%' } }, { aggregation_key: { _ilike: '%web-01%' } }],
    });
  });

  it('trims the typed text and matches ILIKE wildcards literally', () => {
    expect(eventSearchClause('  a%b_ ')?._or[0]).toEqual({ title: { _ilike: '%a\\%b\\_%' } });
  });

  it('returns null for blank input', () => {
    expect(eventSearchClause('')).toBeNull();
    expect(eventSearchClause('   ')).toBeNull();
    expect(eventSearchClause(undefined)).toBeNull();
  });
});

// Cloud alerts carry their resource's tags as "tag.<key>" labels; the alert page
// shows them without the prefix, so that is how people type them.
describe('eventLabelsClause', () => {
  const contains = (key: string, value: string) => ({ labels: { _contains: JSON.stringify({ [key]: value }) } });

  it('matches a bare key as the alert label or the resource tag', () => {
    expect(eventLabelsClause('application-name=Citrix')).toEqual({
      _and: [{ _or: [contains('application-name', 'Citrix'), contains('tag.application-name', 'Citrix')] }],
    });
  });

  it('matches a tag.* key only as the tag', () => {
    expect(eventLabelsClause('tag.Patch Group=group-3-sun')).toEqual({ _and: [contains('tag.Patch Group', 'group-3-sun')] });
  });

  it('keeps values as strings and requires every pair', () => {
    expect(eventLabelsClause('status:401, method=POST')).toEqual({
      _and: [
        { _or: [contains('status', '401'), contains('tag.status', '401')] },
        { _or: [contains('method', 'POST'), contains('tag.method', 'POST')] },
      ],
    });
  });

  it('splits on the first = so keys may contain colons', () => {
    expect(parseLabelFilter('tag.aws:cloudformation:stack-name=orders:v2').pairs).toEqual([['tag.aws:cloudformation:stack-name', 'orders:v2']]);
  });

  it('reports pairs it cannot read and returns null when nothing parses', () => {
    expect(parseLabelFilter('noseparator, =x, k=').invalid).toEqual(['noseparator', '=x', 'k=']);
    expect(eventLabelsClause('noseparator')).toBeNull();
    expect(eventLabelsClause('')).toBeNull();
  });

  it('matches any of the values given for one key', () => {
    expect(eventLabelsClause('tag.app=Citrix, tag.app=Billing, tag.env=prod')).toEqual({
      _and: [{ _or: [contains('tag.app', 'Citrix'), contains('tag.app', 'Billing')] }, contains('tag.env', 'prod')],
    });
  });

  it('round-trips values with commas, quotes, colons and spaces', () => {
    const pairs: [string, string][] = [
      ['tag.team', 'Finance, Ops'],
      ['tag.window', 'Mon, 10:30'],
      ['tag.note', 'say "hi"'],
      ['tag.pad', ' x '],
      ['tag.env', 'prod'],
    ];
    expect(formatLabelFilter(pairs)).toBe('tag.team="Finance, Ops", tag.window="Mon, 10:30", tag.note="say ""hi""", tag.pad=" x ", tag.env=prod');
    expect(parseLabelFilter(formatLabelFilter(pairs))).toEqual({ pairs, invalid: [] });
  });

  it('still reports a typo after a valid pair', () => {
    expect(parseLabelFilter('tag.a=1, foo')).toEqual({ pairs: [['tag.a', '1']], invalid: ['foo'] });
    expect(parseLabelFilter('tag.a="open, k=v')).toEqual({ pairs: [], invalid: ['tag.a="open, k=v'] });
  });
});
