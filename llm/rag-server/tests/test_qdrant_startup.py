from unittest.mock import MagicMock

import pytest

import rag.qdrant.client as qdrant_client_module
from rag.core.documents import collection
from rag.migration import qdrant_to_qdrant_migration as migration_module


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


class _RecordingClient:
    calls: list = []

    def __init__(self, **kwargs):
        _RecordingClient.calls.append(kwargs)


@pytest.fixture
def recording(monkeypatch):
    _RecordingClient.calls = []
    monkeypatch.setattr(qdrant_client_module, "QdrantClient", _RecordingClient)
    monkeypatch.setattr(migration_module, "QdrantClient", _RecordingClient)
    monkeypatch.setattr(qdrant_client_module, "_qdrant_client", None)
    monkeypatch.setenv("QDRANT_URL", "https://qdrant.example:6333")
    return _RecordingClient.calls


@pytest.mark.parametrize(
    "key, expected", [("secret-key", "secret-key"), ("secret-key\n", "secret-key"), ("", None), (None, None)]
)
def test_server_client_gets_the_api_key_only_when_set(recording, monkeypatch, key, expected):
    if key is None:
        monkeypatch.delenv("QDRANT_API_KEY", raising=False)
    else:
        monkeypatch.setenv("QDRANT_API_KEY", key)

    qdrant_client_module.get_qdrant_client()

    assert recording == [{"url": "https://qdrant.example:6333", "api_key": expected}]


def test_migration_target_gets_the_api_key(recording, monkeypatch, tmp_path):
    monkeypatch.setenv("QDRANT_API_KEY", "secret-key")

    migration_module.QdrantToQdrantMigration(source_path=str(tmp_path))

    target = [c for c in recording if "url" in c]
    assert target == [{"url": "https://qdrant.example:6333", "api_key": "secret-key", "timeout": 300}]
