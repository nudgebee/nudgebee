from unittest.mock import MagicMock

from rag.core.documents import collection


def _client(monkeypatch, side_effect):
    client = MagicMock()
    client.get_collections.side_effect = side_effect
    monkeypatch.setattr(collection, "get_qdrant_client", lambda: client)
    monkeypatch.setattr(collection.time, "sleep", lambda _: None)
    return client


def test_waits_until_qdrant_answers(monkeypatch):
    monkeypatch.setenv("QDRANT_URL", "http://qdrant:6333")
    client = _client(monkeypatch, [ConnectionError("refused"), ConnectionError("refused"), MagicMock()])
    assert collection.wait_for_qdrant() is True
    assert client.get_collections.call_count == 3


def test_gives_up_after_the_limit(monkeypatch):
    monkeypatch.setenv("QDRANT_URL", "http://qdrant:6333")
    _client(monkeypatch, ConnectionError("refused"))
    assert collection.wait_for_qdrant(max_wait_seconds=0) is False


def test_embedded_mode_does_not_wait(monkeypatch):
    monkeypatch.delenv("QDRANT_URL", raising=False)
    client = _client(monkeypatch, ConnectionError("refused"))
    assert collection.wait_for_qdrant() is True
    client.get_collections.assert_not_called()


def test_forgets_collections_the_store_no_longer_has():
    from rag.core.cache import get_collection_list_cache
    from rag.core.metadata_cache import get_metadata_cache
    from rag.qdrant.client import CollectionInfo

    get_collection_list_cache().set([CollectionInfo(name="prometheus", metadata={"module": "prometheus"})])
    get_metadata_cache().set("prometheus", {"module": "prometheus"})

    collection.forget_cached_collections()

    assert not get_collection_list_cache().exists("prometheus")
    assert not get_metadata_cache().exists("prometheus")
