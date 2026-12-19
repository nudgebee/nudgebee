-- Audit log for default log / metrics / traces provider changes
-- (event_type INTEGRATION_DEFAULT_PROVIDER_UPDATE, category INTEGRATIONS).
--
-- An account's default providers live in the default_log_provider /
-- default_metrics_provider / default_traces_provider flags of
-- integrations_cloud_accounts. They are written by api-server (Integrations UI,
-- account clean), k8s-collector (heartbeat claim / release / unlink),
-- relay-server (datasource cleanup) and FK cascades from DELETE FROM
-- integrations, so the triggers below are the single writer of this audit type:
-- one row per (link, signal) whose flag changed.
--
-- Who made the change comes from transaction-local settings the writer sets
-- with set_config(name, value, true):
--   nudgebee.audit_skip    'true' -> write nothing (full account / tenant delete)
--   nudgebee.audit_actor   EventActor; when set it wins, with
--   nudgebee.audit_user_id the acting user's uuid, or ''
--   nudgebee.audit_txn     the request trace id, or ''
-- Without an actor, application_name 'k8s-collector' / 'relay-server' maps to
-- that service and the SYSTEM (zero) user. api-server's own pools connect as
-- 'services-server' or 'services-server-<role>' (its fallback_application_name):
-- a write from there without an actor is an api-server path that did not call
-- SetTxAuditContext, recorded as API_SERVICE with no user. Anything else is
-- recorded as actor UNKNOWN with no user, never silently as "system".
--
-- An audit failure never fails the parent write: fn_audit_default_provider_write
-- swallows its errors with RAISE WARNING. The trigger functions have no handler
-- of their own, so an audited row opens one subtransaction, not two: a delete of
-- an integration that is the default on many accounts stays well inside
-- Postgres's per-transaction subtransaction cache.
--
-- Lock window: CREATE TRIGGER briefly takes SHARE ROW EXCLUSIVE on
-- integrations and integrations_cloud_accounts (both small tables). No data is
-- rewritten or backfilled.

-- Writes one audit row for one (link, signal) change.
CREATE OR REPLACE FUNCTION fn_audit_default_provider_write(
    p_tenant_id uuid,
    p_account_id uuid,
    p_integration_id uuid,
    p_signal text,
    p_old boolean,
    p_new boolean,
    p_integration_name text,
    p_integration_type text,
    p_integration_source text
)
RETURNS void AS $$
DECLARE
    v_actor   text;
    v_user_id uuid;
    v_app     text;
    v_txn     text;
BEGIN
    IF current_setting('nudgebee.audit_skip', true) = 'true' THEN
        RETURN;
    END IF;

    v_app := COALESCE(current_setting('application_name', true), '');
    v_actor := NULLIF(current_setting('nudgebee.audit_actor', true), '');
    IF v_actor IS NOT NULL THEN
        v_user_id := NULLIF(current_setting('nudgebee.audit_user_id', true), '')::uuid;
    ELSIF v_app = 'k8s-collector' THEN
        v_actor := 'K8S_COLLECTOR_SERVICE';
        v_user_id := '00000000-0000-0000-0000-000000000000'::uuid;
    ELSIF v_app = 'relay-server' THEN
        v_actor := 'RELAY_SERVER';
        v_user_id := '00000000-0000-0000-0000-000000000000'::uuid;
    ELSIF v_app = 'services-server' OR v_app LIKE 'services-server-%' THEN
        v_actor := 'API_SERVICE';
        v_user_id := NULL;
    ELSE
        v_actor := 'UNKNOWN';
        v_user_id := NULL;
    END IF;

    v_txn := COALESCE(NULLIF(current_setting('nudgebee.audit_txn', true), ''), txid_current()::text);

    INSERT INTO public.audit (
        user_id, tenant_id, account_id, event_time,
        event_category, event_type, event_prev_state, event_state,
        event_actor, event_target, event_action, event_status, transaction_id, event_attr
    ) VALUES (
        v_user_id,
        COALESCE(p_tenant_id::text, ''),
        COALESCE(p_account_id::text, ''),
        now() AT TIME ZONE 'UTC',
        'INTEGRATIONS',
        'INTEGRATION_DEFAULT_PROVIDER_UPDATE',
        jsonb_build_object('is_default', COALESCE(p_old, false))::text,
        jsonb_build_object(
            'is_default', COALESCE(p_new, false),
            'signal', p_signal,
            'integration_id', p_integration_id,
            'integration_name', p_integration_name,
            'integration_type', p_integration_type,
            'integration_source', p_integration_source,
            'account_id', p_account_id
        )::text,
        v_actor,
        COALESCE(p_integration_id::text, ''),
        'UPDATE',
        'SUCCESS',
        v_txn,
        jsonb_build_object('source', 'pg_trigger', 'db_application_name', v_app)::text
    );
EXCEPTION WHEN OTHERS THEN
    -- Never fail the parent operation due to audit errors
    RAISE WARNING 'default provider audit write failed for integration %: %', p_integration_id, SQLERRM;
END;
$$ LANGUAGE plpgsql;

-- Row trigger on integrations_cloud_accounts. The WHEN clauses below keep
-- unchanged rows out of plpgsql (the "reset others" UPDATE touches every link
-- of an account).
CREATE OR REPLACE FUNCTION fn_audit_default_provider_ica()
RETURNS TRIGGER AS $$
DECLARE
    v_tenant_id      uuid;
    v_account_id     uuid;
    v_integration_id uuid;
    v_old_logs       boolean := false;
    v_old_metrics    boolean := false;
    v_old_traces     boolean := false;
    v_new_logs       boolean := false;
    v_new_metrics    boolean := false;
    v_new_traces     boolean := false;
    v_name           text;
    v_type           text;
    v_source         text;
