import React from 'react';
import { render, screen } from '@testing-library/react';
import '@testing-library/jest-dom';
import NotificationsPausedBadge from '@components/common/widgets/NotificationsPausedBadge';

jest.mock('@utils/colors');

const paused = {
  maintenance_rule_name: 'Site X patching',
  maintenance_window: '16 Nov 22:00 – 17 Nov 01:00 Asia/Dubai',
  notifications_paused: true,
};

describe('NotificationsPausedBadge', () => {
  it('shows the full badge in panels', () => {
    render(<NotificationsPausedBadge scoreFactors={paused} />);
    expect(screen.getByTestId('notifications-paused-badge')).toHaveTextContent('Notifications paused');
  });

  it('shows the compact badge in table cells', () => {
    render(<NotificationsPausedBadge scoreFactors={JSON.stringify(paused)} size='compact' />);
    expect(screen.getByTestId('notifications-paused-badge')).toHaveTextContent('Paused');
  });

  it('renders nothing when notifications are not paused', () => {
    const { container } = render(<NotificationsPausedBadge scoreFactors={{ ...paused, notifications_paused: false }} />);
    expect(container).toBeEmptyDOMElement();
    render(<NotificationsPausedBadge scoreFactors={undefined} />);
    expect(screen.queryByTestId('notifications-paused-badge')).not.toBeInTheDocument();
  });
});
