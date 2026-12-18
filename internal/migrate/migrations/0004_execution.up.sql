-- 0004_execution: M2 execution tables — runs, run events, approvals, repos.
-- (design §3 M2; plan m2-plan S2)

CREATE TABLE run (
  id             text PRIMARY KEY,               -- run_
  seed_id        text NOT NULL REFERENCES seed(id) ON DELETE CASCADE,
  stage          text NOT NULL CHECK (stage IN ('ideate','plan','execute','review','merge')),
  attempt        int NOT NULL DEFAULT 1,
  status         text NOT NULL DEFAULT 'pending' CHECK (status IN
                   ('pending','preparing','running','awaiting_approval','succeeded','failed','stopped','timeout')),
  k8s_namespace  text,
  k8s_pod        text,
  model          text,
  agent_id       text REFERENCES agent(id) ON DELETE SET NULL,
  started_at     timestamptz,
  finished_at    timestamptz,
  output         jsonb,                          -- stage artefacts (plan, PR ref…)
  created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ix_run_seed ON run(seed_id);
-- scheduler polls pending runs; the timeout sweep filters by status.
CREATE INDEX ix_run_status ON run(status);

CREATE TABLE run_event (
  id         bigserial PRIMARY KEY,
  run_id     text NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  kind       text NOT NULL CHECK (kind IN
               ('log','artifact','approval_request','approval_decision','error','stage_output')),
  payload    jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
-- timeline reads are (run_id, id)-ordered; the PK prefix already gives
-- (id), so the composite index serves the run-scoped scan.
CREATE INDEX ix_run_event_run ON run_event(run_id, id);

CREATE TABLE approval (
  id             text PRIMARY KEY,               -- appr_
  run_id         text NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  stage          text NOT NULL CHECK (stage IN ('ideate','plan','execute','review','merge')),
  status         text NOT NULL DEFAULT 'pending' CHECK (status IN
                   ('pending','approved','declined','changes_requested','timeout')),
  -- requested_by is nullable on purpose (design §3 shows NOT NULL): runs
  -- created by routines/system have no human requester.
  requested_by   text REFERENCES users(id) ON DELETE SET NULL,
  decided_by     text REFERENCES users(id) ON DELETE SET NULL,
  justification  text,
  decision_note  text,
  decided_at     timestamptz,
  timeout_at     timestamptz NOT NULL
);
CREATE INDEX ix_approval_run ON approval(run_id);
-- timeout sweep: pending approvals past their deadline.
CREATE INDEX ix_approval_timeout ON approval(timeout_at) WHERE status = 'pending';

CREATE TABLE repo (
  id                text PRIMARY KEY,            -- rpo_
  workspace_id      text NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
  provider          text NOT NULL CHECK (provider IN ('gitea','github')),
  base_url          text NOT NULL,               -- Gitea instance / github.com
  owner             text NOT NULL,               -- org/owner of the repository
  name              text NOT NULL,
  secrets_encrypted bytea NOT NULL,              -- repo token, AES-256-GCM
  created_by        text REFERENCES users(id) ON DELETE SET NULL,
  created_at        timestamptz NOT NULL DEFAULT now()
);
-- Case-insensitive uniqueness: Gitea/GitHub treat owner/repo names
-- case-insensitively, so Acme/API and acme/api are the same repository —
-- storing both would make S7 delivery ambiguous.
CREATE UNIQUE INDEX ux_repo_unique ON repo (workspace_id, provider, lower(owner), lower(name));
CREATE INDEX ix_repo_workspace ON repo(workspace_id);