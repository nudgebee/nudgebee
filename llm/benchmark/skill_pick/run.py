"""Skill pick-rate eval: does a normal chat load the right skill for a natural question?

The eval brings its own skills (skills.json): they are created in the target account
before the run and removed after it. Each case is one normal Nubi chat, sent with
`nbctl nubi query` under your nbctl login (production model and settings, normal
agent routing). Which skills a chat loaded is read from its load_skills calls in
llm_conversation_tool_calls (read-only; nbctl doesn't return a tool call's
references). Example, against dev:

  python -m skill_pick.run --profile dev --account <account id> --repeat 3
"""

import argparse
import json
import os
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from skill_pick.skills import SKILLS_PATH, SkillStore, load_fixtures
from skill_pick.scoring import (
    CaseResult,
    RunSummary,
    loaded_names,
    parse_references,
    render_cases,
    render_table,
    score_case,
)

CASES_PATH = Path(__file__).with_name("cases.json")

# A chat that stopped at an approval prompt is scored too: whatever it loaded
# before the prompt is what selection chose.
SCORED_STATUSES = {"COMPLETED", "WAITING"}

TOOL_CALLS_SQL = """
    SELECT tool_name, "references"
    FROM llm_conversation_tool_calls
    WHERE conversation_id = %s
    ORDER BY created_at
"""


def read_tool_calls(db_url: str, conversation_id: str) -> list[tuple[str, list]]:
    import psycopg2

    conn = psycopg2.connect(db_url)
    try:
        conn.set_session(readonly=True)
        with conn.cursor() as cur:
            cur.execute(TOOL_CALLS_SQL, (conversation_id,))
            return [(name, parse_references(refs)) for name, refs in cur.fetchall()]
    finally:
        conn.close()


def send_query(args: argparse.Namespace, message: str) -> dict:
    """One chat through nbctl; returns its JSON (conversation_id, status, …) or an error."""
    cmd = ["nbctl"]
    if args.profile:
        cmd += ["--profile", args.profile]
    cmd += ["nubi", "query", message, "--account-id", args.account]
    cmd += ["-t", f"{int(args.timeout)}s", "-o", "json"]
    try:
        # nbctl enforces -t itself; this only guards against it hanging.
        proc = subprocess.run(
            cmd, capture_output=True, text=True, timeout=args.timeout + 60
        )
    except subprocess.TimeoutExpired:
        return {"error": f"nbctl did not return within {int(args.timeout) + 60}s"}
    try:
        out = json.loads(proc.stdout)
    except ValueError:
        out = None
    if not isinstance(out, dict):
        return {"error": (proc.stderr or proc.stdout or "no output")[-300:]}
    return out


