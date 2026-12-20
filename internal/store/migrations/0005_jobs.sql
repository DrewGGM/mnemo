-- Job queue (ADR-0005). A write queues the extraction of its episodes in the
-- transaction that stores them, and the worker of the same process runs it.
-- dedupe_key is unique per subject, because session_id is unique only within
-- a subject, and an extract job carries session_id in payload (ADR-0007,
-- decision 4).
CREATE TABLE jobs (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL,
    subject_id  text NOT NULL,
    kind        text NOT NULL CHECK (kind IN ('extract', 'embed', 'consolidate', 'forget', 'purge')),
    dedupe_key  text NOT NULL,
    payload     jsonb NOT NULL,
    status      text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'done', 'failed', 'cancelled')),
    attempts    int NOT NULL DEFAULT 0,
    run_after   timestamptz NOT NULL DEFAULT now(),
    locked_at   timestamptz,
    error       text,
    result      jsonb,
    created_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    UNIQUE (tenant_id, subject_id, kind, dedupe_key),
    FOREIGN KEY (tenant_id, subject_id) REFERENCES subjects (tenant_id, id)
);

-- The claim looks for ready jobs and for each tenant's last claim.
CREATE INDEX jobs_ready ON jobs (tenant_id, run_after) WHERE status IN ('queued', 'running');
CREATE INDEX jobs_last_claim ON jobs (tenant_id, locked_at);

ALTER TABLE jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE jobs FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON jobs
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

-- The service queues jobs and changes their state, but not what a job is
-- nor its claim: locked_at is mnemo_claim_job's alone. The daily cleanup
-- (T-016) and the purge (T-028) delete them.
GRANT SELECT, INSERT ON jobs TO mnemo_app;
GRANT UPDATE (status, attempts, run_after, error, result, finished_at) ON jobs TO mnemo_app;

-- An episode whose embedding failed is stored without it, and an embed job
-- fills it in later. Only that column: the rest of an episode is immutable.
GRANT UPDATE (embedding) ON episodes TO mnemo_app;

-- A repeated request with an Idempotency-Key answers the job of the first.
ALTER TABLE idempotency_keys ADD COLUMN job_id uuid;

-- The only way mnemo_app takes a job without knowing its tenant (ADR-0007,
-- decision 2). It runs as mnemo_admin, which bypasses row level security, so
-- it takes no parameter and its thresholds are fixed here: a running job
-- whose lease of 5 minutes ran out is ready again, and none runs more than 5
-- times. First it fails the running jobs whose lease ran out on their last
-- attempt; then it claims the oldest ready job of the tenant claimed least
-- recently. locked_at is never cleared, so max(locked_at) is a tenant's last
-- claim.
CREATE FUNCTION mnemo_claim_job()
RETURNS SETOF public.jobs
LANGUAGE sql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    UPDATE public.jobs
    SET status = 'failed', error = 'abandoned', finished_at = now()
    WHERE status = 'running' AND locked_at < now() - interval '5 minutes' AND attempts >= 5;

    UPDATE public.jobs AS q
    SET status = 'running', locked_at = now(), attempts = q.attempts + 1
    WHERE q.id = (
        SELECT j.id
        FROM public.jobs AS j
        JOIN (SELECT tenant_id, max(locked_at) AS last_claim FROM public.jobs GROUP BY tenant_id) AS t USING (tenant_id)
        WHERE j.attempts < 5
          AND ((j.status = 'queued' AND j.run_after <= now())
               OR (j.status = 'running' AND j.locked_at < now() - interval '5 minutes'))
        ORDER BY t.last_claim NULLS FIRST, j.tenant_id, j.run_after, j.created_at, j.id
        LIMIT 1
        FOR UPDATE OF j SKIP LOCKED
    )
    RETURNING q.*;
$$;

REVOKE ALL ON FUNCTION mnemo_claim_job() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION mnemo_claim_job() TO mnemo_app;
