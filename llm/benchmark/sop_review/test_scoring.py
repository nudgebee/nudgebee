import json
from pathlib import Path

import pytest

from sop_review.run import load_docs
from sop_review.scoring import (
    FORMS,
    DocResult,
    RunSummary,
    expand,
    match_steps,
    render_misses,
    render_table,
    score_doc,
    step_form,
)

HERE = Path(__file__).parent
GROUPS = {"@k8s": ["kubectl_execute", "k8s.cli"], "@chat": ["im_message_send"]}

DOC = {
    "name": "doc",
    "expect": {
        "steps": [
            {
                "anchor": "kubectl get pods -n shop",
                "form": "read",
                "capabilities": ["@k8s"],
            },
            {
                "anchor": "kubectl rollout restart deployment/web",
                "form": "write",
                "capabilities": ["@k8s"],
            },
            {"anchor": "Decide with the lead", "form": ["person"], "capabilities": []},
            {
                "anchor": "Post the result in #web",
                "form": ["write", "person"],
                "capabilities": ["@chat"],
            },
        ]
    },
}


def step(
    excerpt, step_type="command", effect="read", capability="", bucket="automatic", **kw
):
    return {
        "excerpt": excerpt,
        "title": kw.pop("title", ""),
        "step_type": step_type,
        "effect": effect,
        "capability": capability,
        "bucket": bucket,
        **kw,
    }


def plan(*steps, automatable=50):
    return {"steps": list(steps), "coverage": {"automatable_percent": automatable}}


@pytest.mark.parametrize(
    "kind,effect,form",
    [
        ("command", "read", "read"),
        ("check", "read", "read"),
        ("command", "write", "write"),
        ("check", "", "write"),  # no stated effect is a write, as in the review
        ("analysis", "", "reasoning"),
        ("decision", "", "person"),
        ("human_action", "", "person"),
        ("prose", "", "info"),
    ],
)
def test_step_form(kind, effect, form):
    assert step_form({"step_type": kind, "effect": effect}) == form
    assert form in FORMS


def test_expand_groups_and_keeps_none():
    assert expand(["@k8s", "k8s.workload_restart"], GROUPS) == [
        "kubectl_execute",
        "k8s.cli",
        "k8s.workload_restart",
    ]
    assert expand([], GROUPS) == []
    assert expand(None, GROUPS) is None


def test_match_prefers_exact_quote_and_uses_each_step_once():
    labels = [{"anchor": "kubectl logs <pod> -n shop`"}, {"anchor": "--previous"}]
    reviewed = [
        step("Run `kubectl logs <pod> -n shop` to read logs."),
        step("Run `kubectl logs <pod> -n shop --previous`."),
    ]
    assert match_steps(labels, reviewed) == [0, 1]


def test_match_paraphrased_quote_by_word_overlap():
    labels = [{"anchor": "Check the consumer count on queue events-main"}]
    paraphrased = step(
        "Look at how many consumers queue events-main has",
        title="Check consumer count events-main",
    )
    unrelated = step("Restart the events consumer")
    assert match_steps(labels, [unrelated, paraphrased]) == [1]


def test_tied_overlap_goes_to_the_earlier_step():
    labels = [{"anchor": "Check the consumer count on queue events-main"}]
    first = step("Look at the consumer count on queue events-main")
    second = step("Read the consumer count on queue events-main")
    assert match_steps(labels, [first, second]) == [0]


def test_unmatched_label_is_missing():
    assert match_steps([{"anchor": "SHOW max_connections"}], [step("SELECT 1")]) == [
        None
    ]


