-- Idempotency-Key of POST /v1/episodes (FR-2). The key is scoped to the
-- subject of the body, so two subjects of a tenant never share one and the
-- purge finds the rows by subject_id (ADR-0007, decision 10). The row keeps
-- the identifiers the write returned, not the HTTP response, and is written
-- in the transaction that stores the episodes.
CREATE TABLE idempotency_keys (
    tenant_id    uuid NOT NULL,
    subject_id   text NOT NULL,
    key          text NOT NULL CHECK (octet_length(key) BETWEEN 1 AND 256),
    request_hash bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    episode_ids  uuid[] NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, subject_id, key),
    FOREIGN KEY (tenant_id, subject_id) REFERENCES subjects (tenant_id, id)
);

-- The daily cleanup of T-016 deletes by age, one tenant at a time under
-- row level security.
CREATE INDEX idempotency_keys_created_at ON idempotency_keys (tenant_id, created_at);

ALTER TABLE idempotency_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE idempotency_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON idempotency_keys
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

-- UPDATE reuses a key whose 24 hours are over before the daily cleanup
-- deletes it (T-016).
GRANT SELECT, INSERT, UPDATE ON idempotency_keys TO mnemo_app;
