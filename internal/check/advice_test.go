package check

import (
	"strings"
	"testing"
	"time"

	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/source"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func split(t *testing.T, sql string) []sqltext.Statement {
	t.Helper()
	statements, err := sqltext.Split(sql)
	if err != nil {
		t.Fatal(err)
	}
	return statements
}

const shop = `
	CREATE TABLE users (id serial PRIMARY KEY, email text NOT NULL, name text, age int, seen timestamp);
	CREATE TABLE orders (id serial PRIMARY KEY, user_id int NOT NULL REFERENCES users, state varchar(20) NOT NULL DEFAULT 'open',
		total int CHECK (total >= 0), note text, code text);
	CREATE INDEX orders_user ON orders (user_id, state);
	CREATE INDEX orders_total ON orders (total) WHERE total > 5;
	CREATE TABLE lines (order_id int NOT NULL REFERENCES orders ON DELETE CASCADE, n int, PRIMARY KEY (order_id, n));
	CREATE TABLE logs (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, at date NOT NULL, text text);
	CREATE TABLE events (id bigint, at date NOT NULL, PRIMARY KEY (id, at)) PARTITION BY RANGE (at);
	CREATE TABLE events_1 PARTITION OF events FOR VALUES FROM ('2024-01-01') TO ('2025-01-01');
	CREATE TABLE events_2 PARTITION OF events FOR VALUES FROM ('2025-01-01') TO ('2026-01-01');
	CREATE TABLE events_new (id bigint NOT NULL, at date NOT NULL);
	CREATE MATERIALIZED VIEW sums AS SELECT order_id, sum(n) FROM lines GROUP BY order_id;
	CREATE UNIQUE INDEX ON sums (order_id);`

