/**
 * A guide whose anchors live on one tab of a page declares that tab in its
 * route (`/user-management#access-users`). useLaunchGuide must navigate when the
 * user is on the same page but a different tab — otherwise the guide starts
 * where its first anchor never mounts and ends silently (the "Add a user" guide
 * did exactly that once Admin gained an Overview landing tab).
 */
import * as React from 'react';
import { render, act } from '@testing-library/react';
import { useRouter } from 'next/router';
import { useLaunchGuide } from '@components/common/tour/useLaunchGuide';

const startSpy = jest.fn();
const pushSpy = jest.fn(() => Promise.resolve(true));

jest.mock('next/router', () => ({ useRouter: jest.fn() }));
jest.mock('@components/common/tour/TourProvider', () => ({ useTour: () => ({ start: startSpy }) }));
jest.mock('@components/common/tour/tours', () => ({
  TOURS: {
    'tab-guide': { route: '/user-management#access-users', steps: [] },
    'page-guide': { route: '/troubleshoot', steps: [] },
  },
}));

const mockUseRouter = useRouter as jest.Mock;

function Harness({ tourId }: { tourId: string }) {
  const launch = useLaunchGuide();
  return <button onClick={() => launch(tourId)}>launch</button>;
}

async function launchFrom(asPath: string, tourId: string): Promise<void> {
  mockUseRouter.mockReturnValue({ asPath, push: pushSpy });
  const { getByText } = render(<Harness tourId={tourId} />);
  await act(async () => {
    getByText('launch').click();
  });
}

describe('useLaunchGuide — tab (hash) routes', () => {
  beforeEach(() => {
    startSpy.mockClear();
    pushSpy.mockClear();
  });

  it('navigates to the target tab when the same page is open on another tab', async () => {
    await launchFrom('/user-management#overview', 'tab-guide');
    expect(pushSpy).toHaveBeenCalledWith('/user-management#access-users');
    expect(startSpy).toHaveBeenCalledWith('tab-guide');
  });

  it('navigates when the page is open with no tab in the URL', async () => {
    await launchFrom('/user-management', 'tab-guide');
    expect(pushSpy).toHaveBeenCalledWith('/user-management#access-users');
  });

  it('starts in place on the target tab or one of its sub-tabs', async () => {
    await launchFrom('/user-management#access-users/groups', 'tab-guide');
    expect(pushSpy).not.toHaveBeenCalled();
    expect(startSpy).toHaveBeenCalledWith('tab-guide');
  });

  it('does not treat a tab that merely shares a prefix as the target tab', async () => {
    await launchFrom('/user-management#access-users-legacy', 'tab-guide');
    expect(pushSpy).toHaveBeenCalledWith('/user-management#access-users');
  });

  it('ignores the current tab when the guide route names none', async () => {
    await launchFrom('/troubleshoot#kg', 'page-guide');
    expect(pushSpy).not.toHaveBeenCalled();
    expect(startSpy).toHaveBeenCalledWith('page-guide');
  });
});
