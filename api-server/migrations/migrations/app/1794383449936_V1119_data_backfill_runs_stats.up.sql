-- What a data backfill did, per pass: rows read and changed, and for redaction
-- passes the count per rule and per account. Read by support on installs whose
-- logs we cannot see (first user: llm-server chat history scrub, #43660).
-- Nullable column with no default: a catalog-only change, no table rewrite.
ALTER TABLE public.data_backfill_runs ADD COLUMN IF NOT EXISTS stats jsonb;
