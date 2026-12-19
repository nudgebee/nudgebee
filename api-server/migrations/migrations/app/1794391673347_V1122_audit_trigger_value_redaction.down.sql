-- Back to V895: key-name redaction only. Restore fn_audit_redact_jsonb first;
-- it is what references the helpers dropped after it.
CREATE OR REPLACE FUNCTION fn_audit_redact_jsonb(val JSONB)
RETURNS JSONB AS $$
DECLARE
    result JSONB;
BEGIN
    IF val IS NULL THEN
        RETURN NULL;
    END IF;

    IF jsonb_typeof(val) = 'object' THEN
        SELECT COALESCE(
            jsonb_object_agg(
                key,
                CASE WHEN fn_audit_redact_is_sensitive_key(key) THEN '"[REDACTED]"'::jsonb
                     ELSE fn_audit_redact_jsonb(value) END
            ),
            '{}'::jsonb
        ) INTO result FROM jsonb_each(val);
        RETURN result;
    ELSIF jsonb_typeof(val) = 'array' THEN
        SELECT COALESCE(jsonb_agg(fn_audit_redact_jsonb(value)), '[]'::jsonb)
        INTO result FROM jsonb_array_elements(val);
        RETURN result;
    ELSE
        RETURN val;
    END IF;
END;
$$ LANGUAGE plpgsql IMMUTABLE;

DROP FUNCTION IF EXISTS fn_audit_redact_env(JSONB);
DROP FUNCTION IF EXISTS fn_audit_redact_env_entry(JSONB);
DROP FUNCTION IF EXISTS fn_audit_redact_text(TEXT);
DROP FUNCTION IF EXISTS fn_audit_redact_password_flags(TEXT);
DROP FUNCTION IF EXISTS fn_audit_redact_segment_password_flags(TEXT);
DROP FUNCTION IF EXISTS fn_audit_redact_assignments(TEXT, TEXT, TEXT);