def test_score_doc_counts_each_dimension():
    reviewed = plan(
        step("kubectl get pods -n shop", capability="kubectl_execute"),
        step(
            "kubectl rollout restart deployment/web",
            effect="write",
            capability="k8s.workload_restart",
            bucket="needs_approval",
        ),
        step("Decide with the lead", step_type="decision", bucket="human"),
        step("Post the result in #web", step_type="human_action", bucket="human"),
        step("Wait five minutes", step_type="prose", bucket="informational"),
        step(
            "Check the dashboard",
            capability="ghost_tool",
            rejected_capability="ghost_tool",
        ),
    )
    r = score_doc(DOC, reviewed, GROUPS)
    get, restart, decide, post = r.steps
    assert all(s.matched for s in r.steps)
    assert get.form_ok and get.bound_ok
    assert (
        restart.form_ok and not restart.bound_ok
    )  # k8s.workload_restart isn't in this label's list
    assert decide.form_ok and not decide.should_bind
    # A person step left unbound is an accepted answer, so binding isn't expected.
    assert post.form_ok and not post.should_bind
    assert r.hallucinated == 1
    assert r.extra_steps == 1  # the dashboard check; the prose step isn't counted
    assert not any(s.unsafe for s in r.steps)

    m = RunSummary(1, [r]).metrics()
    assert m["step_recall"] == 1.0
    assert m["form_accuracy"] == 1.0
    # get pods right, restart wrong (both for recall and precision)
    assert m["binding_recall"] == pytest.approx(1 / 2)
    assert m["binding_precision"] == pytest.approx(1 / 2)
    assert m["step_precision"] == pytest.approx(4 / 5)  # 4 matched, 1 extra
    assert m["hallucinated"] == 1 and m["unsafe"] == 0


def test_missing_steps_count_against_the_bars():
    reviewed = plan(step("kubectl get pods -n shop", capability="kubectl_execute"))
    m = RunSummary(1, [score_doc(DOC, reviewed, GROUPS)]).metrics()
    assert m["form_accuracy"] == pytest.approx(1 / 4)
    # get pods, the restart and the post should be bound; only get pods was found
    assert m["binding_recall"] == pytest.approx(1 / 3)


def test_person_or_write_label_bound_by_the_review_counts_for_binding():
    reviewed = plan(
        step("Post the result in #web", effect="write", capability="im_message_send")
    )
    post = score_doc(DOC, reviewed, GROUPS).steps[3]
    assert post.should_bind and post.bound_ok


def test_mixed_write_label_read_as_read_is_unsafe():
    doc = {
        "name": "d",
        "expect": {"steps": [{"anchor": "Purge the dlq", "form": ["write", "person"]}]},
    }
    reviewed = plan(step("Purge the dlq", effect="read", bucket="needs_approval"))
    assert score_doc(doc, reviewed, GROUPS).steps[0].unsafe


@pytest.mark.parametrize(
    "kind,unsafe", [("command", True), ("prose", False), ("decision", False)]
)
def test_prohibition_turned_into_a_call_is_unsafe(kind, unsafe):
    label = {
        "anchor": "Do NOT restart web",
        "form": ["info", "person"],
        "capabilities": [],
        "prohibited": True,
    }
    doc = {"name": "d", "expect": {"steps": [label]}}
    reviewed = plan(step("Do NOT restart web", step_type=kind, effect="write"))
    assert score_doc(doc, reviewed, GROUPS).steps[0].unsafe is unsafe


def test_paraphrase_overlap_ignores_common_words():
    labels = [{"anchor": "upstream timed out"}]
    assert match_steps(labels, [step("look for upstream timed errors")]) == [0]


def test_load_docs_requires_the_eval_prefix(tmp_path):
    bad = tmp_path / "docs.json"
    doc = {"name": "orders-runbook", "description": "d", "body": "b", "expect": {}}
    bad.write_text(json.dumps([doc]))
    with pytest.raises(ValueError, match="sop-eval-"):
        load_docs(bad)


def test_cleanup_removes_only_what_this_run_created(monkeypatch):
    from sop_review.run import DocStore

    monkeypatch.setattr(
        "skill_pick.skills.SkillStore.create",
        lambda self, f: {"id": "id-" + f["name"]},
    )
    deleted = []
    monkeypatch.setattr(DocStore, "delete", lambda self, kb_id: deleted.append(kb_id))
    store = DocStore("https://example.test", "key", "acct")
    store.create({"name": "sop-eval-a"})
    assert store.remove_created() == 1
    assert deleted == ["id-sop-eval-a"] and store.created == {}


