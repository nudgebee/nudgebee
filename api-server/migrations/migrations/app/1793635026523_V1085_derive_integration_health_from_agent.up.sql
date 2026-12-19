-- #42309: record integration health from what the agents already report.
--
-- integrations.health (V1025) held only MCP verdicts. It now also holds, per
-- linked account, the verdict that account's agents report: the agent's own
-- metrics / logs provider, forager datasources, and default providers the
-- observability cron probes. api-server computes and writes those entries
-- (services/integrationhealth); this migration only tells it which accounts
-- to look at again.
--
-- Every writer of agent.connection_status (k8s-collector telemetry, relay-server
-- connect / disconnect and datasource health, api-server's Agent Status Check
-- sweep and RefreshProviderStatus) goes through the trigger below, so none of
-- them has to know about integration health. The trigger fires only when a part
-- of the row the verdict reads changes; report times count to the hour, so each
-- agent's integrations are also looked at about once an hour.
--
-- Lock window: CREATE TABLE and CREATE TRIGGER take brief locks on agent,
-- integrations and integrations_cloud_accounts. The backfill queues each account
-- that has an agent (hundreds of rows).

-- Accounts whose integrations' agent-derived health must be recomputed. Queueing
-- an account again moves queued_at; the api-server worker deletes a row only if
-- queued_at is still the value it read, so a change queued while it computes is
-- picked up next time.
CREATE TABLE IF NOT EXISTS public.integration_health_refresh_queue (
    cloud_account_id uuid PRIMARY KEY,
    queued_at timestamptz NOT NULL DEFAULT now()
);

-- The part of an agent row the verdict depends on. IMMUTABLE so the trigger's
-- WHEN clause can call it. Datasources are reduced to their status and the
-- report times to their hour ("YYYY-MM-DDTHH"), because every telemetry post and
-- forager tick moves them.
CREATE OR REPLACE FUNCTION fn_agent_health_signature(p_status text, p_cs jsonb)
RETURNS jsonb AS $$
    SELECT jsonb_build_object(
        'status', p_status,
        'prometheusConnection', p_cs -> 'prometheusConnection',
        'prometheusUrl', p_cs -> 'prometheusUrl',
        'logsConnection', p_cs -> 'logsConnection',
        'logsConnectionProvider', p_cs -> 'logsConnectionProvider',
        'clickhouseLogsConnection', p_cs -> 'clickhouseLogsConnection',
        'clickhouseLogsTable', p_cs -> 'clickhouseLogsTable',
        'providerStatus', p_cs -> 'providerStatus',
        'healthCheckedHour', left(p_cs ->> 'healthCheckedAt', 13),
        'relayLastSeenHour', left(p_cs ->> 'relayLastSeenAt', 13),
        'datasources', (
            SELECT jsonb_object_agg(d.key, d.value -> 'status')
            FROM jsonb_each(CASE WHEN jsonb_typeof(p_cs -> 'datasources') = 'object'
                                 THEN p_cs -> 'datasources' ELSE '{}'::jsonb END) AS d
        )
    );
$$ LANGUAGE sql IMMUTABLE;

CREATE OR REPLACE FUNCTION fn_queue_integration_health_refresh(p_account_id uuid)
RETURNS void AS $$
    INSERT INTO public.integration_health_refresh_queue (cloud_account_id)
    SELECT p_account_id WHERE p_account_id IS NOT NULL
    ON CONFLICT (cloud_account_id) DO UPDATE SET queued_at = now();
$$ LANGUAGE sql;

-- The accounts an integration is linked to.
CREATE OR REPLACE FUNCTION fn_queue_integration_health_refresh_for(p_integration_id uuid)
RETURNS void AS $$
    INSERT INTO public.integration_health_refresh_queue (cloud_account_id)
    SELECT DISTINCT ica.cloud_account_id FROM integrations_cloud_accounts ica
    WHERE ica.integration_id = p_integration_id
    ON CONFLICT (cloud_account_id) DO UPDATE SET queued_at = now();
$$ LANGUAGE sql;

CREATE OR REPLACE FUNCTION fn_agent_queue_integration_health()
RETURNS TRIGGER AS $$
BEGIN
    PERFORM fn_queue_integration_health_refresh(NEW.cloud_account_id);
    -- Nested so OLD is never read on INSERT (unassigned before Postgres 11).
    IF TG_OP = 'UPDATE' THEN
        IF OLD.cloud_account_id IS DISTINCT FROM NEW.cloud_account_id THEN
            PERFORM fn_queue_integration_health_refresh(OLD.cloud_account_id);
        END IF;
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS agent_queue_integration_health ON agent;
CREATE TRIGGER agent_queue_integration_health
    AFTER UPDATE ON agent
    FOR EACH ROW
    WHEN (fn_agent_health_signature(OLD.status, OLD.connection_status)
              IS DISTINCT FROM fn_agent_health_signature(NEW.status, NEW.connection_status)
          OR OLD.cloud_account_id IS DISTINCT FROM NEW.cloud_account_id)
    EXECUTE FUNCTION fn_agent_queue_integration_health();

DROP TRIGGER IF EXISTS agent_insert_queue_integration_health ON agent;
CREATE TRIGGER agent_insert_queue_integration_health
    AFTER INSERT ON agent
    FOR EACH ROW
    EXECUTE FUNCTION fn_agent_queue_integration_health();

-- Linking an integration to an account, or unlinking it, changes which agents
-- answer for it.
CREATE OR REPLACE FUNCTION fn_integration_links_queue_health()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM fn_queue_integration_health_refresh(OLD.cloud_account_id);
    ELSE
        PERFORM fn_queue_integration_health_refresh(NEW.cloud_account_id);
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS integrations_cloud_accounts_queue_health ON integrations_cloud_accounts;
CREATE TRIGGER integrations_cloud_accounts_queue_health
    AFTER INSERT OR DELETE ON integrations_cloud_accounts
    FOR EACH ROW
    EXECUTE FUNCTION fn_integration_links_queue_health();

-- V1025's resets still discard every stored verdict; they now also queue the
-- integration's accounts, so the agent-derived entries come back.
CREATE OR REPLACE FUNCTION fn_integrations_reset_health_on_status()
RETURNS TRIGGER AS $$
BEGIN
    NEW.health := NULL;
    IF NEW.type <> 'mcp' THEN
        PERFORM fn_queue_integration_health_refresh_for(NEW.id);
    END IF;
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

-- Backfill: look at every account that has an agent once.
INSERT INTO public.integration_health_refresh_queue (cloud_account_id)
SELECT DISTINCT a.cloud_account_id FROM agent a WHERE a.cloud_account_id IS NOT NULL
ON CONFLICT (cloud_account_id) DO NOTHING;
