package ticket

import "errors"

// ErrNotSupported indicates the operation is not supported by this platform.
var ErrNotSupported = errors.New("operation not supported by this platform")

// ErrAttachmentNotOnTicket is returned for an attachment id that is not one of
// the ticket's own attachments: the tracker fetches attachments by id alone, so
// without this check any tracker attachment of the integration could be read
// by naming a ticket the caller may read.
var ErrAttachmentNotOnTicket = errors.New("attachment not found on this ticket")
