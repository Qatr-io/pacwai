-- 0019_remove_legacy_provider_secret: restore the historical Git/provider
-- value domain only. This SQL is manual because migrate.Run does not execute
-- down migrations; a manual rollback must also remove the schema_migrations
-- row for version 19. Provider credentials deleted by the up migration are
-- irreversible and are not restored.
ALTER TABLE user_secret
  DROP CONSTRAINT IF EXISTS user_secret_kind_check,
  ADD CONSTRAINT user_secret_kind_check CHECK (kind IN ('git','provider'));