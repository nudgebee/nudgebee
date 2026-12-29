"""Tests for the Confluence Cloud client, which must work on a site whose v1 API is gone."""

from types import SimpleNamespace

import pytest
from rag.core.documents.confluence_cloud import ConfluenceCloud
from rag.core.documents.scraper import (
    build_confluence_client,
    collect_confluence_space_documents,
    collect_confluence_tree_documents,
    fetch_all_spaces,
)

BASE = "https://acme.atlassian.net/wiki"
SPACES = [{"id": "10", "key": "SRE"}, {"id": "20", "key": "OPS"}]


def page(page_id, title, body="<p>text</p>"):
    return {
        "id": page_id,
        "title": title,
        "version": {"createdAt": "2026-12-01T10:00:00.000Z"},
        "body": {"view": {"value": body}},
        "_links": {"base": BASE, "webui": f"/spaces/SRE/pages/{page_id}/x"},
    }


def child(page_id, content_type="page", status="current"):
    return {"id": page_id, "type": content_type, "status": status}


@pytest.fixture
def cloud(monkeypatch):
    client = build_confluence_client({"host": "https://acme.atlassian.net", "username": "me@acme.com", "token": "tok"})
    pages = {"1": page("1", "Home"), "2": page("2", "Restart"), "3": page("3", "Nested")}
    children = {"1": [child("2"), child("7", "folder"), child("8", status="archived")], "2": [child("3")]}
    calls = []

    def reply(path, params):
        if path == "api/v2/spaces":
            return [s for s in SPACES if params.get("keys") in (None, s["key"])]
        if path == "api/v2/spaces/10/pages":
            return [{"id": i} for i in pages]
        parts = path.removeprefix("api/v2/pages/").split("/")
        if parts[1:] == ["direct-children"]:
            return children.get(parts[0], [])
        if parts[1:] == ["attachments"]:
            return [{"title": "a.png", "_links": {"download": "/rest/api/content/1/child/attachment/att5/download"}}]
        return pages.get(parts[0])

    def get(path, params=None, advanced_mode=False):
        assert path.startswith("api/v2/"), f"{path} is not served by Cloud any more"
        params = dict(params or {})
        calls.append((path, params))
        found = reply(path, params)
        if found is None:
            error = {"errors": [{"status": 404, "title": "Cannot find a page"}]}
            return SimpleNamespace(status_code=404, json=lambda: error)
        if isinstance(found, list):
            # One result per request, so every listing has to follow the cursor.
            at = int(params.get("cursor", 0))
            more = {"next": f"/wiki/{path}?limit=250&cursor={at + 1}"} if at + 1 < len(found) else {}
            found = {"results": found[at : at + 1], "_links": {"base": BASE, **more}}
        return SimpleNamespace(status_code=200, json=lambda: found)

    monkeypatch.setattr(client, "get", get)
    client.calls = calls
    return client


def new_stats():
    return {"failed_pages": 0, "empty_spaces": 0, "failed_roots": 0, "failed_spaces": 0}


def test_only_cloud_uses_the_v2_client():
    assert isinstance(build_confluence_client({"host": "https://x.atlassian.net", "token": "t"}), ConfluenceCloud)
    for mode in ("datacenter_pat", "datacenter_password"):
        client = build_confluence_client({"auth_type": mode, "host": "https://wiki.acme.internal", "token": "t"})
        assert not isinstance(client, ConfluenceCloud)


def test_space_walk_reads_every_page(cloud):
    assert fetch_all_spaces(cloud) == ["SRE", "OPS"]
    stats = new_stats()
    documents = collect_confluence_space_documents(cloud, "SRE", stats)

    assert [d.metadata["page_id"] for d in documents] == ["1", "2", "3"]
    assert documents[0].metadata["title"] == "Home"
    assert documents[0].metadata["url"] == f"{BASE}/spaces/SRE/pages/1/x"
    assert not any(stats.values())
    assert all(p["status"] == "current" for path, p in cloud.calls if path.endswith("/spaces/10/pages"))


def test_tree_walk_follows_child_pages_only(cloud):
    documents = collect_confluence_tree_documents(cloud, "1", new_stats())
    assert [d.metadata["page_id"] for d in documents] == ["1", "2", "3"]


def test_an_unknown_space_is_counted_as_failed_not_empty(cloud):
    # A failed space blocks the prune; an empty one would let it delete the pages indexed earlier.
    stats = new_stats()
    assert collect_confluence_space_documents(cloud, "NOPE", stats) == []
    assert stats["failed_spaces"] == 1 and stats["empty_spaces"] == 0


def test_a_failed_space_listing_fails_the_sync(cloud, monkeypatch):
    refused = SimpleNamespace(status_code=404, json=lambda: {"errors": [{"title": "Not Found"}]})
    monkeypatch.setattr(cloud, "get", lambda *a, **k: refused)
    with pytest.raises(Exception, match="did not accept this login"):
        fetch_all_spaces(cloud)


def test_page_date_and_attachments_keep_the_v1_shape(cloud):
    assert cloud.get_page_by_id("1", expand="body.view,version")["version"]["when"] == "2026-12-01T10:00:00.000Z"
    assert cloud.get_attachments_from_content(page_id="1")["results"][0]["_links"]["download"].endswith("/download")
