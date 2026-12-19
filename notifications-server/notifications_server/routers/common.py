import logging
import secrets
from typing import Dict, Any, List, Literal, Optional

from fastapi import APIRouter, BackgroundTasks, Depends, HTTPException, Request
from fastapi.concurrency import run_in_threadpool
from fastapi.responses import JSONResponse
from pydantic import BaseModel, Field
from sqlalchemy.orm import Session

from notifications_server import engine, sync_engine, slack_app
from notifications_server.configs.settings import settings
from notifications_server.schemas.message import (
    SendMessageRequest,
    PlatformResponse,
    GetThreadMessagesRequest,
    GetThreadMessagesResponse,
)
from notifications_server.services.channel_watch import ChannelWatchService
from notifications_server.services.common import CommonService
from notifications_server.services import remediation_thread
from notifications_server.services.message import MessageService
from notifications_server.services.ms_teams.team_binding import NOT_FOUND, disconnect_team, disconnect_workspace
from notifications_server.services.rules import NotificationRulesService
from notifications_server.services.route_check import RouteCheckService
from notifications_server.clients.google_chat_app_client import GoogleChatAppClient


class PlatformInput(BaseModel):
    platform: Literal["slack", "ms_teams", "google_chat", "discord"] = Field(..., description="Target platform")


class HasuraActionPayload(BaseModel):
    input: PlatformInput
    session_variables: Dict[str, Any] = Field(default_factory=dict)


LOG = logging.getLogger(__name__)

# Singleton MessageService instance (created lazily on first use)
_message_service: Optional[MessageService] = None


def _get_message_service() -> MessageService:
    global _message_service
    if _message_service is None:
        _message_service = MessageService(engine=engine, slack_app=slack_app)
    return _message_service


# Error message constants
ERROR_MISSING_TENANT_HEADER = "Missing tenant header"
ERROR_TENANT_NOT_FOUND = "Tenant id not found"

# Broad-`except` rationale (applies to every endpoint below):
# Known/user-actionable errors travel through the structured `{"error": {"message": ...}}`
# return path from the service layer (`if "error" in result: return JSONResponse(result, ...)`).
# Only unexpected bugs/infra failures (DB outage, library crash, etc.) reach the broad
# `except Exception:` blocks. Exposing `str(e)` to clients there risks leaking internals
# (DB hosts, file paths, secrets) without giving the user any actionable information.
# `LOG.exception(...)` preserves the full traceback in server logs for debugging.
# Distributed-trace-based correlation will be added in a follow-up that wires a
# traceparent-aware log formatter; for now ops correlate by timestamp + endpoint.

ACTION_TOKEN_HEADER = "X-ACTION-TOKEN"

if not settings.notification_server_token:
    logging.getLogger(__name__).warning(
        "NOTIFICATION_SERVER_TOKEN is empty — RPC endpoints will reject every "
        "request until it is set (chart nudgebee_secret / .env)."
    )


def _match_configured_token(token: Optional[str]) -> bool:
    """True only when NOTIFICATION_SERVER_TOKEN is set and the request's token
    matches it. Fails closed: an unset server token, or a missing/wrong request
    token, returns False. Uses secrets.compare_digest for constant-time matching
    (CWE-208)."""
    expected = settings.notification_server_token
    if not expected:
        return False
    if not token:
        return False
    return secrets.compare_digest(token.encode(), expected.encode())


def verify_action_token(request: Request):
    """X-ACTION-TOKEN check for every RPC endpoint (not webhooks/OAuth callbacks).
    Fails closed (#43750): a missing or wrong token, or an unset
    NOTIFICATION_SERVER_TOKEN, is rejected with 401. The chart always provisions
    the token, so an unset token means a misconfigured deployment, not open access."""
    if not _match_configured_token(request.headers.get(ACTION_TOKEN_HEADER)):
        raise HTTPException(status_code=401, detail="Unauthorized")


router = APIRouter(
    prefix="/api",
    tags=["common"],
    responses={404: {"description": "Not found"}},
)


@router.post(
    "/messages/send",
    status_code=201,
    response_model=List[PlatformResponse],
    dependencies=[Depends(verify_action_token)],
)
async def send_message(payload: SendMessageRequest) -> List[PlatformResponse]:
    controller = _get_message_service()

    result = await controller.send_message(payload)

    # Handle both response types:
    # - List[Dict]: Normal platform responses
    # - Dict: Queued/cached messages (SLO, anomaly) - return empty list since not sent yet
    if isinstance(result, dict):
        # For queued/cached messages, return empty list (no platforms sent to yet)
        LOG.debug(f"Message queued/cached with status: {result.get('status')}")
        return []

    # Return list of platform responses
    return result


