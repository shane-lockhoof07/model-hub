-- A person looked at a failed job and took it off the unresolved list. The
-- job stays in the log and in the counts.
ALTER TABLE jobs ADD COLUMN dismissed_at timestamptz;
