-- subject_entity_id and object_entity_id get their foreign keys to entities
-- in 0007_entities.sql, which creates that table (A-15, ADR-0007 decision 5).
CREATE TABLE facts (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id         uuid NOT NULL,
    subject_id        text NOT NULL,
    chain_id          uuid NOT NULL,
    subject_entity_id uuid,
    predicate         text NOT NULL,
    object_entity_id  uuid,
    object_value      text,
    statement         text NOT NULL CHECK (octet_length(statement) <= 2048),
    valid_from        timestamptz,
    valid_to          timestamptz,
    recorded_at       timestamptz NOT NULL DEFAULT now(),
    invalidated_at    timestamptz,
    superseded_by     uuid REFERENCES facts (id),
    status            text NOT NULL CHECK (status IN ('active', 'superseded', 'retracted', 'archived', 'quarantined')),
    trust             text NOT NULL CHECK (trust IN ('user', 'assistant', 'untrusted')),
    confidence        real NOT NULL,
    importance        real NOT NULL DEFAULT 0.5,
    access_count      int NOT NULL DEFAULT 0,
    last_accessed_at  timestamptz,
    last_confirmed_at timestamptz NOT NULL DEFAULT now(),
    embedding         vector(1024),
    fts               tsvector,
    CHECK (valid_to IS NULL OR valid_from IS NULL OR valid_to >= valid_from),
    FOREIGN KEY (tenant_id, subject_id) REFERENCES subjects (tenant_id, id)
);

-- Invariant I3 in the database: at most one active fact per chain.
CREATE UNIQUE INDEX facts_one_active_per_chain ON facts (tenant_id, chain_id) WHERE status = 'active';
CREATE INDEX facts_subject_status ON facts (tenant_id, subject_id, status);
CREATE INDEX facts_fts ON facts USING gin (fts);

-- The provenance snapshot (session_id, seq, occurred_at, role) is copied
-- from the episode on insert and never updated, so it outlives the episode:
-- episode_id turns null when the episode is deleted (ADR-0007, decision 4).
CREATE TABLE fact_sources (
    id          bigserial PRIMARY KEY,
    tenant_id   uuid NOT NULL,
    fact_id     uuid NOT NULL REFERENCES facts (id) ON DELETE CASCADE,
    episode_id  uuid REFERENCES episodes (id) ON DELETE SET NULL,
    session_id  text NOT NULL,
    seq         int NOT NULL,
    occurred_at timestamptz NOT NULL,
    role        text NOT NULL,
    UNIQUE (tenant_id, fact_id, session_id, seq)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON facts, fact_sources TO mnemo_app;
GRANT USAGE ON SEQUENCE fact_sources_id_seq TO mnemo_app;
