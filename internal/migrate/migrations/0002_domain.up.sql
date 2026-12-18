-- 0002_domain: SDLC domain (M1) — projects, agents, skills, policies, seeds, routines

-- workspace settings (M1: default policy definition; more in M2/M3)
ALTER TABLE workspace ADD COLUMN settings jsonb NOT NULL DEFAULT '{}'::jsonb;

CREATE TABLE project (
  id            text PRIMARY KEY,
  workspace_id  text NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
  team_id       text NOT NULL REFERENCES team(id) ON DELETE CASCADE,
  name          text NOT NULL,
  slug          text NOT NULL,
  repo_url      text,
  repo_provider text,
  visibility    text NOT NULL DEFAULT 'private' CHECK (visibility IN ('private','workspace')),
  created_by    text REFERENCES users(id) ON DELETE SET NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  -- team must belong to the same workspace (enforced in the service;
  -- a cross-table CHECK subquery is fragile under schema evolution)
  UNIQUE (workspace_id, slug)
);
CREATE INDEX ix_project_team ON project(team_id);

CREATE TABLE project_member (
  project_id text NOT NULL REFERENCES project(id) ON DELETE CASCADE,
  user_id    text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role       text NOT NULL CHECK (role IN ('maintainer','developer','viewer')),
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (project_id, user_id)
);
CREATE INDEX ix_project_member_user ON project_member(user_id);

CREATE TABLE agent (
  id              text PRIMARY KEY,
  workspace_id    text REFERENCES workspace(id) ON DELETE CASCADE,  -- NULL = personal
  name            text NOT NULL,
  description     text NOT NULL DEFAULT '',
  model           text NOT NULL,
  system_prompt   text NOT NULL DEFAULT '',
  tool_config     jsonb NOT NULL DEFAULT '{}'::jsonb,
  owner_user_id   text REFERENCES users(id) ON DELETE SET NULL,
  created_by      text REFERENCES users(id) ON DELETE SET NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  -- a personal agent (owner set) has no workspace, and vice versa
  CHECK (NOT (owner_user_id IS NOT NULL AND workspace_id IS NOT NULL))
);
CREATE INDEX ix_agent_workspace ON agent(workspace_id);
CREATE INDEX ix_agent_owner ON agent(owner_user_id);

-- workspace_id is a deliberate addition over the design sketch: skills are
-- per-workspace OR personal (owner_user_id), mirroring agents.
CREATE TABLE skill (
  id            text PRIMARY KEY,
  workspace_id  text REFERENCES workspace(id) ON DELETE CASCADE,  -- NULL = personal
  slug          text NOT NULL,
  name          text NOT NULL,
  description   text NOT NULL DEFAULT '',
  body_md       text NOT NULL,
  owner_user_id text REFERENCES users(id) ON DELETE SET NULL,
  archived_at   timestamptz,
  created_by    text REFERENCES users(id) ON DELETE SET NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  CHECK (NOT (owner_user_id IS NOT NULL AND workspace_id IS NOT NULL))
);
CREATE UNIQUE INDEX ux_skill_slug_active ON skill (slug) WHERE archived_at IS NULL;
CREATE INDEX ix_skill_workspace ON skill(workspace_id);
CREATE INDEX ix_skill_owner ON skill(owner_user_id);

CREATE TABLE agent_skill (
  agent_id  text NOT NULL REFERENCES agent(id) ON DELETE CASCADE,
  skill_id  text NOT NULL REFERENCES skill(id) ON DELETE CASCADE,
  PRIMARY KEY (agent_id, skill_id)
);

CREATE TABLE policy_definition (
  id           text PRIMARY KEY,
  workspace_id text REFERENCES workspace(id) ON DELETE CASCADE,  -- NULL = instance-level
  name         text NOT NULL,
  slug         text NOT NULL,
  is_default   bool NOT NULL DEFAULT false,
  created_by   text REFERENCES users(id) ON DELETE SET NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  -- NULLS NOT DISTINCT: instance-level defs (workspace_id NULL) must have
  -- globally unique slugs, like workspace-level ones.
  UNIQUE NULLS NOT DISTINCT (workspace_id, slug)
);
-- at most one default per scope (instance or workspace)
CREATE UNIQUE INDEX ux_policy_def_default ON policy_definition (workspace_id)
  WHERE is_default AND workspace_id IS NOT NULL;
-- Expression index: a plain (workspace_id) index would see only NULLs here
-- and enforce nothing; COALESCE collapses them to one comparable value.
CREATE UNIQUE INDEX ux_policy_def_default_instance ON policy_definition (COALESCE(workspace_id, ''))
  WHERE is_default AND workspace_id IS NULL;

