-- 0013_hierarchical_providers: reverse the four-scope provider model.
-- Check first: a failed downgrade must not leave a partially reversed schema.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM model_provider WHERE api_key_encrypted IS NULL) THEN
    RAISE EXCEPTION '0013 down: delete or assign keys to keyless model_provider rows first';
  END IF;
  IF EXISTS (SELECT 1 FROM model_provider WHERE project_id IS NOT NULL OR owner_user_id IS NOT NULL) THEN
    RAISE EXCEPTION '0013 down: re-scope or delete project/user providers first';
  END IF;
  IF EXISTS (SELECT 1 FROM model_provider_key_override) THEN
    RAISE EXCEPTION '0013 down: delete key overrides first';
  END IF;
END $$;

-- Overrides are intentionally removed with the table. Keyless definitions
-- make the old NOT NULL schema impossible to restore, and project/user rows
-- would otherwise become instance-wide rows when their scope columns are
-- dropped. The guards above fail loudly before any DDL rather than silently
-- dropping data or pretending the downgrade is lossless.
DROP TABLE IF EXISTS model_provider_key_override;

DROP INDEX IF EXISTS ux_model_provider_default_instance;
DROP INDEX IF EXISTS ux_model_provider_default_workspace;
DROP INDEX IF EXISTS ux_model_provider_default_project;
DROP INDEX IF EXISTS ux_model_provider_default_user;
DROP INDEX IF EXISTS ix_model_provider_project;
DROP INDEX IF EXISTS ix_model_provider_owner;

ALTER TABLE model_provider DROP CONSTRAINT IF EXISTS ck_model_provider_scope;
ALTER TABLE model_provider DROP CONSTRAINT IF EXISTS model_provider_scope_slug_key;

ALTER TABLE model_provider ALTER COLUMN api_key_encrypted SET NOT NULL;
ALTER TABLE model_provider DROP COLUMN provider_type;
ALTER TABLE model_provider DROP COLUMN project_id;
ALTER TABLE model_provider DROP COLUMN owner_user_id;

ALTER TABLE model_provider
  ADD CONSTRAINT model_provider_workspace_id_slug_key
  UNIQUE NULLS NOT DISTINCT (workspace_id, slug);
CREATE UNIQUE INDEX ux_model_provider_default ON model_provider (workspace_id)
  WHERE is_default AND workspace_id IS NOT NULL;
CREATE UNIQUE INDEX ux_model_provider_default_instance ON model_provider (COALESCE(workspace_id, ''))
  WHERE is_default AND workspace_id IS NULL;
