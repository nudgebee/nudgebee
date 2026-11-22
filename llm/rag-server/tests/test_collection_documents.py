from types import SimpleNamespace

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient

from controllers import collection_controller
from rag.core.documents import collection


def _point(point_id, content, metadata):
    return SimpleNamespace(id=point_id, payload={"page_content": content, "metadata": metadata})


POINTS = [
    _point("a1", "Title: Page A\nbody", {"title": "Page A", "url": "https://wiki/a", "page_id": "1"}),
    _point("b2", "Title: KB0001 reset\nsteps", {"url": "https://sn/kb0001", "kb_number": "KB0001"}),
    _point(7, "plain note", {"source": "/tmp/x.json"}),
    _point(8, "runbook part 1", {"parent_id": "doc-r", "parent_content": "runbook part 1 runbook part 2"}),
    _point(9, "runbook part 2", {"parent_id": "doc-r", "parent_content": "runbook part 1 runbook part 2"}),
]


@pytest.fixture
def client(monkeypatch):
    calls = {"scroll": []}

    def scroll(**kwargs):
        # Mimic Qdrant: points in id order, inclusive offset, next point as cursor.
        calls["scroll"].append(kwargs)
        ids = [p.id for p in POINTS]
        start = ids.index(kwargs["offset"]) if kwargs["offset"] is not None else 0
        page = POINTS[start : start + kwargs["limit"]]
        end = start + kwargs["limit"]
        return page, (POINTS[end].id if end < len(POINTS) else None)

    def retrieve(**kwargs):
        calls["retrieve"] = kwargs
        return [p for p in POINTS if p.id in kwargs["ids"]]

    monkeypatch.setattr(collection, "get_qdrant_client", lambda: SimpleNamespace(scroll=scroll, retrieve=retrieve))
    app = FastAPI()
    app.include_router(collection_controller.router)
    return TestClient(app), calls


def test_list_documents_returns_titles_links_without_content(client):
    http, calls = client
    response = http.get("/collections/c_knowledge_base/documents", params={"limit": 50})
    assert response.status_code == 200
    data = response.json()["data"]
    assert data["next_offset"] is None
    # Chunk 9 is the second chunk of the document listed through chunk 8.
    assert data["items"] == [
        {"id": "a1", "title": "Page A", "url": "https://wiki/a", "source_id": "1"},
        {"id": "b2", "title": "KB0001 reset", "url": "https://sn/kb0001", "source_id": "KB0001"},
        {"id": "7", "title": None, "url": None, "source_id": None},
        {"id": "8", "title": None, "url": None, "source_id": None},
    ]
    assert calls["scroll"][0]["with_vectors"] is False


def test_pages_count_documents_and_never_repeat_one(client, monkeypatch):
    http, _ = client
    monkeypatch.setattr(collection, "_DOCUMENT_SCROLL_BATCH", 2)
    seen, offset = [], None
    for _ in range(10):
        params = {"limit": 2, **({"offset": offset} if offset else {})}
        data = http.get("/collections/c_knowledge_base/documents", params=params).json()["data"]
        seen += [item["id"] for item in data["items"]]
        offset = data["next_offset"]
        if offset is None:
            break
    assert seen == ["a1", "b2", "7", "8"]


def test_listing_stops_at_scan_limit_with_cursor(client, monkeypatch):
    http, _ = client
    monkeypatch.setattr(collection, "_DOCUMENT_SCROLL_BATCH", 2)
    monkeypatch.setattr(collection, "_DOCUMENT_SCAN_LIMIT", 2)
    data = http.get("/collections/c_knowledge_base/documents", params={"limit": 50}).json()["data"]
    assert [item["id"] for item in data["items"]] == ["a1", "b2"]
    assert data["next_offset"] == "7"


def test_blank_chunk_is_not_a_first_chunk():
    blank = {"page_content": "  ", "metadata": {"parent_id": "p", "parent_content": "real text"}}
    assert collection._is_listed_point(blank) is False


def test_get_document_returns_content_and_parses_numeric_id(client):
    http, calls = client
    response = http.get("/collections/kb_1/documents/7")
    assert response.status_code == 200
    assert response.json()["data"]["content"] == "plain note"
    assert calls["retrieve"]["ids"] == [7]


