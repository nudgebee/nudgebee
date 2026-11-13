-- One row per rightsizing scan attempt a consumer picks up: what happened to it,
-- as facts. Each attempt writes only its own row, so overlapping attempts
-- (a redelivered retry, Refresh during the daily run) never overwrite each other.
-- Only whole-account and whole-namespace scans that store their results get a row.
CREATE TABLE IF NOT EXISTS public.rightsizing_scan_attempts (
    attempt_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    account_id uuid NOT NULL,
    kind text NOT NULL,
    -- '' for a whole-account scan, else the namespace scanned.
    scope text NOT NULL DEFAULT '',
    outcome text NOT NULL,
    -- What the reason is about, for copy: the metrics source failed or had nothing
    -- (source), the scan ran out of time (deadline), there was no data to read
    -- (no_data), saving failed (storage), our own error (internal), or the scan
    -- stopped reporting progress (lost). The reason itself is detail, at most 500
    -- characters, and never the queued message.
    reason_kind text,
    reason text,
    started_at timestamptz NOT NULL,
    -- The scan's last sign of life. A running row whose progress is stale is swept to lost.
    progress_at timestamptz NOT NULL,
    ended_at timestamptz,
    -- Workload counts (PVCs for volume scans), NULL when not known. A workload is
    -- counted once: read, failed at the source, or failed with an internal error. The
    -- rest of workloads_total was not reached, or had too little data.
    workloads_total integer,
    workloads_read integer,
    source_failures integer,
    internal_errors integer,
    recommendations_saved integer,
    CONSTRAINT rightsizing_scan_attempts_tenant_id_fkey FOREIGN KEY (tenant_id) REFERENCES public.tenant (id) ON UPDATE RESTRICT ON DELETE CASCADE,
    CONSTRAINT rightsizing_scan_attempts_account_id_fkey FOREIGN KEY (account_id) REFERENCES public.cloud_accounts (id) ON UPDATE RESTRICT ON DELETE CASCADE,
    CONSTRAINT rightsizing_scan_attempts_kind_check CHECK (kind IN ('vertical', 'volume')),
    CONSTRAINT rightsizing_scan_attempts_outcome_check CHECK (outcome IN ('running', 'finished', 'stopped', 'lost')),
    CONSTRAINT rightsizing_scan_attempts_reason_kind_check CHECK (reason_kind IN ('source', 'deadline', 'no_data', 'storage', 'internal', 'lost'))
);

-- The latest attempt per account, kind and scope.
CREATE INDEX IF NOT EXISTS idx_rightsizing_scan_attempts_latest ON public.rightsizing_scan_attempts (account_id, kind, scope, started_at DESC);

-- Running attempts by last progress, for the sweep that marks them lost.
CREATE INDEX IF NOT EXISTS idx_rightsizing_scan_attempts_running ON public.rightsizing_scan_attempts (progress_at) WHERE outcome = 'running';
