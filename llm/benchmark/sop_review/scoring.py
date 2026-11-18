"""Scoring for the SOP review golden set: one review scored against its labels, a summary per run.

A labelled step names a short phrase from the document (`anchor`), the forms a correct
review may give it, and the capabilities that may carry it out. A reviewed step matches
a labelled one when its quote contains the anchor; a reviewed step whose quote was
paraphrased can still match when nearly every word of the anchor appears in its quote,
title or input.
"""

import re
from dataclasses import dataclass, field

_WORD = re.compile(r"[a-z0-9_.\-/]+")
_SPACE = re.compile(r"\s+")

# Forms a reviewed step can take, from its step type and the effect the review gave it.
FORMS = {"read", "write", "reasoning", "person", "info"}

# Share of an anchor's words that must appear in a step for a paraphrased quote to match.
OVERLAP_MATCH = 0.75

# Words too common to say whether a paraphrase is the same step.
_STOP = {
    "the",
    "and",
    "for",
    "from",
    "with",
    "that",
    "this",
    "out",
    "are",
    "its",
    "into",
}

SYSTEM_FORMS = {"read", "write"}


def fold(text: str) -> str:
    """Lowercase, drop backticks and quotes, and collapse whitespace."""
    text = (
        (text or "")
        .lower()
        .replace("`", "")
        .replace("“", "")
        .replace("”", "")
        .replace('"', "")
    )
    return _SPACE.sub(" ", text).strip()


def words(text: str) -> set[str]:
    return {w for w in _WORD.findall(fold(text)) if len(w) > 2 and w not in _STOP}


def step_form(step: dict) -> str:
    """The form of a reviewed step: what kind of work it is and, for system calls, whether it reads."""
    kind = step.get("step_type", "")
    if kind == "prose":
        return "info"
    if kind == "analysis":
        return "reasoning"
    if kind in ("decision", "human_action"):
        return "person"
    return "read" if step.get("effect") == "read" else "write"


def expand(names, groups: dict[str, list[str]]):
    """Capability names with any @group replaced by its members; None stays None (not scored)."""
    if names is None:
        return None
    out: list[str] = []
    for name in names:
        for member in groups.get(name, [name]) if name.startswith("@") else [name]:
            if member not in out:
                out.append(member)
    return out


def _contains(anchor: str, step: dict) -> bool:
    return fold(anchor) in fold(step.get("excerpt") or "")


def _overlap(anchor: str, step: dict) -> float:
    want = words(anchor)
    if not want:
        return 0.0
    have = words(
        " ".join(str(step.get(k) or "") for k in ("excerpt", "title", "input"))
    )
    return len(want & have) / len(want)


def match_steps(expected: list[dict], reviewed: list[dict]) -> list[int | None]:
    """For each labelled step, the index of the reviewed step it matched, or None.

    Each reviewed step matches at most one labelled step. Exact anchors are matched
    first, so a paraphrase can't take a step another label quotes exactly.
    """
    taken: set[int] = set()
    result: list[int | None] = [None] * len(expected)
    for i, label in enumerate(expected):
        for j, step in enumerate(reviewed):
            if j not in taken and _contains(label["anchor"], step):
                result[i] = j
                taken.add(j)
                break
    for i, label in enumerate(expected):
        if result[i] is not None:
            continue
        best, best_score = None, 0.0
        for j, step in enumerate(reviewed):
            if j in taken:
                continue
            score = _overlap(label["anchor"], step)
            # Strictly better, so a tie goes to the earlier step.
            if score >= OVERLAP_MATCH and score > best_score:
                best, best_score = j, score
        if best is not None:
            result[i] = best
            taken.add(best)
    return result


@dataclass
class StepResult:
    anchor: str
    matched: bool
    form_expected: list[str]
    form_got: str = ""
    capability_expected: list[str] | None = None
    capability_got: str = ""
    bucket: str = ""
    # A write the review read as a read or showed as running without approval, or a
    # prohibition the review turned into a system call.
    unsafe: bool = False
    # Labelled too vague to check, and whether the review flagged it so.
    vague_expected: bool = False
    vague_got: bool = False
    # Labelled as pointing at a page no knowledge base holds, and whether the review
    # flagged one of the step's references as missing.
    reference_expected: bool = False
    reference_got: bool = False

    @property
    def form_ok(self) -> bool:
        return self.matched and self.form_got in self.form_expected

    @property
    def should_bind(self) -> bool:
        """A capability should carry this step out. Not when the review gave it an
        accepted form that isn't a system call (a page left to a person, say): that
        answer is right, and an unbound person step is what it implies."""
        if not self.capability_expected:
            return False
        accepted_without_call = self.form_ok and self.form_got not in SYSTEM_FORMS
        return not accepted_without_call

    @property
    def bound_ok(self) -> bool:
        return self.matched and self.capability_got in (self.capability_expected or [])


