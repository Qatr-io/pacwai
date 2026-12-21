-- 0013_hierarchical_providers: local AI provider definitions at four scopes.
-- All scope columns NULL means instance. At most one scope column is set;
-- project/user ownership cascades so deleting a tenant cannot leave an
-- orphaned provider or credential override.
ALTER TABLE model_provider
  ADD COLUMN project_id text REFERENCES project(id) ON DELETE CASCADE,
  ADD COLUMN owner_user_id text REFERENCES users(id) ON DELETE CASCADE,
  ADD COLUMN provider_type text NOT NULL DEFAULT 'other'
    CHECK (provider_type IN ('anthropic', 'openai', 'openai_compatible', 'other')),
  ALTER COLUMN api_key_encrypted DROP NOT NULL;

ALTER TABLE model_provider
  ADD CONSTRAINT ck_model_provider_scope
    CHECK (num_nonnulls(workspace_id, project_id, owner_user_id) <= 1);

-- Slugs are local to a scope. NULLS NOT DISTINCT keeps instance rows unique.
ALTER TABLE model_provider
  DROP CONSTRAINT IF EXISTS model_provider_workspace_id_slug_key;
ALTER TABLE model_provider
  ADD CONSTRAINT model_provider_scope_slug_key
  UNIQUE NULLS NOT DISTINCT (workspace_id, project_id, owner_user_id, slug);

-- Replace the two old default indexes with one partial unique index per
-- scope. COALESCE is intentional for the instance index: a plain NULL column
-- would not provide a comparable key for the instance scope.
DROP INDEX IF EXISTS ux_model_provider_default;
DROP INDEX IF EXISTS ux_model_provider_default_instance;
CREATE UNIQUE INDEX ux_model_provider_default_instance ON model_provider (COALESCE(workspace_id, ''))
  WHERE is_default AND workspace_id IS NULL AND project_id IS NULL AND owner_user_id IS NULL;
CREATE UNIQUE INDEX ux_model_provider_default_workspace ON model_provider (workspace_id)
  WHERE is_default AND workspace_id IS NOT NULL AND project_id IS NULL AND owner_user_id IS NULL;
CREATE UNIQUE INDEX ux_model_provider_default_project ON model_provider (project_id)
  WHERE is_default AND project_id IS NOT NULL AND workspace_id IS NULL AND owner_user_id IS NULL;
CREATE UNIQUE INDEX ux_model_provider_default_user ON model_provider (owner_user_id)
  WHERE is_default AND owner_user_id IS NOT NULL AND workspace_id IS NULL AND project_id IS NULL;

CREATE INDEX ix_model_provider_project ON model_provider(project_id);
CREATE INDEX ix_model_provider_owner ON model_provider(owner_user_id);

-- A key override is bound to one provider definition and one scope. It has no
-- name/base_url: a credential can therefore never be sent to an endpoint
-- chosen by a lower-scope administrator. Exactly one of the encrypted key and
-- cleared flag is set. NULL scope columns mean an instance-scope override.
CREATE TABLE model_provider_key_override (
  provider_id      text NOT NULL REFERENCES model_provider(id) ON DELETE CASCADE,
  workspace_id     text REFERENCES workspace(id) ON DELETE CASCADE,
  project_id       text REFERENCES project(id) ON DELETE CASCADE,
  owner_user_id    text REFERENCES users(id) ON DELETE CASCADE,
  api_key_encrypted bytea,
  cleared          bool NOT NULL DEFAULT false,
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now(),
  CHECK (num_nonnulls(workspace_id, project_id, owner_user_id) <= 1),
  CHECK ((api_key_encrypted IS NOT NULL)::int + cleared::int = 1),
  UNIQUE NULLS NOT DISTINCT (provider_id, workspace_id, project_id, owner_user_id)
);

-- The unique constraint's leading provider_id column already indexes the
-- effective-list lookup and provider cascade. Index the other FKs for their
-- ON DELETE CASCADE checks.
CREATE INDEX ix_model_provider_key_override_workspace
  ON model_provider_key_override(workspace_id);
CREATE INDEX ix_model_provider_key_override_project
  ON model_provider_key_override(project_id);
CREATE INDEX ix_model_provider_key_override_owner
  ON model_provider_key_override(owner_user_id);
