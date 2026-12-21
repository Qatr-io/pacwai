-- 0010_agent_sessions: M2 S11 — interactive agent sessions (the
-- developer's personal code agent, distinct from the seed stage runs),
-- the user's own git/provider credentials, and their VS Code profile.
--
-- Sessions are OWNER-ONLY: the personal domain follows the user (the
-- invariant personal agents already establish) — even a project
-- maintainer cannot see another user's session (404). Push-to-seed
-- (S11b) is what makes the OUTPUT visible to the project, never the
-- session itself. This is the key distinction from the seed pipeline:
-- stage runs carry zero credentials (the agent is untrusted, S5); an
-- interactive session is the user's own work, running with the user's
-- own PATs (user_secret, encrypted at rest like model_provider/repo).

CREATE TABLE agent_session (
  id             text PRIMARY KEY,
  user_id        text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  project_id     text NOT NULL REFERENCES project(id) ON DELETE CASCADE,
  agent_id       text REFERENCES agent(id) ON DELETE SET NULL,
  title          text NOT NULL DEFAULT '',
  ref            text,
  status         text NOT NULL DEFAULT 'created'
                 CHECK (status IN ('created','running','stopped','error')),
  saved          boolean NOT NULL DEFAULT false,
  -- Pod coordinates (S11a-ii lifecycle): the session's workspace
  -- container in the per-workspace namespace. NULL until started.
  k8s_namespace  text,
  k8s_pod        text,
  created_at     timestamptz NOT NULL DEFAULT now(),
  updated_at     timestamptz NOT NULL DEFAULT now()
);

-- The only non-PK read is the owner's list in a project, newest first:
--   WHERE user_id=$1 AND project_id=$2 [AND saved] ORDER BY created_at DESC, id DESC
-- A single (user_id, project_id, created_at, id) index serves both the
-- equality filters and the ordering (Postgres scans it backwards for
-- DESC). A project-only index would only pay for itself once some
-- project-anchored query lands (S11b) — add it then, not before.
CREATE INDEX agent_session_user_project ON agent_session (user_id, project_id, created_at, id);

-- The user's own credentials, injected into the session container at
-- launch and revoked at stop/delete. One per kind (git PAT, provider
-- PAT); AES-256-GCM at rest (the model_provider / repo convention). The
-- plaintext is returned once at creation and never again.
CREATE TABLE user_secret (
  id               text PRIMARY KEY,
  user_id          text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind             text NOT NULL CHECK (kind IN ('git','provider')),
  token_encrypted  bytea NOT NULL,
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now(),
  UNIQUE (user_id, kind)
);

-- No separate user_secret(user_id) index: UNIQUE (user_id, kind) already
-- leads with user_id, which serves the only read (WHERE user_id=$1 ORDER
-- BY kind) — filter and ordering — so a standalone index is redundant.

-- Per-user VS Code profile (extensions + settings.json), applied at
-- openvscode-server launch (S10). One row per user, lazily created.
CREATE TABLE vscode_profile (
  user_id     text PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  extensions  jsonb NOT NULL DEFAULT '[]'::jsonb,
  settings    jsonb NOT NULL DEFAULT '{}'::jsonb,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);