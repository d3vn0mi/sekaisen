-- The lease on a reserved stage run: when the engine sending its turn stops
-- holding it, by that engine's clock. NULL when no engine holds it.

ALTER TABLE {{schema}}.stage_runs ADD COLUMN reserved_until timestamptz;
