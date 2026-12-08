-- Credentials (ADR-0003). Only the SHA-256 of the key is kept; prefix is the
-- 8 characters after "mnemo_", which name the key in logs without exposing it.
-- key_hash is looked up without a tenant, so its index cannot start with
-- tenant_id (ADR-0007, decision 2).
CREATE TABLE api_keys (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  uuid NOT NULL REFERENCES tenants (id),
    key_hash   bytea NOT NULL UNIQUE CHECK (octet_length(key_hash) = 32),
    prefix     text NOT NULL,
    scopes     text[] NOT NULL CHECK (cardinality(scopes) > 0 AND scopes <@ ARRAY['read', 'write', 'admin']),
    subject_id text,
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz
);

-- Row level security on every table with tenant_id, forced as ADR-0003 asks
-- (mnemo_admin, the owner, has BYPASSRLS). Without app.tenant_id,
-- current_setting or the uuid cast raises an error, so a statement outside
-- WithScope fails instead of reading every tenant.
ALTER TABLE subjects ENABLE ROW LEVEL SECURITY;
ALTER TABLE subjects FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON subjects
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

ALTER TABLE episodes ENABLE ROW LEVEL SECURITY;
ALTER TABLE episodes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON episodes
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

ALTER TABLE facts ENABLE ROW LEVEL SECURITY;
ALTER TABLE facts FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON facts
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

ALTER TABLE fact_sources ENABLE ROW LEVEL SECURITY;
ALTER TABLE fact_sources FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON fact_sources
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

ALTER TABLE api_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE api_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON api_keys
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

-- The service reads tenants.fts_config and nothing else of tenants: it sees
-- its own tenant only, so it cannot list the others.
ALTER TABLE tenants ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenants FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenants FOR SELECT
    USING (id = current_setting('app.tenant_id')::uuid);

-- Episodes are immutable, and nothing of the service updates or deletes
-- them yet; the purge grants DELETE when it needs it (T-028).
REVOKE UPDATE, DELETE ON episodes FROM mnemo_app;

-- Full text indexes start with tenant_id, as every index does (ADR-0003);
-- btree_gin lets a GIN index hold the uuid column. It is a trusted
-- extension, so the database owner creates it.
CREATE EXTENSION IF NOT EXISTS btree_gin;
DROP INDEX episodes_fts;
CREATE INDEX episodes_fts ON episodes USING gin (tenant_id, fts);
DROP INDEX facts_fts;
CREATE INDEX facts_fts ON facts USING gin (tenant_id, fts);

-- The only way mnemo_app reads a credential: the tenant is unknown until
-- the key is found. It runs as mnemo_admin, which bypasses row level
-- security, so it takes no tenant, returns no hash, names its table with the
-- schema and fixes search_path (ADR-0007, decision 2).
CREATE FUNCTION mnemo_lookup_api_key(p_key_hash bytea)
RETURNS TABLE (tenant_id uuid, key_id uuid, scopes text[], subject_id text)
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT k.tenant_id, k.id, k.scopes, k.subject_id
    FROM public.api_keys AS k
    WHERE k.key_hash = p_key_hash AND k.revoked_at IS NULL
$$;

REVOKE ALL ON FUNCTION mnemo_lookup_api_key(bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION mnemo_lookup_api_key(bytea) TO mnemo_app;
