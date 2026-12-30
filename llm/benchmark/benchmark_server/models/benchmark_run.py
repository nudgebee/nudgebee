"""SQLAlchemy models for benchmark runs and test results."""

from sqlalchemy import (
    Boolean,
    Column,
    DateTime,
    Float,
    ForeignKey,
    Index,
    Integer,
    String,
    Text,
    func,
    text,
)
from sqlalchemy.dialects.postgresql import JSONB
from sqlalchemy.orm import DeclarativeBase, relationship


class Base(DeclarativeBase):
    pass


class BenchmarkRun(Base):
    __tablename__ = "llm_benchmark_runs"

    run_id = Column(String(12), primary_key=True)
    agent = Column(String(64), nullable=False, index=True)
    state = Column(String(20), nullable=False, default="running", index=True)
    phase = Column(String(40), nullable=False, default="initializing")

    # Who triggered it
    user_id = Column(String(64), nullable=True)
    account_id = Column(String(64), nullable=True)
    tenant_id = Column(String(64), nullable=True)

    # LLM config
    tool_config = Column(String(64), nullable=True)
    # Per-request K8s orchestrator mode forwarded to the llm-server chat
    # config (e.g. "native" selects the kubectl-first k8s_orchestrator_native
    # variant). Persisted so rerun/restart honour it. Renamed from
    # log_provider_override — the old field carried "k8s" to pin the log
    # backend, superseded by the mode signal that now selects the whole
    # orchestrator variant. See _apply_migrations for the DB rename.
    k8s_orchestrator_mode = Column(String(32), nullable=True)

    # Which configured LLM slot every call in the run resolves through, as
    # {layer}:{scope}[:{name}] (env:global, db:<uuid>:tier:summary, ...). Pins
    # endpoint/api-key/region so two runs are comparable rather than drifting
    # with whatever the resolver's layered walk picks up.
    llm_config_source = Column(String(128), nullable=True)
    # Blanket model for the run. Mutually exclusive with llm_tier_models below,
    # same rule the conversation row enforces.
    llm_provider = Column(String(64), nullable=True)
    llm_model_name = Column(String(128), nullable=True)
    # Per-tier picks: {"reasoning": {"provider", "model", "llm_config_source"}}.
    # Lets a run pin only the tier under test and leave the rest on defaults.
    llm_tier_models = Column(JSONB, nullable=True)

    # Timestamps
    created_at = Column(DateTime, server_default=func.now(), nullable=False)
    updated_at = Column(
        DateTime, server_default=func.now(), onupdate=func.now(), nullable=False
    )
    started_at = Column(DateTime, nullable=True)
    completed_at = Column(DateTime, nullable=True)
    duration_seconds = Column(Float, default=0.0)

    # Progress
    progress_current = Column(Integer, default=0)
    progress_total = Column(Integer, default=0)
    current_query = Column(String(200), default="")

    # Run config (stored for rerun)
    max_tests = Column(Integer, nullable=True)
    test_indices = Column(String(200), nullable=True)
    test_filter = Column(String(200), nullable=True)
    tag_filter = Column(String(200), nullable=True)
    parallel_workers = Column(Integer, nullable=True)
    run_name = Column(String(100), nullable=True)
    cc_emails = Column(JSONB, nullable=True)

    # Structured data
    errors = Column(JSONB, default=list)
    report_json = Column(JSONB, nullable=True)

    # Which server process is executing the run, and when it last said so.
    # A run whose owner stopped heartbeating was orphaned by a restart and is
    # resumed by another process (run_manager.resume_orphaned_runs).
    owner_id = Column(String(128), nullable=True)
    heartbeat_at = Column(DateTime, nullable=True)
    auto_resume_count = Column(Integer, nullable=True, default=0)

    # Caller-supplied key so a retried POST /run returns the existing run.
    idempotency_key = Column(String(128), nullable=True)

    # Started by the service key (a workflow): nobody can answer the agent's
    # questions, so the orchestrator skips them instead of waiting forever.
    unattended = Column(Boolean, nullable=True, default=False)

    __table_args__ = (
        Index(
            "uq_llm_benchmark_runs_tenant_idempotency",
            "tenant_id",
            "idempotency_key",
            unique=True,
            postgresql_where=text("idempotency_key IS NOT NULL"),
        ),
    )

    # Relationship
    test_results = relationship(
        "BenchmarkTestResult",
        back_populates="run",
        cascade="all, delete-orphan",
        order_by="BenchmarkTestResult.test_index",
    )


