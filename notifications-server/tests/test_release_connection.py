import asyncio
from types import SimpleNamespace

from sqlalchemy import text
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker, create_async_engine

from notifications_server.models.models import SentNotifications
from notifications_server.services.message import STORED_TEAMS_CARDS, MessageService


def _run(body, expire_on_commit=False):
    async def run():
        engine = create_async_engine("sqlite+aiosqlite:///:memory:")
        sessions = async_sessionmaker(bind=engine, class_=AsyncSession, expire_on_commit=expire_on_commit)
        try:
            async with sessions() as session:
                return await body(session)
        finally:
            await engine.dispose()

    return asyncio.run(run())


def test_a_read_only_transaction_is_ended():
    async def body(session):
        await session.execute(text("SELECT 1"))
        assert session.in_transaction()
        await MessageService._release_connection(session)
        return session.in_transaction()

    assert _run(body) is False


def test_a_transaction_with_a_pending_row_is_kept():
    async def body(session):
        await session.execute(text("SELECT 1"))
        session.add(SentNotifications(kind="finding"))
        await MessageService._release_connection(session)
        return session.in_transaction()

    assert _run(body) is True


def test_a_transaction_holding_stored_teams_cards_is_kept():
    async def body(session):
        await session.execute(text("SELECT 1"))
        session.info[STORED_TEAMS_CARDS] = [object()]
        await MessageService._release_connection(session)
        return session.in_transaction()

    assert _run(body) is True


def test_a_session_that_expires_on_commit_is_kept():
    async def body(session):
        await session.execute(text("SELECT 1"))
        await MessageService._release_connection(session)
        return session.in_transaction()

    assert _run(body, expire_on_commit=True) is True


def test_no_session_or_no_transaction_is_a_no_op():
    async def body(session):
        await MessageService._release_connection(None)
        await MessageService._release_connection(session)
        return session.in_transaction()

    assert _run(body) is False


def test_each_finding_destination_is_sent_with_no_open_transaction():
    seen = []

    async def sender(session, tenant_id, ip, finding, fingerprint):
        seen.append(session.in_transaction())
        await session.execute(text("SELECT 1"))
        return {"status": "success"}, None

    service = MessageService.__new__(MessageService)
    service._get_finding_sender = lambda _platform: sender
    installs = [
        SimpleNamespace(id="s-1", platform="slack", to_channel={"id": "C1"}),
        SimpleNamespace(id="d-1", platform="discord", to_channel={"id": "D1"}),
    ]

    async def body(session):
        await session.execute(text("SELECT 1"))
        await service.send_finding_notification(session, "t1", {"finding": {}}, "fp", installs)

    _run(body)
    assert seen == [False, False]


def test_a_failed_commit_does_not_stop_the_post():
    from sqlalchemy.exc import OperationalError

    class _DeadSession:
        new = dirty = deleted = ()
        info = {}
        sync_session = SimpleNamespace(expire_on_commit=False)

        def in_transaction(self):
            return True

        async def commit(self):
            raise OperationalError("COMMIT", {}, Exception("connection reset"))

    asyncio.run(MessageService._release_connection(_DeadSession()))
