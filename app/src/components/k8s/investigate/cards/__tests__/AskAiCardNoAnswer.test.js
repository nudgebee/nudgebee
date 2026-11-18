import apiKubernetes from '@api1/kubernetes';
import AskAiCard from '../AskAiCard';

jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: { generateAiRecommendation: jest.fn() } }));
jest.mock('@api1/ask-nudgebee', () => ({
  __esModule: true,
  default: {},
  createConversationFetcher: () => ({ fetch: jest.fn(), reset: jest.fn() }),
}));
jest.mock('@hooks/useTenantBranding', () => ({ getNubiIconUrl: () => '', getAssistantLabel: () => 'Nubi' }));
jest.mock('@lib/auth', () => ({ hasWriteAccess: () => true, hasFeatureAccess: () => Promise.resolve(false) }));

// generateAiRecommendation returns '' when the request got no answer it could read
// (network drop, gateway restart, a non-GraphQL error page). #39571
const event = { id: 'ev-1', cloud_account_id: 'acc-1' };

beforeEach(() => apiKubernetes.generateAiRecommendation.mockReset());

describe('AskAiCard when the request gets no answer', () => {
  it('opening the tab says the server could not be reached, not a blank reason', async () => {
    apiKubernetes.generateAiRecommendation.mockResolvedValue('');
    const card = new AskAiCard();
    await card.canRenderContent(null, event);
    expect(card.errorMessage).toBe('Failed to generate investigation- Could not reach the server. Please try again.');
    expect(card.isError()).toBe(true);
  });

  it('a refresh that gets no answer says the same', async () => {
    apiKubernetes.generateAiRecommendation.mockResolvedValue('');
    const card = new AskAiCard();
    card.event = event;
    await card.refreshInvestigation();
    expect(card.errorMessage).toBe('Failed to generate investigation- Could not reach the server. Please try again.');
  });

  it('keeps the server’s own message when there is one', async () => {
    apiKubernetes.generateAiRecommendation.mockResolvedValue('budget: daily investigation count limit exceeded');
    const card = new AskAiCard();
    await card.canRenderContent(null, event);
    expect(card.errorMessage).toBe('Failed to generate investigation- budget: daily investigation count limit exceeded');
  });

  it('keeps the stored failure reason for a failed run', async () => {
    apiKubernetes.generateAiRecommendation.mockResolvedValue({ status: 'FAILED', status_reason: 'The AI service is temporarily unavailable.' });
    const card = new AskAiCard();
    await card.canRenderContent(null, event);
    expect(card.errorMessage).toBe('Failed to generate investigation- The AI service is temporarily unavailable.');
  });
});
