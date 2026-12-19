"""Both Postgres engines name their connections (application_name).

Without a name, pg_stat_activity cannot say which service holds connections.
The async engine uses asyncpg, which ignores PGAPPNAME, and the URL's query
string is dropped before either engine sees it, so the name is passed
explicitly.
"""

from unittest import mock

from notifications_server.models import db_postgres


def _engines(monkeypatch, appname=None):
    if appname is None:
        monkeypatch.delenv("PGAPPNAME", raising=False)
    else:
        monkeypatch.setenv("PGAPPNAME", appname)
    monkeypatch.setattr(db_postgres.settings.database, "url", "postgresql://u:p@db:5432/n?sslmode=disable")
    db = db_postgres.PostgresSQLDB()
    with (
        mock.patch.object(db_postgres, "create_async_engine") as async_engine,
        mock.patch.object(db_postgres, "create_engine") as sync_engine,
    ):
        db._get_async_engine()
        db._get_sync_engine()
    return async_engine.call_args.kwargs["connect_args"], sync_engine.call_args.kwargs["connect_args"]


def test_both_engines_are_named(monkeypatch):
    async_args, sync_args = _engines(monkeypatch)
    assert async_args["server_settings"] == {"application_name": "notifications"}
    assert "ssl" not in async_args
    assert sync_args["application_name"] == "notifications"


def test_pgappname_overrides_the_default(monkeypatch):
    async_args, sync_args = _engines(monkeypatch, appname="notifications-canary")
    assert async_args["server_settings"]["application_name"] == "notifications-canary"
    assert sync_args["application_name"] == "notifications-canary"