def _common_sync(method, **kwargs):
    """Call one CommonService method. CommonService is sync (database and blocking
    Slack / Google Chat calls), so routes run this through run_in_threadpool; the
    service is built here so its thread-local session stays on that worker thread."""
    with CommonService(engine=sync_engine, slack_app=slack_app) as controller:
        return method(controller, **kwargs)


def _list_channels_sync(platform, tenant):
    with CommonService(engine=sync_engine, slack_app=slack_app) as controller:
        return controller.list_channels(platform, tenant)


@router.post("/channels/list", dependencies=[Depends(verify_action_token)])
async def list_channels(request: Request, body: HasuraActionPayload):
    try:
        tenant = body.session_variables.get("tenant_id") or request.headers.get("tenant")
        if not tenant:
            return JSONResponse({"error": {"message": ERROR_TENANT_NOT_FOUND}})

        platform = body.input.platform

        # CommonService is synchronous and can make blocking HTTP calls (Discord lists
        # channels across every guild) — run it off the event loop so a slow provider
        # can't stall the async worker or its health checks.
        channels = await run_in_threadpool(_list_channels_sync, platform, tenant)
        return JSONResponse(content=channels)
    except Exception:
        LOG.exception("Error in list_channels endpoint")
        return JSONResponse({"error": {"message": "Unable to list channels"}})


def _list_users_sync(platform, tenant):
    with CommonService(engine=sync_engine, slack_app=slack_app) as controller:
        return controller.list_users(platform, tenant)


@router.post("/users/list", dependencies=[Depends(verify_action_token)])
async def list_users(request: Request, body: HasuraActionPayload):
    try:
        tenant = body.session_variables.get("tenant_id") or request.headers.get("tenant")
        if not tenant:
            return JSONResponse({"error": {"message": ERROR_TENANT_NOT_FOUND}})

        # Slack paging and the DB lookup block; keep them off the event loop (#41063).
        users = await run_in_threadpool(_list_users_sync, body.input.platform, tenant)
        if isinstance(users, dict) and isinstance(users.get("error"), dict):
            code = users["error"].get("code")
            status = 429 if code == "rate_limited" else 500 if code == "internal_error" else 502
            return JSONResponse(users, status_code=status)
        return JSONResponse(content=users)
    except Exception:
        LOG.exception("Error in list_users endpoint")
        return JSONResponse({"error": {"message": "Unable to list users"}}, status_code=500)


def _list_watchable_sync(tenant, team_id):
    with ChannelWatchService(engine=sync_engine, slack_app=slack_app) as svc:
        return svc.list_watchable_channels(tenant, team_id=team_id)


def _enable_watch_sync(tenant, channel_id, team_id, channel_name, created_by):
    with ChannelWatchService(engine=sync_engine, slack_app=slack_app) as svc:
        return svc.enable_watch(tenant, channel_id, team_id=team_id, channel_name=channel_name, created_by=created_by)


def _disable_watch_sync(tenant, channel_id, team_id):
    with ChannelWatchService(engine=sync_engine, slack_app=slack_app) as svc:
        return svc.disable_watch(tenant, channel_id, team_id=team_id)


@router.post("/channels/watchable", dependencies=[Depends(verify_action_token)])
async def list_watchable_channels(request: Request, body: Dict[Any, Any]):
    try:
        session_variables = body.get("session_variables", {})
        tenant = session_variables.get("tenant_id") or request.headers.get("tenant")
        if not tenant:
            return JSONResponse({"error": {"message": ERROR_TENANT_NOT_FOUND}}, status_code=401)

        payload = body.get("input", {}) or {}

        # Slack pagination is blocking HTTP — keep it off the event loop.
        result = await run_in_threadpool(_list_watchable_sync, tenant, payload.get("team_id"))
        if "error" in result:
            return JSONResponse(result, status_code=400)
        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in list_watchable_channels endpoint")
        return JSONResponse({"error": {"message": "Unable to list watchable channels"}}, status_code=500)


