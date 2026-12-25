package catalog_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func read(t *testing.T, c *pgwire.Conn) *catalog.Schema {
	t.Helper()
	s, err := catalog.Read(pgtest.Context(t), c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const shop = `
	CREATE TYPE status AS ENUM ('open', 'paid');
	CREATE TABLE users (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, email varchar(200) NOT NULL UNIQUE);
	CREATE TABLE orders (id serial PRIMARY KEY, user_id bigint REFERENCES users, total numeric(10,2) CHECK (total >= 0), state status DEFAULT 'open');
	CREATE INDEX orders_state ON orders (state) WHERE total > 10;`

func TestDiff(t *testing.T) {
	tests := []struct {
		name, sql string
		want      []string // beginnings
	}{
		{"column with a default", "ALTER TABLE orders ADD note text NOT NULL DEFAULT ''", []string{"column orders.note added: text NOT NULL DEFAULT ''::text"}},
		{"renamed column", "ALTER TABLE orders RENAME total TO amount", []string{
			"column total renamed to orders.amount",
			"constraint orders.orders_total_check changed", "index orders.orders_state changed"}},
		{"renamed table", "ALTER TABLE orders RENAME TO purchases", []string{"table orders renamed to purchases", "index purchases.orders_pkey changed",
			"index purchases.orders_state changed", "sequence orders_id_seq changed"}},
		{"not null", "ALTER TABLE orders ALTER user_id SET NOT NULL", []string{"column orders.user_id changed from bigint to bigint NOT NULL"}},
		{"in a DO block", "DO $$ BEGIN EXECUTE 'ALTER TABLE users ALTER email TYPE text'; END $$", []string{"column users.email changed from character varying(200) NOT NULL to text NOT NULL"}},
		{"enum value", "ALTER TYPE status ADD VALUE 'sent'", []string{"type status changed from ENUM 'open', 'paid' OWNER"}},
		{"nothing", "ALTER TABLE orders ALTER state SET DEFAULT 'open'", nil},
		{"not validated", "ALTER TABLE orders ADD CONSTRAINT small CHECK (total < 100) NOT VALID", []string{"constraint orders.small added: CHECK ((total < (100)::numeric)) NOT VALID"}},
		{"trigger", "CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'; CREATE TRIGGER tr BEFORE INSERT ON users FOR EACH ROW EXECUTE FUNCTION f()",
			[]string{"function f() added", "trigger users.tr added"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := pgtest.Connect(t, pgtest.Database(t, shop))
			before := read(t, c)
			pgtest.Run(t, c, test.sql)
			after := read(t, c)
			var got []string
			for _, change := range catalog.Diff(before, after) {
				got = append(got, change.String())
			}
			if len(got) != len(test.want) {
				t.Fatalf("got %q", got)
			}
			for i := range got {
				if !strings.HasPrefix(got[i], test.want[i]) {
					t.Errorf("got  %s\nwant %s", got[i], test.want[i])
				}
			}
		})
	}
}

func TestReadKeepsTheSearchPathAndTheTransaction(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, shop))
	pgtest.Run(t, c, "BEGIN; SET LOCAL search_path = public, pg_temp; CREATE TABLE extra (a int)")
	s := read(t, c)
	if s.Table("extra") == nil {
		t.Error("the open transaction is not visible")
	}
	if path := pgtest.Run(t, c, "SHOW search_path").Rows[0].String(0); path != "public, pg_temp" {
		t.Errorf("the search path is now %s", path)
	}
	pgtest.Run(t, c, "ROLLBACK")
}

func TestStructure(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, shop+`
		CREATE TABLE events (id bigint, at date NOT NULL, PRIMARY KEY (id, at)) PARTITION BY RANGE (at);
		CREATE TABLE events_2024 PARTITION OF events FOR VALUES FROM ('2024-01-01') TO ('2025-01-01');`))
	s := read(t, c)
	orders := s.Table("orders")
	if pk := orders.PrimaryKey(); len(pk) != 1 || pk[0].Name != "id" {
		t.Errorf("the primary key is %v", pk)
	}
	var fk *catalog.Constraint
	for _, k := range orders.Constraints {
		if k.Type == "f" {
			fk = k
		}
	}
	if fk == nil || s.ByOID(fk.RefTable) != s.Table("public.users") || !reflect.DeepEqual(fk.RefColumns, []int{1}) {
		t.Errorf("the foreign key is %+v", fk)
	}
	if index := orders.Index("orders_state"); !index.Partial || !index.Valid || !reflect.DeepEqual(index.Columns, []int{4}) {
		t.Errorf("the index is %+v", index)
	}
	events := s.Table("events")
	parts := s.Partitions(events)
	if events.PartitionKey != "RANGE (at)" || len(parts) != 1 || parts[0].Bound != "FOR VALUES FROM ('2024-01-01') TO ('2025-01-01')" {
		t.Errorf("got %+v with %+v", events, parts)
	}
}

func TestQuoteAgreesWithTheServer(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, ""))
	for _, name := range []string{"plain", "Upper", "with space", `quo"te`, "é", "user", "order", "1st", "a$b", "end", "timestamp", "value", "name"} {
		r, err := c.Query(pgtest.Context(t), "SELECT quote_ident($1)", name)
		if err != nil {
			t.Fatal(err)
		}
		if server := r.Rows[0].String(0); server != catalog.Quote(name) {
			t.Errorf("%s: the server writes %s, we write %s", name, server, catalog.Quote(name))
		}
		pgtest.Run(t, c, "CREATE TEMP TABLE "+catalog.Quote(name)+" ("+catalog.Quote(name)+" int)")
	}
	for _, text := range []string{"a", "it's", `back\slash`, `both\'`} {
		if got := pgtest.Run(t, c, "SELECT "+catalog.Literal(text)).Rows[0].String(0); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
	r := pgtest.Run(t, c, "SELECT word FROM pg_get_keywords() WHERE catcode IN ('R', 'T', 'C')")
	for _, row := range r.Rows {
		if word := row.String(0); catalog.Quote(word) == word && len(word) > 0 {
			t.Errorf("the keyword %s is not quoted", word)
		}
	}
}
