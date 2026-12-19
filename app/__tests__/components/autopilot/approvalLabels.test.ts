import { cancelledByText, cancelReasonText } from '@components/autopilot/approvalLabels';

describe('approval labels', () => {
  it('names who cancelled, or nobody when the system did', () => {
    expect(cancelledByText('Sam')).toBe('Cancelled by Sam');
    expect(cancelledByText(null)).toBe('-');
  });

  it('marks the stored text as a reason', () => {
    expect(cancelReasonText('The automation was switched to dry run')).toBe('Reason: The automation was switched to dry run');
  });

  it('falls back for cancels recorded without a reason', () => {
    expect(cancelReasonText(null)).toBe('Reason: The automation was changed or disabled');
  });
});