@router.post("/channels/watch", status_code=201, dependencies=[Depends(verify_action_token)])
async def watch_channel(request: Request, body: Dict[Any, Any]):
    try:
        session_variables = body.get("session_variables", {})
        tenant = session_variables.get("tenant_id") or request.headers.get("tenant")
        if not tenant:
            return JSONResponse({"error": {"message": ERROR_TENANT_NOT_FOUND}}, status_code=401)

        payload = body.get("input", {}) or {}
        channel_id = payload.get("channel_id")
        if not channel_id:
            return JSONResponse({"error": {"message": "Missing required field: channel_id"}}, status_code=400)

        result = await run_in_threadpool(
            _enable_watch_sync,
            tenant,
            channel_id,
            payload.get("team_id"),
            payload.get("channel_name"),
            session_variables.get("user_id"),
        )
        if "error" in result:
            return JSONResponse(result, status_code=400)
        return JSONResponse(content=result, status_code=201)
    except Exception:
        LOG.exception("Error in watch_channel endpoint")
        return JSONResponse({"error": {"message": "Unable to enable channel watch"}}, status_code=500)


@router.post("/channels/unwatch", dependencies=[Depends(verify_action_token)])
async def unwatch_channel(request: Request, body: Dict[Any, Any]):
    try:
        session_variables = body.get("session_variables", {})
        tenant = session_variables.get("tenant_id") or request.headers.get("tenant")
        if not tenant:
            return JSONResponse({"error": {"message": ERROR_TENANT_NOT_FOUND}}, status_code=401)

        payload = body.get("input", {}) or {}
        channel_id = payload.get("channel_id")
        if not channel_id:
            return JSONResponse({"error": {"message": "Missing required field: channel_id"}}, status_code=400)

        result = await run_in_threadpool(_disable_watch_sync, tenant, channel_id, payload.get("team_id"))
        if "error" in result:
            return JSONResponse(result, status_code=400)
        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in unwatch_channel endpoint")
        return JSONResponse({"error": {"message": "Unable to disable channel watch"}}, status_code=500)


def _join_channel_sync(**kwargs):
    with CommonService(engine=sync_engine, slack_app=slack_app) as controller:
        return controller.join_channel(**kwargs)


@router.post("/channels/join", status_code=201, dependencies=[Depends(verify_action_token)])
async def join_channel(request: Request, payload: Dict[Any, Any], background_tasks: BackgroundTasks):
    try:
        # Get tenant from header (set by authenticated callers like runbook-server)
        tenant_id = request.headers.get("tenant")
        if not tenant_id:
            return JSONResponse(
                {"error": {"message": ERROR_MISSING_TENANT_HEADER}},
                status_code=401,
            )

        platform = payload.get("platform")
        account_id = payload.get("account_id")
        channel_id = payload.get("channel_id")
        session_id = payload.get("session_id")
        bind_session_id = payload.get("bind_session_id")
        team_id = payload.get("team_id")
        text = payload.get("text")
        bind_account = bool(payload.get("bind_account", False))

        # Validate required fields
        if not platform or not account_id or not channel_id:
            return JSONResponse(
                {"error": {"message": "Missing required fields: platform, account_id, channel_id"}},
                status_code=400,
            )

        # Slack joins a channel; Google Chat self-joins a space (service-account bot).
        if platform.lower() not in ["slack", "google_chat"]:
            return JSONResponse(
                {
                    "error": {
                        "message": f"Platform {platform} is not supported yet. "
                        "Only 'slack' and 'google_chat' are currently supported."
                    }
                },
                status_code=400,
            )

        result = await run_in_threadpool(
            _join_channel_sync,
            platform=platform.lower(),
            account_id=account_id,
            tenant_id=tenant_id,
            channel_id=channel_id,
            session_id=session_id,
            bind_session_id=bind_session_id,
            team_id=team_id,
            text=text,
            bind_account=bind_account,
        )

        if "error" in result:
            return JSONResponse(result, status_code=400)

        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in join_channel endpoint")
        return JSONResponse({"error": {"message": "Unable to join channel"}}, status_code=500)


