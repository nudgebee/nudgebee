import { analyserTabUrl } from '../cost-analyser/format';

// #43154: a Users row opens that user's conversations, but the address kept naming the Users tab.
describe('analyserTabUrl', () => {
  it('replaces the old tab in the hash', () => {
    expect(analyserTabUrl('/optimise#llm-analyser/users', 'conversations')).toBe('/optimise#llm-analyser/conversations');
  });

  it('keeps the query string', () => {
    expect(analyserTabUrl('/optimise?accountId=a1#llm-analyser/users', 'conversations')).toBe('/optimise?accountId=a1#llm-analyser/conversations');
  });

  it('adds the hash when the address has none', () => {
    expect(analyserTabUrl('/optimise', 'conversations')).toBe('/optimise#llm-analyser/conversations');
  });
});
