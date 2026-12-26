-- Looks careful: the index is built without blocking anyone.
ALTER TABLE orders ADD COLUMN shipped_on date;
CREATE INDEX CONCURRENTLY orders_shipped_on ON orders (shipped_on);
