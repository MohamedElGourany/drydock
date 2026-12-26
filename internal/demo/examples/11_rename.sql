-- Takes a millisecond, for a table of any size.
ALTER TABLE orders RENAME COLUMN total TO total_cents;