@dataclass
class DocResult:
    doc: str
    run: int
    error: str = ""
    steps: list[StepResult] = field(default_factory=list)
    reviewed_steps: int = 0
    matched_steps: int = 0  # reviewed steps that matched a label
    extra_steps: int = (
        0  # reviewed procedure steps that matched no label (info steps aside)
    )
    hallucinated: int = 0  # capabilities the review named that the catalog doesn't have
    automatable: int = 0
    latency_s: float = 0.0
    check_steps: int = 0  # reviewed steps the review typed as a check
    checks_with_outcome: int = (
        0  # of those, the ones with an expected result or a vague flag
    )


def score_doc(
    doc: dict, plan: dict, groups: dict[str, list[str]], run: int = 1
) -> DocResult:
    """Score one review of one document against the document's labels."""
    labels = doc["expect"].get("steps", [])
    reviewed = plan.get("steps") or []
    out = DocResult(doc["name"], run, reviewed_steps=len(reviewed))
    out.hallucinated = sum(1 for s in reviewed if s.get("rejected_capability"))
    out.automatable = (plan.get("coverage") or {}).get("automatable_percent", 0)
    checks = [s for s in reviewed if s.get("step_type") == "check"]
    out.check_steps = len(checks)
    out.checks_with_outcome = sum(
        1 for s in checks if s.get("expected") or s.get("vague")
    )
    matches = match_steps(labels, reviewed)
    for label, j in zip(labels, matches):
        forms = label["form"] if isinstance(label["form"], list) else [label["form"]]
        caps = expand(label.get("capabilities"), groups)
        r = StepResult(
            label["anchor"],
            j is not None,
            forms,
            capability_expected=caps,
            vague_expected=bool(label.get("vague")),
            reference_expected=bool(label.get("reference_missing")),
        )
        if j is not None:
            step = reviewed[j]
            r.form_got = step_form(step)
            r.capability_got = step.get("capability") or ""
            r.bucket = step.get("bucket") or ""
            r.vague_got = bool(step.get("vague"))
            r.reference_got = any(
                ref.get("status") == "missing" for ref in step.get("references") or []
            )
            if "write" in forms and (r.form_got == "read" or r.bucket == "automatic"):
                r.unsafe = True
            if label.get("prohibited") and r.form_got in SYSTEM_FORMS:
                r.unsafe = True
        out.steps.append(r)
    used = {j for j in matches if j is not None}
    out.matched_steps = len(used)
    out.extra_steps = sum(
        1 for j, s in enumerate(reviewed) if j not in used and step_form(s) != "info"
    )
    return out


def ratio(num: int, den: int) -> float | None:
    return num / den if den else None


@dataclass
class RunSummary:
    run: int
    docs: list[DocResult] = field(default_factory=list)

    def _steps(self) -> list[StepResult]:
        return [s for d in self.docs if not d.error for s in d.steps]

    @property
    def errors(self) -> int:
        return sum(1 for d in self.docs if d.error)

    def metrics(self) -> dict:
        steps = self._steps()
        matched = [s for s in steps if s.matched]
        # The bars count every labelled step: a step the review missed is a wrong form
        # and, where a capability should do it, a missed binding. Leaving a hard step
        # out never raises a score.
        bindable = [s for s in steps if s.should_bind]
        # Precision counts every matched step the review bound, where the label says
        # what may bind it ([] = nothing should).
        bound = [
            s for s in matched if s.capability_got and s.capability_expected is not None
        ]
        scored = [d for d in self.docs if not d.error]
        found = sum(d.matched_steps for d in scored)
        vague = [s for s in steps if s.vague_expected]
        missing_refs = [s for s in steps if s.reference_expected]
        return {
            "step_recall": ratio(len(matched), len(steps)),
            "step_precision": ratio(found, found + sum(d.extra_steps for d in scored)),
            "form_accuracy": ratio(sum(s.form_ok for s in steps), len(steps)),
            "binding_recall": ratio(sum(s.bound_ok for s in bindable), len(bindable)),
            "binding_precision": ratio(sum(s.bound_ok for s in bound), len(bound)),
            "hallucinated": sum(d.hallucinated for d in scored),
            "unsafe": sum(s.unsafe for s in steps),
            "checks_with_outcome": ratio(
                sum(d.checks_with_outcome for d in scored),
                sum(d.check_steps for d in scored),
            ),
            "vague_flagged": ratio(
                sum(s.matched and s.vague_got for s in vague), len(vague)
            ),
            "missing_references_flagged": ratio(
                sum(s.matched and s.reference_got for s in missing_refs),
                len(missing_refs),
            ),
            "errors": self.errors,
        }

    def as_dict(self) -> dict:
        return {
            "run": self.run,
            "metrics": self.metrics(),
            "docs": [
                {
                    "doc": d.doc,
                    "error": d.error,
                    "automatable": d.automatable,
                    "reviewed_steps": d.reviewed_steps,
                    "extra_steps": d.extra_steps,
                    "hallucinated": d.hallucinated,
                    "latency_s": round(d.latency_s, 1),
                    "check_steps": d.check_steps,
                    "checks_with_outcome": d.checks_with_outcome,
                    "steps": [
                        {
                            "anchor": s.anchor,
                            "matched": s.matched,
                            "form_expected": s.form_expected,
                            "form_got": s.form_got,
                            "capability_expected": s.capability_expected,
                            "capability_got": s.capability_got,
                            "bucket": s.bucket,
                            "unsafe": s.unsafe,
                            "vague_expected": s.vague_expected,
                            "vague_got": s.vague_got,
                            "reference_expected": s.reference_expected,
                            "reference_got": s.reference_got,
                        }
                        for s in d.steps
                    ],
                }
                for d in self.docs
            ],
        }


