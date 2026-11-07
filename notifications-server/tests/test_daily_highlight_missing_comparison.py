"""The daily highlight compares each error count with the day before.

When the day before could not be loaded, api-server now sends the report with
highlight2 null instead of skipping it. The comparison must then be left out:
reading the missing day as zero printed "(none yesterday)", a claim nobody
checked.
"""

import copy

from notifications_server.emailer.generator import render_template_html
from notifications_server.message_templates.slack.daily_highlight import calculate_trend
from tests.test_digest_email_theme_colour import ACCOUNT_ID, PARAMS


def _params(highlight2):
    params = copy.deepcopy(PARAMS["daily_highlight_report"])
    params["highlight1"]["data"]["app_events"]["rows"] = [{"account_id": ACCOUNT_ID, "event_count": 5}]
    params["highlight2"] = highlight2
    return params


def test_calculate_trend_without_previous_day_shows_nothing():
    assert calculate_trend(5, None) == ""
    assert calculate_trend(5, 0) == "(none yesterday)"
    assert calculate_trend(5, 10) == "(Down by 5, 50.0%)"


def test_email_without_previous_day_renders_counts_and_no_comparison():
    html = render_template_html(_params(None), "daily_highlight_report")
    assert "Application Errors</a>: 5" in html
    assert "none yesterday" not in html


def test_email_with_previous_day_still_compares():
    previous = {
        "data": {
            "app_events": {"rows": [{"account_id": ACCOUNT_ID, "event_count": 10}]},
            "node_events": {"rows": []},
            "pod_events": {"rows": []},
        }
    }
    html = render_template_html(_params(previous), "daily_highlight_report")
    assert "none yesterday" not in html
    assert "50.0%" in html
