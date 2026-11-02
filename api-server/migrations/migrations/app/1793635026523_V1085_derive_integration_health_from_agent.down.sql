-- Reverts V1085: stop queueing agent-derived health, restore V1025's reset
-- functions, and drop the agent-derived entries.

DROP TRIGGER IF EXISTS agent_queue_integration_health ON agent;
DROP TRIGGER IF EXISTS agent_insert_queue_integration_health ON agent;
DROP TRIGGER IF EXISTS integrations_cloud_accounts_queue_health ON integrations_cloud_accounts;

CREATE OR REPLACE FUNCTION fn_integrations_reset_health_on_status()
RETURNS TRIGGER AS $$
BEGIN
    NEW.health := NULL;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION fn_integration_config_values_reset_health()
RETURNS TRIGGER AS $$
DECLARE
    target uuid;
BEGIN
    IF TG_OP = 'DELETE' THEN
        target := OLD.integration_id;
    ELSE
        target := NEW.integration_id;
    END IF;
    UPDATE integrations SET health = NULL WHERE id = target AND health IS NOT NULL;
    -- A value moved to another integration changes both.
    IF TG_OP = 'UPDATE' AND OLD.integration_id IS DISTINCT FROM NEW.integration_id THEN
        UPDATE integrations SET health = NULL WHERE id = OLD.integration_id AND health IS NOT NULL;
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

WITH stripped AS (
    SELECT i.id, (
        SELECT jsonb_object_agg(e.key, e.value) FROM jsonb_each(i.health) AS e
        WHERE COALESCE(e.value ->> 'source', '') NOT IN ('agent', 'datasource', 'provider_check')
    ) AS health
    FROM integrations i
    WHERE i.type <> 'mcp' AND jsonb_typeof(i.health) = 'object'
)
UPDATE integrations i SET health = stripped.health
FROM stripped WHERE i.id = stripped.id AND i.health IS DISTINCT FROM stripped.health;

DROP FUNCTION IF EXISTS fn_integration_links_queue_health();
DROP FUNCTION IF EXISTS fn_agent_queue_integration_health();
DROP FUNCTION IF EXISTS fn_queue_integration_health_refresh_for(uuid);
DROP FUNCTION IF EXISTS fn_queue_integration_health_refresh(uuid);
DROP FUNCTION IF EXISTS fn_agent_health_signature(text, jsonb);
DROP TABLE IF EXISTS public.integration_health_refresh_queue;
