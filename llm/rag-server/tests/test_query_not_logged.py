"""
A user's question must not reach rag-server's INFO logs (#42715). The logs are
searchable, so "show error logs" written there becomes a false match for the
next error search, and questions can hold sensitive text.
"""

import ast
import logging
from pathlib import Path

from rag.core.log_fields import describe_query

SERVICE_ROOT = Path(__file__).resolve().parent.parent
SOURCE_DIRS = ("controllers", "rag", "utils")
ABOVE_DEBUG = {"info", "warning", "error", "exception", "critical"}


def _query_logged_above_debug(path):
    """
    Yield the line of each `logger.<level>(...)` above DEBUG that reads a variable
    or attribute named `query`. It can't see the question under another name, so
    this catches the common mistake rather than proving the logs are clean.
    """
    for node in ast.walk(ast.parse(path.read_text(encoding="utf-8"))):
        if not (isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute)):
            continue
        if node.func.attr not in ABOVE_DEBUG or not isinstance(node.func.value, ast.Name):
            continue
        if "log" not in node.func.value.id.lower():
            continue
        for arg in node.args:
            # describe_query(query) is the safe form, so its subtree is skipped.
            safe = {
                id(inner)
                for call in ast.walk(arg)
                if isinstance(call, ast.Call) and getattr(call.func, "id", "") == "describe_query"
                for inner in ast.walk(call)
            }
            for inner in ast.walk(arg):
                if id(inner) in safe:
                    continue
                name = (
                    inner.id if isinstance(inner, ast.Name) else inner.attr if isinstance(inner, ast.Attribute) else ""
                )
                if name == "query":
                    yield node.lineno


def test_no_logger_call_above_debug_reads_a_variable_named_query():
    offenders = [
        f"{path.relative_to(SERVICE_ROOT)}:{line}"
        for source_dir in SOURCE_DIRS
        for path in (SERVICE_ROOT / source_dir).rglob("*.py")
        for line in _query_logged_above_debug(path)
    ]
    assert offenders == []


def test_describe_query_keeps_no_text_from_the_question(caplog):
    with caplog.at_level(logging.INFO):
        logging.getLogger(__name__).info("query %s", describe_query("show error logs for namespace demo"))

    assert "error" not in caplog.text
    assert "demo" not in caplog.text


def test_describe_query_tells_questions_apart():
    first = describe_query("show error logs")
    assert first == describe_query("show error logs")
    assert first != describe_query("show error logs!")
    assert "len=15" in first


def test_describe_query_accepts_an_empty_query():
    assert "len=0" in describe_query("")
    assert "len=0" in describe_query(None)
