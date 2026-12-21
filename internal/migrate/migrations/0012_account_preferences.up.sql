-- 0012_account_preferences: per-account coding-agent preference.
-- OpenCode is the only runtime available in the session image for now.
ALTER TABLE users
  ADD COLUMN preferred_agent text NOT NULL DEFAULT 'opencode'
  CHECK (preferred_agent IN ('opencode'));
