-- An invented shop. The tables are empty: Drydock makes up the rows.
CREATE TYPE payment AS ENUM ('card', 'invoice');

CREATE TABLE customers (
  id serial PRIMARY KEY,
  email text NOT NULL,
  name varchar(80),
  created_at timestamp NOT NULL DEFAULT now()
);

CREATE TABLE orders (
  id serial PRIMARY KEY,
  customer_id int NOT NULL,
  status varchar(20) NOT NULL DEFAULT 'open',
  total int NOT NULL,
  paid_by payment,
  note text
);
CREATE INDEX orders_customer ON orders (customer_id);

CREATE TABLE order_lines (
  order_id int NOT NULL REFERENCES orders,
  line int NOT NULL,
  amount int NOT NULL,
  PRIMARY KEY (order_id, line)
);
