"""Every outbound HTTP call sets a timeout. Without one, a peer that accepts the
connection and never answers holds the calling worker thread forever (requests)
or for aiohttp's 300s default."""

import ast
from pathlib import Path

PACKAGE = Path(__file__).resolve().parent.parent / "notifications_server"
REQUESTS_VERBS = {"get", "post", "put", "patch", "delete", "head", "request"}


def _has_timeout(call: ast.Call) -> bool:
    return any(kw.arg == "timeout" for kw in call.keywords)


def _untimed_calls():
    missing = []
    for path in sorted(PACKAGE.rglob("*.py")):
        for node in ast.walk(ast.parse(path.read_text(encoding="utf-8"), filename=str(path))):
            if not (isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute)):
                continue
            owner = node.func.value
            if not isinstance(owner, ast.Name):
                continue
            is_requests = owner.id == "requests" and node.func.attr in REQUESTS_VERBS
            is_aiohttp_session = owner.id == "aiohttp" and node.func.attr == "ClientSession"
            if (is_requests or is_aiohttp_session) and not _has_timeout(node):
                missing.append(f"{path.relative_to(PACKAGE.parent)}:{node.lineno}")
    return missing


def test_every_outbound_http_call_sets_a_timeout():
    assert _untimed_calls() == []
