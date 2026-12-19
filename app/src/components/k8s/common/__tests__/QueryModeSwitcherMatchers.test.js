import { chipsToBlockLabelMatchers } from '../QueryModeSwitcher';
import { generateQuery, groupSameLabelChips } from '../LogGenerateQuery';

// #42845: two `namespace =` chips mean "datadog OR rabbit", and two `!=` chips "neither",
// for every provider. Each place chips become a query groups them the same way
// (groupSameLabelChips): the Code tab sends one _in / _not_in matcher with the raw values
// and the backend renders it; the Builder renders the same list itself.
const block = (...items) => ({ queryItems: items.map((it, i) => ({ id: i, ...it })) });
const twoNamespaces = [
  { label: 'namespace', operator: '=', value: 'datadog' },
  { label: 'namespace', operator: '=', value: 'rabbit' },
];

describe('groupSameLabelChips', () => {
  it('groups same-label = chips into _in and != chips into _not_in, with raw values', () => {
    expect(
      groupSameLabelChips([
        { label: 'pod', operator: '_eq', value: 'a.b' },
        { label: 'ns', operator: '!=', value: 'x' },
        { label: 'pod', operator: '=', value: 'c+d' },
        { label: 'ns', operator: '_neq', value: 'y' },
      ])
    ).toEqual([
      { label: 'pod', operator: '_in', value: ['a.b', 'c+d'] },
      { label: 'ns', operator: '_not_in', value: ['x', 'y'] },
    ]);
  });

  it('leaves single chips and mixed operators on one label as they are', () => {
    const chips = [
      { label: 'ns', operator: '=', value: 'a' },
      { label: 'ns', operator: '!=', value: 'b' },
      { label: 'pod', operator: '_regex', value: 'x.*' },
    ];
    expect(groupSameLabelChips(chips)).toEqual(chips);
  });
});

describe('chipsToBlockLabelMatchers — the Code tab (#42845)', () => {
  it('sends same-label chips as one list matcher for every provider, values unescaped', () => {
    for (const provider of ['prometheus', 'signoz', 'datadog', 'dynatrace', 'newrelic', 'splunk', 'ES']) {
      expect(chipsToBlockLabelMatchers(block(...twoNamespaces), provider)).toEqual([
        { label: 'namespace', operator: '_in', values: ['datadog', 'rabbit'] },
      ]);
    }
    const notEq = block({ label: 'pod', operator: '!=', value: 'a.b' }, { label: 'pod', operator: '!=', value: 'c+d' });
    expect(chipsToBlockLabelMatchers(notEq)).toEqual([{ label: 'pod', operator: '_not_in', values: ['a.b', 'c+d'] }]);
  });

  it('keeps single chips as one matcher with a value, in chip order', () => {
    const b = block({ label: 'namespace', operator: '=', value: 'datadog' }, { label: 'pod', operator: '!=', value: 'x' });
    expect(chipsToBlockLabelMatchers(b)).toEqual([
      { label: 'namespace', operator: '_eq', value: 'datadog' },
      { label: 'pod', operator: '_neq', value: 'x' },
    ]);
  });
});

describe('generateQuery — the Builder renders the same OR (#42845)', () => {
  const metric = (provider) => generateQuery(provider, twoNamespaces, [], 'cpu', 'avg', [], 'metrics');

  it('PromQL family: one anchored alternation', () => {
    for (const p of ['prometheus', 'victoria-metrics', 'chronosphere', 'openobserve', 'cubeapm']) {
      expect(metric(p)).toBe('cpu{namespace=~"datadog|rabbit"}');
    }
  });

  it('Datadog: IN / NOT IN, and != as a negated tag', () => {
    expect(metric('datadog')).toBe('avg:cpu{namespace IN (datadog,rabbit)}');
    const notEq = [
      { label: 'namespace', operator: '!=', value: 'a' },
      { label: 'namespace', operator: '!=', value: 'b' },
    ];
    expect(generateQuery('datadog', notEq, [], 'cpu', 'avg', [], 'metrics')).toBe('avg:cpu{namespace NOT IN (a,b)}');
    expect(generateQuery('datadog', [notEq[0]], [], 'cpu', 'avg', [], 'metrics')).toBe('avg:cpu{!namespace:a}');
  });

  it('Dynatrace: in() over an array', () => {
    expect(metric('dynatrace')).toBe('timeseries val = avg(cpu), filter: {in(`namespace`, array("datadog", "rabbit"))}');
  });

  it('New Relic: IN list', () => {
    expect(metric('newrelic')).toBe("SELECT average(`cpu`) FROM Metric WHERE `namespace` IN ('datadog', 'rabbit')");
  });

  it('logs: one _in where clause, which the backend renders per provider', () => {
    expect(JSON.parse(generateQuery('loki', twoNamespaces, [], '', undefined, undefined, 'logs'))).toEqual([
      { _binary: { namespace: { _in: ['datadog', 'rabbit'] } } },
    ]);
  });

  it('escapes a PromQL value for the string it sits in, as the backend does', () => {
    // Prometheus rejects `\.` inside a string ("unknown escape sequence"), so a value
    // quoted for the regex must have its backslashes doubled again for the string.
    const chips = [
      { label: 'instance', operator: '=', value: '10.0.0.1:9100' },
      { label: 'instance', operator: '=', value: 'a+b' },
    ];
    expect(generateQuery('prometheus', chips, [], 'up', undefined, undefined, 'metrics')).toBe('up{instance=~"10\\\\.0\\\\.0\\\\.1:9100|a\\\\+b"}');
    expect(generateQuery('prometheus', [{ label: 'msg', operator: '=', value: 'say "hi"' }], [], 'up', undefined, undefined, 'metrics')).toBe(
      'up{msg="say \\"hi\\""}'
    );
  });
});
