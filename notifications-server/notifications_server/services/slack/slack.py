from typing import Optional
from slack_sdk.errors import SlackApiError


def retriable_slack_api_error(exc: Exception) -> bool:
    """Check if a Slack API error is retriable (rate limited)."""
    if isinstance(exc, SlackApiError) and exc.response.headers.get("Retry-After"):
        return True
    return False


def get_retry_after(exc: SlackApiError) -> Optional[int]:
    """Extract Retry-After header value from Slack API error."""
    retry_after = exc.response.headers.get("Retry-After")
    if retry_after:
        try:
            return int(retry_after)
        except (ValueError, TypeError):
            pass
    return None
