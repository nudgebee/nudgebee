"""SOP review golden set: how accurately does the review turn a runbook into a plan?

Each labelled SOP is created as a knowledge base in the target account, reviewed with
the same actions the Automation plan tab calls (ai_generate_kb_document_plan starts the
review, ai_get_kb_document_plan reads it when it is done), scored against its labels, and
removed at the end. Example, against dev:

  python -m sop_review.run --account <account id> --repeat 3
"""

import argparse
import json
import os
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from skill_pick.skills import SkillStore
from sop_review.scoring import (
    DocResult,
    RunSummary,
    render_docs,
    render_misses,
    render_table,
    score_doc,
)

HERE = Path(__file__).parent
NAME_PREFIX = "sop-eval-"
SOPS_PATH = HERE / "sops.json"
GROUPS_PATH = HERE / "capability_groups.json"

_LIST_DOCS = """query ListKBDocuments($request: ListKBDocumentsRequest!) {
  ai_list_kb_documents(request: $request) { data { items { id title } } errors { message } }
}"""
_REVIEW = """mutation GenerateKBDocumentPlan($request: GetKBDocumentRequest!) {
  ai_generate_kb_document_plan(request: $request) { data errors { message } }
}"""
_REVIEW_STATE = """query GetKBDocumentPlan($request: GetKBDocumentRequest!) {
  ai_get_kb_document_plan(request: $request) { data errors { message } }
}"""
# The review runs in the background (#44600); poll it, and stop a little after the
# server's own 10-minute limit on one review.
REVIEW_POLL_S = 5
REVIEW_LIMIT_S = 12 * 60

COST_SQL = """
    SELECT count(*), coalesce(sum(cost_usd), 0), coalesce(sum(input_tokens), 0),
           coalesce(sum(cached_input_tokens), 0)
    FROM llm_conversation_token_usage
    WHERE agent_name = 'sop_review' AND created_at >= %s AND created_at < %s
"""


def load_docs(path: Path) -> list[dict]:
    docs = json.loads(path.read_text())
    for d in docs:
        for key in ("name", "description", "body", "expect"):
            if key not in d:
                raise ValueError(
                    f"{path}: document {d.get('name', '?')} has no {key!r}"
                )
        if not d["name"].startswith(NAME_PREFIX):
            # A run removes leftovers by name and description; the prefix keeps that
            # away from any real knowledge base.
            raise ValueError(f"{path}: {d['name']!r} must start with {NAME_PREFIX!r}")
        for label in d["expect"].get("steps", []):
            if not str(label.get("anchor") or "").strip():
                # An empty anchor is contained in every quote, so it would match the
                # first step whatever it is.
                raise ValueError(f"{path}: {d['name']} has a step with no anchor")
    return docs


class DocStore(SkillStore):
    """The skill store, plus the two calls a review needs. Leftovers of an earlier run
    are removed as skill_pick removes them (name and description both match); at the
    end, only what this run created is removed. Run one eval per account at a time:
    a second run's install would remove the first run's documents as leftovers."""

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.created: dict[str, str] = {}  # name -> knowledge base id

    def create(self, fixture: dict) -> dict:
        data = super().create(fixture)
        if data and data.get("id"):
            self.created[fixture["name"]] = data["id"]
        return data

    def remove_created(self) -> int:
        """Delete what this run created, best effort: one failed delete doesn't stop the
        rest, and what couldn't be deleted stays listed (and is reported)."""
        removed = 0
        for name, kb_id in list(self.created.items()):
            try:
                self.delete(kb_id)
            except Exception as exc:
                print(
                    f"documents: could not remove {name} ({kb_id}): {exc}",
                    file=sys.stderr,
                )
                continue
            del self.created[name]
            removed += 1
        return removed

    def first_document(self, kb_id: str) -> str | None:
        data = self._call(
            _LIST_DOCS,
            "ListKBDocuments",
            {"account_id": self.account, "kb_id": kb_id, "limit": 5, "offset": ""},
        )
        # Like the review, the list may come back as a JSON string.
        data = json.loads(data) if isinstance(data, str) else data
        items = (data.get("items") if isinstance(data, dict) else None) or []
        return items[0]["id"] if items else None

    def review(self, kb_id: str, document_id: str) -> dict:
        request = {
            "account_id": self.account,
            "kb_id": kb_id,
            "document_id": document_id,
        }
        state = self._state(_REVIEW, "GenerateKBDocumentPlan", request)
        give_up = time.monotonic() + REVIEW_LIMIT_S
        while state.get("status") == "running":
            if time.monotonic() > give_up:
                raise RuntimeError("the review did not finish in time")
            time.sleep(REVIEW_POLL_S)
            state = self._state(_REVIEW_STATE, "GetKBDocumentPlan", request)
        if state.get("status") == "failed":
            raise RuntimeError(state.get("error") or "the review failed")
        plan = state.get("plan")
        if state.get("status") != "done" or not isinstance(plan, dict):
            raise RuntimeError(
                f"the review returned no plan (status {state.get('status')!r})"
            )
        return plan

    def _state(self, query: str, operation: str, request: dict) -> dict:
        state = self._call(query, operation, request)
        # Like the list, the review state may come back as a JSON string.
        state = json.loads(state) if isinstance(state, str) else state
        return state if isinstance(state, dict) else {}


