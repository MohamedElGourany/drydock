package datagen

import (
	"strings"
	"testing"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
	"github.com/MohamedElGourany/drydock/internal/stats"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func fill(t *testing.T, sql string, opt Options) (*pgwire.Conn, *catalog.Schema, *Data) {
	t.Helper()
	c := pgtest.Connect(t, pgtest.Database(t, sql))
	ctx := pgtest.Context(t)
	schema, err := catalog.Read(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if opt.Rows == nil {
		opt.Rows = func(*catalog.Table) int64 { return 500 }
	}
	data, err := Fill(ctx, c, schema, opt)
	if err != nil {
		t.Fatal(err)
	}
	return c, schema, data
}

// recheck makes the server verify every foreign key and check once more. While
// filling, a superuser session skips the foreign keys.
func recheck(t *testing.T, c *pgwire.Conn, s *catalog.Schema) {
	t.Helper()
	for _, table := range s.Tables {
		for _, k := range table.Constraints {
			if (k.Type == "f" || k.Type == "c") && !k.Inherited {
				name := catalog.Quote(k.Name)
				if _, err := c.Exec(pgtest.Context(t), "ALTER TABLE "+table.SQL()+" DROP CONSTRAINT "+name+", ADD CONSTRAINT "+name+" "+k.Def); err != nil {
					t.Errorf("%s of %s does not hold: %v", k.Name, table, err)
				}
			}
		}
	}
}

const shop = `
	CREATE EXTENSION citext;
	CREATE TYPE state AS ENUM ('open', 'paid', 'sent');
	CREATE DOMAIN percent AS int CHECK (VALUE BETWEEN 0 AND 100);
	CREATE DOMAIN code AS char(6);
	CREATE TABLE "User" (id uuid PRIMARY KEY, "E-Mail" citext NOT NULL UNIQUE, born date, boss uuid REFERENCES "User", active bool NOT NULL);
	CREATE TABLE products (id serial PRIMARY KEY, sku varchar(8) UNIQUE NOT NULL, price numeric(8,2) NOT NULL CHECK (price > 0),
		discount percent, tags text[], attributes jsonb, c code, kind text CHECK (kind IN ('book', 'toy, big', 'it''s')));
	CREATE UNIQUE INDEX ON products (lower(sku));
	CREATE TABLE orders (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, user_id uuid NOT NULL REFERENCES "User" ON DELETE CASCADE,
		state state NOT NULL DEFAULT 'open', at timestamptz NOT NULL DEFAULT now(), total numeric(12,2), paid numeric(12,2),
		tax numeric GENERATED ALWAYS AS (total * 0.081) STORED, CHECK (total >= 0 AND total <= 5000));
	CREATE TABLE lines (order_id bigint REFERENCES orders, product_id int REFERENCES products, amount smallint NOT NULL CHECK (amount BETWEEN 1 AND 9),
		PRIMARY KEY (order_id, product_id));
	CREATE TABLE profiles (user_id uuid PRIMARY KEY REFERENCES "User", bio text NOT NULL, link inet, during tstzrange, EXCLUDE USING gist (during WITH &&));
	CREATE TABLE notes (order_id bigint, product_id int, n int, body text, FOREIGN KEY (order_id, product_id) REFERENCES lines, UNIQUE (order_id, product_id, n));
	CREATE MATERIALIZED VIEW totals AS SELECT state, sum(total) FROM orders GROUP BY 1;
	CREATE FUNCTION boom() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''fired''; END';`

func TestFill(t *testing.T) {
	c, schema, data := fill(t, shop, Options{})
	if len(data.Notes) != 1 {
		t.Errorf("notes: %q", data.Notes)
	}
	for _, table := range schema.Tables {
		if table.Kind != "r" {
			continue
		}
		want := int64(500)
		if table.Name == "profiles" {
			want = 496 // one for each user, with a few to spare
		}
		if n := pgtest.Run(t, c, "SELECT count(*) FROM "+table.SQL()).Rows[0].Int(0); n != want || data.Rows(table) != n {
			t.Errorf("%s has %d rows, and the data says %d", table, n, data.Rows(table))
		}
	}
	for what, sql := range map[string]string{
		"children of one user":  `SELECT count(DISTINCT user_id) > 100 FROM orders`,
		"all states":            `SELECT count(DISTINCT state) = 3 FROM orders`,
		"all kinds":             `SELECT count(DISTINCT kind) = 3 FROM products`,
		"a tree of users":       `SELECT count(*) = 1 FROM "User" WHERE boss IS NULL`,
		"the materialized view": `SELECT count(*) = 3 FROM totals`,
	} {
		if !pgtest.Run(t, c, sql).Rows[0].Bool(0) {
			t.Errorf("%s: not as expected", what)
		}
	}
	recheck(t, c, schema)
	for _, table := range schema.Tables {
		for _, all := range []bool{true, false} {
			sql, ok := data.NewRow(table, all, 1)
			if !ok {
				continue
			}
			if _, err := c.Exec(pgtest.Context(t), "BEGIN; "+sql+"; ROLLBACK"); err != nil {
				t.Errorf("a new row for %s: %v\nin %s", table, err, sql)
				c.Exec(pgtest.Context(t), "ROLLBACK")
			}
		}
	}
}

func TestSmallKeySpaces(t *testing.T) {
	c, schema, data := fill(t, `
		CREATE TABLE a (id smallint PRIMARY KEY); CREATE TABLE b (id int PRIMARY KEY, flag bool);
		CREATE TABLE ab (a smallint REFERENCES a, b int REFERENCES b, flag bool, PRIMARY KEY (a, b), UNIQUE (b, a));
		CREATE TABLE flags (flag bool PRIMARY KEY);`,
		Options{Rows: func(t *catalog.Table) int64 {
			return map[string]int64{"a": 7, "b": 20, "ab": 1000, "flags": 1000}[t.Name]
		}})
	for table, want := range map[string]int64{"ab": 136, "flags": 1} {
		if n := data.Rows(schema.Table(table)); n != want {
			t.Errorf("%s has %d rows, want %d", table, n, want)
		}
	}
	if len(data.Notes) != 2 {
		t.Errorf("notes: %q", data.Notes)
	}
	recheck(t, c, schema)
}

func TestPartitions(t *testing.T) {
	c, schema, data := fill(t, `
		CREATE TABLE events (id bigint, at timestamptz NOT NULL, region text NOT NULL, PRIMARY KEY (id, at, region)) PARTITION BY RANGE (at);
		CREATE TABLE events_1 PARTITION OF events FOR VALUES FROM ('2024-01-01') TO ('2024-02-01');
		CREATE TABLE events_2 PARTITION OF events FOR VALUES FROM ('2024-02-01') TO (MAXVALUE) PARTITION BY LIST (region);
		CREATE TABLE events_2_eu PARTITION OF events_2 FOR VALUES IN ('ch', 'fr');
		CREATE TABLE events_2_us PARTITION OF events_2 FOR VALUES IN ('us');
		CREATE TABLE hits (id int PRIMARY KEY) PARTITION BY HASH (id);
		CREATE TABLE hits_0 PARTITION OF hits FOR VALUES WITH (MODULUS 2, REMAINDER 0);
		CREATE TABLE hits_1 PARTITION OF hits FOR VALUES WITH (MODULUS 2, REMAINDER 1);`,
		Options{Rows: func(*catalog.Table) int64 { return 600 }})
	if len(data.Notes) > 0 {
		t.Errorf("notes: %q", data.Notes)
	}
	for table, want := range map[string]int64{"events": 600, "events_1": 200, "events_2_eu": 200, "events_2_us": 200, "hits": 600} {
		if n := pgtest.Run(t, c, "SELECT count(*) FROM "+table).Rows[0].Int(0); n != want {
			t.Errorf("%s has %d rows, want %d", table, n, want)
		}
	}
	recheck(t, c, schema)
}

// Rows that an earlier migration inserted stay, and new ones can refer to them.
func TestSeededTables(t *testing.T) {
	c, schema, data := fill(t, `
		CREATE TABLE roles (id serial PRIMARY KEY, name text UNIQUE); INSERT INTO roles (name) VALUES ('admin'), ('guest');
		CREATE TABLE users (id serial PRIMARY KEY, role_id int NOT NULL REFERENCES roles); INSERT INTO users (role_id) VALUES (1);`,
		Options{Rows: func(t *catalog.Table) int64 { return map[string]int64{"users": 300}[t.Name] }})
	if data.Rows(schema.Table("users")) != 301 || data.Rows(schema.Table("roles")) != 2 {
		t.Errorf("got %d users and %d roles", data.Rows(schema.Table("users")), data.Rows(schema.Table("roles")))
	}
	if n := pgtest.Run(t, c, "SELECT count(DISTINCT role_id) FROM users").Rows[0].Int(0); n != 2 {
		t.Errorf("%d roles are used", n)
	}
	recheck(t, c, schema)
	pgtest.Run(t, c, "INSERT INTO users (role_id) VALUES (2)")
}

func TestStatisticsShapeTheData(t *testing.T) {
	s := &stats.Stats{Tables: map[string]stats.Table{"public.t": {Columns: map[string]stats.Column{
		"a": {NullFraction: 0.3, Distinct: 10, Width: 4}, "b": {Distinct: -1, Width: 700}}}}}
	c, _, _ := fill(t, "CREATE TABLE t (a int, b text)", Options{Stats: s, Rows: func(*catalog.Table) int64 { return 5000 }})
	r := pgtest.Run(t, c, "SELECT avg((a IS NULL)::int), count(DISTINCT a), avg(length(b)), count(DISTINCT b) FROM t").Rows[0]
	if r.Float(0) < 0.27 || r.Float(0) > 0.33 || r.Int(1) != 10 || r.Float(2) < 690 || r.Float(2) > 710 || r.Int(3) < 3000 {
		t.Errorf("got %s", r)
	}
}

func TestChecksItCannotRead(t *testing.T) {
	c, schema, data := fill(t, `
		CREATE TABLE half (id int PRIMARY KEY, a int, b int, CHECK (a % 2 = b % 2));
		CREATE TABLE child (half_id int NOT NULL REFERENCES half);
		CREATE TABLE optional (id int, a text CHECK (a ~ '^[A-Z]{3}$'));
		CREATE TABLE hopeless (id int, a text NOT NULL CHECK (a ~ '^[A-Z]{3}$'));
		CREATE TABLE helped (id int, a text NOT NULL CHECK (a ~ '^[A-Z]{3}$'));
		CREATE TABLE odd (id int, x tid NOT NULL);`,
		Options{Expressions: map[string]string{"helped.a": "chr(65 + (i % 26)::int) || 'BC'"}})
	for table, want := range map[string]int64{"half": 500, "child": 500, "optional": 500, "hopeless": 0, "helped": 500, "odd": 0} {
		if n := data.Rows(schema.Table(table)); n != want {
			t.Errorf("%s has %d rows, want %d", table, n, want)
		}
	}
	if len(data.Notes) != 2 || !strings.Contains(strings.Join(data.Notes, " "), "type tid") {
		t.Errorf("notes: %q", data.Notes)
	}
	recheck(t, c, schema)
}

// The rows have to survive what the migration demands of them.
func TestFuture(t *testing.T) {
	ctx := pgtest.Context(t)
	const migration = `ALTER TABLE users ADD UNIQUE (name), ALTER age SET NOT NULL, ADD CHECK (age > 17), ADD new int NOT NULL DEFAULT 0;
		ALTER TABLE orders ALTER code TYPE int USING code::int, ALTER label TYPE varchar(3), ADD FOREIGN KEY (user_id) REFERENCES users`
	d := pgtest.Database(t, `CREATE TABLE users (id int PRIMARY KEY, name text, age int); CREATE TABLE orders (user_id int, code text, label varchar(40))`)
	// orders comes first by name, but needs the rows of users.
	c := pgtest.Connect(t, d)
	before, err := catalog.Read(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	pgtest.Run(t, c, "BEGIN; "+migration)
	after, err := catalog.Read(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	pgtest.Run(t, c, "ROLLBACK")
	data, err := Fill(ctx, c, before, Options{Rows: func(*catalog.Table) int64 { return 500 }, Future: after})
	if err != nil || len(data.Notes) > 0 {
		t.Fatalf("%v, %q", err, data.Notes)
	}
	pgtest.Run(t, c, migration)
	if n := pgtest.Run(t, c, "SELECT count(user_id) FROM orders").Rows[0].Int(0); n != 500 {
		t.Errorf("only %d orders have a user", n)
	}
	if sql, _ := data.NewRow(before.Table("users"), false, 1); strings.Contains(sql, "age") {
		t.Errorf("the application knows of the new NOT NULL: %s", sql)
	}
}

func TestUnknownExpression(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, "CREATE TABLE t (a int)"))
	schema, err := catalog.Read(pgtest.Context(t), c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Fill(pgtest.Context(t), c, schema, Options{Expressions: map[string]string{"t.b": "1"}}); err == nil {
		t.Error("an expression for a column that does not exist was accepted")
	}
}

func TestReadChecks(t *testing.T) {
	show := func(h hint) string {
		s := strings.Join(h.values, "|")
		if h.low != nil {
			s += " low"
		}
		if h.high != nil {
			s += " high"
		}
		if h.minChars+h.maxLen > 0 {
			s += " length"
		}
		return s
	}
	for check, want := range map[string]string{
		`((status)::text = ANY ((ARRAY['a'::character varying, 'b, c'::character varying])::text[]))`: "'a'|'b, c'",
		`((status = 'x'::text) OR (status = 'y'::text))`:                                              "'x'|'y'",
		`((status > 0) AND (status <= 10))`:                                                           " low high",
		`(status >= '-1.5'::numeric)`:                                                                 " low",
		`(char_length((status)::text) <= 20)`:                                                         " length",
		`((other > 0) OR (status > 5))`:                                                               "",
		`(other = 'x'::text)`:                                                                         "",
	} {
		if got := show(readChecks("status", []string{check})); got != want {
			t.Errorf("%s: got %q, want %q", check, got, want)
		}
	}
}