func run(t *testing.T, opt Options) *Report {
	t.Helper()
	if opt.Progress == nil {
		opt.Progress = func(s string) { t.Log(time.Now().Format("05.000"), s) }
	}
	report, err := Run(pgtest.Context(t), pgtest.Server(t), opt)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// migration has all statements in one transaction, as most tools do it.
func migration(t *testing.T, name, up string) source.Migration {
	return source.Migration{Name: name, Path: name + ".sql", Up: split(t, up), OneTransaction: true}
}

// Every recipe has to pass the same tests as in real use: same schema, same
// data, nobody blocked for long. A limit of a few milliseconds stands for a table
// that is much larger than the ones used here.
func TestEveryRecipe(t *testing.T) {
	tests := []struct {
		name, sql string
		contains  string // of the safer version
		verdict   string
	}{
		{"index", "CREATE INDEX i ON orders (note)", "CREATE INDEX CONCURRENTLY i ON", "safe"},
		{"index on partitions", "CREATE INDEX i ON events (id)", "ATTACH PARTITION", "safe"},
		{"unique constraint", "ALTER TABLE users ADD CONSTRAINT one_email UNIQUE (email) DEFERRABLE INITIALLY DEFERRED", "UNIQUE USING INDEX one_email DEFERRABLE INITIALLY DEFERRED", "safe"},
		{"primary key", "ALTER TABLE lines DROP CONSTRAINT lines_pkey; ALTER TABLE lines ADD PRIMARY KEY (n, order_id)", "PRIMARY KEY USING INDEX", "safe"},
		{"not null", "ALTER TABLE users ALTER age SET NOT NULL", "VALIDATE CONSTRAINT users_age_present", "safe"},
		{"check", "ALTER TABLE users ADD CONSTRAINT adult CHECK (age > 17)", "NOT VALID", "safe"},
		{"foreign key", "ALTER TABLE logs ADD user_id int; ALTER TABLE lines ADD CONSTRAINT f FOREIGN KEY (n) REFERENCES users", "VALIDATE CONSTRAINT f", "safe"},
		{"several at once", "ALTER TABLE users ALTER age SET NOT NULL, ADD CONSTRAINT adult CHECK (age > 17), ADD UNIQUE (email), ALTER name SET DEFAULT 'x'", "VALIDATE", "safe"},
		{"volatile default", "ALTER TABLE orders ADD key uuid NOT NULL DEFAULT gen_random_uuid()", "SET DEFAULT gen_random_uuid()", "safe"},
		{"new serial column", "ALTER TABLE orders ADD number bigserial", "CREATE SEQUENCE public.orders_number_seq", "safe"},
		{"type of a plain column", "ALTER TABLE orders ALTER total TYPE bigint", "DROP COLUMN total", "safe"},
		{"type with an expression", "ALTER TABLE orders ALTER code TYPE int USING (code::int + 1)", "(NEW.code::int + 1)", "safe"},
		{"type of a primary key that others refer to", "ALTER TABLE orders ALTER id TYPE bigint; ALTER SEQUENCE orders_id_seq AS bigint", "PRIMARY KEY USING INDEX orders_pkey_new", "safe"},
		{"a type that depends on the time zone", "SET timezone = 'Asia/Tokyo'; ALTER TABLE users ALTER seen TYPE timestamptz", "SET timezone = 'Asia/Tokyo' SET datestyle", "safe"},
		{"type of an identity column", "ALTER TABLE logs ALTER id TYPE bigint", "ADD GENERATED ALWAYS AS IDENTITY", "safe"},
		{"type of a foreign key", "ALTER TABLE orders ALTER user_id TYPE bigint", "orders_user_id_fkey_new", "safe"},
		{"renamed column", "ALTER TABLE orders RENAME total TO amount", "NEW.amount IS DISTINCT FROM OLD.amount", "safe"},
		{"renamed required column", "ALTER TABLE orders RENAME state TO status", "SET NOT NULL", "safe"},
		{"renamed table", "ALTER TABLE logs RENAME TO journal", "CREATE VIEW public.logs", "safe"},
		{"update", "UPDATE orders SET note = 'x' || id WHERE total > 100", "BETWEEN batch_first AND batch_last AND (total > 100)", "safe"},
		{"delete with a key of two columns", "DELETE FROM lines WHERE n < 100000", "(batch_last_1, batch_last_2)", "safe"},
		{"drop index", "DROP INDEX orders_user", "DROP INDEX CONCURRENTLY public.orders_user", "safe"},
		{"drop column", "ALTER TABLE orders DROP note", "lock_timeout", "safe"},
		{"attach a partition", "ALTER TABLE events ATTACH PARTITION events_new FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')", "events_new_bound", "safe"},
		{"refresh", "REFRESH MATERIALIZED VIEW sums", "REFRESH MATERIALIZED VIEW CONCURRENTLY", "safe"},
		{"reindex", "REINDEX TABLE orders", "REINDEX TABLE CONCURRENTLY", "safe"},
		{"in a DO block", "DO $$ BEGIN EXECUTE 'ALTER TABLE users ALTER ' || 'age SET NOT NULL'; END $$", "users_age_present", "safe"},
		{"early lock, late work", "ALTER TABLE users ADD x int; CREATE INDEX i ON orders (note)", "lock_timeout", "safe"},
		{"update behind another lock", "ALTER TABLE orders ADD x int; UPDATE orders SET note = 'x'", "BETWEEN batch_first AND batch_last", "safe"},
		{"stored generated column", "ALTER TABLE orders ADD double int GENERATED ALWAYS AS (total * 2) STORED", "", "failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := run(t, Options{Schema: split(t, shop), Targets: []source.Migration{migration(t, "m", test.sql)},
				Sizes: []int64{1000, 12000}, AssumedRows: 20_000_000, Repeats: 1})
			m := report.Migrations[0]
			for _, f := range m.Findings {
				t.Logf("%s %s: %s %s", f.Level, f.Rule, f.Title, f.Detail)
			}
			if m.Safe == nil {
				if test.verdict != "" {
					t.Error("there is no safer version")
				}
				return
			}
			if m.Safe.Verdict != test.verdict || !strings.Contains(m.Safe.SQL, test.contains) {
				t.Errorf("verdict %q, want %q\nchecks: %+v\ngaps: %+v\nleft: %q\n%s", m.Safe.Verdict, test.verdict, m.Safe.Checks, m.Safe.Gaps, m.Safe.Left, m.Safe.SQL)
			}
		})
	}
}
