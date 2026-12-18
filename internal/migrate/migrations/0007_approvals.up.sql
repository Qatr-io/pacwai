-- 0007_approvals: per-user decisions on approval requests (M2 S4, plan
-- m2-plan S4, design §5). An approval reaches its terminal state when its
-- quorum (min_approvers distinct approvals) is met; a decline or
-- changes_requested resolves it immediately. approval.decided_by records
-- the deciding user; the full decision history lives here.

CREATE TABLE approval_decision (
  id          bigserial PRIMARY KEY,
  approval_id text NOT NULL REFERENCES approval(id) ON DELETE CASCADE,
  user_id     text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  decision    text NOT NULL CHECK (decision IN ('approved','declined','changes_requested')),
  note        text,
  created_at  timestamptz NOT NULL DEFAULT now(),
  -- one decision per user per approval; re-deciding is a 409. The unique
  -- index doubles as the approval_id lookup path.
  UNIQUE (approval_id, user_id)
);