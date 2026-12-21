-- 0012_account_preferences: reverse the per-account preference column.
ALTER TABLE users DROP COLUMN preferred_agent;