CREATE TABLE policy (
  id                     text PRIMARY KEY,
  policy_definition_id   text NOT NULL REFERENCES policy_definition(id) ON DELETE CASCADE,
  project_id             text REFERENCES project(id) ON DELETE CASCADE,  -- NULL = bundle rules
  stage                  text NOT NULL CHECK (stage IN ('ideate','plan','execute','review','merge')),
  -- rules; NULL = inherit from the definition level
  agent_id               text REFERENCES agent(id) ON DELETE RESTRICT,
  enabled                bool,
  requires_approval      bool,
  min_approvers          int CHECK (min_approvers BETWEEN 1 AND 5),
  min_approver_role      text CHECK (min_approver_role IN ('maintainer','developer')),
  allow_auto_approve     bool,
  allow_self_approval    bool,
  max_attempts           int CHECK (max_attempts BETWEEN 1 AND 10),
  timeout_minutes        int CHECK (timeout_minutes BETWEEN 1 AND 1440),
  -- one rule row per (scope, definition, stage); project_id NULL = bundle
  UNIQUE NULLS NOT DISTINCT (project_id, policy_definition_id, stage)
);
CREATE INDEX ix_policy_definition ON policy(policy_definition_id);
CREATE INDEX ix_policy_project ON policy(project_id);

CREATE TABLE seed (
  id                     text PRIMARY KEY,
  project_id             text NOT NULL REFERENCES project(id) ON DELETE CASCADE,
  title                  text NOT NULL,
  body_md                text NOT NULL DEFAULT '',
  specification          text,
  current_stage          text CHECK (current_stage IN ('ideate','plan','execute','review','merge')),
  status                 text NOT NULL DEFAULT 'staged' CHECK (status IN
    ('staged','queued','running','awaiting_approval','blocked','failed','stopped','merged','closed')),
  blocked_reason         text,
  policy_definition_id   text REFERENCES policy_definition(id) ON DELETE SET NULL,
  started_by             text REFERENCES users(id) ON DELETE SET NULL,
  created_by             text REFERENCES users(id) ON DELETE SET NULL,
  created_at             timestamptz NOT NULL DEFAULT now(),
  updated_at             timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ix_seed_project ON seed(project_id);
CREATE INDEX ix_seed_status ON seed(project_id, status);

CREATE TABLE seed_task (
  id          text PRIMARY KEY,
  seed_id     text NOT NULL REFERENCES seed(id) ON DELETE CASCADE,
  title       text NOT NULL,
  description text NOT NULL DEFAULT '',
  status      text NOT NULL DEFAULT 'todo' CHECK (status IN ('todo','doing','done')),
  agent_id    text REFERENCES agent(id) ON DELETE SET NULL,
  position    int NOT NULL DEFAULT 0,
  created_by  text REFERENCES users(id) ON DELETE SET NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ix_seed_task_seed ON seed_task(seed_id, position);

CREATE TABLE routine (
  id                   text PRIMARY KEY,
  workspace_id         text NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
  project_id           text REFERENCES project(id) ON DELETE CASCADE,
  name                 text NOT NULL,
  slug                 text NOT NULL,
  cron                 text NOT NULL DEFAULT '',   -- empty = on-demand
  prompt_md            text NOT NULL,
  agent_id             text NOT NULL REFERENCES agent(id) ON DELETE RESTRICT,
  max_cost_per_run     numeric(12,2) CHECK (max_cost_per_run >= 0),  -- display only in MVP
  overlap_policy       text NOT NULL DEFAULT 'skip' CHECK (overlap_policy IN ('skip','queue_one','cancel_previous')),
  max_attempts         int NOT NULL DEFAULT 3,
  timeout_minutes      int NOT NULL DEFAULT 120,
  enabled              bool NOT NULL DEFAULT true,
  next_run_at          timestamptz,
  consecutive_failures int NOT NULL DEFAULT 0,
  created_by           text REFERENCES users(id) ON DELETE SET NULL,
  created_at           timestamptz NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, slug)
);
CREATE INDEX ix_routine_ws ON routine(workspace_id);

CREATE TABLE routine_run (
  id          text PRIMARY KEY,
  routine_id  text NOT NULL REFERENCES routine(id) ON DELETE CASCADE,
  status      text NOT NULL DEFAULT 'pending' CHECK (status IN
    ('pending','running','succeeded','failed','cancelled','timeout')),
  seed_id     text REFERENCES seed(id) ON DELETE SET NULL,
  started_at  timestamptz,
  finished_at timestamptz,
  error       text
);
CREATE INDEX ix_routine_run_routine ON routine_run(routine_id, started_at DESC);
