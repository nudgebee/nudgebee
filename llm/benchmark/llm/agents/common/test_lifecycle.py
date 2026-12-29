"""Fixture setup scripts run under bash, whatever /bin/sh is."""

from llm.agents.common.lifecycle import run_commands


def test_setup_scripts_get_bash_syntax(tmp_path):
    # Fixture retry loops use brace ranges and $RANDOM; dash runs the loop
    # once over the literal "{1..3}" and leaves $RANDOM empty.
    script = (
        'for i in {1..3}; do printf "%s" "$i"; done\n[ -n "$RANDOM" ] && echo " ok"'
    )

    result = run_commands(script, cwd=str(tmp_path), test_case_id="t")

    assert result.success
    assert result.stdout.strip() == "123 ok"