@router.post("/channels/create", status_code=201, dependencies=[Depends(verify_action_token)])
async def create_channel(request: Request, payload: Dict[Any, Any]):
    try:
        # Get tenant from header (set by authenticated callers like runbook-server)
        tenant_id = request.headers.get("tenant")
        if not tenant_id:
            return JSONResponse(
                {"error": {"message": ERROR_MISSING_TENANT_HEADER}},
                status_code=401,
            )

        platform = payload.get("platform")
        name = payload.get("name")
        is_private = bool(payload.get("is_private", False))
        description = payload.get("description")
        team_id = payload.get("team_id")

        if not platform or not name:
            return JSONResponse(
                {"error": {"message": "Missing required fields: platform, name"}},
                status_code=400,
            )

        if platform.lower() not in ["slack", "google_chat"]:
            return JSONResponse(
                {
                    "error": {
                        "message": (
                            f"Platform {platform} is not supported for channel creation. "
                            "Supported platforms: slack, google_chat"
                        )
                    }
                },
                status_code=400,
            )

        result = await run_in_threadpool(
            _common_sync,
            CommonService.create_channel,
            platform=platform.lower(),
            tenant_id=tenant_id,
            name=name,
            is_private=is_private,
            description=description,
            team_id=team_id,
        )

        if "error" in result:
            return JSONResponse(result, status_code=400)

        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in create_channel endpoint")
        return JSONResponse({"error": {"message": "Unable to create channel"}}, status_code=500)


@router.post("/channels/members/add", status_code=201, dependencies=[Depends(verify_action_token)])
async def add_channel_members(request: Request, payload: Dict[Any, Any]):
    try:
        # Get tenant from header (set by authenticated callers like runbook-server)
        tenant_id = request.headers.get("tenant")
        if not tenant_id:
            return JSONResponse(
                {"error": {"message": ERROR_MISSING_TENANT_HEADER}},
                status_code=401,
            )

        platform = payload.get("platform")
        channel_id = payload.get("channel_id")
        team_id = payload.get("team_id")
        user_ids = payload.get("user_ids")

        # Accept a single id or a list; normalize to a clean list of non-empty ids.
        # Guard against non-iterable payload shapes (e.g. an int) so a malformed
        # body yields a 400, not an unhandled TypeError.
        if isinstance(user_ids, str):
            user_ids = [user_ids]
        elif not isinstance(user_ids, list):
            user_ids = []
        user_ids = [str(u) for u in user_ids if u]

        if not isinstance(platform, str) or not isinstance(channel_id, str) or not user_ids:
            return JSONResponse(
                {"error": {"message": "Missing or invalid required fields: platform, channel_id, user_ids"}},
                status_code=400,
            )

        if platform.lower() not in ["slack", "google_chat"]:
            return JSONResponse(
                {
                    "error": {
                        "message": (
                            f"Platform {platform} is not supported for adding members. "
                            "Supported platforms: slack, google_chat"
                        )
                    }
                },
                status_code=400,
            )

        result = await run_in_threadpool(
            _common_sync,
            CommonService.add_channel_members,
            platform=platform.lower(),
            tenant_id=tenant_id,
            channel_id=channel_id,
            user_ids=user_ids,
            team_id=team_id,
        )

        if "error" in result:
            return JSONResponse(result, status_code=400)

        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in add_channel_members endpoint")
        return JSONResponse({"error": {"message": "Unable to add members"}}, status_code=500)


@router.post("/channels/message", status_code=201, dependencies=[Depends(verify_action_token)])
async def send_channel_message(request: Request, payload: Dict[Any, Any]):
    try:
        # Get tenant from header (set by authenticated callers like runbook-server)
        tenant_id = request.headers.get("tenant")
        if not tenant_id:
            return JSONResponse(
                {"error": {"message": ERROR_MISSING_TENANT_HEADER}},
                status_code=401,
            )

        platform = payload.get("platform")
        channel_id = payload.get("channel_id")
        session_id = payload.get("session_id")
        text = payload.get("text")

        if not platform or not channel_id or not session_id or not text:
            return JSONResponse(
                {"error": {"message": "Missing required fields: platform, channel_id, session_id, text"}},
                status_code=400,
            )

        if platform.lower() not in ["slack"]:
            return JSONResponse(
                {
                    "error": {
                        "message": f"Platform {platform} is not supported yet. Only 'slack' is currently supported."
                    }
                },
                status_code=400,
            )

        result = await run_in_threadpool(
            _common_sync,
            CommonService.send_channel_message,
            platform=platform.lower(),
            tenant_id=tenant_id,
            channel_id=channel_id,
            session_id=session_id,
            text=text,
            account_id=payload.get("account_id"),
        )

        if "error" in result:
            return JSONResponse(result, status_code=400)

        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in send_channel_message endpoint")
        return JSONResponse({"error": {"message": "Unable to send message"}}, status_code=500)


