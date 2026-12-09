"""Unit tests for budget-exceeded error handling in ``bot_messages``.

When the LLM server rejects a request because the organization's usage budget
limit is exceeded, it responds with HTTP 429 and a body shaped like::

    {"errors": [{"message": "budget: monthly budget limit exceeded for your organization"}]}

Previously the notifications server treated this like any other LLM failure and
replied with a generic "couldn't reach Nubi" offline message. Budget errors are
now detected (primarily by 429 status, with this body sniff as a fallback) and
the user gets the same branded copy shown in the web app's Nubi snackbar.
"""

from types import SimpleNamespace

import pytest
import requests

from notifications_server.configs import settings
from notifications_server.services.actions_common import analysis_refusal
from notifications_server.services.events import Events
from notifications_server.services.bot_messages import (
    LLM_OFFLINE_MESSAGES,
    get_budget_exceeded_message,
    is_budget_exceeded_error,
    is_conversation_in_progress_error,
)

_MONTHLY_BUDGET_BODY = {"errors": [{"message": "budget: monthly budget limit exceeded for your organization"}]}


def test_detects_monthly_budget_error():
    assert is_budget_exceeded_error(_MONTHLY_BUDGET_BODY) is True


def test_detects_daily_count_budget_error():
    body = {"errors": [{"message": "budget: daily investigation count limit exceeded for your organization"}]}
    assert is_budget_exceeded_error(body) is True


def test_ignores_non_budget_and_empty_errors():
    assert is_budget_exceeded_error(None) is False
    assert is_budget_exceeded_error({}) is False
    assert is_budget_exceeded_error({"errors": [{"message": "conversation already in progress"}]}) is False


def test_budget_and_in_progress_are_mutually_exclusive():
    # A budget error must not be misclassified as a busy/in-progress error.
    assert is_conversation_in_progress_error(_MONTHLY_BUDGET_BODY) is False


def test_message_is_branded_and_not_offline_fallback():
    msg = get_budget_exceeded_message()
    assert msg == f"Monthly Budget Limit exceeded for this account. Contact {settings.urls.branding_name} Support team."
    # Branded copy, never the generic offline fallback.
    assert msg not in LLM_OFFLINE_MESSAGES
    # No internal LLM-server "budget:" tag leaks to the user.
    assert "budget:" not in msg.lower()


def test_message_uses_brand_name():
    assert settings.urls.branding_name in get_budget_exceeded_message()


def _body(message):
    return {"errors": [{"message": message}]}


@pytest.mark.parametrize(
    "upstream, shown",
    [
        (
            "budget: daily budget limit exceeded for your organization",
            "Daily budget limit exceeded for your organization",
        ),
        (
            "budget: monthly investigation count limit exceeded for your organization",
            "Monthly investigation count limit exceeded for your organization",
        ),
        (
            "budget: daily investigation count limit exceeded for this account",
            "Daily investigation count limit exceeded for this account",
        ),
        ("budget: monthly budget limit exceeded for this account.", "Monthly budget limit exceeded for this account"),
        ("Budget:  daily budget limit exceeded for this account", "Daily budget limit exceeded for this account"),
    ],
)
def test_message_names_the_limit_llm_server_reported(upstream, shown):
    msg = get_budget_exceeded_message(_body(upstream))
    assert msg == f"{shown}. Contact {settings.urls.branding_name} Support team."


@pytest.mark.parametrize(
    "error_response",
    [
        None,
        {},
        {"errors": []},
        {"errors": "budget exceeded"},
        {"errors": [{}]},
        {"errors": [{"message": None}]},
        _body("rate limited, retry shortly"),
        _body("budget:"),
        ["budget: daily budget limit exceeded for this account"],
    ],
)
def test_message_falls_back_when_the_body_names_no_limit(error_response):
    msg = get_budget_exceeded_message(error_response)
    assert msg == f"Monthly Budget Limit exceeded for this account. Contact {settings.urls.branding_name} Support team."


def test_refused_analysis_names_the_limit():
    body = _body("budget: daily investigation count limit exceeded for this account")
    error = requests.HTTPError(response=SimpleNamespace(status_code=429, json=lambda: body))
    assert analysis_refusal(error) == get_budget_exceeded_message(body)
    assert analysis_refusal(error).startswith("Daily investigation count limit exceeded for this account.")


def test_refused_analysis_without_a_json_body_falls_back():
    def not_json():
        raise ValueError("not json")

    error = requests.HTTPError(response=SimpleNamespace(status_code=429, json=not_json))
    assert analysis_refusal(error) == get_budget_exceeded_message()


def test_chat_reply_names_the_limit():
    body = _body("budget: daily budget limit exceeded for this account")
    assert Events._llm_error_reply(429, body).startswith("Daily budget limit exceeded for this account.")
