-- The audit trigger also redacts secrets inside values (Part of #43649).
--
-- fn_audit_trigger (V700, V895) copies whole rows of jira_configurations,
-- tickets, auto_pilot, auto_playbook and messaging_platforms into audit, and
-- fn_audit_redact_jsonb redacted them by key name only. tickets carries free
-- text (title, description, message), so a description quoting a connection
-- string or an Authorization header was copied into audit on every write.
--
-- This ports the value rules of the Go audit redactor
-- (api-server/services/audit/redact_rules.go) to Postgres regular expressions,
-- in the same order, and applies them to every string in the row:
--   * fn_audit_redact_text: secret shapes inside one string;
--   * fn_audit_redact_jsonb: as before, plus strings (JSON held in a string is
--     parsed and redacted as JSON), {name, value} entries whose name looks
--     secret, and every value of an env set (env, env_vars, ...).
-- The shared cases are testdata/secret-redaction/corpus.json. Differences from
-- the Go rules:
--   * strings over 64 KB become a marker (Go scans any length);
--   * leftmost-longest matching (Postgres) instead of leftmost-first (Go) can
--     pick a different span when two rules overlap.
-- fn_audit_trigger itself is unchanged; it already calls fn_audit_redact_jsonb.
--
-- Cost: every rule is one pass over the string (regexp_replace with 'g', or a
-- split around the matches that decides each one), so the work grows linearly;
-- no rule loops replace() per match. This runs inside every write to the
-- audited tables, so a string over 64 KB is not scanned at all: it is stored as
-- '[REDACTED: value too large to scan]', never as unscanned text.
--
-- Lock window: CREATE OR REPLACE FUNCTION only; no table is read or locked.
-- Rows already stored are cleaned by the api-server audit redaction backfill,
-- not here.

CREATE OR REPLACE FUNCTION fn_audit_redact_assignments(s TEXT, pattern TEXT, quote TEXT)
RETURNS TEXT AS $$
    -- Groups: 1 name, 2 separator, 3 value; the whole match is
    -- quote||name||quote||sep||quote||value||quote. The value is redacted when the
    -- name looks secret (an Authorization scheme word and an empty quoted value
    -- are not values). One pass: the text between matches comes from
    -- regexp_split_to_array, the matches from regexp_matches, rejoined in order.
    SELECT COALESCE(string_agg(p.piece || COALESCE(
               CASE WHEN fn_audit_redact_is_sensitive_key(m.g[1])
                         AND lower(m.g[3]) NOT IN ('bearer', 'basic', 'token', 'digest')
                         AND NOT (quote = '' AND m.g[3] IN ('""', ''''''))
                    THEN quote || m.g[1] || quote || m.g[2] || quote || '[REDACTED]' || quote
                    ELSE quote || m.g[1] || quote || m.g[2] || quote || m.g[3] || quote END,
               ''), '' ORDER BY p.ord), s)
      FROM unnest(regexp_split_to_array(s, pattern)) WITH ORDINALITY AS p(piece, ord)
      LEFT JOIN regexp_matches(s, pattern, 'g') WITH ORDINALITY AS m(g, ord) ON m.ord = p.ord;
$$ LANGUAGE sql IMMUTABLE;

-- -p passwords in one command segment: from the first password-flag tool to
-- the segment's end, every -p value. psql/pg_dump/pg_dumpall/pg_restore are not
-- tools here: their -p is the port.
CREATE OR REPLACE FUNCTION fn_audit_redact_segment_password_flags(seg TEXT)
RETURNS TEXT AS $$
DECLARE
    parts TEXT[];
    tail  TEXT;
BEGIN
    parts := regexp_match(seg,
        '^(.*?(?:^|[\s/("''])(?:(?:mysql|mysqldump|mysqladmin|mariadb|mariadb-dump|sshpass|mongo|mongosh)|(?:docker|podman|nerdctl|buildah|skopeo)\s+login|helm\s+registry\s+login)(?=\s))(.*)$',
        'i');
    IF parts IS NULL THEN
        RETURN seg;
    END IF;
    tail := regexp_replace(parts[2], '(\s-p)\s+(''[^'']*''|"[^"]*"|[^\s-][^\s]*)', '\1 [REDACTED]', 'g');
    tail := regexp_replace(tail, '(\s-p)(''[^'']*''|"[^"]*"|[^\s]+)', '\1[REDACTED]', 'g');
    RETURN parts[1] || tail;
END;
$$ LANGUAGE plpgsql IMMUTABLE;

-- Splits s into command segments (between ; | & and newlines that are not
-- inside quotes, separators kept) and redacts -p passwords in each, so
-- -p'pa;ss' is one value, not cut at the ';'. An unpaired quote is an
-- ordinary character. The pieces are consecutive and cover all of s.
CREATE OR REPLACE FUNCTION fn_audit_redact_password_flags(s TEXT)
RETURNS TEXT AS $$
    SELECT CASE
        WHEN s !~* '(?:mysql|mysqldump|mysqladmin|mariadb|sshpass|mongo|docker|podman|nerdctl|buildah|skopeo|helm)' THEN s
        ELSE (SELECT string_agg(CASE WHEN seg.m[1] ~ '^[;|&\n]+$' THEN seg.m[1]
                                     ELSE fn_audit_redact_segment_password_flags(seg.m[1]) END, '' ORDER BY seg.ord)
                FROM regexp_matches(s, '(?:''[^'']*''|"[^"]*"|[^;|&\n''"]+|[''"])+|[;|&\n]+', 'g') WITH ORDINALITY AS seg(m, ord))
    END;
$$ LANGUAGE sql IMMUTABLE;

CREATE OR REPLACE FUNCTION fn_audit_redact_text(s TEXT)
RETURNS TEXT AS $$
DECLARE
    res TEXT := s;
BEGIN
    IF s IS NULL OR btrim(s) = '' THEN
        RETURN s;
    END IF;
    -- Fail closed above 64 KB: the scan runs inside the audited write.
    IF length(s) > 65536 THEN
        RETURN '[REDACTED: value too large to scan]';
    END IF;

    -- -p carrying a password (mysql/mariadb family, sshpass, mongo/mongosh,
    -- docker/podman/nerdctl/buildah/skopeo login, helm registry login).
    res := fn_audit_redact_password_flags(res);

    -- kubectl --from-literal key=value: a Secret's content, whatever the key.
    res := regexp_replace(res, '(--from-literal(?:=|\s+))("[^"=\s]+=|''[^''=\s]+=)([^"'']*)(["''])', '\1\2[REDACTED]\4', 'g');
    res := regexp_replace(res, '(--from-literal(?:=|\s+)[^=\s''"]+=)([^\s''"]+)', '\1[REDACTED]', 'g');

    -- Secret shapes.
    res := regexp_replace(res, '-----BEGIN [A-Z ]*PRIVATE KEY-----[^-]*-----END [A-Z ]*PRIVATE KEY-----', '[REDACTED]', 'g');
    res := regexp_replace(res, '([A-Za-z][A-Za-z0-9+.-]*://[^\s/:@"''<>]+:)([^\s@"''\\<>/]+)(@)', '\1[REDACTED]\3', 'g');
    res := regexp_replace(res, '((?:proxy-)?authorization:[ \t]*(?:bearer|basic|token|digest)?[ \t]*)([^\s''"]+)', '\1[REDACTED]', 'gi');
    res := regexp_replace(res, '((?:x-)?(?:api|auth|access)[-_]?(?:key|token):[ \t]*)([^\s''"]+)', '\1[REDACTED]', 'gi');
    res := regexp_replace(res, '(\ybearer[ \t]+)[A-Za-z0-9._~+/=-]{8,}', '\1[REDACTED]', 'gi');
    res := regexp_replace(res, '\yeyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}', '[REDACTED]', 'g');
    res := regexp_replace(res, '\y(?:AKIA|ASIA|AGPA|AIDA|AROA|ANPA|ANVA)[0-9A-Z]{16}\y', '[REDACTED]', 'g');
    res := regexp_replace(res, '\ysk-[A-Za-z0-9_-]{16,}', '[REDACTED]', 'g');
    res := regexp_replace(res, '\ygh[pousr]_[A-Za-z0-9]{20,}', '[REDACTED]', 'g');
    res := regexp_replace(res, '\ygithub_pat_[A-Za-z0-9_]{20,}', '[REDACTED]', 'g');
    res := regexp_replace(res, '\yglpat-[A-Za-z0-9_-]{20,}', '[REDACTED]', 'g');
    res := regexp_replace(res, '\yxox[abposr]-[A-Za-z0-9-]{10,}', '[REDACTED]', 'g');
    res := regexp_replace(res, 'https://hooks\.slack\.com/(?:services|workflows|triggers)/[A-Za-z0-9/_-]+', '[REDACTED]', 'g');
    res := regexp_replace(res, '\yAIza[0-9A-Za-z_-]{35}', '[REDACTED]', 'g');
    res := regexp_replace(res, '\yGOCSPX-[A-Za-z0-9_-]{20,}', '[REDACTED]', 'g');
    res := regexp_replace(res, '(redis-cli\y[^;|&\n]*\s(?:-a|--pass))(\s+)(\S+)', '\1\2[REDACTED]', 'gi');
    res := regexp_replace(res, '(\ycurl\y[^;|&\n]*\s(?:-u|--user)(?:=|[ \t]+)?[''"]?[^\s:''"]+:)(''[^'']*''|"[^"]*"|[^\s''"]+)', '\1[REDACTED]', 'gi');

    -- A flag named like a secret, and its value, unless the flag names one
    -- (--secret-id app, --token-file /path, --password-stdin): the lookahead
    -- refuses a flag name ending in such a word.
    res := regexp_replace(res,
        '(\s|^)(--?(?![a-z0-9_.-]*[-_](?:id|ids|name|names|arn|ref|file|path|ttl|type|version|stdin|duration|expiry)(?:=|\s|$))[a-z0-9_.-]*(?:password|passwd|pwd|token|secret|api[-_]?key|access[-_]?key|private[-_]?key|credentials?)[a-z0-9_.-]*)(=|\s+)(''[^'']*''|"[^"]*"|[^\s''"=-][^\s''"]*)',
        '\1\2\3[REDACTED]', 'gi');

    -- NAME=value, NAME: value, "name": "value" (also shell-escaped) whose NAME
    -- looks secret. NAME: value also redacts the word after a prose colon.
    res := fn_audit_redact_assignments(res,
        '\\"([A-Za-z_][A-Za-z0-9_.-]{0,63})\\"([ \t]*:[ \t]*)\\"((?:[^"\\\n]|\\[^"\n])*)\\"', '\"');
    res := fn_audit_redact_assignments(res,
        '"([A-Za-z_][A-Za-z0-9_.-]{0,63})"([ \t]*:[ \t]*)"((?:[^"\\\n]|\\.)*)"', '"');
    res := fn_audit_redact_assignments(res,
        '\y([A-Za-z_][A-Za-z0-9_.-]{0,63})([ \t]*=[ \t]*)("[^"\n]*"|''[^''\n]*''|[^\s"''\\,;&|]+)', '');
    res := fn_audit_redact_assignments(res,
        '\y([A-Za-z_][A-Za-z0-9_.-]{0,63})(:[ \t]+)("[^"\n]*"|''[^''\n]*''|[^\s"''\\,]+)', '');

    -- A Kubernetes env entry in YAML text: the value after any name: line. An
    -- empty quoted value ("" or '') matches no alternative and stays.
    res := regexp_replace(res,
        '(\yname:[ \t]*"?[A-Za-z0-9_.-]+"?[ \t]*(?:\r?\n|\\n)[ \t]*-?[ \t]*value:[ \t]*)("[^"\n]+"|''[^''\n]+''|[^\s"''\\]+)',
        '\1[REDACTED]', 'g');

    RETURN res;
END;
$$ LANGUAGE plpgsql IMMUTABLE;

-- One {name, value} entry of an env set: its non-empty string value.
CREATE OR REPLACE FUNCTION fn_audit_redact_env_entry(entry JSONB)
RETURNS JSONB AS $$
DECLARE
    vk TEXT;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM jsonb_object_keys(entry) k WHERE lower(k) = 'name') THEN
        RETURN entry;
    END IF;
    SELECT k INTO vk FROM jsonb_object_keys(entry) k WHERE lower(k) = 'value' LIMIT 1;
    IF vk IS NOT NULL AND jsonb_typeof(entry -> vk) = 'string' AND entry ->> vk <> '' THEN
        RETURN jsonb_set(entry, ARRAY[vk], '"[REDACTED]"'::jsonb);
    END IF;
    RETURN entry;
