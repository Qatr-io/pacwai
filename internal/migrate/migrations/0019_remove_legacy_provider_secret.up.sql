-- 0019_remove_legacy_provider_secret: remove the retired provider personal
-- credential. The encrypted blobs are deliberately deleted without being read
-- or decrypted. Git credentials are retained. If a recovery window is required,
-- export the encrypted rows with kind='provider' before applying 0019; the down
-- migration does not restore deleted rows.
-- Serialize with an old pod during a rolling upgrade: writes that began before
-- the lock are deleted; later writes wait and fail the Git-only CHECK.
LOCK TABLE user_secret IN ACCESS EXCLUSIVE MODE;

DELETE FROM user_secret
WHERE kind = 'provider';

ALTER TABLE user_secret
  DROP CONSTRAINT IF EXISTS user_secret_kind_check,
  ADD CONSTRAINT user_secret_kind_check CHECK (kind = 'git');