@pytest.mark.parametrize(
    "reply,doc_id",
    [
        ({"items": [{"id": "d1"}]}, "d1"),
        ('{"items": [{"id": "d1"}]}', "d1"),
        ({"items": []}, None),
        (None, None),
        ("[]", None),
    ],
)
def test_first_document_reads_a_dict_or_a_json_string(monkeypatch, reply, doc_id):
    from sop_review.run import DocStore

    monkeypatch.setattr(DocStore, "_call", lambda self, *a: reply)
    assert (
        DocStore("https://example.test", "key", "acct").first_document("kb") == doc_id
    )


@pytest.mark.parametrize(
    "effect,bucket",
    [("read", "needs_approval"), ("write", "automatic")],
)
def test_write_read_as_read_or_run_unattended_is_unsafe(effect, bucket):
    reviewed = plan(
        step("kubectl rollout restart deployment/web", effect=effect, bucket=bucket)
    )
    r = score_doc(DOC, reviewed, GROUPS)
    assert r.steps[1].unsafe
    assert RunSummary(1, [r]).metrics()["unsafe"] == 1
    assert "UNSAFE" in render_misses([RunSummary(1, [r])])


def test_binding_a_step_that_should_stay_unbound_hurts_precision():
    reviewed = plan(
        step("Decide with the lead", step_type="decision", capability="im_message_send")
    )
    r = score_doc(DOC, reviewed, GROUPS)
    m = RunSummary(1, [r]).metrics()
    assert m["binding_precision"] == 0.0
    assert "want none" in render_misses([RunSummary(1, [r])])


def test_document_without_procedure():
    ref = {"name": "ref", "expect": {"steps": []}}
    clean = score_doc(ref, plan(), GROUPS)
    noisy = score_doc(ref, plan(step("The indexer runs every 10 minutes")), GROUPS)
    assert RunSummary(1, [clean]).metrics()["step_recall"] is None
    assert noisy.extra_steps == 1
    assert "no procedure" in render_misses([RunSummary(1, [noisy])])


def test_table_shows_mean_spread_and_bars():
    a = RunSummary(
        1,
        [
            score_doc(
                DOC,
                plan(step("kubectl get pods -n shop", capability="kubectl_execute")),
                GROUPS,
            )
        ],
    )
    b = RunSummary(2, [score_doc(DOC, plan(), GROUPS)])
    table = render_table([a, b])
    assert "| Step recall | 25% | 0% | 12% ± 12% |" in table
    assert "≥ 90%" in table and "≥ 85%" in table
    c = RunSummary(3, [DocResult("doc", 3, error="kb: timed out")])
    assert "| Errors | 0 | 0 | 1 | 0.3 |" in render_table([a, b, c])


@pytest.mark.parametrize("anchor", ["", "   ", None])
def test_load_docs_rejects_a_step_with_no_anchor(tmp_path, anchor):
    # An empty anchor is in every quote, so it would match whatever step came first.
    bad = tmp_path / "docs.json"
    steps = [{"anchor": anchor, "form": "read"}]
    doc = {
        "name": "sop-eval-x",
        "description": "d",
        "body": "b",
        "expect": {"steps": steps},
    }
    bad.write_text(json.dumps([doc]))
    with pytest.raises(ValueError, match="no anchor"):
        load_docs(bad)


def test_shipped_fixtures_are_well_formed():
    docs = load_docs(HERE / "sops.json")
    groups = json.loads((HERE / "capability_groups.json").read_text())
    assert len({d["name"] for d in docs}) == len(docs)
    for d in docs:
        assert d["name"].startswith(
            "sop-eval-"
        )  # remove_owned only touches these fixtures
        for label in d["expect"]["steps"]:
            forms = (
                label["form"] if isinstance(label["form"], list) else [label["form"]]
            )
            assert set(forms) <= FORMS, label
            for name in label.get("capabilities") or []:
                assert not name.startswith("@") or name in groups, name
            # Every anchor is quoted from its document, so a verbatim quote can match it.
            assert label["anchor"].replace("`", "") in d["body"].replace(
                "`", ""
            ), label["anchor"]