@router.post("/users/send", status_code=201, dependencies=[Depends(verify_action_token)])
async def send_direct_message(request: Request, payload: Dict[Any, Any]):
    try:
        tenant_id = request.headers.get("tenant")
        if not tenant_id:
            return JSONResponse(
                {"error": {"message": ERROR_MISSING_TENANT_HEADER}},
                status_code=401,
            )

        platform = payload.get("platform")
        user_id = payload.get("user_id")
        text = payload.get("text")
        team_id = payload.get("team_id")

        if not platform or not user_id or not text:
            return JSONResponse(
                {"error": {"message": "Missing required fields: platform, user_id, text"}},
                status_code=400,
            )

        if platform.lower() not in ["slack", "google_chat"]:
            return JSONResponse(
                {
                    "error": {
                        "message": (
                            f"Platform {platform} is not supported for direct messages. "
                            "Supported platforms: slack, google_chat"
                        )
                    }
                },
                status_code=400,
            )

        result = await run_in_threadpool(
            _common_sync,
            CommonService.send_direct_message,
            platform=platform.lower(),
            tenant_id=tenant_id,
            user_id=user_id,
            text=text,
            team_id=team_id,
            account_id=payload.get("account_id"),
        )

        if "error" in result:
            return JSONResponse(result, status_code=400)

        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in send_direct_message endpoint")
        return JSONResponse({"error": {"message": "Unable to send direct message"}}, status_code=500)


# The test send does blocking network I/O, so it runs off the event loop.
def _send_test_notification_sync(platform, tenant_id, channel_id, team_id):
    with CommonService(engine=sync_engine, slack_app=slack_app) as controller:
        return controller.send_test_notification(
            platform=platform, tenant_id=tenant_id, channel_id=channel_id, team_id=team_id
        )


@router.post("/notifications/test", dependencies=[Depends(verify_action_token)])
async def send_test_notification(request: Request, body: Dict[Any, Any]):
    try:
        session_variables = body.get("session_variables", {})
        tenant = session_variables.get("tenant_id") or request.headers.get("tenant")
        if not tenant:
            return JSONResponse({"success": False, "error": ERROR_TENANT_NOT_FOUND})

        input_data = body.get("input", {})
        platform = input_data.get("platform")
        channel_id = input_data.get("channel_id")
        team_id = input_data.get("team_id")

        if not platform or not channel_id:
            return JSONResponse({"success": False, "error": "Missing required fields: platform, channel_id"})

        result = await run_in_threadpool(_send_test_notification_sync, platform, tenant, channel_id, team_id)
        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in send_test_notification endpoint")
        return JSONResponse({"success": False, "error": "Unexpected error"})


def _disconnect_ms_teams_sync(tenant):
    with Session(sync_engine) as session:
        return disconnect_workspace(session, tenant)


@router.post("/integrations/ms-teams/disconnect", dependencies=[Depends(verify_action_token)])
async def disconnect_ms_teams(request: Request, body: Dict[Any, Any]):
    """Disconnect Microsoft Teams from the caller's workspace: every team bound
    to it is released, and their channel mappings and the connection removed."""
    tenant = body.get("session_variables", {}).get("tenant_id") or request.headers.get("tenant")
    if not tenant:
        return JSONResponse({"success": False, "error": ERROR_TENANT_NOT_FOUND})
    try:
        released = await run_in_threadpool(_disconnect_ms_teams_sync, tenant)
    except Exception:
        LOG.exception("Error disconnecting Microsoft Teams for tenant %s", tenant)
        return JSONResponse({"success": False, "error": "Unable to disconnect Microsoft Teams"})
    LOG.info("Microsoft Teams disconnected for tenant %s; %s teams released", tenant, released)
    return JSONResponse({"success": True, "released_teams": released})


def _disconnect_ms_teams_team_sync(tenant, team_id):
    with Session(sync_engine) as session:
        return disconnect_team(session, tenant, team_id)


@router.post("/integrations/ms-teams/disconnect-team", dependencies=[Depends(verify_action_token)])
async def disconnect_ms_teams_team(request: Request, body: Dict[Any, Any]):
    """Disconnect one Microsoft Teams team from the caller's workspace. Only a
    team bound to that workspace can be disconnected."""
    tenant = body.get("session_variables", {}).get("tenant_id") or request.headers.get("tenant")
    if not tenant:
        return JSONResponse({"success": False, "error": ERROR_TENANT_NOT_FOUND})
    team_id = (body.get("input") or {}).get("team_id")
    if not team_id:
        return JSONResponse({"success": False, "error": "team_id is required"})
    try:
        result = await run_in_threadpool(_disconnect_ms_teams_team_sync, tenant, team_id)
    except Exception:
        LOG.exception("Error disconnecting Microsoft Teams team %s for tenant %s", team_id, tenant)
        return JSONResponse({"success": False, "error": "Unable to disconnect the team"})
    if result == NOT_FOUND:
        return JSONResponse({"success": False, "error": "This team isn't connected to this workspace"})
    LOG.info("Microsoft Teams team %s disconnected for tenant %s", team_id, tenant)
    return JSONResponse({"success": True})