def test_get_chunk_returns_whole_parent_document(client):
    http, _ = client
    response = http.get("/collections/kb_1/documents/9")
    assert response.json()["data"]["content"] == "runbook part 1 runbook part 2"


def test_get_missing_document_is_404(client):
    http, _ = client
    assert http.get("/collections/kb_1/documents/gone").status_code == 404


def test_title_falls_back_to_confluence_url_slug():
    slug = {"url": "https://x.atlassian.net/wiki/spaces/NS/pages/590112/Notification+Rules"}
    assert collection._document_title(slug, "Notification Rules\nbody") == "Notification Rules"
    # A truncated slug ending in the page id is not a title.
    assert collection._document_title({"url": "https://x.atlassian.net/wiki/spaces/NS/pages/9142310/"}, "body") is None


def test_non_http_url_is_dropped():
    assert collection._document_url({"url": "javascript:alert(1)"}) is None


def test_chunk_index_marks_the_listed_chunk():
    from rag.core.documents.collection import _is_listed_point

    # One row per document, without a full copy of the document on every chunk.
    first = {"page_content": "part 1", "metadata": {"parent_id": "doc-a", "chunk_index": 0}}
    second = {"page_content": "part 2", "metadata": {"parent_id": "doc-a", "chunk_index": 1}}

    assert _is_listed_point(first) is True
    assert _is_listed_point(second) is False


def test_points_indexed_before_chunk_index_still_list():
    from rag.core.documents.collection import _is_listed_point

    # The parent_content rule stays for points written before the marker existed.
    legacy = {
        "page_content": "runbook part 1",
        "metadata": {"parent_id": "doc-r", "parent_content": "runbook part 1 runbook part 2"},
    }
    unchunked = {"page_content": "whole page", "metadata": {"url": "https://wiki/a"}}

    assert _is_listed_point(legacy) is True
    assert _is_listed_point(unchunked) is True


def _lookup_client(monkeypatch, points, missing=()):
    calls = []

    def scroll(**kwargs):
        # Mimic Qdrant: points in order, the offset as an index, the next index as cursor.
        calls.append(kwargs)
        if kwargs["collection_name"] in missing:
            raise Exception("Not found: Collection `%s` doesn't exist!" % kwargs["collection_name"])
        start = kwargs["offset"] or 0
        end = start + kwargs["limit"]
        return points[start:end], (end if end < len(points) else None)

    monkeypatch.setattr(collection, "get_qdrant_client", lambda: SimpleNamespace(scroll=scroll))
    app = FastAPI()
    app.include_router(collection_controller.router)
    return TestClient(app), calls


def test_lookup_finds_a_page_by_id_link_or_title_without_reading_content(monkeypatch):
    chunks = [
        _point(11, "part 2", {"title": "Deployment runbook", "page_id": "123", "parent_id": "d", "chunk_index": 1}),
        _point(10, "part 1", {"title": "Deployment runbook", "page_id": "123", "parent_id": "d", "chunk_index": 0}),
    ]
    http, calls = _lookup_client(monkeypatch, chunks, missing={"gone_knowledge_base"})
    body = {
        "collections": ["c_knowledge_base", "gone_knowledge_base", "c_knowledge_base"],
        "source_ids": ["123"],
        "urls": ["https://wiki/x"],
        "titles": ["Deployment runbook"],
    }
    response = http.post("/collections/documents/lookup", json=body)
    assert response.status_code == 200
    # One entry per document, through its first chunk; a missing collection holds nothing.
    assert response.json()["data"] == {
        "items": [
            {
                "collection": "c_knowledge_base",
                "id": "10",
                "title": "Deployment runbook",
                "url": None,
                "source_id": "123",
            }
        ],
        "complete": True,
    }
    assert [c["collection_name"] for c in calls] == ["c_knowledge_base", "gone_knowledge_base"]
    conditions = calls[0]["scroll_filter"].should
    # A numeric id is looked for as a number too: Confluence stores page_id as one.
    assert [(c.key, c.match.any) for c in conditions if c.key == "metadata.page_id"] == [
        ("metadata.page_id", ["123"]),
        ("metadata.page_id", [123]),
    ]
    assert [c.key for c in conditions][-2:] == ["metadata.url", "metadata.title"]
    assert "metadata.parent_content" not in calls[0]["with_payload"].include
    assert calls[0]["with_vectors"] is False


