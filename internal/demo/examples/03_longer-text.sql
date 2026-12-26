-- Looks dangerous: the type of a column with millions of values changes.
ALTER TABLE orders ALTER COLUMN status TYPE varchar(40);
