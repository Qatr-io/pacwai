-- 0017_session_storage: reverse the additive persistent-storage slice.
-- The slice's own tables and columns are intentionally destroyed with the
-- reversal (no restore path — same stance as 0014/0016). The one
-- exception is data the restored CHECK could not represent: gitlab repos
-- would hard-fail the constraint re-add, so the down refuses them with an
-- actionable message instead of erroring obscurely (the 0013/0015 guard
-- pattern).

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM repo WHERE provider = 'gitlab') THEN
    RAISE EXCEPTION '0017 down: delete or reassign gitlab repos first';
  END IF;
END
$$;

ALTER TABLE repo DROP CONSTRAINT repo_provider_check;
ALTER TABLE repo
  ADD CONSTRAINT repo_provider_check
  CHECK (provider IN ('gitea','github'));

DROP TABLE IF EXISTS instance_setting;
DROP TABLE IF EXISTS session_storage_lease;

ALTER TABLE agent_session
  DROP COLUMN IF EXISTS persistent_storage,
  DROP COLUMN IF EXISTS storage_size;