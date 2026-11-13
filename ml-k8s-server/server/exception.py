import re


class CancelPrediction(Exception):
    pass


class MetricsReadError(ValueError):
    """The metrics could not be read, as opposed to there being none."""


# The metrics layer quotes the whole query, pod selectors included, ahead of the reason it
# failed: "... for query '<query>': <reason>" and "query '<query>' failed: <reason>". Only
# that quote is dropped. Other quoted text can be the reason itself: a refused key quotes
# the provider's own error. Non-greedy up to the quote that ends the query -- the one
# followed by ": " or " failed:" -- so a query holding an apostrophe or a colon is dropped
# whole.
_QUOTED_QUERY = re.compile(r"(\bquery )'.+?'(?=: | failed:|$)", re.DOTALL)


def _root_cause(error: BaseException) -> BaseException:
    """The bottom of the exception chain, explicit (`from e`) or implicit."""
    root, seen = error, {id(error)}
    while True:
        below = root.__cause__ or (None if root.__suppress_context__ else root.__context__)
        if below is None or id(below) in seen:
            return root
        root = below
        seen.add(id(root))


def describe_read_failure(error: BaseException, limit: int = 300) -> str:
    """The provider's own reason a read failed, short enough to log or store.

    Each layer wraps the one below and adds the query again, so the reason is at the
    bottom of the chain: the connection error, or api-server's text for a non-200.
    """
    root = _root_cause(error)
    text = " ".join(_QUOTED_QUERY.sub(r"\1<query>", str(root)).split())
    return (text or type(root).__name__)[:limit]
