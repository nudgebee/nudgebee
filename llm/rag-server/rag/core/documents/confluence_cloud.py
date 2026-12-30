"""Confluence Cloud client on v2 of the REST API.

Atlassian is removing the v1 space and content endpoints from Cloud one site at a time (HTTP 410), and
``atlassian-python-api`` still calls them. This client answers the calls the scraper makes from v2 and keeps v1's field
names, so the scraper reads Cloud and Data Center pages alike. Data Center has no v2 and keeps the library's client.
"""

from typing import Any, Dict, Iterator, List, Optional
from urllib.parse import parse_qs, urlparse

import requests
from atlassian import Confluence

# The most v2 returns per listing request.
_PAGE_SIZE = 250


class ConfluenceCloud(Confluence):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self._space_ids: Dict[str, str] = {}

    def _get_v2(self, path: str, params: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        response = self.get(f"api/v2/{path}", params=params, advanced_mode=True)
        if response.status_code == 404 and path == "spaces":
            # An unknown space is an empty list, so a 404 here is Cloud's answer to a refused login.
            raise requests.HTTPError(
                "Confluence did not accept this login. Check the email and API token, and that the account can open "
                "Confluence.",
                response=response,
            )
        if response.status_code >= 400:
            raise requests.HTTPError(_error_message(response), response=response)
        reply: Dict[str, Any] = response.json()
        return reply

    def _list_v2(self, path: str, params: Optional[Dict[str, Any]] = None) -> Iterator[Dict[str, Any]]:
        query = {"limit": _PAGE_SIZE, **(params or {})}
        while True:
            reply = self._get_v2(path, query)
            yield from reply["results"]
            following = (reply.get("_links") or {}).get("next")
            if not following:
                return
            query["cursor"] = parse_qs(urlparse(following).query)["cursor"][0]

    def _space_id(self, space_key: str) -> str:
        if space_key not in self._space_ids:
            # An unknown or hidden space is an empty list here, not an error. Left as "no pages" it would read as a
            # space that was emptied.
            match = next(self._list_v2("spaces", {"keys": space_key}), None)
            if match is None:
                raise LookupError(f"Confluence space {space_key} does not exist or is not accessible")
            self._space_ids[space_key] = str(match["id"])
        return self._space_ids[space_key]

    def list_space_keys(self) -> List[str]:
        spaces = [space for space in self._list_v2("spaces") if space.get("key")]
        self._space_ids.update({space["key"]: str(space["id"]) for space in spaces})
        return [space["key"] for space in spaces]

    def list_space_pages(self, space_key: str) -> List[Dict[str, Any]]:
        return list(self._list_v2(f"spaces/{self._space_id(space_key)}/pages", {"status": "current"}))

    def get_page_by_id(self, page_id, expand=None, status=None, version=None):
        page = self._get_v2(f"pages/{page_id}", {"body-format": "view"})
        if isinstance(page.get("version"), dict):
            page["version"]["when"] = page["version"].get("createdAt")
        return page

    def get_child_pages(self, page_id):
        # Folders, whiteboards and databases are listed beside pages; v1 listed pages only.
        children = self._list_v2(f"pages/{page_id}/direct-children")
        return [c for c in children if c.get("type") == "page" and c.get("status") == "current"]

    def get_attachments_from_content(self, page_id, **_):
        return {"results": list(self._list_v2(f"pages/{page_id}/attachments", {"status": "current"}))}


def _error_message(response) -> str:
    detail = ""
    try:
        detail = response.json()["errors"][0]["title"]
    except (ValueError, KeyError, IndexError, TypeError):
        pass
    return f"Confluence returned HTTP {response.status_code}{f': {detail}' if detail else ''}"
