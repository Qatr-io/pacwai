-- 0017_session_storage: the session persistent-storage slice (plan
-- "Sessions VS Code — PVC persistant et clonage multi-dépôts", §1-§2).
-- ADDITIVE ONLY: a session that never asks for persistent storage keeps
-- every historical behaviour (emptyDir workspace, no lease, no settings).
--
--   1. agent_session gains the two contract fields: persistent_storage
--      (boolean NOT NULL DEFAULT false — absent/false is the historical
--      emptyDir session) and storage_size (nullable text — the effective
--      PVC size once a persistent start recorded it; NULL until then).
--   2. session_storage_lease: the per-(user, project) mutex that makes one
--      RWO volume per pair safe. It carries NO foreign keys at all — not
--      even NO ACTION ones towards session/project/user: lease release is
--      explicitly ordered AFTER the pod's disappearance is confirmed
--      (plan §2), and a cascade would destroy the mutex mid-teardown.
--   3. instance_setting: the persistence behind the two dedicated
--      /instance/settings/{session-storage,git-clone} admin routes. The
--      API surface stays the two dedicated routes (no generic key/value
--      API); this table is only their storage.
--   4. the repo provider vocabulary admits 'gitlab' in lockstep with the
--      domain/API/UI (plan §3: GitLab is a first-class provider and
--      subgroup owners — group/subgroup — are supported downstream). The
--      0004 column CHECK was unnamed, so Postgres auto-named it
--      repo_provider_check; it is dropped and re-added with the extended
--      value domain.

-- 1. Session storage contract fields.
ALTER TABLE agent_session
  ADD COLUMN persistent_storage boolean NOT NULL DEFAULT false,
  ADD COLUMN storage_size text;

-- 2. The storage lease. One row per (user_id, project_id) pair: the pair
-- PRIMARY KEY *is* the mutex — a second lease for the same pair is a
-- unique violation, which the domain surfaces as 409. session_id,
-- namespace and pod carry the deterministic crash-recovery coordinates
-- (a crash between lease acquisition and the session-row write stays
-- recoverable from this row alone, plan §2); expires_at is the TTL the
-- takeover path checks before reclaiming the pair.
CREATE TABLE session_storage_lease (
  user_id    text NOT NULL,
  project_id text NOT NULL,
  session_id text NOT NULL,
  namespace  text NOT NULL,
  pod        text NOT NULL,
  expires_at timestamptz NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, project_id)
  -- Deliberately NO foreign keys (see the header): the lease outlives the
  -- rows it names, and its release is an ordered, confirmed operation —
  -- never a cascade side effect.
);

-- 3. Instance-admin settings store: one jsonb row per dedicated setting
-- key ('session_storage', 'git_clone'). The routes that read/write these
-- rows are the only settings surface (plan §1); the table is not a
-- generic key/value API.
CREATE TABLE instance_setting (
  key        text PRIMARY KEY,
  value      jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- 4. 'gitlab' joins the repo provider vocabulary.
ALTER TABLE repo DROP CONSTRAINT repo_provider_check;
ALTER TABLE repo
  ADD CONSTRAINT repo_provider_check
  CHECK (provider IN ('gitea','github','gitlab'));