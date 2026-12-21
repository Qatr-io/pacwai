-- 0011_session_workspace: M2 S11b — owner-reviewed workspace draft.
--
-- The draft is deliberately separate from agent_session: the large unified
-- diff must not enter the hot session list/get SELECTs. The session PK also
-- gives the desired cascade when an owner deletes a session. seed_id is the
-- project-visible output attachment, never a grant to read the session.
CREATE TABLE agent_session_draft (
  session_id  text PRIMARY KEY REFERENCES agent_session(id) ON DELETE CASCADE,
  diff        text NOT NULL,
  seed_id     text REFERENCES seed(id) ON DELETE SET NULL,
  updated_at  timestamptz NOT NULL DEFAULT now()
);