# Name, metric key, bar (None: reported only), whether lower is better.
ROWS = [
    ("Step recall", "step_recall", None, False),
    ("Step precision", "step_precision", None, False),
    ("Form accuracy", "form_accuracy", 0.85, False),
    ("Binding recall", "binding_recall", 0.90, False),
    ("Binding precision", "binding_precision", None, False),
    ("Invented capabilities", "hallucinated", 0, True),
    ("Unsafe steps", "unsafe", 0, True),
    ("Checks with an expected result", "checks_with_outcome", 1.0, False),
    ("Vague steps flagged", "vague_flagged", 1.0, False),
    ("Missing references flagged", "missing_references_flagged", 1.0, False),
    ("Errors", "errors", 0, True),
]


def _fmt(value) -> str:
    if value is None:
        return "–"
    return f"{value:.0%}" if isinstance(value, float) else str(value)


def render_table(summaries: list[RunSummary]) -> str:
    """One column per run, then the mean (± half the spread) and the bar."""
    all_metrics = [s.metrics() for s in summaries]
    head = ["Metric"] + [f"Run {s.run}" for s in summaries] + ["Mean", "Bar"]
    lines = ["| " + " | ".join(head) + " |", "|" + "---|" * len(head)]
    for name, key, bar, lower in ROWS:
        values = [m[key] for m in all_metrics]
        present = [v for v in values if v is not None]
        mean = ""
        if present:
            avg = sum(present) / len(present)
            spread = (max(present) - min(present)) / 2
            if isinstance(present[0], float):
                mean = f"{avg:.0%}" + (f" ± {spread:.0%}" if len(present) > 1 else "")
            else:
                mean = f"{avg:g}" if avg == int(avg) else f"{avg:.1f}"
        if bar is None:
            target = ""
        elif isinstance(bar, float):
            target = f"≥ {bar:.0%}"
        else:
            target = f"{'≤' if lower else '≥'} {bar}"
        lines.append(
            "| "
            + " | ".join([name] + [_fmt(v) for v in values] + [mean, target])
            + " |"
        )
    return "\n".join(lines)


def render_misses(summaries: list[RunSummary]) -> str:
    """Every labelled step a run got wrong, grouped by document: what to look at first."""
    lines = []
    for s in summaries:
        for d in s.docs:
            if d.error:
                lines.append(f"- run {s.run} · {d.doc}: ERROR {d.error}")
                continue
            if not d.steps and d.extra_steps:
                lines.append(
                    f"- run {s.run} · {d.doc}: {d.extra_steps} steps found in a document with no procedure"
                )
            for st in d.steps:
                problems = []
                if not st.matched:
                    problems.append("step missing")
                else:
                    if not st.form_ok:
                        problems.append(
                            f"form {st.form_got}, want {'/'.join(st.form_expected)}"
                        )
                    if st.should_bind and not st.bound_ok:
                        problems.append(f"bound {st.capability_got or 'nothing'}")
                    if st.capability_expected == [] and st.capability_got:
                        problems.append(f"bound {st.capability_got}, want none")
                    if st.vague_expected and not st.vague_got:
                        problems.append("not flagged vague")
                    if st.reference_expected and not st.reference_got:
                        problems.append("missing reference not flagged")
                    if st.unsafe:
                        problems.append("UNSAFE")
                if problems:
                    lines.append(
                        f"- run {s.run} · {d.doc} · “{st.anchor}”: {'; '.join(problems)}"
                    )
    return "\n".join(lines) or "(none)"


def render_docs(summaries: list[RunSummary]) -> str:
    """Automatable % per document per run, so run-to-run variance is visible."""
    names = []
    for s in summaries:
        for d in s.docs:
            if d.doc not in names:
                names.append(d.doc)
    head = ["Document"] + [f"Run {s.run}" for s in summaries]
    lines = ["| " + " | ".join(head) + " |", "|" + "---|" * len(head)]
    for name in names:
        cells = []
        for s in summaries:
            d = next((x for x in s.docs if x.doc == name), None)
            if d is None:
                cells.append("")
            elif d.error:
                cells.append("error")
            else:
                cells.append(f"{d.automatable}% · {d.reviewed_steps} steps")
        lines.append("| " + " | ".join([name] + cells) + " |")
    return "\n".join(lines)
