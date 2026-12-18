-- 0009_run_deadline: per-run execution deadline (M2 S5-a, design §6).
-- executeStage stamps the deadline in the same INSERT that creates the
-- run (atomic: a crash between claim and stamping cannot leave a
-- deadline-less live run), so the tick's sweep can time out runs whose
-- runner stalled or died. awaiting_approval runs are excluded — gates
-- carry their own approval.timeout_at.

ALTER TABLE run ADD COLUMN deadline timestamptz;

-- Backfill the live runs of pre-0009 deployments: a crash orphan from
-- before this migration would otherwise never be swept (NULL deadline is
-- outside the sweep) and wedge its seed forever. They get one deadline
-- cycle, then the sweep lands them like any other timeout.
UPDATE run SET deadline = now() + interval '30 minutes'
WHERE deadline IS NULL AND status IN ('pending','preparing','running');

CREATE INDEX run_deadline_live ON run (deadline)
  WHERE status IN ('pending','preparing','running');