@router.post("/integrations/messaging/invalidate-cache", dependencies=[Depends(verify_action_token)])
async def invalidate_messaging_cache(body: Dict[Any, Any]):
    """Drop a tenant's cached messaging installs. Called by api-server when a
    messaging integration (Slack, MS Teams, Discord, Google Chat space or a
    webhook target) is created, saved, deleted, enabled or disabled, or a legacy
    messaging install is updated or deleted, so the change applies without the
    cache TTL."""
    tenant = body.get("tenant_id")
    if not tenant:
        raise HTTPException(status_code=400, detail="tenant_id is required")
    await _get_message_service().cache.aio.delete_cached_installations(tenant)
    return JSONResponse({"success": True})


@router.post("/integrations/google-chat/notify", dependencies=[Depends(verify_action_token)])
async def notify_google_chat_binding(body: Dict[Any, Any]):
    """Post a binding-change notice into a Google Chat space (and leave on unbind).

    Called by api-server when a google_chat_space integration is created/deleted;
    `event` is "bound" or "unbound"."""
    space_id = body.get("space_id")
    event = body.get("event")
    if not space_id or event not in ("bound", "unbound"):
        raise HTTPException(status_code=400, detail="space_id and event ('bound'|'unbound') are required")
    if not GoogleChatAppClient.is_enabled():
        return JSONResponse({"success": False, "reason": "sa_not_configured"})
    tenant = body.get("tenant_id")
    # A bind/unbind adds or removes the tenant's synthesized google_chat install, so
    # drop the cached installations to pick up the change on the next send.
    if tenant:
        await _get_message_service().cache.aio.delete_cached_installations(tenant)
    # The Google Chat client blocks (with retries and back-off sleeps); keep it off the event loop.
    if event == "bound":
        text = f"✅ This space is now connected to {settings.urls.branding_name}. Mention me to get started."
        result = await run_in_threadpool(GoogleChatAppClient.post_message, space=space_id, message=text, tenant=tenant)
        return JSONResponse({"success": bool(result.get("success"))})
    text = f"🔌 This space has been disconnected from {settings.urls.branding_name}. Re-add me to reconnect."
    await run_in_threadpool(GoogleChatAppClient.post_message, space=space_id, message=text, tenant=tenant)
    leave_result = await run_in_threadpool(GoogleChatAppClient.leave_space, space_id)
    return JSONResponse({"success": bool(leave_result.get("success"))})


@router.post("/integrations/google-chat/join", dependencies=[Depends(verify_action_token)])
async def join_google_chat_space(body: Dict[Any, Any]):
    """Have the Chat app self-join a space (e.g. a ZenDuty-created incident space).

    Requires the chat.app.memberships scope authorized by the Workspace admin; until
    then Google returns 403, surfaced as reason='needs_authorization'."""
    space_id = body.get("space_id")
    if not space_id:
        raise HTTPException(status_code=400, detail="space_id is required")
    if not GoogleChatAppClient.is_enabled():
        return JSONResponse({"success": False, "reason": "sa_not_configured"})
    return JSONResponse(await run_in_threadpool(GoogleChatAppClient.join_space, space_id))


@router.post("/integrations/google-chat/membership-status", dependencies=[Depends(verify_action_token)])
async def google_chat_membership_status(body: Dict[Any, Any]):
    """Probe whether the app can manage its membership in a space, for the guided
    'grant join-permission' UI. status: already_member | can_join | needs_authorization | error."""
    space_id = body.get("space_id")
    if not space_id:
        raise HTTPException(status_code=400, detail="space_id is required")
    if not GoogleChatAppClient.is_enabled():
        return JSONResponse({"status": "sa_not_configured"})
    return JSONResponse(await run_in_threadpool(GoogleChatAppClient.membership_status, space_id))


