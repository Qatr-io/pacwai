-- 0016_git_credentials: workspace repo credentials + project repo links.
-- repo.token_access declares the capability of the inherited workspace token
-- (read|read_write); it is not a check of the real PAT scope and does not cap
-- project overrides. repo.stage_permissions is the workspace stage policy
-- {stage: "read"|"read_write"}; an absent stage means denied. The DB only
-- enforces the value domain and the object shape — stage keys, values and
-- caps are validated by the domain on write. project.repo_url/repo_provider
-- are deliberately untouched: legacy display fields, never a resolution
-- source, so no backfill happens here.

ALTER TABLE repo
  ADD COLUMN token_access text NOT NULL DEFAULT 'read',
  ADD COLUMN stage_permissions jsonb NOT NULL DEFAULT '{}'::jsonb;

ALTER TABLE repo
  ADD CONSTRAINT ck_repo_token_access
    CHECK (token_access IN ('read','read_write')),
  ADD CONSTRAINT ck_repo_stage_permissions_object
    CHECK (jsonb_typeof(stage_permissions) = 'object');

CREATE TABLE project_repo (
  project_id      text NOT NULL REFERENCES project(id) ON DELETE CASCADE,
  -- NO ACTION DEFERRABLE INITIALLY DEFERRED: the FK check is postponed to
  -- COMMIT, after all deletes in the transaction have settled. A direct
  -- DeleteRepo on a linked repo still fails — with SQLSTATE 23503 at commit,
  -- which the app maps to 409 — while delete→unlink→commit (atomic reorder)
  -- and project/workspace cascades are safe: the links are gone by the time
  -- the deferred check runs.
  repo_id         text NOT NULL REFERENCES repo(id) ON DELETE NO ACTION DEFERRABLE INITIALLY DEFERRED,
  -- both NULL = inherit the workspace token; both set = project override.
  -- Cross-workspace linkage (project.workspace_id = repo.workspace_id) is a
  -- cross-table invariant the FKs cannot express; the domain enforces it.
  token_encrypted bytea,
  token_access    text,
  created_at      timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (project_id, repo_id),
  CONSTRAINT ck_project_repo_token_access
    CHECK (token_access IS NULL OR token_access IN ('read','read_write')),
  CONSTRAINT ck_project_repo_token_pair
    CHECK ((token_encrypted IS NULL) = (token_access IS NULL))
);
-- The composite PK serves (project_id, repo_id) and project-prefixed reads;
-- repo_id alone needs an index for the linked-repo delete check and per-repo
-- link listings from workspace settings.
CREATE INDEX ix_project_repo_repo ON project_repo(repo_id);