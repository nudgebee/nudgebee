"""Cross-encoder reranker: scale handling, thresholding, and fail-closed behaviour.

The model itself is stubbed. What needs pinning here is the logic around it —
which scale the scores are on, what survives the cut, and what happens when
scoring dies. Loading a real 90MB model would test sentence-transformers, not
this module.
"""

import importlib
import logging
import os
import re
import subprocess
import sys
import threading
import time

import pytest

from rag.core.llm import local_reranker as lr
from rag.core.types import Document


def _Doc(text):
    return Document(page_content=text)


def _docs(n):
    """n (document, similarity) pairs shaped like retrieval output."""
    return [(_Doc(f"doc {i}"), 0.84) for i in range(n)]


@pytest.fixture(autouse=True)
def _no_cached_model():
    lr._model_instance = None
    yield
    lr._model_instance = None


@pytest.fixture(autouse=True)
def _no_leaked_slots():
    """Fail the test that leaks an admission slot, not the twenty after it.

    A slot held past return starves every later caller, so without this the
    suite hangs somewhere downstream of the actual bug. Restore the count so
    the remaining tests still run and report honestly.
    """
    before = lr._inference_slots._value
    yield
    after = lr._inference_slots._value
    while lr._inference_slots._value < before:
        lr._inference_slots.release()
    assert after == before, "rerank leaked an admission slot"


def _stub(monkeypatch, scores):
    # predict must accept batch_size: rerank passes it to bound activation memory.
    monkeypatch.setattr(
        lr,
        "get_reranker",
        lambda: type("M", (), {"predict": lambda self, pairs, batch_size=None, **kwargs: scores})(),
    )


# ─── score scale ────────────────────────────────────────────────────────────


def test_logit_output_is_converted_to_unit_scale():
    # ms-marco emits raw logits; 0 is the midpoint, not the floor.
    out = lr._to_unit_scale([-10.0, 0.0, 9.0])
    assert out[0] == pytest.approx(0.0000454, abs=1e-5)
    assert out[1] == pytest.approx(0.5)
    assert out[2] == pytest.approx(0.99988, abs=1e-4)


def test_extreme_negative_logit_does_not_overflow():
    # 1/(1+exp(-v)) raises OverflowError below -709. rerank fails closed, so an
    # overflow would cost the query every document rather than one score.
    assert lr._to_unit_scale([-1000.0, -710.0])[0] == pytest.approx(0.0)


def test_extreme_positive_logit_saturates_to_one():
    assert lr._to_unit_scale([1000.0])[0] == pytest.approx(1.0)


def test_already_unit_scale_output_is_left_alone():
    # BGE rerankers sigmoid internally. Applying a second sigmoid squashes
    # 0..1 into 0.5..0.73 and destroys the separation the threshold needs.
    assert lr._to_unit_scale([0.0, 0.31, 1.0]) == [0.0, 0.31, 1.0]


def test_boundary_values_stay_on_the_unit_branch():
    # Exactly 0 and 1 are legitimate BGE outputs, not logits.
    assert lr._to_unit_scale([0.0, 1.0]) == [0.0, 1.0]


def test_quantization_engine_covers_both_arm_spellings():
    # macOS says arm64, Linux says aarch64 for the same hardware. Matching only
    # one sends ARM hosts to fbgemm, which is x86-only and raises at load time.
    assert lr._quantization_engine("arm64") == "qnnpack"
    assert lr._quantization_engine("aarch64") == "qnnpack"
    assert lr._quantization_engine("AArch64") == "qnnpack"
    assert lr._quantization_engine("x86_64") == "fbgemm"


# ─── thresholding ───────────────────────────────────────────────────────────


def test_keeps_only_documents_at_or_above_threshold(monkeypatch):
    _stub(monkeypatch, [0.99, 0.96, 0.80, 0.10])
    kept, ok = lr.rerank("q", _docs(4), threshold=0.95)
    assert ok is True
    assert [round(s, 2) for _, s in kept] == [0.99, 0.96]


