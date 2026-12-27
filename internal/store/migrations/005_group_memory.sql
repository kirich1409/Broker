-- One optional summary per execution, no process list or sample history.
ALTER TABLE jobs ADD COLUMN group_memory TEXT;
PRAGMA user_version=5;
