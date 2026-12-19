"""Authorization tests for the agent-analyzer routes.

These routes read conversation, agent and tool-call rows across every
tenant, so only super_admin may call them. Regular users and tenant
admins get 403; a request with no session gets 401.
"""

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient

ROUTES = [
    "/agent-analyzer/filters",
    "/agent-analyzer/conversations",
    "/agent-analyzer/agents?conversation_id=c-1",
    "/agent-analyzer/tool-calls?conversation_id=c-1",
    "/agent-analyzer/token-usage?conversation_id=c-1",
    "/agent-analyzer/flow?conversation_id=c-1",
]


@pytest.fixture
def analyzer_app():
    from benchmark_server.controllers.agent_analyzer_controller import router

    app = FastAPI()
    app.include_router(router)
    yield app
    app.dependency_overrides.clear()


def _client_with_authz(app, authz):
    from benchmark_server.middleware.auth import get_authz

    app.dependency_overrides[get_authz] = lambda: authz
    return TestClient(app)


def test_every_analyzer_route_is_covered():
    """Fail if a route is added to the router without being listed here."""
    from benchmark_server.controllers.agent_analyzer_controller import router

    paths = {r.path for r in router.routes}
    assert paths == {r.split("?")[0] for r in ROUTES}


@pytest.mark.parametrize("route", ROUTES)
def test_regular_user_gets_403(analyzer_app, make_authz, route):
    client = _client_with_authz(analyzer_app, make_authz(tenants=["tenant-A"]))
    assert client.get(route).status_code == 403


@pytest.mark.parametrize("route", ROUTES)
def test_tenant_admin_gets_403(analyzer_app, make_authz, route):
    authz = make_authz(tenants=[{"id": "tenant-A", "role": "tenant_admin"}])
    client = _client_with_authz(analyzer_app, authz)
    assert client.get(route).status_code == 403


@pytest.mark.parametrize("route", ROUTES)
def test_unauthenticated_gets_401(analyzer_app, route):
    client = TestClient(analyzer_app)
    assert client.get(route).status_code == 401


@pytest.mark.parametrize("route", ROUTES)
def test_super_admin_passes_gate(analyzer_app, make_authz, monkeypatch, route):
    """With no database, a super_admin reaches the handler and gets 503
    (database not configured) rather than 401/403."""
    from benchmark_server.controllers import agent_analyzer_controller

    monkeypatch.setattr(agent_analyzer_controller, "get_db", lambda: None)
    client = _client_with_authz(analyzer_app, make_authz(is_super_admin=True))
    assert client.get(route).status_code == 503