class Runner:
    def __init__(self, args: argparse.Namespace, db_url: str):
        self.args = args
        self.db_url = db_url

    def run_case(self, case: dict) -> CaseResult:
        expect = list(case.get("expect", []))
        message = (
            f"@{self.args.agent} {case['message']}"
            if self.args.agent
            else case["message"]
        )
        start = time.monotonic()
        out = send_query(self.args, message)
        latency = time.monotonic() - start
        conversation_id = out.get("conversation_id")
        status = out.get("status")
        if not conversation_id or status not in SCORED_STATUSES:
            detail = out.get("error") or f"status {status}"
            return CaseResult(
                case["id"], expect, "error", latency_s=latency, detail=detail
            )

        try:
            calls = self.tool_calls(conversation_id)
        except Exception as exc:  # one failed read must not end the whole run
            detail = f"tool calls not read: {exc}"[:300]
            return CaseResult(
                case["id"], expect, "error", latency_s=latency, detail=detail
            )
        loaded: list[str] = []
        for name, refs in calls:
            if name == "load_skills":
                loaded.extend(n for n in loaded_names(refs) if n not in loaded)
        searches = sum(1 for name, _ in calls if name == "search_skills")
        return CaseResult(
            case["id"],
            expect,
            score_case(case, loaded),
            loaded=loaded,
            searches=searches,
            latency_s=latency,
            detail=f"{status} {conversation_id}",
        )

    def tool_calls(self, conversation_id: str) -> list[tuple[str, list]]:
        # Tool calls are written as the chat runs; a short wait covers the last
        # few. Any tool call at all means they're written, so a chat that loaded
        # no skill doesn't wait; one that ran no tool waits the full retries.
        calls: list[tuple[str, list]] = []
        for _ in range(3):
            calls = read_tool_calls(self.db_url, conversation_id)
            if calls:
                break
            time.sleep(self.args.settle)
        return [c for c in calls if c[0] in ("load_skills", "search_skills")]

    def run(self, cases: list[dict], run: int) -> RunSummary:
        summary = RunSummary(run)

        def one(case: dict) -> CaseResult:
            result = self.run_case(case)
            print(
                f"[run {run}] {case['id']}: {result.outcome} {result.loaded or ''}",
                file=sys.stderr,
                flush=True,
            )
            return result

        with ThreadPoolExecutor(max_workers=self.args.parallel) as pool:
            summary.results = list(pool.map(one, cases))
        return summary


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("--profile", default="", help="nbctl profile, e.g. dev")
    p.add_argument("--account", default=os.environ.get("TEST_ACCOUNT"))
    p.add_argument(
        "--agent",
        default="",
        help="send every case to this agent (@name); default: normal routing, as users chat",
    )
    p.add_argument("--cases", type=Path, default=CASES_PATH)
    p.add_argument("--only", default="", help="comma list of case ids to run")
    p.add_argument("--timeout", type=float, default=600, help="seconds per chat")
    p.add_argument("--parallel", type=int, default=2, help="chats at once within a run")
    p.add_argument("--repeat", type=int, default=1, help="runs over the whole set")
    p.add_argument(
        "--settle", type=float, default=5, help="seconds between tool-call reads"
    )
    p.add_argument("--out", type=Path, default=Path("skill_pick_results.json"))
    p.add_argument("--skills", type=Path, default=SKILLS_PATH)
    p.add_argument(
        "--keep-skills",
        action="store_true",
        help="leave the eval's skills in the account after the run",
    )
    args = p.parse_args()
    if not args.account:
        p.error("--account (or TEST_ACCOUNT) is required")
    endpoint, api_key = os.environ.get("NB_ENDPOINT"), os.environ.get("NB_API_KEY")
    if not (endpoint and api_key):
        p.error(
            "NB_ENDPOINT and NB_API_KEY must be set (to create and remove the eval's skills)"
        )
    db_url = os.environ.get("LLM_SERVER_DB_URL")
    if not db_url:
        p.error(
            "LLM_SERVER_DB_URL must be set (read-only use: which skills each chat loaded)"
        )
    if args.repeat < 1 or args.parallel < 1:
        p.error("--repeat and --parallel must be at least 1")

    cases = json.loads(args.cases.read_text())
    if args.only:
        wanted = {c.strip() for c in args.only.split(",") if c.strip()}
        cases = [c for c in cases if c["id"] in wanted]
    fixtures = load_fixtures(args.skills)
    store = SkillStore(endpoint, api_key, args.account)
    try:
        # Inside the try: a failed create, an indexing timeout or Ctrl-C during the
        # wait still removes what was already created.
        store.install(fixtures)
        runner = Runner(args, db_url)
        summaries = [runner.run(cases, r) for r in range(1, args.repeat + 1)]
    finally:
        if not args.keep_skills:
            print(f"skills: removed {store.remove_owned(fixtures)}", file=sys.stderr)

    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps([s.as_dict() for s in summaries], indent=2))
    print(render_table(summaries))
    print("\n" + render_cases(summaries))
    print(f"\nfull results: {args.out}")
    return 1 if any(s.errors for s in summaries) else 0


if __name__ == "__main__":
    sys.exit(main())