BEGIN
    -- Branch on TG_OP so OLD is never read on INSERT (unassigned before Postgres 11).
    IF TG_OP = 'DELETE' THEN
        v_tenant_id := OLD.tenant_id;
        v_account_id := OLD.cloud_account_id;
        v_integration_id := OLD.integration_id;
    ELSE
        v_tenant_id := NEW.tenant_id;
        v_account_id := NEW.cloud_account_id;
        v_integration_id := NEW.integration_id;
        v_new_logs := NEW.default_log_provider;
        v_new_metrics := NEW.default_metrics_provider;
        v_new_traces := NEW.default_traces_provider;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        v_old_logs := OLD.default_log_provider;
        v_old_metrics := OLD.default_metrics_provider;
        v_old_traces := OLD.default_traces_provider;
    END IF;

    SELECT i.name, i.type, i.source INTO v_name, v_type, v_source
    FROM public.integrations i WHERE i.id = v_integration_id;
    -- Parent already gone: this is the FK cascade from DELETE FROM integrations,
    -- which fn_audit_default_provider_integration_delete already recorded.
    IF TG_OP = 'DELETE' AND NOT FOUND THEN
        RETURN OLD;
    END IF;

    IF v_old_logs IS DISTINCT FROM v_new_logs THEN
        PERFORM fn_audit_default_provider_write(v_tenant_id, v_account_id, v_integration_id, 'logs',
            v_old_logs, v_new_logs, v_name, v_type, v_source);
    END IF;
    IF v_old_metrics IS DISTINCT FROM v_new_metrics THEN
        PERFORM fn_audit_default_provider_write(v_tenant_id, v_account_id, v_integration_id, 'metrics',
            v_old_metrics, v_new_metrics, v_name, v_type, v_source);
    END IF;
    IF v_old_traces IS DISTINCT FROM v_new_traces THEN
        PERFORM fn_audit_default_provider_write(v_tenant_id, v_account_id, v_integration_id, 'traces',
            v_old_traces, v_new_traces, v_name, v_type, v_source);
    END IF;

    RETURN COALESCE(NEW, OLD);
END;
$$ LANGUAGE plpgsql;

-- BEFORE DELETE on integrations: records the "lost" rows while the links and
-- the integration's name still exist (the FK cascade removes the links after
-- the integration row is gone, so the link trigger can no longer name it).
CREATE OR REPLACE FUNCTION fn_audit_default_provider_integration_delete()
RETURNS TRIGGER AS $$
DECLARE
    r RECORD;
BEGIN
    FOR r IN
        SELECT ica.tenant_id, ica.cloud_account_id,
               ica.default_log_provider, ica.default_metrics_provider, ica.default_traces_provider
        FROM public.integrations_cloud_accounts ica
        WHERE ica.integration_id = OLD.id
          AND (ica.default_log_provider OR ica.default_metrics_provider OR ica.default_traces_provider)
    LOOP
        IF r.default_log_provider THEN
            PERFORM fn_audit_default_provider_write(r.tenant_id, r.cloud_account_id, OLD.id, 'logs',
                true, false, OLD.name, OLD.type, OLD.source);
        END IF;
        IF r.default_metrics_provider THEN
            PERFORM fn_audit_default_provider_write(r.tenant_id, r.cloud_account_id, OLD.id, 'metrics',
                true, false, OLD.name, OLD.type, OLD.source);
        END IF;
        IF r.default_traces_provider THEN
            PERFORM fn_audit_default_provider_write(r.tenant_id, r.cloud_account_id, OLD.id, 'traces',
                true, false, OLD.name, OLD.type, OLD.source);
        END IF;
    END LOOP;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS audit_ica_default_provider_ins_pg ON integrations_cloud_accounts;
CREATE TRIGGER audit_ica_default_provider_ins_pg
    AFTER INSERT ON integrations_cloud_accounts
    FOR EACH ROW
    WHEN (NEW.default_log_provider OR NEW.default_metrics_provider OR NEW.default_traces_provider)
    EXECUTE FUNCTION fn_audit_default_provider_ica();

DROP TRIGGER IF EXISTS audit_ica_default_provider_upd_pg ON integrations_cloud_accounts;
CREATE TRIGGER audit_ica_default_provider_upd_pg
    AFTER UPDATE OF default_log_provider, default_metrics_provider, default_traces_provider
    ON integrations_cloud_accounts
    FOR EACH ROW
    WHEN (OLD.default_log_provider IS DISTINCT FROM NEW.default_log_provider
          OR OLD.default_metrics_provider IS DISTINCT FROM NEW.default_metrics_provider
          OR OLD.default_traces_provider IS DISTINCT FROM NEW.default_traces_provider)
    EXECUTE FUNCTION fn_audit_default_provider_ica();

DROP TRIGGER IF EXISTS audit_ica_default_provider_del_pg ON integrations_cloud_accounts;
CREATE TRIGGER audit_ica_default_provider_del_pg
    AFTER DELETE ON integrations_cloud_accounts
    FOR EACH ROW
    WHEN (OLD.default_log_provider OR OLD.default_metrics_provider OR OLD.default_traces_provider)
    EXECUTE FUNCTION fn_audit_default_provider_ica();

DROP TRIGGER IF EXISTS audit_integrations_default_provider_del_pg ON integrations;
CREATE TRIGGER audit_integrations_default_provider_del_pg
    BEFORE DELETE ON integrations
    FOR EACH ROW
    EXECUTE FUNCTION fn_audit_default_provider_integration_delete();
