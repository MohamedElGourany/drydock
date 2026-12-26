-- No schema change at all.
UPDATE orders SET note = 'none' WHERE total > 0;
