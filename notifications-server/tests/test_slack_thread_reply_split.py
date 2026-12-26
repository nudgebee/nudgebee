from types import SimpleNamespace

from notifications_server.message_templates.slack.generic import MAX_SLACK_BLOCK_LENGTH
from notifications_server.services.common import CommonService

# A long root-cause reply in an alert thread was cut at Slack's block limit with "...",
# even in the middle of a link (#46805). It now goes out as several sections.


def _service(sent):
    service = CommonService.__new__(CommonService)
    service.get_slack_installation = lambda team_id: SimpleNamespace(token="t")
    service.slack_app = SimpleNamespace(client=SimpleNamespace(reply_in_thread=lambda **kw: sent.update(kw)))
    return service


def test_a_long_thread_reply_is_split_into_sections_not_cut():
    sent = {}
    link = "<https://app.example.com/investigate?accountId=a-1&id=e-1|Open the investigation>"
    filler = "The pod restarted after the readiness probe failed. " * ((MAX_SLACK_BLOCK_LENGTH - 60) // 52)
    text = f"Here's what I'm finding on the likely root cause\n\n{filler}{link} and the deploy before it."
    assert len(text) > MAX_SLACK_BLOCK_LENGTH

    _service(sent).slack_reply_in_thread("C1", "T1", "1.0", text)

    sections = [b["text"]["text"] for b in sent["blocks"]]
    assert len(sections) > 1
    assert all(len(s) <= MAX_SLACK_BLOCK_LENGTH for s in sections)
    assert any(link in s for s in sections), "the link must stay whole in one section"
    assert not any(s.endswith("...") for s in sections)
    assert sections[-1].endswith("the deploy before it.")
    assert " ".join(" ".join(sections).split()) == " ".join(text.split())


def test_a_short_thread_reply_is_still_one_section():
    sent = {}
    _service(sent).slack_reply_in_thread("C1", "T1", "1.0", "Short root cause.")
    assert [b["text"]["text"] for b in sent["blocks"]] == ["Short root cause."]
