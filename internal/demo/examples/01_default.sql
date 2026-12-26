-- Looks dangerous: a new column that every one of the rows needs a value for.
ALTER TABLE orders ADD COLUMN currency text NOT NULL DEFAULT 'CHF';