END;
$$ LANGUAGE plpgsql IMMUTABLE;

-- An env set: every value of a name -> value map, or of each {name, value}
-- entry in a list, whatever the variable is called.
CREATE OR REPLACE FUNCTION fn_audit_redact_env(val JSONB)
RETURNS JSONB AS $$
DECLARE
    result JSONB;
BEGIN
    IF jsonb_typeof(val) = 'object' THEN
        SELECT COALESCE(jsonb_object_agg(key,
            CASE WHEN jsonb_typeof(value) = 'string' AND value #>> '{}' <> '' THEN '"[REDACTED]"'::jsonb
                 ELSE fn_audit_redact_jsonb(value) END), '{}'::jsonb)
        INTO result FROM jsonb_each(val);
        RETURN result;
    ELSIF jsonb_typeof(val) = 'array' THEN
        SELECT COALESCE(jsonb_agg(
            CASE WHEN jsonb_typeof(elem) = 'object' THEN fn_audit_redact_jsonb(fn_audit_redact_env_entry(elem))
                 ELSE fn_audit_redact_jsonb(elem) END ORDER BY ord), '[]'::jsonb)
        INTO result FROM jsonb_array_elements(val) WITH ORDINALITY AS a(elem, ord);
        RETURN result;
    END IF;
    RETURN fn_audit_redact_jsonb(val);
