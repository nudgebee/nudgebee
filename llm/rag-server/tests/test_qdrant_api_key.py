import pytest

import rag.qdrant.client as qdrant_client_module
from rag.migration import qdrant_to_qdrant_migration as migration_module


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