@router.post("/channels/google-chat/permission-status", dependencies=[Depends(verify_action_token)])
async def google_chat_permission_status_endpoint(request: Request, body: Dict[Any, Any]):
    """Tenant-scoped probe for the guided 'grant join-permission' UI: resolves a bound
    space for the caller's tenant and reports whether the bot's self-join permission is
    authorized. status: authorized | needs_authorization | no_spaces | sa_not_configured | unknown."""
    try:
        session_variables = body.get("session_variables", {})
        tenant = session_variables.get("tenant_id") or request.headers.get("tenant")
        if not tenant:
            return JSONResponse({"status": "unknown", "error": ERROR_TENANT_NOT_FOUND})
        result = await run_in_threadpool(_common_sync, CommonService.google_chat_permission_status, tenant=tenant)
        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in google_chat_permission_status endpoint")
        return JSONResponse({"status": "unknown"})


@router.post("/rules/save", status_code=201, dependencies=[Depends(verify_action_token)])
async def save_or_update_rule(data: Dict[Any, Any]):
    service = NotificationRulesService(engine)
    response = await service.save_or_update_rule(**data)
    response.pop("status_code", None)
    return JSONResponse(response, status_code=201)


@router.post("/rules/defaults", status_code=201, dependencies=[Depends(verify_action_token)])
async def list_default_policies(data: Dict[Any, Any]):
    response = await NotificationRulesService(engine).list_default_policies(**data)
    response.pop("status_code", None)
    return JSONResponse(response, status_code=201)


@router.post("/rules/defaults/save", status_code=201, dependencies=[Depends(verify_action_token)])
async def upsert_default_policy(data: Dict[Any, Any]):
    response = await NotificationRulesService(engine).upsert_default_policy(**data)
    response.pop("status_code", None)
    return JSONResponse(response, status_code=201)


@router.post("/rules/check", status_code=201, dependencies=[Depends(verify_action_token)])
async def check_route(data: Dict[Any, Any]):
    response = await RouteCheckService(engine).check_route(**data)
    response.pop("status_code", None)
    return JSONResponse(response, status_code=201)


@router.post("/rules/invalidate-cache", dependencies=[Depends(verify_action_token)])
async def invalidate_rules_cache(body: Dict[Any, Any]):
    """Drop a tenant's cached notification rules. Called by api-server after it
    deletes a rule, so the deleted rule stops applying without the cache TTL."""
    tenant = body.get("tenant_id")
    if not tenant:
        raise HTTPException(status_code=400, detail="tenant_id is required")
    await NotificationRulesService(engine).invalidate_cached_rules(tenant)
    return JSONResponse({"success": True})


@router.post("/emails/send", status_code=201, dependencies=[Depends(verify_action_token)])
async def send_email(request: Request, payload: Dict[Any, Any]):
    """
    Send an email to one or more recipients.

    Request body:
        - recipients: string or array of email addresses (required, acts as To)
        - cc: optional string or array of Cc email addresses
        - bcc: optional string or array of Bcc email addresses
               (envelope-only; never appears in the sent message headers)
        - subject: Email subject (required)
        - body: Email body content (required if template not provided)
        - body_format: How to render the body — "text" (default), "markdown", or "html"
        - template: Template name to use instead of body (optional)
        - template_params: Parameters for template rendering (optional)
        - reply_to: Reply-to email address (optional)

    Returns:
        - success: boolean
        - sent_to: list of recipients email was sent to
        - errors: list of errors if any recipients failed
    """
    try:
        recipients = payload.get("recipients")
        cc = payload.get("cc")
        bcc = payload.get("bcc")
        subject = payload.get("subject")
        body = payload.get("body")
        body_format = payload.get("body_format")
        template = payload.get("template")
        template_params = payload.get("template_params")
        reply_to = payload.get("reply_to")

        # Validate required fields
        if not recipients:
            return JSONResponse(
                {"success": False, "error": "recipients is required"},
                status_code=400,
            )

        if not subject:
            return JSONResponse(
                {"success": False, "error": "subject is required"},
                status_code=400,
            )

        if not body and not template:
            return JSONResponse(
                {"success": False, "error": "Either body or template is required"},
                status_code=400,
            )

        with CommonService(engine=sync_engine, slack_app=slack_app) as controller:
            result = await controller.send_email(
                recipients=recipients,
                subject=subject,
                body=body,
                body_format=body_format,
                template=template,
                template_params=template_params,
                reply_to=reply_to,
                cc=cc,
                bcc=bcc,
                tenant_id=request.headers.get("tenant"),
            )

            if not result.get("success"):
                return JSONResponse(result, status_code=400)

            return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in send_email endpoint")
        return JSONResponse({"success": False, "error": "Unexpected error"}, status_code=500)


