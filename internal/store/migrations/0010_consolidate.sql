-- Consolidation (T-026) replaces the episodes of an old session by one
-- summary episode and deletes them, in the transaction that points their
-- fact_sources rows to the summary. 0003_tenancy.sql revoked DELETE on
-- episodes until a task needed it; UPDATE stays revoked, episodes are
-- immutable.
GRANT DELETE ON episodes TO mnemo_app;

-- Deleting an episode runs the ON DELETE SET NULL of fact_sources.episode_id,
-- whose query looks rows up by episode_id alone, across tenants: an index
-- that starts with tenant_id would not serve it, and without one every
-- deleted episode scans the whole table (open-questions §3, row T-026).
-- The consolidation looks the sources of its episodes up by it too.
CREATE INDEX fact_sources_episode ON fact_sources (episode_id);