def test_threshold_is_inclusive(monkeypatch):
    _stub(monkeypatch, [0.95])
    kept, _ = lr.rerank("q", _docs(1), threshold=0.95)
    assert len(kept) == 1


def test_all_irrelevant_yields_empty_not_best_of_a_bad_set(monkeypatch):
    # The whole point. Retrieval always returns its nearest k, so "nothing
    # relevant" has to be expressible as zero documents.
    _stub(monkeypatch, [0.82, 0.81, 0.80])
    kept, ok = lr.rerank("get me the pod count", _docs(3), threshold=0.95)
    assert kept == []
    assert ok is True


def test_results_are_ordered_by_relevance_not_retrieval_order(monkeypatch):
    _stub(monkeypatch, [0.96, 0.99, 0.97])
    kept, _ = lr.rerank("q", _docs(3), threshold=0.95)
    assert [round(s, 2) for _, s in kept] == [0.99, 0.97, 0.96]


def test_scores_replace_the_incoming_similarity(monkeypatch):
    # Callers must see cross-encoder relevance, not the 0.84 cosine it replaced.
    _stub(monkeypatch, [0.99])
    kept, _ = lr.rerank("q", _docs(1), threshold=0.95)
    assert kept[0][1] == pytest.approx(0.99)


def test_threshold_defaults_to_config(monkeypatch):
    monkeypatch.setattr(lr.Config, "reranker_threshold", 0.90)
    _stub(monkeypatch, [0.92])
    kept, _ = lr.rerank("q", _docs(1))
    assert len(kept) == 1


# ─── failure handling ───────────────────────────────────────────────────────


def test_scoring_failure_reports_not_ok_and_returns_nothing(monkeypatch):
    def _boom():
        raise RuntimeError("model unavailable")

    monkeypatch.setattr(lr, "get_reranker", _boom)
    kept, ok = lr.rerank("q", _docs(3))
    # Returning the unranked docs here is what shipped six irrelevant
    # documents into a prompt — the caller cannot tell good from bad without
    # a working score, so it must get nothing and know why.
    assert kept == []
    assert ok is False


def test_document_with_null_content_does_not_fail_the_batch(monkeypatch):
    # page_content is typed str but arrives from a Qdrant payload that can carry
    # an explicit null; one bad document must not cost the whole query.
    _stub(monkeypatch, [0.99, 0.98])
    docs = [(_Doc(None), 0.84), (_Doc("real text"), 0.84)]
    kept, ok = lr.rerank("q", docs, threshold=0.95)
    assert ok is True
    assert len(kept) == 2


def test_short_score_list_is_a_failure_not_silent_truncation(monkeypatch):
    # zip() would pair 2 of 3 documents and return success, dropping one with no
    # error. That is the silent degradation this reranker exists to remove.
    _stub(monkeypatch, [0.99, 0.98])
    kept, ok = lr.rerank("q", _docs(3), threshold=0.95)
    assert kept == []
    assert ok is False


def test_empty_score_list_does_not_raise(monkeypatch):
    _stub(monkeypatch, [])
    kept, ok = lr.rerank("q", _docs(3))
    assert kept == []
    assert ok is False


def test_empty_input_is_not_a_failure():
    kept, ok = lr.rerank("q", [])
    assert kept == []
    assert ok is True


# ─── admission control ──────────────────────────────────────────────────────