def test_lookup_with_nothing_to_look_for_reads_nothing(monkeypatch):
    http, calls = _lookup_client(monkeypatch, [])
    response = http.post("/collections/documents/lookup", json={"collections": ["c_knowledge_base"]})
    assert response.json()["data"] == {"items": [], "complete": True}
    assert calls == []


def test_lookup_reads_every_page_and_says_when_it_stopped_short(monkeypatch):
    chunks = [_point(i, "x", {"title": f"Page {i}", "page_id": str(i)}) for i in range(5)]
    http, calls = _lookup_client(monkeypatch, chunks)
    monkeypatch.setattr(collection, "_DOCUMENT_LOOKUP_BATCH", 2)
    body = {"collections": ["c_knowledge_base"], "titles": ["Page 4"]}
    data = http.post("/collections/documents/lookup", json=body).json()["data"]
    assert [item["id"] for item in data["items"]] == ["0", "1", "2", "3", "4"]
    assert data["complete"] is True
    assert len(calls) == 3

    monkeypatch.setattr(collection, "_DOCUMENT_LOOKUP_LIMIT", 4)
    data = http.post("/collections/documents/lookup", json=body).json()["data"]
    assert data["complete"] is False, "a lookup cut short must not let an unread page read as absent"


def _memory_http():
    app = FastAPI()
    app.include_router(collection_controller.router)
    return TestClient(app)


def test_memory_ids_lists_every_point_with_its_row_id(monkeypatch):
    points = [
        SimpleNamespace(id="r1", payload={"metadata": {"_id": "r1"}}),
        SimpleNamespace(id="x9", payload={"metadata": {"_id": "r1"}}),  # extra point of row r1
        SimpleNamespace(id="r2", payload={"metadata": {}}),
        SimpleNamespace(id=5, payload={"metadata": {"_id": 5}}),
    ]
    seen = {}

    def scroll(**kwargs):
        seen.update(kwargs)
        return points, "r3"

    monkeypatch.setattr(collection, "get_qdrant_client", lambda: SimpleNamespace(scroll=scroll))
    response = _memory_http().get("/memory/t1/memory_collective/ids", params={"limit": 3})
    assert response.status_code == 200
    assert response.json()["data"] == {
        "items": [
            {"point_id": "r1", "id": "r1"},
            {"point_id": "x9", "id": "r1"},
            {"point_id": "r2", "id": None},
            {"point_id": "5", "id": "5"},
        ],
        "next_offset": "r3",
    }
    assert seen["collection_name"] == "t1_memory_collective"
    assert seen["with_vectors"] is False


def test_memory_ids_missing_collection_is_empty(monkeypatch):
    def scroll(**kwargs):
        raise Exception("Not found: Collection `t1_memory_patterns` doesn't exist!")

    monkeypatch.setattr(collection, "get_qdrant_client", lambda: SimpleNamespace(scroll=scroll))
    monkeypatch.setattr(collection, "is_not_found_error", lambda e: True)
    response = _memory_http().get("/memory/t1/memory_patterns/ids")
    assert response.status_code == 200
    assert response.json()["data"] == {"items": [], "next_offset": None}


def test_memory_ids_refuses_non_memory_modules():
    response = _memory_http().get("/memory/t1/knowledge_base/ids")
    assert response.status_code == 400


def test_memory_ids_refuses_a_crafted_account_id():
    response = _memory_http().get("/memory/x_memory_patterns_y/memory_patterns/ids")
    assert response.status_code == 400


def test_memory_ids_refuses_odd_module_names():
    response = _memory_http().get("/memory/t1/memory_x.y/ids")
    assert response.status_code == 400


def test_memory_ids_refuses_a_malformed_offset():
    response = _memory_http().get("/memory/t1/memory_patterns/ids", params={"offset": "not-a-point"})
    assert response.status_code == 400
