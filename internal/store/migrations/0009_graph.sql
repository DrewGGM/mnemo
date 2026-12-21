-- The graph source of recall (T-022) looks facts up by their subject and by
-- their object entity, and the timeline (T-020) and the neighbours of a
-- candidate (T-019) by their subject entity. Entity matching scans the entities of one subject, which the
-- unique index (tenant_id, subject_id, name_norm) bounds, so it has no
-- trigram index: open-questions §3, row T-022.
CREATE INDEX facts_subject_entity ON facts (tenant_id, subject_entity_id);
CREATE INDEX facts_object_entity ON facts (tenant_id, object_entity_id);
