-- Consumption of the models (FR-23): one row per call, written by the call's
-- own transaction under the tenant it was made for. subject_id has no
-- foreign key: the purge (T-028) deletes the rows by that column, and a
-- call may serve no single subject.
CREATE TABLE usage_events (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id     uuid NOT NULL REFERENCES tenants (id),
    subject_id    text,
    operation     text NOT NULL,
    provider      text NOT NULL,
    model         text NOT NULL,
    input_tokens  int NOT NULL CHECK (input_tokens >= 0),
    output_tokens int NOT NULL CHECK (output_tokens >= 0),
    duration_ms   int NOT NULL CHECK (duration_ms >= 0),
    job_id        uuid,
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- GET /v1/usage and the daily extraction quota read a tenant's rows by time.
CREATE INDEX usage_events_created_at ON usage_events (tenant_id, created_at);

ALTER TABLE usage_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE usage_events FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON usage_events
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

GRANT SELECT, INSERT ON usage_events TO mnemo_app;

-- Settings of the instance, not of a tenant: the embedding model the stored
-- vectors come from (ADR-0006, decision 4). A value is written once and
-- never changed by the service.
CREATE TABLE instance_settings (
    key   text PRIMARY KEY,
    value text NOT NULL
);

GRANT SELECT, INSERT ON instance_settings TO mnemo_app;

-- The daily cleanup is the only reader of this index, and it reads every
-- tenant's jobs, so it does not start with tenant_id.
CREATE INDEX jobs_finished_at ON jobs (finished_at) WHERE finished_at IS NOT NULL;

-- The daily cleanup (ADR-0007, decision 2): ended jobs after 30 days, except
-- failed extract jobs, which only the purge removes; idempotency keys after
-- 24 hours; usage events after 180 days. Its thresholds are fixed here and
-- it takes no parameter, so a caller cannot widen what it deletes.
CREATE FUNCTION mnemo_cleanup()
RETURNS TABLE (jobs_deleted bigint, keys_deleted bigint, usage_deleted bigint)
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    WITH j AS (
        DELETE FROM public.jobs
        WHERE finished_at < now() - interval '30 days'
          AND status IN ('done', 'failed', 'cancelled')
          AND NOT (kind = 'extract' AND status = 'failed')
        RETURNING 1
    ), k AS (
        DELETE FROM public.idempotency_keys
        WHERE created_at < now() - interval '24 hours'
        RETURNING 1
    ), u AS (
        DELETE FROM public.usage_events
        WHERE created_at < now() - interval '180 days'
        RETURNING 1
    )
    SELECT (SELECT count(*) FROM j), (SELECT count(*) FROM k), (SELECT count(*) FROM u);
$$;

REVOKE ALL ON FUNCTION mnemo_cleanup() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION mnemo_cleanup() TO mnemo_app;

-- The saturation of the queue for /metrics (ADR-0005), which no tenant's
-- scope can count: only two numbers over every tenant, never a row. A job
-- waiting for its retry or postponed by its tenant's quota counts as queued
-- but not as waiting; the age is that of the ready job that has waited
-- longest.
CREATE FUNCTION mnemo_queue_stats()
RETURNS TABLE (queued bigint, oldest_wait_seconds double precision)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT count(*),
           coalesce(extract(epoch FROM now() - min(run_after) FILTER (WHERE run_after <= now())), 0)::double precision
    FROM public.jobs
    WHERE status = 'queued';
$$;

REVOKE ALL ON FUNCTION mnemo_queue_stats() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION mnemo_queue_stats() TO mnemo_app;