def test_forward_passes_are_bounded_by_the_semaphore(monkeypatch):
    # The handler is a sync def on a 40-worker threadpool. Unbounded, forty
    # concurrent passes each held their own activations and OOMKilled the pod;
    # the bound is what keeps peak memory a property of config, not of traffic.
    monkeypatch.setattr(lr, "_inference_slots", threading.Semaphore(2))
    live = peak = 0
    lock = threading.Lock()

    def predict(self, pairs, batch_size=None, **kwargs):
        nonlocal live, peak
        with lock:
            live += 1
            peak = max(peak, live)
        time.sleep(0.05)
        with lock:
            live -= 1
        return [0.99] * len(pairs)

    monkeypatch.setattr(lr, "get_reranker", lambda: type("M", (), {"predict": predict})())
    threads = [threading.Thread(target=lambda: lr.rerank("q", _docs(2))) for _ in range(8)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    assert peak <= 2


def test_a_slot_is_released_when_scoring_raises(monkeypatch):
    # A leaked slot wedges the reranker permanently after one bad batch. Driven
    # from a worker thread with a join deadline so the leak fails the test
    # instead of hanging the suite, which is how it presents in production.
    monkeypatch.setattr(lr, "_inference_slots", threading.Semaphore(1))

    def boom(self, pairs, batch_size=None, **kwargs):
        raise RuntimeError("scoring blew up")

    monkeypatch.setattr(lr, "get_reranker", lambda: type("M", (), {"predict": boom})())
    results, done = [], threading.Event()

    def drive():
        for _ in range(3):
            results.append(lr.rerank("q", _docs(2)))
        done.set()

    threading.Thread(target=drive, daemon=True).start()
    assert done.wait(timeout=5), "rerank blocked: a slot was not released on the failure path"
    assert results == [([], False)] * 3


def test_default_slot_count_comes_from_config():
    # The bound only holds if the module-level semaphore is sized from config;
    # tests that patch in their own semaphore cannot see a wrong default.
    want = lr.Config.reranker_max_concurrency
    held = 0
    try:
        while held <= want and lr._inference_slots.acquire(blocking=False):
            held += 1
    finally:
        for _ in range(held):
            lr._inference_slots.release()
    assert held == want


def test_batch_size_is_taken_from_config(monkeypatch):
    # Without it sentence-transformers scores every pair in one batch, so peak
    # activation scaled with whatever retrieval happened to return.
    monkeypatch.setattr(lr.Config, "reranker_batch_size", 3)
    seen = {}

    def predict(self, pairs, batch_size=None, **kwargs):
        seen["batch_size"] = batch_size
        seen["show_progress_bar"] = kwargs.get("show_progress_bar")
        return [0.99] * len(pairs)

    monkeypatch.setattr(lr, "get_reranker", lambda: type("M", (), {"predict": predict})())
    kept, ok = lr.rerank("q", _docs(9), threshold=0.5)
    assert ok is True
    assert seen["batch_size"] == 3
    assert seen["show_progress_bar"] is False

    seen.clear()
    scores, ok = lr.score_documents("q", _docs(9))
    assert ok is True
    assert seen["batch_size"] == 3
    assert seen["show_progress_bar"] is False


def test_non_positive_bounds_are_clamped():
    # A negative RAG_RERANKER_MAX_CONCURRENCY makes threading.Semaphore raise at
    # import so the server never starts; 0 blocks every rerank forever. Both are
    # plausible typos in a values file, so neither may reach the semaphore.
    #
    # Checked in a subprocess rather than by reloading utils.config: reload
    # rebinds utils.config.Config to a new class object while every module that
    # did `from utils.config import Config` keeps the old one, leaving the rest
    # of the session holding two different Config classes.
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    env = {
        **os.environ,
        "RAG_RERANKER_MAX_CONCURRENCY": "-1",
        "RAG_RERANKER_BATCH_SIZE": "0",
        "APP_DATABASE_URL": os.environ.get("APP_DATABASE_URL", "postgres://x"),
        "RELAY_SERVER_ENDPOINT": os.environ.get("RELAY_SERVER_ENDPOINT", "http://x"),
        "RELAY_SERVER_SECRET_KEY": os.environ.get("RELAY_SERVER_SECRET_KEY", "x"),
    }
    probe = (
        "import threading\n"
        "from utils.config import Config\n"
        "threading.Semaphore(Config.reranker_max_concurrency)\n"
        "print(Config.reranker_max_concurrency, Config.reranker_batch_size)\n"
    )
    out = subprocess.run([sys.executable, "-c", probe], capture_output=True, text=True, env=env, cwd=root)
    assert out.returncode == 0, f"config import failed: {out.stderr}"
    assert out.stdout.split() == ["1", "1"]


def test_queue_wait_excludes_model_loading(caplog):
    # queued= exists to show semaphore contention. Measuring it from function
    # entry would fold in the one-off ~35s model load and report a cold start as
    # contention — the opposite of what the number is read for.
    def slow_load():
        time.sleep(0.3)
        return type("M", (), {"predict": lambda self, pairs, batch_size=None, **kwargs: [0.99] * len(pairs)})()

    lr.get_reranker = slow_load
    try:
        with caplog.at_level(logging.INFO, logger=lr.logger.name):
            kept, ok = lr.rerank("q", _docs(2), threshold=0.5)
        assert ok is True and len(kept) == 2
        line = next(r.getMessage() for r in caplog.records if "Reranked" in r.getMessage())
        queued = float(re.search(r"queued=([0-9.]+)s", line).group(1))
        total = float(re.search(r"total=([0-9.]+)s", line).group(1))
        assert queued < 0.1, f"queued={queued}s absorbed the model load: {line}"
        assert total >= 0.3, f"total={total}s should still cover the load: {line}"
    finally:
        importlib.reload(lr)


# ─── weights dtype ──────────────────────────────────────────────────────────


def test_dtype_names_map_to_torch_dtypes():
    torch = pytest.importorskip("torch")
    assert lr._resolve_dtype("float32", torch) is torch.float32
    assert lr._resolve_dtype("bfloat16", torch) is torch.bfloat16


def test_float16_is_not_an_offered_option():
    # float16 does run on the deployment CPUs, but bf16 is what the AMX path
    # accelerates and has the wider exponent range, so offering fp16 would be a
    # knob with no use behind it.
    torch = pytest.importorskip("torch")
    assert lr._resolve_dtype("float16", torch) is torch.float32


def test_unknown_dtype_falls_back_to_float32_rather_than_raising():
    # A typo in a values file must not stop the server from starting, and
    # getattr(torch, "bfloat_16") would raise at import of the first request.
    torch = pytest.importorskip("torch")
    assert lr._resolve_dtype("bfloat_16", torch) is torch.float32
    assert lr._resolve_dtype("", torch) is torch.float32


def test_dtype_never_resolves_to_an_arbitrary_torch_attribute():
    # Guards the allowlist: without it any torch attribute name would resolve,
    # so RAG_RERANKER_DTYPE=nn would hand CrossEncoder a module.
    torch = pytest.importorskip("torch")
    for hostile in ("nn", "load", "device", "__class__"):
        assert lr._resolve_dtype(hostile, torch) is torch.float32


def test_bf16_acceleration_names_the_path_when_present():
    class _CPU:
        _is_amx_tile_supported = staticmethod(lambda: True)
        _is_avx512_bf16_supported = staticmethod(lambda: True)

    assert lr._bf16_acceleration(type("T", (), {"cpu": _CPU})) == "AMX"


def test_bf16_acceleration_is_unconfirmed_on_cpus_without_the_probes():
    # An ARM host has none of these x86 probes. This is why the flag check only
    # names the path for the log and never decides whether bf16 is worth using.
    assert lr._bf16_acceleration(type("T", (), {"cpu": type("C", (), {})})) is None


def test_a_raising_flag_probe_does_not_stop_the_model_loading():
    def _boom():
        raise RuntimeError("probe gone")

    class _CPU:
        _is_amx_tile_supported = staticmethod(_boom)
        _is_avx512_bf16_supported = staticmethod(_boom)

    assert lr._bf16_acceleration(type("T", (), {"cpu": _CPU})) is None


# ─── bfloat16 speed probe (architecture-independent) ────────────────────────


class _FakeTensor:
    """Matmul that costs a fixed amount of time, so the probe can be driven."""

    def __init__(self, cost, dtype=None):
        self.cost, self.dtype = cost, dtype

    def to(self, dtype):
        return _FakeTensor(dtype.cost, dtype)

    def __matmul__(self, other):
        time.sleep(self.cost)
        return self


class _FakeDtype:
    def __init__(self, cost):
        self.cost = cost


class _FakeTorch:
    """Minimal stand-in: randn gives fp32-cost tensors, .to(bfloat16) rescales."""

    def __init__(self, f32_cost, bf16_cost):
        self.bfloat16 = _FakeDtype(bf16_cost)
        self._f32_cost = f32_cost

    def randn(self, *_):
        return _FakeTensor(self._f32_cost)

    @staticmethod
    def no_grad():
        import contextlib

        return contextlib.nullcontext()


def test_bf16_speed_probe_accepts_hardware_that_keeps_up():
    # Measured on the deployment node: bf16 matmul ran at 0.43x the fp32 time.
    assert lr._bf16_is_fast(_FakeTorch(f32_cost=0.002, bf16_cost=0.001)) is True


def test_bf16_speed_probe_rejects_software_emulation():
    # Measured on Apple Silicon: bf16 was several times slower than fp32.
    assert lr._bf16_is_fast(_FakeTorch(f32_cost=0.001, bf16_cost=0.006)) is False


def test_bf16_speed_probe_reports_unknown_rather_than_raising():
    # The probe is a diagnostic. If anything about it breaks, loading the model
    # must still proceed — the caller treats None as "could not confirm".
    class _Broken:
        def randn(self, *_):
            raise RuntimeError("no randn here")

    assert lr._bf16_is_fast(_Broken()) is None


def test_model_still_loads_when_interop_threads_are_already_fixed(monkeypatch):
    """Torch refuses set_num_interop_threads once parallel work has started.

    With EMBEDDINGS_PROVIDER=ondevice the embedding model always runs before
    the first rerank, so this call raised, the model load aborted, and every
    search came back empty with only a WARNING in the log. Losing a thread
    tuning preference must not cost us reranking.
    """
    calls = {"threads": 0, "interop": 0, "loaded": 0}

    class _FakeTorch:
        float32 = "float32"
        bfloat16 = "bfloat16"

        @staticmethod
        def set_num_threads(_n):
            calls["threads"] += 1

        @staticmethod
        def set_num_interop_threads(_n):
            calls["interop"] += 1
            raise RuntimeError("cannot set number of interop threads after parallel work has started")

    class _FakeCrossEncoder:
        def __init__(self, *_a, **_k):
            calls["loaded"] += 1
            self.model = type("m", (), {"eval": lambda self: None, "to": lambda self, *a: None})()

    monkeypatch.setitem(sys.modules, "torch", _FakeTorch)
    monkeypatch.setitem(sys.modules, "sentence_transformers", type("st", (), {"CrossEncoder": _FakeCrossEncoder}))
    monkeypatch.setattr(lr, "_resolve_dtype", lambda *_a, **_k: "float32")

    model = lr._load_model()

    assert calls["interop"] == 1, "the interop call should still be attempted"
    assert calls["loaded"] == 1, "the model must load despite the interop failure"
    assert model is not None


def test_inference_slot_gives_up_instead_of_waiting_forever(monkeypatch):
    """A held slot must not block a later rerank indefinitely.

    The wait was unbounded, so one stuck pass queued every request behind it
    and a caller that had already gone away kept its place.
    """
    monkeypatch.setattr(lr.Config, "reranker_slot_wait_seconds", 1)
    taken = threading.Event()
    release = threading.Event()

    def hold():
        with lr._inference_slot():
            taken.set()
            release.wait(10)

    holder = threading.Thread(target=hold, daemon=True)
    holder.start()
    assert taken.wait(5)
    try:
        started = time.monotonic()
        with pytest.raises(lr._SlotTimeout):
            with lr._inference_slot():
                pass
        assert time.monotonic() - started < 5
    finally:
        release.set()
        holder.join(10)


def test_inference_slot_is_returned_after_use(monkeypatch):
    """The slot must come back even when the body raises."""
    monkeypatch.setattr(lr.Config, "reranker_slot_wait_seconds", 1)
    with pytest.raises(ValueError):
        with lr._inference_slot():
            raise ValueError("scoring blew up")
    # A second acquire proves the first was released.
    with lr._inference_slot():
        pass