class BenchmarkTestResult(Base):
    __tablename__ = "llm_benchmark_test_results"

    id = Column(Integer, primary_key=True, autoincrement=True)
    run_id = Column(
        String(12),
        ForeignKey("llm_benchmark_runs.run_id", ondelete="CASCADE"),
        nullable=False,
        index=True,
    )
    test_id = Column(String(128), nullable=False)
    test_index = Column(Integer, nullable=False)
    status = Column(String(20), nullable=False, default="pending")
    # Minimal context the reconciler needs to run this test's per-test teardown
    # (after_test) when IT finalizes the test — the orchestrator worker skips
    # teardown for handed-off non-terminal tests, so the reconciler owns it.
    # Shape: {"after_test": str, "__path__": str, "__id__": str,
    #         "teardown_timeout": int|None}. Null when there's no after_test.
    teardown_ctx = Column(JSONB, nullable=True)

    # Query & answers
    query = Column(Text, nullable=True)
    expected_answer = Column(Text, nullable=True)
    actual_answer = Column(Text, nullable=True)

    # LLM conversation references (for re-evaluation)
    conversation_id = Column(
        String(128), nullable=True
    )  # DB conversation UUID (planner, tools)
    polling_conversation_id = Column(
        String(128), nullable=True
    )  # LLM session_id (token usage metrics API)

    # Scores
    answer_similarity = Column(Float, default=0.0)
    answer_relevancy = Column(Float, default=0.0)
    planner_relevancy = Column(Float, default=0.0)
    score_reason = Column(
        Text, nullable=True
    )  # LLM judge feedback for answer_relevancy
    execution_trace = Column(Text, nullable=True)  # Full plan + agent/tool call trace

    # Verdict: an independent LLM judge's qualitative verdict on whether the
    # agent actually solved the task (passed / partially_correct / failed),
    # separate from the numeric Sim/Rel/Plan scores above. NULL means not yet
    # judged, or skipped for lack of evidence (see verdict_judge.should_skip_verdict).
    verdict_status = Column(String(20), nullable=True)
    verdict_result = Column(
        JSONB, nullable=True
    )  # full structured verdict, see verdict_judge.VerdictOutput
    # Set only when the judge itself errored (crashed / returned unparseable
    # output) — distinct from a real "failed" verdict, which lands in
    # verdict_status instead.
    verdict_error = Column(Text, nullable=True)

    # Performance
    duration_seconds = Column(Float, default=0.0)
    # Time the agent sat parked on followups waiting for a human answer, already
    # excluded from duration_seconds. Nullable with no default on purpose: a real
    # 0.0 means "asked nobody", while NULL means "recorded before this column
    # existed" — a DEFAULT would make every historical row claim it never waited.
    followup_wait_seconds = Column(Float, nullable=True)
    setup_duration = Column(Float, default=0.0)  # before_test time
    llm_duration = Column(Float, default=0.0)  # LLM call + eval time
    teardown_duration = Column(Float, default=0.0)  # after_test time
    cost = Column(Float, default=0.0)
    total_tokens = Column(Integer, default=0)
    input_tokens = Column(Integer, default=0)
    output_tokens = Column(Integer, default=0)
    cache_read_tokens = Column(Integer, default=0)

    # Tool usage
    tool_calls_total = Column(Integer, default=0)
    tool_calls_successful = Column(Integer, default=0)
    tool_names = Column(JSONB, default=list)

    # Model info (from token metrics) — stored as JSON arrays
    model_names = Column(JSONB, default=list)
    model_providers = Column(JSONB, default=list)

    # Metadata
    tags = Column(JSONB, default=list)
    error_message = Column(Text, nullable=True)
    error_category = Column(String(30), nullable=True)
    followup_request = Column(JSONB, nullable=True)  # followup data when status=waiting
    # Pre-authored answer for a followup the agent may ask (from the fixture's
    # ``followup_response``). Used by the auto-followup resolver to answer
    # clarification / write-approval questions unattended so the test completes.
    expected_followup = Column(JSONB, nullable=True)
    created_at = Column(DateTime, server_default=func.now(), nullable=False)
    # Auto-bumped by SQLAlchemy on every UPDATE. Used by the abandoned-
    # followup sweeper to decide which waiting tests have gone stale —
    # ``created_at`` wouldn't work because rows are upserted across
    # followup rounds and we need the last-activity stamp, not first-seen.
    updated_at = Column(
        DateTime,
        server_default=func.now(),
        onupdate=func.now(),
        nullable=False,
    )

    # Relationship
    run = relationship("BenchmarkRun", back_populates="test_results")


