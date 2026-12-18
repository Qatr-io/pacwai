-- 0003: model providers — AI gateway endpoint configuration (M2 S1).
-- workspace_id NULL = instance-level (same scoping pattern as
-- policy_definition); the API key is stored AES-256-GCM encrypted and is
-- never returned after creation/rotation.
CREATE TABLE model_provider (
  id                text PRIMARY KEY,
  workspace_id      text REFERENCES workspace(id) ON DELETE CASCADE,  -- NULL = instance-level
  name              text NOT NULL,
  slug              text NOT NULL,
  is_default        bool NOT NULL DEFAULT false,
  base_url          text NOT NULL,
  api_key_encrypted bytea NOT NULL,
  created_by        text REFERENCES users(id) ON DELETE SET NULL,
  created_at        timestamptz NOT NULL DEFAULT now(),
  -- NULLS NOT DISTINCT: instance-level providers (workspace_id NULL) must
  -- have globally unique slugs, like workspace-level ones.
  UNIQUE NULLS NOT DISTINCT (workspace_id, slug)
);
-- at most one default per scope (instance or workspace)
CREATE UNIQUE INDEX ux_model_provider_default ON model_provider (workspace_id)
  WHERE is_default AND workspace_id IS NOT NULL;
-- Expression index: a plain (workspace_id) index would see only NULLs here
-- and enforce nothing; COALESCE collapses them to one comparable value.
CREATE UNIQUE INDEX ux_model_provider_default_instance ON model_provider (COALESCE(workspace_id, ''))
  WHERE is_default AND workspace_id IS NULL;
