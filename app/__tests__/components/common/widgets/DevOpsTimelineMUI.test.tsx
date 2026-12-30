import React from 'react';
import { render, screen, waitFor } from '@testing-library/react';
import DevOpsTimelineMUI from '@shared/widgets/DevOpsTimelineMUI';
import apiKubernetes1 from '@api1/kubernetes1';

jest.mock('@utils/colors');

jest.mock('@api1/kubernetes1', () => ({
  getTimelineData: jest.fn(),
}));

jest.mock('@assets', () => ({ ExternalLinkIcon: 'mock-external-link-icon' }), { virtual: true });

jest.mock('next/image', () => ({
  __esModule: true,
  default: (props: React.ImgHTMLAttributes<HTMLImageElement>) => React.createElement('img', { ...props, alt: props.alt }),
}));

jest.mock('@shared/Loader', () => () => <div data-testid='loader'>Loading...</div>);
jest.mock('@shared/buttons/CopyButton', () => () => <button data-testid='copy-button' />);
jest.mock('@shared/icons/SafeIcon', () => () => <span data-testid='safe-icon' />);
jest.mock('@ui/Toast', () => ({ toast: { error: jest.fn(), success: jest.fn() } }));

describe('DevOpsTimelineMUI', () => {
  const mockEventId = 'event-123';
  const mockTimelineData = {
    data: {
      data: {
        event_get_timeline: {
          event_id: 'event-123',
          timeline: [
            {
              timestamp: '2023-10-27T10:00:00Z',
              ref_type: 'event',
              ref_id: 'evt-1',
              action: 'fired',
              summary: 'Alert fired',
              metadata: {},
            },
            {
              timestamp: '2023-10-27T11:00:00Z',
              ref_type: 'workload',
              ref_id: 'wl-1',
              action: 'created',
              summary: 'Workload created',
              metadata: {
                cloud_account_id: 'acc-1',
                namespace: 'ns-1',
                workload_name: 'deployment-1',
              },
            },
          ],
        },
      },
    },
  };

  beforeEach(() => {
    jest.clearAllMocks();
  });

  test('renders timeline events correctly', async () => {
    (apiKubernetes1.getTimelineData as jest.Mock).mockResolvedValue(mockTimelineData);

    render(<DevOpsTimelineMUI eventId={mockEventId} />);

    await waitFor(() => {
      expect(screen.getByText('Alert fired')).toBeInTheDocument();
    });

    expect(screen.getByText('Workload created')).toBeInTheDocument();
    expect(screen.getByText('event-123')).toBeInTheDocument();
  });

  test('shows loader while fetching', () => {
    (apiKubernetes1.getTimelineData as jest.Mock).mockReturnValue(new Promise(() => {}));
    render(<DevOpsTimelineMUI eventId={mockEventId} />);
    expect(screen.getByTestId('loader')).toBeInTheDocument();
  });

  test('shows empty state when no timeline events', async () => {
    (apiKubernetes1.getTimelineData as jest.Mock).mockResolvedValue({
      data: { data: { event_get_timeline: { event_id: 'event-123', timeline: [] } } },
    });

    render(<DevOpsTimelineMUI eventId={mockEventId} />);

    await waitFor(() => {
      expect(screen.getByText('No timeline events found.')).toBeInTheDocument();
    });
  });

  test('labels repeat firings, the hidden-occurrences marker and another alert on the same resource', () => {
    const open = jest.spyOn(window, 'open').mockImplementation(() => null);
    const prefetched = {
      event_id: 'event-123',
      timeline: [
        { timestamp: '2026-11-17T14:40:52Z', ref_type: 'event', ref_id: 'event-123', action: 'fired', summary: 'Site down · occurrence 1 of 4' },
        {
          timestamp: '2026-11-17T14:45:18Z',
          ref_type: 'event',
          ref_id: 'evt-2',
          action: 'repeat_fired',
          summary: 'Occurrence 2 of 4 · resolved after 2m 9s',
        },
        {
          timestamp: '2026-11-17T14:45:19Z',
          ref_type: 'event',
          ref_id: '',
          action: 'occurrences_hidden',
          summary: '2 more occurrences not shown (4 in total)',
        },
        { timestamp: '2026-11-17T15:11:54Z', ref_type: 'event', ref_id: 'evt-9', action: 'related_resource_event', summary: 'Site down' },
      ],
    };
    render(<DevOpsTimelineMUI eventId='event-123' prefetched={prefetched} />);

    expect(screen.getByText('Fired Again')).toBeInTheDocument();
    expect(screen.getByText('More Occurrences')).toBeInTheDocument();
    expect(screen.getByText('Other Alert')).toBeInTheDocument();
    expect(screen.queryByText('Event')).not.toBeInTheDocument();
    // The gap row has no time of its own: three rows carry a time, the marker does not.
    expect(screen.getAllByText(/17 Nov/)).toHaveLength(3);

    // The marker has no record behind it, so clicking it opens nothing.
    screen.getByText('2 more occurrences not shown (4 in total)').click();
    expect(open).not.toHaveBeenCalled();
    screen.getByText('Occurrence 2 of 4 · resolved after 2m 9s').click();
    expect(open).toHaveBeenCalledWith('/investigate?id=evt-2', '_blank');
    open.mockRestore();
  });

  test('labels the hidden-history marker and shows no time for it', () => {
    const open = jest.spyOn(window, 'open').mockImplementation(() => null);
    const prefetched = {
      event_id: 'event-123',
      timeline: [
        { timestamp: '2026-11-17T14:40:52Z', ref_type: 'event', ref_id: 'event-123', action: 'fired', summary: 'Disk full' },
        { timestamp: '2026-11-17T14:59:59Z', ref_type: 'event_history', ref_id: '', action: 'history_hidden', summary: 'Earlier changes not shown' },
        {
          timestamp: '2026-11-17T15:00:00Z',
          ref_type: 'event_history',
          ref_id: 'event-123',
          action: 'priority_changed',
          summary: 'Priority: P3 → P2',
        },
      ],
    };
    render(<DevOpsTimelineMUI eventId='event-123' prefetched={prefetched} />);

    expect(screen.getByText('Earlier Changes')).toBeInTheDocument();
    expect(screen.getByText('Status Change')).toBeInTheDocument();
    // Two rows carry a time; the marker does not.
    expect(screen.getAllByText(/17 Nov/)).toHaveLength(2);

    screen.getByText('Earlier changes not shown').click();
    expect(open).not.toHaveBeenCalled();
    open.mockRestore();
  });
});
