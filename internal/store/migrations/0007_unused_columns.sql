-- Closing M2: no code writes or reads these episode columns and no task of
-- the plan uses them; the context budget (T-024) estimates tokens from the
-- text itself.
ALTER TABLE episodes DROP COLUMN token_count, DROP COLUMN api_key_id;
