-- Restore the V1085 function: every config value change resets health.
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
