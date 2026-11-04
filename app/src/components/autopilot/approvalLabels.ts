// A cancelled approval stores its editor and system reason in the reviewer fields.

// Cancels recorded before the reason was stored have no comment.
const LEGACY_CANCEL_REASON = 'The automation was changed or disabled';

export const cancelledByText = (name?: string | null) => (name ? `Cancelled by ${name}` : '-');

export const cancelReasonText = (comment?: string | null) => `Reason: ${comment || LEGACY_CANCEL_REASON}`;
