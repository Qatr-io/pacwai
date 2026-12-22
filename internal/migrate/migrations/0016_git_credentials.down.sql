-- 0016_git_credentials: reverse the git credentials slice.
-- Links and override blobs are intentionally destroyed with the table (there
-- is no restore path, same stance as 0014). Repo rows survive: dropping the
-- two columns keeps every existing repo, and the legacy
-- project.repo_url/repo_provider values are never touched, so the pre-0016
-- write shape keeps working and the up migration re-applies cleanly (existing
-- rows receive the 0016 defaults again).

DROP TABLE IF EXISTS project_repo;

ALTER TABLE repo DROP CONSTRAINT IF EXISTS ck_repo_token_access;
ALTER TABLE repo DROP CONSTRAINT IF EXISTS ck_repo_stage_permissions_object;
ALTER TABLE repo DROP COLUMN IF EXISTS token_access;
ALTER TABLE repo DROP COLUMN IF EXISTS stage_permissions;