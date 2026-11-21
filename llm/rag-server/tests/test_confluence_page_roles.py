"""Tests for the incident RCA labels on indexed Confluence pages (#42424).

A page tree marked as ``incident_rca_trees`` is walked through ``get_child_pages`` for its page IDs; after a sync the
stored chunks of those pages carry ``doc_role = incident_rca`` and every other chunk loses it.
"""

from types import SimpleNamespace

import rag.core.documents.page_roles as page_roles
import rag.core.documents.scraper as scraper
from qdrant_client.models import FilterSelector


def fake_confluence(readable, children):
    """readable: page ids that can be fetched; children: id -> [ids]."""

    def get_child_pages(page_id):
        if page_id == "boom":
            raise RuntimeError("HTTP 500")
        return [{"id": child} for child in children.get(page_id, [])]

    return SimpleNamespace(get_child_pages=get_child_pages, readable=set(readable))


def fetch_page(confluence, page_id):
    return {"id": page_id} if page_id in confluence.readable else None


class FakeQdrant:
    def __init__(self, exists=True, fail=False):
        self.exists, self.fail, self.calls = exists, fail, []

    def collection_exists(self, name):
        return self.exists

    def set_payload(self, **kwargs):
        if self.fail:
            raise RuntimeError("qdrant down")
        self.calls.append(("set", kwargs))

    def delete_payload(self, **kwargs):
        self.calls.append(("delete", kwargs))


def _values(selector):
    """The page ids a FilterSelector matches, as (strings, ints), and whether it is a must_not."""
    assert isinstance(selector, FilterSelector)
    f = selector.filter
    conds = f.should or f.must_not or []
    vals = [c.match.any for c in conds if c.key == "metadata.page_id"]
    return vals


def test_configured_rca_trees_splits_and_trims():
    assert page_roles.configured_rca_trees({"incident_rca_trees": " 300, 301 ,,"}) == ["300", "301"]
    assert page_roles.configured_rca_trees({}) == []


def test_collects_every_page_beneath_each_root_once():
    confluence = fake_confluence(
        readable={"300", "400"}, children={"300": ["301", "302"], "301": ["303"], "400": ["301"]}
    )
    ids, failed, complete = page_roles.collect_rca_page_ids(confluence, ["300", "400"], fetch_page)
    assert ids == {"300", "301", "302", "303", "400"}
    assert failed == 0 and complete


def test_an_unreadable_root_is_counted_and_a_failed_listing_keeps_the_page():
    confluence = fake_confluence(readable={"300"}, children={"300": ["boom"]})
    ids, failed, complete = page_roles.collect_rca_page_ids(confluence, ["300", "missing"], fetch_page)
    assert ids == {"300", "boom"}
    assert failed == 1 and not complete


def test_labels_the_pages_and_clears_pages_that_left_the_trees():
    client = FakeQdrant()
    page_roles.publish_page_roles(client, "int-1_knowledge_base", {"300", "301"})
    (op1, set_kw), (op2, del_kw) = client.calls
    assert op1 == "set" and set_kw["payload"] == {"doc_role": "incident_rca"} and set_kw["key"] == "metadata"
    # Both forms of a page id: Qdrant may hold a Confluence page_id as a string or a number.
    assert _values(set_kw["points"]) == [["300", "301"], [300, 301]]
    assert op2 == "delete" and del_kw["keys"] == ["metadata.doc_role"]
    stale = del_kw["points"].filter
    assert stale.must[0].key == "metadata.doc_role" and stale.must[0].match.value == "incident_rca"
    assert _values(del_kw["points"]) == [["300", "301"], [300, 301]]


def test_no_trees_clears_every_label():
    client = FakeQdrant()
    page_roles.publish_page_roles(client, "c", set())
    assert [op for op, _ in client.calls] == ["delete"]
    assert client.calls[0][1]["points"].filter.must_not is None


def test_sync_never_raises_and_keeps_labels_when_every_tree_is_unreadable():
    confluence = fake_confluence(readable=set(), children={})
    client = FakeQdrant()
    out = page_roles.sync_page_roles(lambda: client, confluence, {"incident_rca_trees": "300"}, "c", fetch_page)
    assert out["failed_roots"] == 1 and out["error"] and client.calls == []

    failing = FakeQdrant(fail=True)
    confluence = fake_confluence(readable={"300"}, children={})
    out = page_roles.sync_page_roles(lambda: failing, confluence, {"incident_rca_trees": "300"}, "c", fetch_page)
    assert out["error"] == "qdrant down"

    out = page_roles.sync_page_roles(
        lambda: (_ for _ in ()).throw(RuntimeError("no qdrant")), confluence, {}, "c", fetch_page
    )
    assert out["error"] == "no qdrant"


def test_sync_skips_a_collection_that_does_not_exist():
    client = FakeQdrant(exists=False)
    confluence = fake_confluence(readable={"300"}, children={})
    out = page_roles.sync_page_roles(lambda: client, confluence, {"incident_rca_trees": "300"}, "c", fetch_page)
    assert client.calls == [] and out["pages"] == 0


def test_integration_sync_labels_rca_pages_after_the_embed(monkeypatch):
    bodies = {"100": "<p>Runbooks</p>", "300": "<p>RCAs</p>", "301": "<p>RCA: pool exhausted</p>"}
    children = {"100": ["300"], "300": ["301"]}

    def get_page_by_id(page_id, expand=None):
        return {
            "id": page_id,
            "title": f"Page {page_id}",
            "body": {"view": {"value": bodies[page_id]}},
            "_links": {"base": "https://wiki.example.com", "webui": f"/pages/{page_id}"},
        }

    confluence = SimpleNamespace(
        get_page_by_id=get_page_by_id,
        get_child_pages=lambda page_id: [{"id": c} for c in children.get(page_id, [])],
    )
    monkeypatch.setattr(scraper, "build_confluence_client", lambda config: confluence)
    order = []
    monkeypatch.setattr(
        scraper,
        "process_documents",
        lambda documents, embeddings, **kw: order.append("embed") or (kw["collection_name"], ["x"]),
    )
    monkeypatch.setattr(scraper, "update_integration_kb_load_result", lambda *a, **k: None)
    monkeypatch.setattr(scraper.source_store, "store", lambda *a, **k: None)
    client = FakeQdrant()
    monkeypatch.setattr(scraper, "get_qdrant_client", lambda: order.append("label") or client)

    integration = {"integration_id": "int-1", "config": {"page_trees": "100", "incident_rca_trees": "300"}}
    scraper._process_integration(integration, "tenant-1", embeddings=None)

    assert order == ["embed", "label"]
    assert _values(client.calls[0][1]["points"]) == [["300", "301"], [300, 301]]


def test_a_partly_unreadable_tree_labels_what_it_found_and_clears_nothing():
    # One root unreadable, or one child listing failing: the pages it missed may still be in a tree.
    for config, children in (
        ({"incident_rca_trees": "300,missing"}, {"300": ["301"]}),
        ({"incident_rca_trees": "300"}, {"300": ["boom"]}),
    ):
        client = FakeQdrant()
        confluence = fake_confluence(readable={"300"}, children=children)
        out = page_roles.sync_page_roles(lambda: client, confluence, config, "c", fetch_page)
        assert [op for op, _ in client.calls] == ["set"]
        assert "stale labels kept" in out["error"]
