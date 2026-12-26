package stats

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// configOf finds out how to reach a scratch database without the checks.
func configOf(t *testing.T, name string) pgwire.Config {
	var cfg pgwire.Config
	if dsn := os.Getenv(pgtest.ServerEnv); dsn != "" {
		var err error
		if cfg, err = pgwire.ParseConfig(dsn); err != nil {
			t.Fatal(err)
		}
	} else {
		c := pgtest.Connect(t, pgtest.Database(t, ""))
		dir := pgtest.Run(t, c, "SHOW unix_socket_directories").Rows[0].String(0)
		port := pgtest.Run(t, c, "SHOW port").Rows[0].Int(0)
		cfg = pgwire.Config{Host: dir, Port: int(port), User: "postgres"}
	}
	cfg.Database = name
	return cfg
}

func TestTake(t *testing.T) {
	d := pgtest.Database(t, `CREATE SCHEMA sales; CREATE TABLE sales.orders (id int PRIMARY KEY, secret text);
		INSERT INTO sales.orders SELECT i, CASE WHEN i % 2 = 0 THEN 'top secret value' END FROM generate_series(1, 1000) i;
		CREATE TABLE parts (id int) PARTITION BY RANGE (id); CREATE TABLE part_1 PARTITION OF parts FOR VALUES FROM (0) TO (400) PARTITION BY RANGE (id);
		CREATE TABLE part_1_1 PARTITION OF part_1 FOR VALUES FROM (0) TO (400); CREATE TABLE part_2 PARTITION OF parts FOR VALUES FROM (400) TO (2000);
		INSERT INTO parts SELECT generate_series(1, 1000); ANALYZE part_1_1; ANALYZE part_2; ANALYZE sales.orders; CREATE TABLE fresh (id int)`)
	s, err := Take(pgtest.Context(t), configOf(t, d.Name()), 0)
	if err != nil {
		t.Fatal(err)
	}
	if rows, ok := s.Rows("sales", "orders"); !ok || rows != 1000 {
		t.Errorf("got %d rows, %v", rows, ok)
	}
	// Only the partitions were analyzed, as autovacuum does it.
	if rows, ok := s.Rows("public", "parts"); !ok || rows != 1000 {
		t.Errorf("the partitioned table has %d rows, %v", rows, ok)
	}
	if rows, ok := s.Rows("public", "fresh"); ok {
		t.Errorf("a table that was never analyzed has %d rows", rows)
	}
	if c, ok := s.Column("sales", "orders", "secret"); !ok || c.NullFraction != 0.5 || c.Distinct != 1 || c.Width < 16 {
		t.Errorf("got %+v", c)
	}
	path := filepath.Join(t.TempDir(), "stats.json")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	// ANALYZE keeps the most common values, which is where a real value could leak.
	if text, _ := os.ReadFile(path); strings.Contains(string(text), "top secret") {
		t.Errorf("the file contains a value of a row:\n%s", text)
	}
	again, err := Load(path)
	if err != nil || !reflect.DeepEqual(again, s) {
		t.Errorf("got %+v, %v", again, err)
	}
}

// The guard has to hold even if a query of ours were wrong.
func TestGuard(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, "CREATE TABLE t (a int)"))
	ctx := context.Background()
	if _, err := c.Exec(ctx, guard); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"INSERT INTO t VALUES (1)", "DROP TABLE t", "CREATE TABLE u ()", "TRUNCATE t"} {
		if _, err := c.Exec(ctx, sql); err == nil {
			t.Errorf("%s was allowed", sql)
		}
	}
	if got := pgtest.Run(t, c, "SHOW lock_timeout").Rows[0].String(0); got != "200ms" {
		t.Errorf("lock_timeout is %s", got)
	}
}

func TestMissingExtension(t *testing.T) {
	d := pgtest.Database(t, "")
	if _, err := Take(pgtest.Context(t), configOf(t, d.Name()), 5); err == nil || !strings.Contains(err.Error(), "pg_stat_statements") {
		t.Errorf("got %v", err)
	}
}

func TestLoadRejectsOtherFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.json")
	for _, content := range []string{"", "{}", `{"version": 2}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("accepted %q", content)
		}
	}
}
