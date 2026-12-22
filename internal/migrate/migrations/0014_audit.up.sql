-- 0014_audit: tamper-evident audit chain.
--
-- Every row links to its predecessor through prev_hash; entry_hash is the
-- lowercase hex SHA-256 of prev_hash || 0x00 || canonical_json (see
-- internal/audit for the hash contract). actor_user_id and workspace_id
-- deliberately carry no FK: the audit trail must outlive the tenants it
-- references. created_at is DB-generated and is not part of the hash.
-- This slice adds no HMAC, retention, partitioning, action CHECK, or
-- read-path indexes; the primary key on id is the only index.
CREATE TABLE audit (
  id             bigserial PRIMARY KEY,
  actor_user_id  text,
  action         text NOT NULL,
  resource_type  text NOT NULL,
  resource_id    text NOT NULL,
  workspace_id   text,
  payload        jsonb NOT NULL DEFAULT '{}'::jsonb,
  prev_hash      text NOT NULL,
  entry_hash     text NOT NULL,
  created_at     timestamptz NOT NULL DEFAULT now()
);