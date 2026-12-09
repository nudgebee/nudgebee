"""The hourly batched-findings digest as api-server sends it: an hour with no High
findings carries `critical_findings: null`, which the send path drops. The digest
must still go out, and a payload that can't be read must not be retried."""

import asyncio

from notifications_server.message_templates.slack.batched_findings import (
    get_batched_findings_message_params,
    get_batched_findings_message_template,
)
from notifications_server.schemas import SendMessageRequest
from notifications_server.services.delivery_errors import INVALID_REQUEST
from notifications_server.services.message import MessageService

# The shape report_service.go publishes when the hour had only Medium/Low findings.
HOURLY_BATCH_WITHOUT_CRITICALS = {
    "kind": "notification",
    "type": "batched_findings",
    "tenant_id": "org-1",
    "source": "hourly_batch",
    "parameters": {
        "organization_id": "org-1",
        "organization_name": "TestOrg",
        "accounts": {"data": {"accounts": [{"id": "acc-1", "account_name": "prod-aws"}]}},
        "critical_findings": None,
        "critical_count": 0,
        "aggregated_findings": {"acc-1": {"PodCrashLooping": 3}},
        "total_findings_count": 3,
        "batch_start_time": "2026-10-31T08:00:00Z",
        "batch_end_time": "2026-10-31T09:00:00Z",
    },
}


def test_a_digest_without_critical_findings_renders():
    request = SendMessageRequest(**HOURLY_BATCH_WITHOUT_CRITICALS)
    parameters = request.model_dump(exclude_none=True, by_alias=True)["parameters"]
    assert "critical_findings" not in parameters  # what the send path hands the template

    payload = get_batched_findings_message_params(**parameters)

    assert payload.critical_findings == []
    assert get_batched_findings_message_template(payload)


def test_an_unreadable_payload_is_not_retried():
    service = MessageService.__new__(MessageService)
    kwargs = {"parameters": {"organization_id": "org-1"}}  # most required fields missing

    responses = asyncio.run(service.send_template_notification(None, "org-1", kwargs, "batched_findings", []))

    (response,) = responses
    assert response["status"] == "failed"
    assert response["reason"] == INVALID_REQUEST
    assert response["retryable"] is False