class Reviewer:
    def __init__(self, store: DocStore, docs: list[dict], parallel: int):
        self.store = store
        self.docs = docs
        self.parallel = parallel
        self.document_ids: dict[str, tuple[str, str]] = {}

    def resolve(self) -> None:
        """The knowledge base and document id of each fixture, once, after they are indexed."""
        for d in self.docs:
            kb_id = self.store.created.get(d["name"])
            if not kb_id:
                raise RuntimeError(
                    f"{d['name']}: knowledge base not found after install"
                )
            document_id = self.store.first_document(kb_id)
            if not document_id:
                raise RuntimeError(f"{d['name']}: knowledge base has no document")
            self.document_ids[d["name"]] = (kb_id, document_id)

    def review(self, doc: dict, run: int) -> dict:
        """One review, as saved in the results file: the plan, or the error."""
        kb_id, document_id = self.document_ids[doc["name"]]
        start = time.monotonic()
        out: dict = {"run": run, "doc": doc["name"]}
        try:
            out["plan"] = self.store.review(kb_id, document_id)
        except Exception as exc:  # one failed review must not end the run
            out["error"] = str(exc)[:300]
        out["latency_s"] = round(time.monotonic() - start, 1)
        plan = out.get("plan") or {}
        status = out.get("error") or (
            f"{(plan.get('coverage') or {}).get('automatable_percent', 0)}% · {len(plan.get('steps') or [])} steps"
        )
        print(f"[run {run}] {doc['name']}: {status}", file=sys.stderr, flush=True)
        return out

    def run(self, run: int) -> list[dict]:
        with ThreadPoolExecutor(max_workers=self.parallel) as pool:
            return list(pool.map(lambda d: self.review(d, run), self.docs))


def summarize(reviews: list[dict], docs: list[dict], groups: dict) -> list[RunSummary]:
    """Score saved reviews against the labels, one summary per run. Reviews of documents
    that aren't in the labelled set are skipped."""
    by_name = {d["name"]: d for d in docs}
    runs: dict[int, RunSummary] = {}
    for r in reviews:
        doc = by_name.get(r["doc"])
        if doc is None:
            continue
        summary = runs.setdefault(r["run"], RunSummary(r["run"]))
        if r.get("error"):
            result = DocResult(r["doc"], r["run"], error=r["error"])
        else:
            result = score_doc(doc, r.get("plan") or {}, groups, r["run"])
        result.latency_s = r.get("latency_s", 0.0)
        summary.docs.append(result)
    return [runs[k] for k in sorted(runs)]


