-- The first statement takes a millisecond. The second only touches another table.
ALTER TABLE customers ADD COLUMN vip boolean;
CREATE INDEX orders_total ON orders (total);
