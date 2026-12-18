-- 0001_init: identity & organization (M0)

CREATE EXTENSION IF NOT EXISTS citext;

CREATE TABLE users (
  id            text PRIMARY KEY,
  email         citext NOT NULL UNIQUE,
  password_hash text NOT NULL,
  display_name  text NOT NULL DEFAULT '',
  org_role      text NOT NULL DEFAULT 'member' CHECK (org_role IN ('admin','member')),
  status        text NOT NULL DEFAULT 'active' CHECK (status IN ('active','suspended')),
  created_at    timestamptz NOT NULL DEFAULT now(),
  created_by    text REFERENCES users(id) ON DELETE SET NULL,
  updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE pat (
  id           text PRIMARY KEY,
  user_id      text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name         text NOT NULL,
  token_hash   text NOT NULL UNIQUE,
  expires_at   timestamptz,
  last_used_at timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ix_pat_user ON pat(user_id);

CREATE TABLE workspace (
  id         text PRIMARY KEY,
  slug       text NOT NULL UNIQUE CHECK (slug ~ '^[a-z][a-z0-9-]{1,39}$'),
  name       text NOT NULL,
  status     text NOT NULL DEFAULT 'active' CHECK (status IN ('active','suspended','archived')),
  created_by text REFERENCES users(id) ON DELETE SET NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  archived_at timestamptz
);

CREATE TABLE workspace_member (
  workspace_id text NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
  user_id      text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role         text NOT NULL CHECK (role IN ('admin','member')),
  source       text NOT NULL DEFAULT 'manual' CHECK (source IN ('manual','sso')),
  created_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (workspace_id, user_id)
);
CREATE INDEX ix_ws_member_user ON workspace_member(user_id);

CREATE TABLE team (
  id           text PRIMARY KEY,
  workspace_id text NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
  slug         text NOT NULL CHECK (slug ~ '^[a-z][a-z0-9-]{1,39}$'),
  name         text NOT NULL,
  created_by   text REFERENCES users(id) ON DELETE SET NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  UNIQUE (workspace_id, slug)
);

CREATE TABLE team_member (
  team_id    text NOT NULL REFERENCES team(id) ON DELETE CASCADE,
  user_id    text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role       text NOT NULL CHECK (role IN ('admin','member')),
  source     text NOT NULL DEFAULT 'manual' CHECK (source IN ('manual','sso')),
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (team_id, user_id)
);
CREATE INDEX ix_team_member_user ON team_member(user_id);

CREATE TABLE sso_group_binding (
  id           text PRIMARY KEY,
  workspace_id text NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
  group_claim  text NOT NULL,
  team_id      text REFERENCES team(id) ON DELETE CASCADE,
  role         text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  -- NULLS NOT DISTINCT: team_id NULL is the workspace-default binding and
  -- must be unique per (workspace, group_claim) like any other value.
  UNIQUE NULLS NOT DISTINCT (workspace_id, group_claim, team_id)
);