def read_cost(db_url: str, since: str, until: str) -> dict:
    import psycopg2

    conn = psycopg2.connect(db_url)
    try:
        conn.set_session(readonly=True)
        with conn.cursor() as cur:
            cur.execute(COST_SQL, (since, until))
            calls, cost, tokens, cached = cur.fetchone()
    finally:
        conn.close()
    return {
        "calls": calls,
        "cost_usd": float(cost),
        "input_tokens": tokens,
        "cached_input_tokens": cached,
    }


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("--account", default=os.environ.get("TEST_ACCOUNT"))
    p.add_argument(
        "--docs",
        type=Path,
        default=SOPS_PATH,
        help="labelled SOPs (JSON); point at a set kept outside the repo for customer SOPs",
    )
    p.add_argument("--groups", type=Path, default=GROUPS_PATH)
    p.add_argument("--only", default="", help="comma list of document names to run")
    p.add_argument("--repeat", type=int, default=1, help="runs over the whole set")
    p.add_argument(
        "--parallel", type=int, default=3, help="reviews at once within a run"
    )
    p.add_argument("--out", type=Path, default=Path("sop_review_results.json"))
    p.add_argument(
        "--keep-docs", action="store_true", help="leave the documents in the account"
    )
    p.add_argument(
        "--rescore",
        type=Path,
        help="score the reviews saved in an earlier results file instead of running new ones",
    )
    args = p.parse_args()
    groups = json.loads(args.groups.read_text())
    docs = load_docs(args.docs)
    if args.only:
        wanted = {n.strip() for n in args.only.split(",") if n.strip()}
        docs = [d for d in docs if d["name"] in wanted]
    if args.rescore:
        saved = json.loads(args.rescore.read_text())
        summaries = summarize(saved["reviews"], docs, groups)
        return report(summaries, saved.get("cost"), None)
    if not args.account:
        p.error("--account (or TEST_ACCOUNT) is required")
    endpoint, api_key = os.environ.get("NB_ENDPOINT"), os.environ.get("NB_API_KEY")
    if not (endpoint and api_key):
        p.error(
            "NB_ENDPOINT and NB_API_KEY must be set (to create, review and remove the documents)"
        )
    if args.repeat < 1 or args.parallel < 1:
        p.error("--repeat and --parallel must be at least 1")

    store = DocStore(endpoint, api_key, args.account, timeout=180)
    started = time.strftime("%Y-%m-%d %H:%M:%S", time.gmtime())
    reviews: list[dict] = []
    args.out.parent.mkdir(parents=True, exist_ok=True)

    def save(cost: dict | None = None) -> None:
        args.out.write_text(
            json.dumps({"started": started, "reviews": reviews, "cost": cost}, indent=2)
        )

    try:
        # Inside the try: a failed create, an indexing timeout or Ctrl-C still removes
        # what was already created.
        store.install(docs)
        reviewer = Reviewer(store, docs, args.parallel)
        reviewer.resolve()
        for r in range(1, args.repeat + 1):
            reviews += reviewer.run(r)
            save()  # an interrupted run keeps the runs already done
    finally:
        if not args.keep_docs:
            try:
                print(f"documents: removed {store.remove_created()}", file=sys.stderr)
            except Exception as exc:  # don't hide the error that ended the run
                print(
                    f"documents: cleanup failed ({exc}); remove the {NAME_PREFIX}* "
                    "knowledge bases by hand",
                    file=sys.stderr,
                )
    finished = time.strftime("%Y-%m-%d %H:%M:%S", time.gmtime(time.time() + 1))

    cost = None
    db_url = os.environ.get("LLM_SERVER_DB_URL")
    if db_url:
        # Every sop_review call in the window, so a review someone else ran at the same
        # time is counted too; run on a quiet environment for an exact figure.
        try:
            cost = read_cost(db_url, started, finished)
        except Exception as exc:  # optional: never lose the reviews over it
            print(f"cost: not read ({exc})", file=sys.stderr)
    save(cost)
    return report(summarize(reviews, docs, groups), cost, args.out)


def report(summaries: list[RunSummary], cost: dict | None, out: Path | None) -> int:
    print(render_table(summaries))
    print("\n" + render_docs(summaries))
    print("\nWhat to look at:\n" + render_misses(summaries))
    if cost:
        print(
            f"\nModel calls: {cost['calls']}, ${cost['cost_usd']:.4f} "
            f"({cost['cached_input_tokens']}/{cost['input_tokens']} input tokens cached)"
        )
    if out:
        print(f"\nreviews saved to {out}; rescore them with --rescore {out}")
    return 1 if any(s.errors for s in summaries) else 0


if __name__ == "__main__":
    sys.exit(main())
