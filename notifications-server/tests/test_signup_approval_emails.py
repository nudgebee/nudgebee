"""Emails of the self-signup approval flow (#43871).

The approver gets one link per decision; the signing-up user hears back
either way: approved (with a sign-in link) or rejected.
"""

from notifications_server.emailer.generator import render_template_html

APPROVE = "https://ops.example.com/signup_approve?token=abc&decision=approve"
REJECT = "https://ops.example.com/signup_approve?token=abc&decision=reject"


def test_approval_request_links_each_decision_and_names_the_signup():
    html = render_template_html(
        {
            "org_name": "Acme Labs",
            "user_name": "Jane Doe",
            "email": "jane@acme.example",
            "requested_at": "11 Nov 2026, 10:00 UTC",
            "approve_url": APPROVE,
            "reject_url": REJECT,
        },
        "signup_approval_request",
    )
    # autoescape turns & into &amp; inside the href; a mail client decodes it back.
    assert APPROVE.replace("&", "&amp;") in html
    assert REJECT.replace("&", "&amp;") in html
    for value in ("Acme Labs", "Jane Doe", "jane@acme.example", "11 Nov 2026, 10:00 UTC"):
        assert value in html
    assert "7 days" in html


def test_approval_request_shows_the_tenant_name_that_will_be_created():
    # Onboarding ignores the typed name; the approver approves the generated one.
    html = render_template_html(
        {"org_name": "Acme Corp", "org_name_to_create": "Jane's Org", "approve_url": APPROVE, "reject_url": REJECT},
        "signup_approval_request",
    )
    assert "Jane&#39;s Org" in html
    assert "Name they typed" in html
    assert "Acme Corp" in html


def test_approval_request_skips_the_typed_name_row_when_it_matches():
    html = render_template_html(
        {"org_name": "Jane's Org", "org_name_to_create": "Jane's Org", "approve_url": APPROVE, "reject_url": REJECT},
        "signup_approval_request",
    )
    assert "Name they typed" not in html


def test_approved_email_links_to_sign_in_and_names_the_created_org():
    signin = "https://app.example.com/signin"
    html = render_template_html(
        {"org_name": "Jane's Org", "user_name": "Jane", "email": "jane@acme.example", "signin_url": signin},
        "signup_approved",
    )
    assert f'href="{signin}"' in html
    assert "Jane&#39;s Org" in html
    assert "jane@acme.example" in html
    assert "approved" in html
    assert "/setup" not in html


def test_approval_request_escapes_signup_supplied_values():
    # Org and display names come from an unauthenticated form.
    html = render_template_html(
        {"org_name": "<script>x</script>", "user_name": "", "email": "", "approve_url": APPROVE, "reject_url": REJECT},
        "signup_approval_request",
    )
    assert "<script>x</script>" not in html
    assert "&lt;script&gt;" in html


def test_rejection_names_the_org_without_any_approval_link():
    html = render_template_html({"org_name": "Acme Labs", "user_name": "Jane"}, "signup_rejected")
    assert "Acme Labs" in html
    assert "Hey Jane" in html
    assert "signup_approve" not in html
