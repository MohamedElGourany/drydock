CREATE TABLE customers (
  id serial PRIMARY KEY,
  email text NOT NULL
);

CREATE TABLE orders (
  id serial PRIMARY KEY,
  customer_id int NOT NULL REFERENCES customers,
  status varchar(20) NOT NULL DEFAULT 'open',
  total int NOT NULL CHECK (total >= 0)
);
