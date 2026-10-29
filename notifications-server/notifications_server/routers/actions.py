import asyncio
import json
import logging
from json import JSONDecodeError
from urllib.parse import parse_qs

from fastapi import APIRouter, BackgroundTasks, HTTPException, Request, Response
from fastapi.concurrency import run_in_threadpool
from fastapi.responses import JSONResponse, PlainTextResponse

from notifications_server import sync_engine, teams_app, slack_app
from notifications_server.security.webhook_auth import internal_token_valid, slack_signature_valid
from notifications_server.services import remediation_actions, spend_anomaly_actions
from notifications_server.services.actions_common import (
    SlackInteractiveActionsService,
    SlackEventsService,
    MsTeamsEventsService,
    GoogleChatEventsService,
)

LOG = logging.getLogger(__name__)

UNAUTHORIZED = "Unauthorized webhook request"

router = APIRouter(
    prefix="/webhooks",
    tags=["actions"],
    responses={404: {"description": "Not found"}},
)


@router.post("/slack/events")
async def handle_slack_events(request: Request):
    # Direct ingress path: accept the Slack HMAC; edge-forwarded path: the token.
    raw = await request.body()
    if not (internal_token_valid(request.headers) or slack_signature_valid(raw, request.headers)):
        raise HTTPException(status_code=401, detail=UNAUTHORIZED)

    try:
        payload = json.loads(raw or b"{}")
    except JSONDecodeError:
        raise HTTPException(status_code=400, detail="Invalid JSON")
    if not isinstance(payload, dict):
        raise HTTPException(status_code=400, detail="Invalid data format")

    # Echo the URL-verification challenge before dispatch (the service expects a
    # real event payload).
    if payload.get("type") == "url_verification":
        return PlainTextResponse(payload.get("challenge", ""))

    service = SlackEventsService(engine=sync_engine, slack_app=slack_app, teams_app=teams_app)
    try:
        await run_in_threadpool(service.execute_event, payload)
    finally:
        service.close()


@router.post("/slack/interactive")
async def handle_slack_interactive_action(request: Request, background_tasks: BackgroundTasks):
    # Interactive arrives only via the edge (token); the HMAC branch is kept for
    # symmetry with /slack/events.
    raw = await request.body()
    if not (internal_token_valid(request.headers) or slack_signature_valid(raw, request.headers)):
        raise HTTPException(status_code=401, detail=UNAUTHORIZED)

    try:
        payload = json.loads(raw or b"{}")
    except JSONDecodeError:
        # Slack's native interactive delivery is application/x-www-form-urlencoded
        # with the JSON payload URL-encoded in a `payload` field (unlike
        # /slack/events, which Slack sends as raw JSON). The edge-forwarded path
        # re-serializes as plain JSON and is handled above; this is the fallback
        # for interactive requests arriving directly from Slack.
        try:
            form_payload = parse_qs(raw.decode("utf-8")).get("payload", [None])[0]
            payload = json.loads(form_payload) if form_payload else None
        except (JSONDecodeError, UnicodeDecodeError, AttributeError):
            payload = None
        if payload is None:
            raise HTTPException(status_code=400, detail="Invalid JSON")
    actions = payload.get("actions") if isinstance(payload, dict) else None
    # A remediation modal's submit (#40734) has no actions list; every other payload without one is refused as before.
    is_view_submission = remediation_actions.is_view_submission(payload) or spend_anomaly_actions.is_view_submission(
        payload
    )
    if not is_view_submission and (not isinstance(actions, list) or len(actions) == 0):
        msg = f"Illegal trigger request {payload}"
        raise HTTPException(status_code=400, detail={"error": msg, "actions": actions})

    service = SlackInteractiveActionsService(engine=sync_engine, slack_app=slack_app, teams_app=teams_app)
    try:
        result = await run_in_threadpool(service.execute_action, payload, background_tasks)
    finally:
        service.close()

    # Mark expected's dialog answers a submit it refuses with its errors, which
    # Slack shows on the field and keeps the dialog open.
    if spend_anomaly_actions.is_view_submission(payload) and isinstance(result, dict):
        return JSONResponse(result)

    # An empty ack, not FastAPI's default (a JSON "null" body): for legacy
    # interactive_message actions, Slack treats a non-empty response body
    # that isn't a valid replacement-message payload as an ack it can't use,
    # and falls back to its own bare "OK" placeholder -- exactly the failure
    # mode this endpoint exists to avoid. The actual update happens via
    # chat.update above (or the background task); Slack shouldn't apply
    # this response as a message replacement at all.
    return Response(status_code=200)


@router.api_route("/msteams/events", methods=["POST", "OPTIONS"])
async def handle_ms_teams_events(request: Request, background_tasks: BackgroundTasks):
    if request.method == "OPTIONS":
        return Response(status_code=200)

    # The edge verifies the Bot Framework JWT; gate this hop on the internal token.
    if not internal_token_valid(request.headers):
        raise HTTPException(status_code=401, detail=UNAUTHORIZED)

    try:
        payload = await request.json()
    except JSONDecodeError as e:
        LOG.warning(f"Teams event did not contain valid JSON. {e}")
        raise HTTPException(status_code=400, detail="Invalid JSON")

    # The Teams handlers make blocking calls (database, Bot Connector, member
    # lookups), so they run off the main event loop, as Google Chat's do below: a
    # sync BackgroundTask runs in the threadpool, the service and its thread-local
    # DB session are built in that thread, and asyncio.run drives the handlers in
    # a loop confined to it.
    def execute_and_close():
        service = MsTeamsEventsService(engine=sync_engine, slack_app=slack_app, teams_app=teams_app)
        try:
            asyncio.run(service.execute_event(payload))
        finally:
            service.close()

    background_tasks.add_task(execute_and_close)

    return Response(status_code=200, content="ok")


@router.api_route("/google-chat/events", methods=["POST"])
async def handle_google_chat_events(request: Request, background_tasks: BackgroundTasks):
    # The edge verifies the Google JWT; gate this hop on the internal token.
    if not internal_token_valid(request.headers):
        raise HTTPException(status_code=401, detail=UNAUTHORIZED)

    try:
        payload = await request.json()
    except JSONDecodeError as e:
        LOG.warning(f"Google Chat event did not contain valid JSON. {e}")
        raise HTTPException(status_code=400, detail="Invalid JSON")

    # The handler makes blocking Google Chat API calls. Run it OFF the main event loop:
    # as a *sync* BackgroundTask, Starlette dispatches it to the threadpool, so a stalled
    # Google API can never freeze the loop (and thus /health). asyncio.run drives the
    # handler's own awaits in a fresh loop confined to that worker thread. The service
    # (and its thread-local scoped DB session) is built inside the worker so its whole
    # lifecycle — create, use, close — stays on that one thread.
    def execute_and_close():
        service = GoogleChatEventsService(engine=sync_engine, slack_app=slack_app, teams_app=teams_app)
        try:
            asyncio.run(service.execute_event(payload))
        finally:
            service.close()

    background_tasks.add_task(execute_and_close)

    # Return a JSON ack rather than plain text. Google Chat treats the response
    # body as the bot's synchronous reply; a non-JSON body ("ok") on a
    # CARD_CLICKED event surfaces as "unable to process your request" in the
    # client. The empty-object response says "received, handling asynchronously"
    # — the actual reply is posted via the Chat API in the background task.
    return {}
