"""A knowledge search returns each document once, through its best chunk."""

from types import SimpleNamespace

import pytest

from rag.core.llm import rag
from rag.core.monitoring.audit import RetrievalTrace


def _chunk(text, parent=None, collection="kb_a"):
    metadata = {"collection": collection}
    if parent:
        metadata["parent_id"] = parent
    return SimpleNamespace(page_content=text, metadata=metadata)


@pytest.fixture
def search(monkeypatch):
    def run(ranked, k=5, module="knowledge_base", trace=None):
        monkeypatch.setattr(rag, "list_collections_optimized", lambda: [])
        monkeypatch.setattr(rag, "_filter_collections_for_module_and_account", lambda *a, **k: ["kb_a"])
        monkeypatch.setattr(rag, "_retrieve_documents_from_collections", lambda *a, **k: ranked)
        monkeypatch.setattr(rag.local_reranker, "rerank", lambda query, docs: (docs, True))
        monkeypatch.setattr(rag.Config, "ranked_mode", False)
        docs, _, _ = rag.get_matching_documents(
            "q", k, "acct", module=module, use_reranking=True, tenant_id="tenant", trace=trace
        )
        return [d.page_content for d, _ in docs]

    return run


def test_a_document_is_returned_once_through_its_best_chunk(search):
    ranked = [(_chunk("best", "pdf"), 0.9), (_chunk("other", "page"), 0.8), (_chunk("second", "pdf"), 0.7)]

    assert search(ranked) == ["best", "other"]


def test_a_repeated_document_does_not_take_a_slot_from_another(search):
    ranked = [(_chunk("a1", "a"), 0.9), (_chunk("a2", "a"), 0.8), (_chunk("b1", "b"), 0.7)]

    assert search(ranked, k=2) == ["a1", "b1"]


def test_the_same_parent_in_two_collections_is_two_documents(search):
    ranked = [(_chunk("one", "p", "kb_a"), 0.9), (_chunk("two", "p", "kb_b"), 0.8)]

    assert search(ranked) == ["one", "two"]


def test_unchunked_documents_are_all_kept(search):
    ranked = [(_chunk("first"), 0.9), (_chunk("second"), 0.8)]

    assert search(ranked) == ["first", "second"]


def test_other_modules_keep_every_chunk(search):
    ranked = [(_chunk("one", "p"), 0.9), (_chunk("two", "p"), 0.8)]

    assert search(ranked, module="memory") == ["one", "two"]


def test_the_trace_says_a_chunk_lost_to_its_own_document(search):
    trace = RetrievalTrace("acct", "knowledge_base", "q")
    ranked = [(_chunk("a1", "a"), 0.9), (_chunk("a2", "a"), 0.8), (_chunk("b1", "b"), 0.7)]

    search(ranked, k=1, trace=trace)

    assert [c.status for c in trace.candidates] == ["returned", "dropped_sibling", "dropped_rank"]
