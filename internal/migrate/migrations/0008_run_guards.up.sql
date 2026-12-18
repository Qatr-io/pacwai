-- 0008_run_guards: one live run per (seed, stage) (M2 S4 review, design §3).
-- The engine's queued->running claim is atomic, but the resume passes
-- (running/awaiting_approval seeds) are not claimed: two replicas driving
-- the same seed could otherwise insert duplicate attempts of the same stage
-- (no unique constraint existed on run). The partial index makes the
-- duplicate insert fail at the schema level; executeStage inserts with
-- ON CONFLICT DO NOTHING and treats a 0-row insert as "another replica
-- owns this step". Terminal runs (succeeded/failed/stopped/timeout) leave
-- the index, so retries, changes_requested re-runs and the maintainer
-- supersede are unaffected.

CREATE UNIQUE INDEX ux_run_live ON run (seed_id, stage)
  WHERE status IN ('pending','preparing','running','awaiting_approval');