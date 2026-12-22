-- 0014_audit: reverse the audit chain.
--
-- Dropping the table intentionally destroys the audit trail: there is no
-- restore path, and that is the point. An append-only chain cannot be
-- "unwritten" partially, so the only honest down migration is the full
-- drop.
DROP TABLE audit;