import json
from pathlib import Path

import pytest

from skill_pick.scoring import (
    CaseResult,
    RunSummary,
    fold,
    loaded_names,
    parse_references,
    render_table,
    score_case,
)

CASE = {
    "id": "c",
    "expect": ["crashloop_triage_runbook", "sop-k8s-01-crashloopbackoff"],
}
NONE = {"id": "n", "expect": []}


def test_fold_treats_separators_alike():
    assert fold("SOP_k8s-01  crashloop") == "sop k8s 01 crashloop"


@pytest.mark.parametrize(
    "case,loaded,outcome",
    [
        (CASE, ["crashloop_triage_runbook"], "right"),
        (CASE, ["sop_k8s_01_crashloopbackoff"], "right"),  # separators differ
        (CASE, ["redis_internal_troubleshooting", "crashloop_triage_runbook"], "right"),
        (CASE, ["redis_internal_troubleshooting"], "wrong"),
        (CASE, [], "missed"),
        (NONE, ["promql"], "false_load"),
        (
            {"id": "p", "expect": ["Runbook — Slow*"]},
            ["Runbook — slow queries"],
            "right",
        ),
        ({"id": "p", "expect": ["prometheus"]}, ["prometheus-label-strategy"], "wrong"),
        (NONE, [], "quiet"),
    ],
)
def test_score_case(case, loaded, outcome):
    assert score_case(case, loaded) == outcome


def test_loaded_names_reads_knowledge_references_only():
    refs = parse_references(
        json.dumps(
            [
                {
                    "text": "github_actions_failure_investigation",
                    "url": "ccdd",
                    "type": "knowledge_base",
                },
                {
                    "text": "github_actions_failure_investigation",
                    "url": "ccdd",
                    "type": "knowledge_base",
                },
                {"text": "pods.txt", "url": "/workspace/pods.txt", "type": "file"},
            ]
        )
    )
    assert loaded_names(refs) == ["github_actions_failure_investigation"]


@pytest.mark.parametrize("raw", [None, "", "not json", '{"a": 1}'])
def test_parse_references_tolerates_bad_rows(raw):
    assert parse_references(raw) == []


def test_rates_leave_errors_out():
    s = RunSummary(
        1,
        [
            CaseResult("a", ["x"], "right"),
            CaseResult("b", ["x"], "wrong"),
            CaseResult("c", ["x"], "missed"),
            CaseResult("d", ["x"], "error"),
            CaseResult("e", [], "false_load"),
            CaseResult("f", [], "quiet"),
        ],
    )
    assert s.should_load == 3
    assert s.right_rate == pytest.approx(1 / 3)
    assert s.wrong_rate == pytest.approx(1 / 3)
    assert s.false_load_rate == 0.5
    # 2 correct (right + quiet) of 5 scored; 1 right of 3 that loaded something.
    assert s.accuracy == pytest.approx(2 / 5)
    assert s.precision == pytest.approx(1 / 3)
    assert s.recall == s.right_rate
    assert s.f1 == pytest.approx(1 / 3)
    assert s.errors == 1
    assert "mean" in render_table([s, RunSummary(2, s.results)])


def test_cases_file_is_well_formed():
    cases = json.loads(Path(__file__).with_name("cases.json").read_text())
    ids = [c["id"] for c in cases]
    assert len(ids) == len(set(ids))
    for c in cases:
        assert c["message"] and isinstance(c["expect"], list)
        # Natural questions: no slash commands, no skill identifiers like
        # "payments_oom_runbook" (plain words such as "tempo" are fine).
        assert not c["message"].startswith("/")
        assert not any(
            n.lower() in c["message"].lower()
            for n in c["expect"]
            if "_" in n or "-" in n
        )
    assert sum(1 for c in cases if not c["expect"]) >= 8


def test_every_expected_skill_is_a_fixture():
    from skill_pick.skills import load_fixtures

    fixtures = load_fixtures()
    names = [f["name"] for f in fixtures]
    assert len(names) == len(set(names))
    for f in fixtures:
        assert f["name"] and f["description"] and f["body"]
    cases = json.loads(Path(__file__).with_name("cases.json").read_text())
    for c in cases:
        assert set(c["expect"]) <= set(names), c["id"]
    # Every fixture is either expected somewhere or there as a distractor; most are targets.
    assert len({n for c in cases for n in c["expect"]}) >= 15


def test_owned_needs_name_and_description():
    from skill_pick.skills import owned

    fixtures = [{"name": "a", "description": "d", "body": "b"}]
    kbs = [
        {"id": "1", "name": "a", "description": "d"},
        {"id": "2", "name": "a", "description": "someone else's"},
        {"id": "3", "name": "b", "description": "d"},
    ]
    assert [kb["id"] for kb in owned(kbs, fixtures)] == ["1"]


def test_fixtures_are_synthetic():
    # This suite ships in the OSS repo: no product or environment names (customer
    # names are caught by the customer-names CI scan, so they are not listed here).
    text = (Path(__file__).parent / "skills.json").read_text().lower()
    text += (Path(__file__).parent / "cases.json").read_text().lower()
    for word in ("nudgebee", "k8s-dev", "confluence"):
        assert word not in text
