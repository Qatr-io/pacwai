-- 0010_agent_sessions: reverse. Drop children before parents is not an
-- issue here (no inter-table FKs among the three); order is cosmetic.

DROP TABLE IF EXISTS vscode_profile;
DROP TABLE IF EXISTS user_secret;
DROP TABLE IF EXISTS agent_session;