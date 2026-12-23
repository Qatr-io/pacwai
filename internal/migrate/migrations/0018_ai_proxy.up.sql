-- 0018_ai_proxy: additive reservation and provider-pin state for the AI
-- reverse proxy. Legacy sessions leave every reservation column NULL.
--
-- The six reservation/pin columns are all-or-none. ai_start_expires_at is
-- deliberately outside that CHECK: it is set only while a created reservation
-- is valid and is cleared when the session becomes running or is cleared.
ALTER TABLE agent_session
  ADD COLUMN ai_start_id text,
  ADD COLUMN ai_token_hash text,
  ADD COLUMN ai_provider_id text,
  ADD COLUMN ai_provider_type text,
  ADD COLUMN ai_provider_scope text,
  ADD COLUMN ai_upstream_base_url text,
  ADD COLUMN ai_start_expires_at timestamptz;

-- The plaintext token is never stored. Its SHA-256 hash is the lookup key and
-- is unique across sessions, including reservations that have since expired.
CREATE UNIQUE INDEX agent_session_ai_token_hash_unique
  ON agent_session (ai_token_hash)
  WHERE ai_token_hash IS NOT NULL;

ALTER TABLE agent_session
  ADD CONSTRAINT agent_session_ai_reservation_check CHECK (
    num_nonnulls(
      ai_start_id,
      ai_token_hash,
      ai_provider_id,
      ai_provider_type,
      ai_provider_scope,
      ai_upstream_base_url
    ) IN (0, 6)
  );
