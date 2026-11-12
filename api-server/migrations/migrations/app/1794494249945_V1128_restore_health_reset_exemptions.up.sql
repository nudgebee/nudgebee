-- #41887: saving which MCP tools need approval (write_tools) or the text
-- given to Nubi (llm_instructions) must not reset the integration's health to
-- "Not checked yet". V1081 exempted those keys, but V1085 (#42982) replaced this
-- function afterwards without them, so every such save resets health again
-- (confirmed on dev: the live function has V1085's body and no exemption).
--
-- This keeps V1085's body (health reset + agent refresh queue) and restores the
-- exemptions. It also exempts write_by_default, the MCP setting for whether
-- tools the server doesn't mark read-only ask for approval (#43649), which
-- doesn't affect the connection either. Every other key still resets health.
--
-- Lock window: CREATE OR REPLACE FUNCTION only; no table lock, no rows rewritten.

CREATE OR REPLACE FUNCTION fn_integration_config_values_reset_health()
RETURNS TRIGGER AS $$
DECLARE
    target uuid;
BEGIN
    -- Changes to these keys leave health alone. On UPDATE both the old and the new
    -- name must be one of them (a row renamed from url to write_tools still resets),
    -- and the row must stay on the same integration.
    IF TG_OP = 'INSERT' THEN
        IF NEW.name IN ('write_tools', 'llm_instructions', 'write_by_default') THEN
            RETURN NULL;
        END IF;
    ELSIF TG_OP = 'DELETE' THEN
        IF OLD.name IN ('write_tools', 'llm_instructions', 'write_by_default') THEN
            RETURN NULL;
        END IF;
    ELSIF TG_OP = 'UPDATE' THEN
        IF OLD.name IN ('write_tools', 'llm_instructions', 'write_by_default')
           AND NEW.name IN ('write_tools', 'llm_instructions', 'write_by_default')
           AND OLD.integration_id IS NOT DISTINCT FROM NEW.integration_id THEN
            RETURN NULL;
        END IF;
    END IF;

    IF TG_OP = 'DELETE' THEN
        target := OLD.integration_id;
    ELSE
        target := NEW.integration_id;
    END IF;
    UPDATE integrations SET health = NULL WHERE id = target AND health IS NOT NULL;
    PERFORM fn_queue_integration_health_refresh_for(target);
    -- A value moved to another integration changes both.
    IF TG_OP = 'UPDATE' THEN
        IF OLD.integration_id IS DISTINCT FROM NEW.integration_id THEN
            UPDATE integrations SET health = NULL WHERE id = OLD.integration_id AND health IS NOT NULL;
            PERFORM fn_queue_integration_health_refresh_for(OLD.integration_id);
        END IF;
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
