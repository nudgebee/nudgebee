/**
 * Pins the welcome card's dismissal contract: "Skip" means never again.
 *
 * The failure mode is silent in both directions and neither `lint2` nor a data
 * test can see it — a dismissal that stops persisting nags the user on every
 * visit forever, and a preference key missing from `availablePreferences` makes
 * `storeUserPreferences` throw into the handler's own catch, which looks
 * identical from the outside. So these drive the real `apiUser` against jsdom's
 * localStorage rather than a mock, and assert on what actually landed there.
 */
import { render, screen, fireEvent, act } from '@testing-library/react';
import apiUser, { PREFERENCE_APP_TOUR_SEEN, PREFERENCE_OPTIMIZE_TOUR_SEEN } from '@api1/user';
import FirstLoginTour from '@components/onboarding/FirstLoginTour';
import SectionFirstVisitTour from '@components/onboarding/SectionFirstVisitTour';

const startTour = jest.fn();

jest.mock('next/router', () => ({
  useRouter: () => ({ pathname: '/optimise', asPath: '/optimise', push: jest.fn(), replace: jest.fn(), query: {} }),
}));

jest.mock('@lib/auth', () => ({
  fetchFeatureFlagsForTenant: jest.fn().mockResolvedValue({}),
}));

jest.mock('@components/common/tour', () => ({
  useTour: () => ({ start: startTour, isActive: false }),
  TOURS: {
    'app-overview': { id: 'app-overview', steps: [{}, {}], welcome: { title: 'Welcome', description: 'Body' } },
    'optimize-overview': { id: 'optimize-overview', steps: [{}] },
  },
  brandText: (s: string) => s,
  canAccessTour: () => true,
}));

jest.mock('@hooks/useTenantBranding', () => ({
  useTenantBranding: () => ({ assistantName: 'nubi', baseTitle: 'Nudgebee', nubiIconUrl: '' }),
  useBrandingConfig: () => ({}),
}));

// Mirrors the DS Modal's close contract: the X calls handleClose with no
// arguments (see ds/Modal.tsx), which is the path the card's header X takes.
jest.mock('@ui/Modal', () => ({
  Modal: ({ open, children, actionButtons, handleClose }: any) =>
    open ? (
      <div data-testid='welcome-card'>
        <button data-testid='card-x' onClick={() => handleClose?.()} />
        {children}
        {actionButtons}
      </div>
    ) : null,
}));

const storedPrefs = () => JSON.parse(localStorage.getItem('nudgebee.userPreferences') || '{}');

// The section card holds off until the app overview has been answered.
const markAppTourSeen = () => apiUser.storeUserPreferences(PREFERENCE_APP_TOUR_SEEN, true);

// SectionFirstVisitTour warms the tenant flag cache before it offers anything.
const renderSectionTour = async () => {
  let result!: ReturnType<typeof render>;
  await act(async () => {
    result = render(<SectionFirstVisitTour />);
  });
  return result;
};

describe('welcome card dismissal', () => {
  beforeEach(() => {
    localStorage.clear();
    jest.clearAllMocks();
  });

  it('offers the app overview while its flag is unset', () => {
    render(<FirstLoginTour />);
    expect(screen.getByRole('button', { name: /skip/i })).toBeInTheDocument();
  });

  it('persists the seen flag when the app overview is declined', () => {
    render(<FirstLoginTour />);
    fireEvent.click(screen.getByRole('button', { name: /skip/i }));

    // Written through the real preference allowlist — a key missing from it
    // would throw into the handler's catch and leave this empty.
    expect(storedPrefs()[PREFERENCE_APP_TOUR_SEEN]).toBe(true);
    expect(screen.queryByTestId('welcome-card')).not.toBeInTheDocument();
    expect(startTour).not.toHaveBeenCalled();
  });

  it('does not offer the app overview again after it was declined', () => {
    const { unmount } = render(<FirstLoginTour />);
    fireEvent.click(screen.getByRole('button', { name: /skip/i }));
    unmount();

    render(<FirstLoginTour />);
    expect(screen.queryByTestId('welcome-card')).not.toBeInTheDocument();
  });

  it('treats the card X as the same permanent decline', () => {
    render(<FirstLoginTour />);
    fireEvent.click(screen.getByTestId('card-x'));

    expect(storedPrefs()[PREFERENCE_APP_TOUR_SEEN]).toBe(true);
  });

  it("still starts the tour and sets the flag on Let's go", () => {
    render(<FirstLoginTour />);
    fireEvent.click(screen.getByRole('button', { name: /let’s go/i }));

    // The card counts as step 1 of the tour, so the start says it was shown.
    expect(startTour).toHaveBeenCalledWith('app-overview', { welcomeShown: true });
    expect(storedPrefs()[PREFERENCE_APP_TOUR_SEEN]).toBe(true);
  });

  it("persists the section's own flag when a section card is declined", async () => {
    markAppTourSeen();
    await renderSectionTour();

    fireEvent.click(screen.getByRole('button', { name: /skip/i }));

    expect(storedPrefs()[PREFERENCE_OPTIMIZE_TOUR_SEEN]).toBe(true);
    expect(screen.queryByTestId('welcome-card')).not.toBeInTheDocument();
  });

  it('does not offer a section card again after it was declined', async () => {
    markAppTourSeen();
    const { unmount } = await renderSectionTour();
    fireEvent.click(screen.getByRole('button', { name: /skip/i }));
    unmount();

    await renderSectionTour();
    expect(screen.queryByTestId('welcome-card')).not.toBeInTheDocument();
  });
});
