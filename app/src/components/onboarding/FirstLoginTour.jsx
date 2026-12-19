import { useEffect, useRef, useState } from 'react';
import apiUser, { PREFERENCE_APP_TOUR_SEEN } from '@api1/user';
import { useTour, TOURS, brandText } from '@components/common/tour';
import { useBrandingConfig } from '@hooks/useTenantBranding';
import TourWelcomeDialog from './TourWelcomeDialog';

const APP_TOUR_ID = 'app-overview';

/**
 * On a user's first visit, shows a welcome card; "Let's go" launches the
 * "app-overview" sidebar walkthrough, "Skip" declines it for good.
 * Render it only where the sidebar is present (the tour anchors to the sidebar
 * nav buttons).
 *
 * "First time" is tracked in localStorage (PREFERENCE_APP_TOUR_SEEN), so it's
 * per-browser, not per-user across devices. True cross-device first-login would
 * need a server-side flag on the user record; localStorage is the pragmatic v1.
 *
 * Both answers set the seen flag, so the card is offered exactly once either
 * way — there is no defer-and-ask-again state. Declining only turns off the
 * unprompted offer; the walkthrough itself stays available from the Guides menu.
 */
const FirstLoginTour = () => {
  const { start } = useTour();
  const [welcomeOpen, setWelcomeOpen] = useState(false);
  const firedRef = useRef(false);
  // Subscribed for the re-render, not the value: brandText() reads the brand
  // name from a non-reactive module cache, and the branding fetch may resolve
  // after this dialog has already mounted. Without this, a slow
  // /api/public/app_config would leave the fallback name on screen.
  useBrandingConfig();

  const tour = TOURS[APP_TOUR_ID];

  useEffect(() => {
    // Guard against React 18 StrictMode double-invoke and layout remounts.
    if (firedRef.current) {
      return;
    }
    firedRef.current = true;

    let seen = false;
    try {
      const prefs = apiUser.getUserPreferences() || {};
      seen = Boolean(prefs[PREFERENCE_APP_TOUR_SEEN]);
    } catch {
      seen = false;
    }
    if (!seen) {
      setWelcomeOpen(true);
    }
  }, []);

  const handleStart = () => {
    setWelcomeOpen(false);
    try {
      apiUser.storeUserPreferences(PREFERENCE_APP_TOUR_SEEN, true);
    } catch {
      // localStorage unavailable — still run the tour this session.
    }
    start(APP_TOUR_ID, { welcomeShown: true });
  };

  const handleSkip = () => {
    setWelcomeOpen(false);
    try {
      apiUser.storeUserPreferences(PREFERENCE_APP_TOUR_SEEN, true);
    } catch {
      // localStorage unavailable — nothing to persist, so the card returns on
      // the next visit. Same fallback as the "Let's go" path.
    }
  };

  if (!tour?.welcome) {
    return null;
  }

  return (
    <TourWelcomeDialog
      open={welcomeOpen}
      title={brandText(tour.welcome.title)}
      description={brandText(tour.welcome.description)}
      totalSteps={tour.steps.length + 1}
      onStart={handleStart}
      onSkip={handleSkip}
    />
  );
};

export default FirstLoginTour;
