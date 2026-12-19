"""Creates the eval's own skills in the target account before a run and removes them after.

Skills are account knowledge bases, created through the app's GraphQL API with an
API key (the same endpoint and key nbctl uses). A skill is only ever deleted when
both its name and description match a fixture in skills.json, so an unrelated
knowledge base that happens to share a name is left alone.
"""

import json
import sys
import time
from pathlib import Path

import httpx

SKILLS_PATH = Path(__file__).with_name("skills.json")

_LIST = """query ListKB($request: ListKBRequest!) {
  ai_list_kb(request: $request) { data { id name description status } errors { message } }
}"""
_CREATE = """mutation CreateKB($request: CreateKBRequest!) {
  ai_create_kb(request: $request) { data { id name status } errors { message } }
}"""
_DELETE = """mutation DeleteKB($request: DeleteKBRequest!) {
  ai_delete_kb(request: $request) { data errors { message } }
}"""


def load_fixtures(path: Path = SKILLS_PATH) -> list[dict]:
    return json.loads(path.read_text())


def owned(kbs: list[dict], fixtures: list[dict]) -> list[dict]:
    """Knowledge bases this eval created: same name and same description as a fixture."""
    want = {(f["name"], f["description"]) for f in fixtures}
    return [kb for kb in kbs if (kb.get("name"), kb.get("description")) in want]


class SkillStore:
    def __init__(self, endpoint: str, api_key: str, account: str, timeout: float = 60):
        self.url = endpoint.rstrip("/") + "/api/graphql"
        self.headers = {"Authorization": f"Bearer {api_key}"}
        self.account = account
        self.timeout = timeout

    def _call(self, query: str, name: str, request: dict):
        resp = httpx.post(
            self.url,
            json={
                "query": query,
                "operationName": name,
                "variables": {"request": request},
            },
            headers=self.headers,
            timeout=self.timeout,
        )
        resp.raise_for_status()
        body = resp.json()
        if body.get("errors"):
            raise RuntimeError(f"{name}: {body['errors']}")
        # One root field per operation (ai_list_kb, ai_create_kb, ai_delete_kb).
        result = next(iter((body.get("data") or {}).values()), None) or {}
        if result.get("errors"):
            raise RuntimeError(f"{name}: {result['errors']}")
        return result.get("data")

    def list_kbs(self) -> list[dict]:
        return self._call(_LIST, "ListKB", {"account_id": self.account}) or []

    def create(self, fixture: dict) -> dict:
        kb = {
            "name": fixture["name"],
            "description": fixture["description"],
            "data": fixture["body"],
            "format": "text",
            "file_name": f"{fixture['name']}.md",
        }
        return self._call(
            _CREATE, "CreateKB", {"account_id": self.account, "knowledgebase": kb}
        )

    def delete(self, kb_id: str) -> None:
        self._call(_DELETE, "DeleteKB", {"account_id": self.account, "id": kb_id})

    def remove_owned(self, fixtures: list[dict]) -> int:
        stale = owned(self.list_kbs(), fixtures)
        for kb in stale:
            self.delete(kb["id"])
        return len(stale)

    def install(self, fixtures: list[dict], wait: float = 600) -> None:
        """Replace any leftovers from an earlier run, create every fixture, and wait
        until all are indexed (active), so the first case doesn't race indexing."""
        removed = self.remove_owned(fixtures)
        if removed:
            print(
                f"skills: removed {removed} left over from an earlier run",
                file=sys.stderr,
            )
        for f in fixtures:
            self.create(f)
        deadline = time.monotonic() + wait
        while True:
            mine = owned(self.list_kbs(), fixtures)
            pending = [kb["name"] for kb in mine if kb.get("status") != "active"]
            failed = [kb["name"] for kb in mine if kb.get("status") == "error"]
            if failed:
                raise RuntimeError(f"skills failed to index: {failed}")
            if len(mine) == len(fixtures) and not pending:
                print(f"skills: {len(mine)} created and indexed", file=sys.stderr)
                return
            if time.monotonic() > deadline:
                raise RuntimeError(f"skills not indexed after {wait:.0f}s: {pending}")
            time.sleep(10)
