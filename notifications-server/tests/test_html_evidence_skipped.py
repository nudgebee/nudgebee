"""An html evidence (an alert email as sent, #44037) is for the event page only.

Every chat template has to leave it out: it is up to 1 MiB of markup, and Slack's
catch-all branch used to append the raw string as a message block.
"""

from notifications_server.message_templates.discord.finding import _add_evidence_fields
from notifications_server.message_templates.google_chat.finding import add_finding_markdown_evidences
from notifications_server.message_templates.ms_teams.finding import add_finding_evidences
from notifications_server.message_templates.slack.finding import add_individual_evidence

HTML_EVIDENCE = {
    "type": "html",
    "title": "Original email",
    "data": "<html><body><table><tr><td>Entity</td><td>app-01</td></tr></table></body></html>",
    "filename": "original-email.html",
    "additional_info": {"actual_action_name": "workflow_evidence_html", "title": "Original email", "severity": "Info"},
}


def test_slack_skips_html_evidence():
    for is_cloud in (True, False):
        blocks = []
        add_individual_evidence(blocks, HTML_EVIDENCE, is_cloud)
        assert blocks == []


def test_ms_teams_skips_html_evidence():
    evidence_list = []
    add_finding_evidences(HTML_EVIDENCE, evidence_list)
    assert evidence_list == []


def test_google_chat_skips_html_evidence():
    assert add_finding_markdown_evidences(HTML_EVIDENCE) == ""


def test_discord_skips_html_evidence():
    for is_cloud in (True, False):
        embed = {"fields": []}
        _add_evidence_fields(embed, {"evidences": [HTML_EVIDENCE]}, is_cloud)
        assert embed["fields"] == []
