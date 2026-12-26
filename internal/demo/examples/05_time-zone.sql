-- The same statement twice. Only the time zone of the session is another one.
SET timezone = 'UTC';
ALTER TABLE customers ALTER COLUMN created_at TYPE timestamptz;
ALTER TABLE customers ALTER COLUMN created_at TYPE timestamp;
SET timezone = 'Europe/Zurich';
ALTER TABLE customers ALTER COLUMN created_at TYPE timestamptz;