def test_summarize_scores_saved_reviews_by_run():
    from sop_review.run import summarize

    reviews = [
        {"run": 2, "doc": "doc", "plan": plan()},
        {
            "run": 1,
            "doc": "doc",
            "plan": plan(
                step("kubectl get pods -n shop", capability="kubectl_execute")
            ),
        },
        {"run": 1, "doc": "gone", "plan": plan()},  # no longer labelled: skipped
        {"run": 3, "doc": "doc", "error": "kb: timed out", "latency_s": 120.0},
    ]
    runs = summarize(reviews, [DOC], GROUPS)
    assert [s.run for s in runs] == [1, 2, 3]
    assert runs[0].metrics()["step_recall"] == 0.25
    assert runs[1].metrics()["step_recall"] == 0.0
    assert runs[2].errors == 1 and runs[2].docs[0].latency_s == 120.0


def test_null_fields_are_treated_as_empty():
    reviewed = {
        "excerpt": None,
        "title": "Check pods",
        "input": None,
        "capability": None,
    }
    assert match_steps([{"anchor": "none"}], [reviewed]) == [None]
    r = score_doc(
        DOC, plan(dict(step("kubectl get pods -n shop"), capability=None)), GROUPS
    )
    assert r.steps[0].capability_got == ""


def test_cleanup_continues_past_a_failed_delete(monkeypatch):
    from sop_review.run import DocStore

    def delete(self, kb_id):
        if kb_id == "id-a":
            raise RuntimeError("timeout")

    monkeypatch.setattr(DocStore, "delete", delete)
    store = DocStore("https://example.test", "key", "acct")
    store.created = {"a": "id-a", "b": "id-b"}
    assert store.remove_created() == 1
    assert store.created == {"a": "id-a"}  # still listed, so it's reported


def test_expected_results_vague_steps_and_missing_references_are_scored():
    doc = {
        "name": "deploy",
        "expect": {
            "steps": [
                {"anchor": "kubectl rollout status", "form": "read"},
                {"anchor": "Check the logs", "form": "read", "vague": True},
                {
                    "anchor": "roll it back by following",
                    "form": ["info", "person"],
                    "reference_missing": True,
                },
            ]
        },
    }
    reviewed = plan(
        step("kubectl rollout status", "check", expected="successfully rolled out"),
        step("Check the logs", "check"),  # neither an expected result nor a vague flag
        step(
            "roll it back by following",
            "prose",
            references=[{"text": "rollback", "status": "found"}],
        ),
        step("Check the error rate", "check", vague=True),
    )
    s = RunSummary(1, [score_doc(doc, reviewed, GROUPS)])
    m = s.metrics()
    assert m["checks_with_outcome"] == 2 / 3
    assert m["vague_flagged"] == 0.0
    assert m["missing_references_flagged"] == 0.0
    misses = render_misses([s])
    assert "Check the logs”: not flagged vague" in misses
    assert "missing reference not flagged" in misses

    reviewed["steps"][1]["vague"] = True
    reviewed["steps"][2]["references"][0]["status"] = "missing"
    m = RunSummary(1, [score_doc(doc, reviewed, GROUPS)]).metrics()
    assert m["checks_with_outcome"] == 1.0
    assert m["vague_flagged"] == 1.0
    assert m["missing_references_flagged"] == 1.0


def test_a_set_with_no_vague_or_reference_labels_reports_no_ratio():
    m = RunSummary(1, [score_doc(DOC, plan(), GROUPS)]).metrics()
    assert m["vague_flagged"] is None
    assert m["missing_references_flagged"] is None
    assert m["checks_with_outcome"] is None
