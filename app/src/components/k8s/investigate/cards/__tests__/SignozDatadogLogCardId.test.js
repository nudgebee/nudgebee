import SignozDatadogLogCard from '../SignozDatadogLogCard';

jest.mock('@assets', () => ({ LogsIcon: () => null }));
jest.mock('@components/k8s/details/SignozDatadogLogs', () => () => null);
jest.mock('@shared/ExecutedQueryInfo', () => () => null);
jest.mock('../LogGroupsView', () => () => null);

const evidence = { type: 'logs', additional_info: { title: 'Host logs', action_name: 'logs' } };
const event = { id: 'ev-1' };

describe('SignozDatadogLogCard id', () => {
  it('keeps one id per evidence across rebuilds of the card list', () => {
    // The page builds its cards more than once and keeps the first card per id: a new id on
    // each build showed the same logs twice.
    const first = new SignozDatadogLogCard(evidence, event, 2);
    expect(new SignozDatadogLogCard(evidence, event, 2).id).toBe(first.id);
    expect(new SignozDatadogLogCard(evidence, event, 3).id).not.toBe(first.id);
    expect(new SignozDatadogLogCard(evidence, { id: 'ev-2' }, 2).id).not.toBe(first.id);
  });

  it('takes its title from the evidence', () => {
    expect(new SignozDatadogLogCard(evidence, event, 0).text).toBe('Host logs');
  });
});
