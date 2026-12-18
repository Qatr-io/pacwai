-- 0006_scheduler: indexes for the M2 scheduler tick (plan m2-plan S3).
-- Version 0005 stays reserved for S11 (agent_session); numbers need not
-- be contiguous and the migrate loader rejects duplicate versions.

-- Due-routine scan: enabled routines with a scheduled fire time.
CREATE INDEX ix_routine_due ON routine (next_run_at)
  WHERE enabled AND next_run_at IS NOT NULL;

-- Overlap check + timeout sweep: the non-terminal runs of a routine.
CREATE INDEX ix_routine_run_active ON routine_run (routine_id)
  WHERE status IN ('pending','running');

-- Terminal-transition hook: routine_run lookup by seed.
CREATE INDEX ix_routine_run_seed ON routine_run (seed_id);

-- Dispatch scan for queued seeds (orchestrator, S4).
CREATE INDEX ix_seed_queued ON seed (created_at)
  WHERE status = 'queued';