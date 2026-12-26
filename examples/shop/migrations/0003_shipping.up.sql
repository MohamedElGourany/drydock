-- One transaction: the lock of the first statement stays while the index is built.
ALTER TABLE orders ADD COLUMN shipped_on date;
CREATE INDEX orders_status ON orders (status);
