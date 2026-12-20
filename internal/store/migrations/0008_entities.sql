-- Entities a subject's facts talk about (FR-5). name is the first mention
-- as written; name_norm is extract.NormalizeName of it, the key under which
-- later mentions match, exactly or by trigram similarity within the subject
-- (docs/architecture.md §9). The extractor gives no kind, so the key has none.
-- No trigram index: matching scans one subject's entities through the
-- unique index, which starts with tenant_id like every index here.
CREATE TABLE entities (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  uuid NOT NULL,
    subject_id text NOT NULL,
    name       text NOT NULL,
    name_norm  text NOT NULL CHECK (name_norm <> ''),
    UNIQUE (tenant_id, subject_id, name_norm),
    FOREIGN KEY (tenant_id, subject_id) REFERENCES subjects (tenant_id, id)
);

ALTER TABLE entities ENABLE ROW LEVEL SECURITY;
ALTER TABLE entities FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON entities
    USING (tenant_id = current_setting('app.tenant_id')::uuid)
    WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);

GRANT SELECT, INSERT ON entities TO mnemo_app;

-- The foreign keys 0002_facts.sql left out (A-15, ADR-0007 decision 5).
-- Facts stored before this migration keep subject_entity_id null: their
-- subject was never recorded.
ALTER TABLE facts
    ADD FOREIGN KEY (subject_entity_id) REFERENCES entities (id),
    ADD FOREIGN KEY (object_entity_id) REFERENCES entities (id);