@router.post("/reactions/add", status_code=201, dependencies=[Depends(verify_action_token)])
async def add_reaction(request: Request, payload: Dict[Any, Any]):
    """
    Add a reaction to a message on any supported platform (Slack, MS Teams, Google Chat).

    Request body:
        - platform: "slack" | "ms_teams" | "google_chat"
        - channel_id: Channel/Space ID
        - message_id: Message timestamp/ID
        - emoji: Emoji (name for Slack e.g. "thumbsup", unicode for Teams/GChat e.g. "👍")
        - team_id: Optional team ID (required for MS Teams)

    Headers:
        - tenant: Tenant identifier (required, set by authenticated callers)

    Returns:
        - success: boolean
        - provider: platform name
        - message_id: message identifier
        - reaction: emoji added
        - error: error message if failed
    """
    try:
        # Get tenant from header (set by authenticated callers like runbook-server)
        tenant_id = request.headers.get("tenant")
        if not tenant_id:
            return JSONResponse(
                {"success": False, "error": ERROR_MISSING_TENANT_HEADER},
                status_code=401,
            )

        platform = payload.get("platform")
        channel_id = payload.get("channel_id")
        message_id = payload.get("message_id")
        emoji = payload.get("emoji")
        team_id = payload.get("team_id")

        # Validate required fields
        if not platform or not channel_id or not message_id or not emoji:
            return JSONResponse(
                {
                    "success": False,
                    "error": "Missing required fields: platform, channel_id, message_id, emoji",
                },
                status_code=400,
            )

        result = await run_in_threadpool(
            _common_sync,
            CommonService.add_reaction,
            platform=platform.lower(),
            tenant_id=tenant_id,
            channel_id=channel_id,
            message_id=message_id,
            emoji=emoji,
            team_id=team_id,
        )

        if not result.get("success"):
            return JSONResponse(result, status_code=400)

        return JSONResponse(content=result)
    except Exception:
        LOG.exception("Error in add_reaction endpoint")
        return JSONResponse({"success": False, "error": "Unexpected error"}, status_code=500)


@router.post(
    "/threads/messages",
    status_code=200,
    response_model=GetThreadMessagesResponse,
    dependencies=[Depends(verify_action_token)],
)
async def get_thread_messages(request: Request, payload: GetThreadMessagesRequest) -> GetThreadMessagesResponse:
    # Get tenant from header (set by authenticated callers like runbook-server)
    tenant_id = request.headers.get("tenant")
    if not tenant_id:
        return GetThreadMessagesResponse(
            success=False,
            channel_id=payload.channel_id,
            thread_ts=payload.thread_ts,
            messages=[],
            has_more=False,
            error=ERROR_MISSING_TENANT_HEADER,
        )

    result = await run_in_threadpool(
        _common_sync,
        CommonService.get_thread_messages,
        tenant_id=tenant_id,
        channel_id=payload.channel_id,
        thread_ts=payload.thread_ts,
        team_id=payload.team_id,
    )

    if not result.get("success"):
        return GetThreadMessagesResponse(
            success=False,
            channel_id=payload.channel_id,
            thread_ts=payload.thread_ts,
            messages=[],
            has_more=False,
            error=result.get("error", "Unknown error"),
        )

    return GetThreadMessagesResponse(
        success=True,
        channel_id=result["channel_id"],
        thread_ts=result["thread_ts"],
        messages=result["messages"],
        has_more=result.get("has_more", False),
    )


@router.post("/remediation/thread", dependencies=[Depends(verify_action_token)], status_code=200)
async def post_remediation_thread(payload: remediation_thread.Posts):
    """llm-server's remediation posts for one alert (#40734): its plan, or a note, in the alert's Slack thread."""
    try:
        status = await run_in_threadpool(remediation_thread.deliver, payload)
    except Exception:
        LOG.exception("Remediation posts failed for event %s", payload.event_id)
        raise HTTPException(status_code=502, detail="Posting failed")
    if status == "failed":
        raise HTTPException(status_code=502, detail="Slack took none of the posts")
    if status == "busy":
        # Another send for the same thread is being posted: not delivered, so llm-server sends it again.
        return JSONResponse(status_code=409, content={"status": "busy"})
    return {"status": status}
