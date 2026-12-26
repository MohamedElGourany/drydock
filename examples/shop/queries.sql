-- Queries of the application. Values for the parameters are made up.
SELECT o.id, o.total, c.email FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.status = $1 LIMIT 20;
UPDATE orders SET status = $1 WHERE id = $2;
