import hashlib


def describe_query(query: str | None) -> str:
    """
    Identify a user's question in a log line without its text.

    rag-server's logs are searchable, so a question written there matches the
    next search for its words, and it may hold sensitive text. The length and
    short hash are enough to follow one question through the logs.
    """
    text = query or ""
    digest = hashlib.sha256(text.encode("utf-8")).hexdigest()[:8]
    return f"len={len(text)} sha={digest}"
