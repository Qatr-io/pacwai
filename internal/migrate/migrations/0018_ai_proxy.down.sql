-- 0018_ai_proxy: reverse the additive AI reservation/pin state. Dropping the
-- columns also removes their dependent objects, but the explicit drops keep
-- the reversal readable and safe if this migration is inspected independently.
ALTER TABLE agent_session DROP CONSTRAINT IF EXISTS agent_session_ai_reservation_check;
DROP INDEX IF EXISTS agent_session_ai_token_hash_unique;

ALTER TABLE agent_session
  DROP COLUMN IF EXISTS ai_start_id,
  DROP COLUMN IF EXISTS ai_token_hash,
  DROP COLUMN IF EXISTS ai_provider_id,
  DROP COLUMN IF EXISTS ai_provider_type,
  DROP COLUMN IF EXISTS ai_provider_scope,
  DROP COLUMN IF EXISTS ai_upstream_base_url,
  DROP COLUMN IF EXISTS ai_start_expires_at;
