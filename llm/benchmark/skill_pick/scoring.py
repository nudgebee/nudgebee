"""Scoring for the skill pick-rate set: one result per case, a summary per run."""

import json
import re
from dataclasses import dataclass, field

_SEPARATORS = re.compile(r"[-_\s]+")


def fold(text: str) -> str:
    """Lowercase and treat '-', '_' and spaces as one space, so names compare loosely."""
    return _SEPARATORS.sub(" ", text.lower()).strip()


def loaded_names(references: list) -> list[str]:
    """Knowledge bases one load_skills call loaded, from its recorded references.

    load_skills is called with an opaque candidate id ("knowledge:53acd98d…"), so
    the reference (type knowledge_base, text = the skill or document name) is what
    says which skill it was.
    """
    names = []
    for ref in references:
        if not isinstance(ref, dict) or ref.get("type") != "knowledge_base":
            continue
        name = str(ref.get("text") or "").strip()
        if name and name not in names:
            names.append(name)
    return names


def parse_references(raw) -> list:
    if isinstance(raw, list):
        return raw
    try:
        value = json.loads(raw or "[]")
    except (json.JSONDecodeError, TypeError):
        return []
    return value if isinstance(value, list) else []


@dataclass
class CaseResult:
    case_id: str
    expect: list[str]  # empty: the case should load no skill
    # right | wrong | missed | false_load | quiet | error
    outcome: str
    loaded: list[str] = field(default_factory=list)
    searches: int = 0
    latency_s: float = 0.0
    detail: str = ""


def expect_matches(expected: str, loaded: str) -> bool:
    """A name matches as a whole; one ending in '*' matches any name it begins
    (for long document titles, whose full text shouldn't live in this file)."""
    if expected.endswith("*"):
        return fold(loaded).startswith(fold(expected[:-1]))
    return fold(expected) == fold(loaded)


def score_case(case: dict, loaded: list[str]) -> str:
    """Outcome for one case given the skills its chat loaded."""
    expected = case.get("expect", [])
    if not expected:
        return "false_load" if loaded else "quiet"
    if not loaded:
        return "missed"
    hit = any(expect_matches(e, n) for e in expected for n in loaded)
    return "right" if hit else "wrong"


@dataclass
class RunSummary:
    run: int = 1
    results: list[CaseResult] = field(default_factory=list)

    def _count(self, *outcomes: str) -> int:
        return sum(1 for r in self.results if r.outcome in outcomes)

    @property
    def errors(self) -> int:
        return self._count("error")

    @property
    def should_load(self) -> int:
        return self._count("right", "wrong", "missed")

    @property
    def should_not_load(self) -> int:
        return self._count("false_load", "quiet")

    @property
    def right_rate(self) -> float:
        return self._count("right") / self.should_load if self.should_load else 0.0

    @property
    def wrong_rate(self) -> float:
        return self._count("wrong") / self.should_load if self.should_load else 0.0

    @property
    def false_load_rate(self) -> float:
        n = self.should_not_load
        return self._count("false_load") / n if n else 0.0

    @property
    def accuracy(self) -> float:
        """Share of all scored cases that ended correctly: the right skill loaded,
        or nothing loaded when nothing should."""
        n = self.should_load + self.should_not_load
        return self._count("right", "quiet") / n if n else 0.0

    @property
    def precision(self) -> float:
        """Of the chats that loaded any skill, the share where it was a right one."""
        n = self._count("right", "wrong", "false_load")
        return self._count("right") / n if n else 0.0

    @property
    def recall(self) -> float:
        """Same as right_rate: of the cases that should load a skill, the share that did."""
        return self.right_rate

    @property
    def f1(self) -> float:
        p, r = self.precision, self.recall
        return 2 * p * r / (p + r) if p + r else 0.0

    @property
    def avg_latency_s(self) -> float:
        done = [r.latency_s for r in self.results if r.outcome != "error"]
        return sum(done) / len(done) if done else 0.0

    def as_dict(self) -> dict:
        return {
            "run": self.run,
            "right_rate": round(self.right_rate, 3),
            "wrong_rate": round(self.wrong_rate, 3),
            "false_load_rate": round(self.false_load_rate, 3),
            "accuracy": round(self.accuracy, 3),
            "precision": round(self.precision, 3),
            "recall": round(self.recall, 3),
            "f1": round(self.f1, 3),
            "right": self._count("right"),
            "wrong": self._count("wrong"),
            "missed": self._count("missed"),
            "should_load": self.should_load,
            "false_loads": self._count("false_load"),
            "should_not_load": self.should_not_load,
            "errors": self.errors,
            "avg_latency_s": round(self.avg_latency_s, 1),
            "cases": [r.__dict__ for r in self.results],
        }


def render_table(summaries: list[RunSummary]) -> str:
    rows = [
        "| Run | Accuracy | Precision | Recall (right skill) | F1 | Wrong skill "
        "| Missed | False load | Errors | Avg latency |",
        "|" + "---|" * 10,
    ]
    for s in summaries:
        rows.append(
            f"| {s.run} | {s.accuracy:.0%} | {s.precision:.0%} "
            f"| {s.right_rate:.0%} ({s._count('right')}/{s.should_load}) | {s.f1:.0%} "
            f"| {s.wrong_rate:.0%} ({s._count('wrong')}) | {s._count('missed')} "
            f"| {s.false_load_rate:.0%} ({s._count('false_load')}/{s.should_not_load}) "
            f"| {s.errors} | {s.avg_latency_s:.0f}s |"
        )
    if len(summaries) > 1:

        def m(attr: str) -> str:
            values = [getattr(s, attr) for s in summaries]
            return f"{_mean(values):.0%} (±{_spread(values) / 2:.0%})"

        rows.append(
            f"| mean | {m('accuracy')} | {m('precision')} | {m('right_rate')} | {m('f1')} "
            f"| {m('wrong_rate')} | | {m('false_load_rate')} | | |"
        )
    return "\n".join(rows)


def render_cases(summaries: list[RunSummary]) -> str:
    """Per case: the outcome in each run and what loaded, to see which cases flip."""
    by_case: dict[str, list[CaseResult]] = {}
    for s in summaries:
        for r in s.results:
            by_case.setdefault(r.case_id, []).append(r)
    rows = ["| Case | Outcomes | Loaded |", "|---|---|---|"]
    for case_id, results in by_case.items():
        loaded = sorted({n for r in results for n in r.loaded})
        rows.append(
            f"| {case_id} | {' '.join(r.outcome for r in results)} | {', '.join(loaded) or '—'} |"
        )
    return "\n".join(rows)


def _mean(values: list[float]) -> float:
    return sum(values) / len(values) if values else 0.0


def _spread(values: list[float]) -> float:
    return max(values) - min(values) if values else 0.0
