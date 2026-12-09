import apiTriage from '@api1/triage';
import ThresholdSuggestionCard from '@components/cloudaccount/investigate/cards/ThresholdSuggestionCard';

jest.mock('@assets', () => ({ AlertManagerIcon: () => null }));
jest.mock('@components/cloudaccount/investigate/cards/ThresholdSuggestionContent', () => () => null);
jest.mock('@api1/triage', () => ({
  __esModule: true,
  default: {
    getThresholdSuggestion: jest.fn(),
  },
}));

const getThresholdSuggestion = apiTriage.getThresholdSuggestion as jest.Mock;

// #44095: a rule flagged for review from its firing history alone (its metric could not be read) was headlined as
// firing on normal behaviour, beside an investigation that found a real problem.
it('does not call a rule flagged for review normal behaviour', async () => {
  getThresholdSuggestion.mockResolvedValue({
    available: true,
    suggestion: {
      recommendation_type: 'review_alert',
      reason: 'Based on firing history only. The metric behind this rule could not be read for the last 7 days.',
    },
  });
  const card = new ThresholdSuggestionCard(null, null, 0);
  await expect(card.canRenderContent([], { id: 'e1', source: 'prometheus' })).resolves.toBe(true);
  const [highlight] = card.getHighLightsData();
  expect(highlight.severity).toBe('Warning');
  expect(highlight.message).toMatch(/needs review/);
  expect(highlight.message).not.toMatch(/normal behavio/i);
});
