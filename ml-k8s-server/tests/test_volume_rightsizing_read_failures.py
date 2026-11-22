"""A volume scan stops when it cannot read a claim's capacity or current usage.

Each claim reading used to fall back to an empty map on any failure. A failed capacity
read dropped every claim and the scan "completed" with nothing; a failed current-usage
read left every claim looking empty, which is a wrong input to the sizing. Those two now
stop the scan with the provider's error, and nothing is stored or archived.

The seven-day peak is different: without it the scan already skips shrinking and still
recommends growing, and some providers refuse or throttle the long window on its own.
Its failure keeps that degraded mode.

The three claim readings run for real; only the api-server call and the cluster's claim
listing are faked.
"""

import asyncio
import json
from unittest.mock import MagicMock, patch

import pytest

from server.exception import MetricsReadError
from server.metrics.api_server_metrics import ApiServerMetricsError
from server.recommendation.volume_rightsizing import VolumeRightsizingService

GIB = 1024**3
CLAIM = {"name": "data-0", "namespace": "db", "pv_name": "pv-1", "storage_class": "gp3"}


def _series(value: float) -> list:
    return [{"metric": {"persistentvolumeclaim": "data-0", "namespace": "db"}, "values": [value]}]


def _fake_api(fail: str = "", key_error: str = ""):
    """Answers the three claim readings; `fail`/`key_error` names one reading that breaks.

    Readings are told apart the way the service asks for them: capacity by key, current
    usage and the seven-day peak by the same key with and without the max collapse.
    """

    def answer(*, request, aggregate="", on_key_error=lambda key, error: None, **_):
        key = request["metrics"][0]
        reading = "capacity" if key == "pvc_capacity_by_claim" else "peak" if aggregate == "max" else "current"
        if reading == fail:
            raise ApiServerMetricsError(f"utilisation request failed for keys ['{key}']: connection refused")
        if reading == key_error:
            on_key_error(key, "failed to call SigNoz: signoz login: failed to connect")
            return {}
        values = {"capacity": 100 * GIB, "current": 95 * GIB, "peak": 96 * GIB}
        return {key: _series(values[reading])}

    return answer


def _usage(api, recommend=False):
    """The claims the scan reads; with `recommend`, the recommendations made from them."""
    with patch("server.recommendation.volume_rightsizing.DatabaseEngine.get_engine", return_value=MagicMock()):
        svc = VolumeRightsizingService(account_id="acct", tenant_id="tenant")
    try:
        with patch("server.recommendation.volume_rightsizing.query_utilisation_via_api_server", side_effect=api):
            with patch.object(svc, "_get_pvc_metadata", return_value={"data-0_db": CLAIM}):
                volumes = asyncio.run(svc._get_volume_usage_data())
        if not recommend:
            return volumes
        # Storage classes come from the cluster; without them pricing uses provider defaults.
        with patch.object(svc, "_get_storage_classes", return_value={}):
            return asyncio.run(svc._generate_volume_recommendations(volumes))
    finally:
        svc.close()


@pytest.mark.parametrize("reading", ["capacity", "current"])
def test_a_failed_capacity_or_current_usage_read_stops_the_scan(reading):
    with pytest.raises(MetricsReadError, match="connection refused"):
        _usage(_fake_api(fail=reading))


@pytest.mark.parametrize("reading", ["capacity", "current"])
def test_a_key_the_provider_rejected_stops_the_scan_too(reading):
    with pytest.raises(MetricsReadError, match="failed to connect"):
        _usage(_fake_api(key_error=reading))


def test_a_failed_seven_day_peak_keeps_the_claim_without_its_peak():
    volumes = _usage(_fake_api(fail="peak"))

    assert len(volumes) == 1
    assert volumes[0].capacity_gb == pytest.approx(100)
    assert volumes[0].current_usage_gb == pytest.approx(95)
    assert volumes[0].usage_7_days_gb is None


def test_a_full_claim_is_still_grown_without_its_seven_day_peak():
    # 95 of 100 GiB used: over the 90% line, which needs no history.
    recommendations = _usage(_fake_api(fail="peak"), recommend=True)

    assert len(recommendations) == 1
    assert recommendations[0].recommended_capacity_gb > recommendations[0].current_capacity_gb


def test_all_three_readings_answering_gives_the_claim():
    volumes = _usage(_fake_api())

    assert len(volumes) == 1
    assert volumes[0].usage_7_days_gb == pytest.approx(96)


def _listing(agent_reply: dict):
    """The scan's claim listing, with the relay answering HTTP 200 and `agent_reply` as the body."""
    response = MagicMock(status_code=200)
    response.json.return_value = agent_reply
    session = MagicMock()
    session.request.return_value = response
    with patch("server.recommendation.volume_rightsizing.DatabaseEngine.get_engine", return_value=MagicMock()):
        svc = VolumeRightsizingService(account_id="acct", tenant_id="tenant")
    try:
        with patch("server.utils.utils.get_http_session_with_retry", return_value=session):
            return asyncio.run(svc._get_pvc_metadata()), svc._pvc_listing_error
    finally:
        svc.close()


@pytest.mark.parametrize(
    "agent_reply, says",
    [
        (
            {"status_code": 413, "action": "error", "data": "agent reply was 20.0 MiB, over the relay's limit"},
            "20.0 MiB",
        ),
        ({"status_code": 500, "action": "response", "data": {"error": "forbidden: cannot list pvcs"}}, "forbidden"),
    ],
)
def test_an_agent_failure_inside_a_200_is_a_failed_listing_not_zero_claims(agent_reply, says):
    # The relay answers 200 and carries the agent's own status in the body. Read as data,
    # the body has no findings and the scan used to report "no claims" with no failure.
    claims, listing_error = _listing(agent_reply)

    assert claims == {}
    assert listing_error is not None and says in listing_error


def test_a_successful_listing_still_returns_its_claims():
    pvc = {"metadata": {"name": "data-0", "namespace": "db"}, "spec": {"volume_name": "pv-1"}, "status": {}}
    evidence = json.dumps([{"type": "json", "data": json.dumps([pvc])}])
    claims, listing_error = _listing({"status_code": 200, "data": {"findings": [{"evidence": [{"data": evidence}]}]}})

    assert listing_error is None
    assert list(claims) == ["data-0_db"]


def test_the_claim_listing_names_the_scan_tenant_to_the_relay():
    # The relay refuses a tenant that does not own the account, so the listing must say
    # which tenant the scan runs for.
    response = MagicMock(status_code=200)
    response.json.return_value = {"status_code": 200, "data": {"findings": []}}
    session = MagicMock()
    session.request.return_value = response
    with patch("server.recommendation.volume_rightsizing.DatabaseEngine.get_engine", return_value=MagicMock()):
        svc = VolumeRightsizingService(account_id="acct", tenant_id="tenant")
    try:
        with patch("server.utils.utils.get_http_session_with_retry", return_value=session):
            asyncio.run(svc._get_pvc_metadata())
    finally:
        svc.close()

    assert session.request.call_args.kwargs["headers"]["X-TENANT-ID"] == "tenant"


def test_relay_headers_refuse_an_empty_tenant():
    from server.utils.utils import relay_request_headers

    with pytest.raises(ValueError, match="missing caller scope"):
        relay_request_headers("  ")