END;
$$ LANGUAGE plpgsql IMMUTABLE;

CREATE OR REPLACE FUNCTION fn_audit_redact_jsonb(val JSONB)
RETURNS JSONB AS $$
DECLARE
    result    JSONB;
    str       TEXT;
    parsed    JSONB;
    pair_name TEXT;
    value_key TEXT;
BEGIN
    IF val IS NULL THEN
        RETURN NULL;
    END IF;

    IF jsonb_typeof(val) = 'object' THEN
        -- A {name, value} entry whose name looks secret ({"name": "DB_PASSWORD", ...}).
        SELECT e.value #>> '{}' INTO pair_name FROM jsonb_each(val) e
         WHERE lower(e.key) = 'name' AND jsonb_typeof(e.value) = 'string' LIMIT 1;
        SELECT e.key INTO value_key FROM jsonb_each(val) e WHERE lower(e.key) = 'value' LIMIT 1;
        SELECT COALESCE(
            jsonb_object_agg(
                key,
                CASE WHEN fn_audit_redact_is_sensitive_key(key) THEN '"[REDACTED]"'::jsonb
                     WHEN key = value_key AND pair_name IS NOT NULL AND fn_audit_redact_is_sensitive_key(pair_name)
                          AND jsonb_typeof(value) = 'string' AND value #>> '{}' <> '' THEN '"[REDACTED]"'::jsonb
                     WHEN regexp_replace(lower(key), '[^a-z0-9]', '', 'g') IN ('env', 'envvars', 'envvariables', 'environmentvariables')
                          THEN fn_audit_redact_env(value)
                     ELSE fn_audit_redact_jsonb(value) END
            ),
            '{}'::jsonb
        ) INTO result FROM jsonb_each(val);
        RETURN result;
    ELSIF jsonb_typeof(val) = 'array' THEN
        SELECT COALESCE(jsonb_agg(fn_audit_redact_jsonb(elem) ORDER BY ord), '[]'::jsonb)
        INTO result FROM jsonb_array_elements(val) WITH ORDINALITY AS a(elem, ord);
        RETURN result;
    ELSIF jsonb_typeof(val) = 'string' THEN
        str := val #>> '{}';
        -- A string holding a JSON object or array is redacted as JSON.
        IF str ~ '^\s*[\[{]' THEN
            BEGIN
                parsed := str::jsonb;
                IF jsonb_typeof(parsed) IN ('object', 'array') THEN
                    RETURN to_jsonb(fn_audit_redact_jsonb(parsed)::text);
                END IF;
            EXCEPTION WHEN OTHERS THEN
                NULL; -- not JSON after all: scrub it as text below
            END;
        END IF;
        RETURN to_jsonb(fn_audit_redact_text(str));
    ELSE
        RETURN val;
    END IF;
END;
$$ LANGUAGE plpgsql IMMUTABLE;