class BenchmarkInfraState(Base):
    """Tracks infrastructure deployment state per agent.

    Persists across server restarts so the dashboard knows
    whether infra is deployed after a reboot.
    """

    __tablename__ = "llm_benchmark_infra_state"

    agent = Column(String(64), primary_key=True)
    status = Column(String(20), nullable=False, default="unknown")
    started_at = Column(DateTime, nullable=True)
    finished_at = Column(DateTime, nullable=True)
    error = Column(Text, nullable=True)
    output = Column(Text, nullable=True)  # stdout from deploy/nuke script

    # Deploy params (so UI can show what was used and pre-fill for re-deploy)
    test_indices = Column(String(200), nullable=True)
    max_tests = Column(Integer, nullable=True)
    tag_filter = Column(String(200), nullable=True)
    scenarios = Column(JSONB, nullable=True)  # list of scenario IDs deployed

    updated_at = Column(
        DateTime, server_default=func.now(), onupdate=func.now(), nullable=False
    )


class MagicLinkToken(Base):
    """One-shot magic-link tokens, shared across uvicorn workers.

    Previously the token store lived in a per-process dict which only
    worked with ``UVICORN_WORKERS=1`` — an operator or the AutoOptimize
    scaler bumping workers silently broke ~50% of logins (the worker that
    handled the click didn't have the dict entry from the worker that
    minted it). Persisting to Postgres removes the worker-affinity trap.

    Tokens are consumed via ``DELETE ... RETURNING`` for atomic one-shot
    semantics — no window where the same token can be redeemed twice
    across concurrent workers.
    """

    __tablename__ = "benchmark_magic_link_tokens"

    token = Column(String(64), primary_key=True)
    email = Column(String(320), nullable=False)  # RFC 5321 max local+@+domain
    # Naive UTC to stay consistent with the rest of this schema
    # (BenchmarkRun / BenchmarkTestResult all use naive DateTime). Python
    # callers strip tzinfo before inserting, and SQL comparisons use
    # `NOW() AT TIME ZONE 'utc'` so the check is independent of the
    # Postgres session timezone.
    expires_at = Column(DateTime, nullable=False, index=True)
    created_at = Column(DateTime, server_default=func.now(), nullable=False)


class EmailLoginCooldown(Base):
    """Per-email throttle for the unauthenticated /auth/email-login endpoint,
    shared across uvicorn workers.

    Same rationale as MagicLinkToken — the previous in-process dict was
    per-worker, so N workers → up to N sends per cooldown window instead
    of one. Postgres row keyed by (normalised) email closes that.
    """

    __tablename__ = "benchmark_email_login_cooldown"

    email = Column(String(320), primary_key=True)
    # Naive UTC — see MagicLinkToken above for rationale.
    last_sent_at = Column(DateTime, nullable=False)
