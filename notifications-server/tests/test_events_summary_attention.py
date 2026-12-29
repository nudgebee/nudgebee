"""The daily events summary renders the issues-needing-attention layout when the
api-server sends `attention`, and today's layout otherwise, so either service
can be deployed first. The subject inside `attention` is used for the mail and
its delivery record."""

import copy

from notifications_server.emailer.generator import render_template_html
from notifications_server.processors.notification import NotificationProcessor

ACCOUNT = "acct-1"

# The fields the previous layout reads.
LEGACY = {
    "title": "Events Summary",
    "base_url": "https://app.example.com",
    "total_events": 4,
    "total_high_events": 4,
    "accounts": {"data": {"accounts": [{"id": ACCOUNT, "account_name": "prod"}]}},
    "event_counts": {
        "data": {
            "event_groupings": {
                "rows": [
                    {
                        "account_id": ACCOUNT,
                        "aggregation_key": "report_crash_loop",
                        "event_count": 4,
                        "count_priority_high": 4,
                        "count_priority_medium": 0,
                        "count_priority_low": 0,
                    }
                ]
            }
        }
    },
    "events_summarised": {"data": {"event_groupings": {"rows": []}}},
}


def _issue(title, priority="P0", is_new=False):
    return {
        "priority": priority,
        "title": title,
        "event_count": 3,
        "last_seen": "00:10 UTC",
        "is_new": is_new,
        "since": "15 Nov",
        "link": "https://app.example.com/investigate?id=e1&utm=email",
    }


def _account(name, need, p0, env, issues=None):
    return {
        "id": name,
        "name": name,
        "kind": "Kubernetes",
        "env": env,
        "need": need,
        "p0": p0,
        "p1": need - p0,
        "yesterday": need,
        "top_types": [{"label": "Crash Loop", "count": need}],
        "more_types": 0,
        "list_link": "https://app.example.com/troubleshoot?accountIds=" + name,
        "show_detail": bool(issues),
        "issues": issues or [],
        "more": max(0, need - len(issues or [])),
    }


SPLIT = {
    "subject": "Nudgebee · Dev · 3 production issues need attention · 24 on non-prod - 16 Nov",
    "preheader": "P0: PRD-DB-CLAIMS01 is in Trouble.",
    "split": True,
    "total": 27,
    "focus_total": 3,
    "other_total": 24,
    "p0_focus": 2,
    "p0_where": "both on datacenter-prod",
    "new_focus": 0,
    "yesterday_focus": 6,
    "unranked_total": 0,
    "mixed_kinds": False,
    "groups": [
        {
            "label": "Production",
            "accounts": [
                _account(
                    "datacenter-prod",
                    3,
                    2,
                    "prod",
                    [_issue("PRD-DB-CLAIMS01 is in Trouble"), _issue("PRD-DB-CLAIMS01 is Down", is_new=True)],
                )
            ],
            "more_accounts": 0,
            "more_issues": 0,
            "quiet": ["k8s-prod"],
            "quiet_count": 1,
            "list_link": "https://app.example.com/troubleshoot",
        },
        {
            "label": "Non-prod",
            "accounts": [_account("k8s-dev", 24, 0, "non_prod")],
            "more_accounts": 0,
            "more_issues": 0,
            "quiet": [],
            "quiet_count": 0,
            "list_link": "https://app.example.com/troubleshoot",
        },
    ],
    "cta_label": "Open production issues",
    "cta_link": "https://app.example.com/troubleshoot?accountIds=datacenter-prod",
    "funnel": {"events": 1603, "issues": 514, "p2p3": 485, "closed": 0, "own_agent": 2},
    "noise_source": {
        "account": "k8s-dev",
        "type": "Image Pull BackOff",
        "issues": 218,
        "events": 249,
        "link": "https://app.example.com/troubleshoot",
    },
}


def _render(attention=None):
    params = copy.deepcopy(LEGACY)
    if attention is not None:
        params["attention"] = attention
    return render_template_html(params, "events_summary")


def test_previous_payload_renders_previous_layout():
    html = _render()
    assert "I detected" in html
    assert "need attention" not in html


def test_split_tenant_leads_with_production():
    html = _render(SPLIT)
    assert "I detected" not in html, "the attention layout replaces the previous one"
    assert "3 production issues need attention" in html
    assert "and 24 more on non-prod accounts" in html
    assert "both on datacenter-prod" in html
    assert "PRD-DB-CLAIMS01 is in Trouble" in html
    assert "NEW" in html
    assert "Open production issues" in html
    assert "P0: PRD-DB-CLAIMS01 is in Trouble." in html, "inbox preview text"
    assert "Production" in html and "Non-prod" in html
    assert "1 more" in html or "See all on datacenter-prod" in html


def test_tenant_without_production_label_has_one_list():
    attention = copy.deepcopy(SPLIT)
    attention.update(split=False, focus_total=27, other_total=0, cta_label="Open issues needing attention")
    attention["groups"] = [dict(attention["groups"][0], label="")]
    html = _render(attention)
    assert "27 issues need attention" in html
    assert "production issues" not in html
    assert "non-prod accounts" not in html
    assert ">Production<" not in html


def test_production_clear_lists_non_prod():
    attention = copy.deepcopy(SPLIT)
    attention.update(focus_total=0, other_total=0, total=24, p0_focus=0, cta_label="Open non-prod issues")
    attention["groups"][0]["accounts"] = []
    attention["groups"][1]["accounts"][0]["issues"] = [_issue("Pod qdrant is in CrashLoopBackOff", "P1")]
    attention["groups"][1]["accounts"][0]["show_detail"] = True
    html = _render(attention)
    assert "Nothing on production needs attention" in html
    assert "24 issues need attention on non-prod accounts." in html
    assert "Pod qdrant is in CrashLoopBackOff" in html
    assert "Open non-prod issues" in html


def test_unranked_only_never_claims_all_clear():
    attention = copy.deepcopy(SPLIT)
    attention.update(
        total=0, focus_total=0, other_total=0, p0_focus=0, unranked_total=4, groups=[], cta_label="Open unranked issues"
    )
    html = _render(attention)
    assert "No ranked issue needs attention" in html
    assert "4 issues have no triage rank yet" in html
    assert "Nothing needs attention" not in html
    assert "Open unranked issues" in html


def test_links_carry_no_count():
    attention = copy.deepcopy(SPLIT)
    attention["groups"][0]["accounts"][0]["more"] = 1
    html = _render(attention)
    assert "See all on datacenter-prod" in html
    assert "See all 3" not in html


def test_attention_subject_is_used_for_the_mail():
    task = {"kind": "email", "type": "events_summary", "subject": "old subject", "parameters": {"attention": SPLIT}}
    NotificationProcessor._normalize_email_task(task)
    assert task["subject"] == SPLIT["subject"]
    assert task["template_params"]["attention"]["subject"] == SPLIT["subject"]


def test_subject_without_attention_is_unchanged():
    task = {"kind": "email", "type": "events_summary", "subject": "old subject", "parameters": copy.deepcopy(LEGACY)}
    NotificationProcessor._normalize_email_task(task)
    assert task["subject"] == "old subject"
