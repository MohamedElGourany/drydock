package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MohamedElGourany/drydock/internal/check"
	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/report"
)

func TestMain(m *testing.M) {
	// The command starts a server of its own, or uses the one of the tests.
	if dsn := os.Getenv(pgtest.ServerEnv); dsn != "" {
		os.Setenv("DRYDOCK_SERVER", dsn)
	}
	pgtest.Main(m)
}

// project makes a folder with migrations and goes there.
func project(t *testing.T, files map[string]string) {
	t.Helper()
	t.Chdir(t.TempDir())
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func drydock(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, problems bytes.Buffer
	err = run(pgtest.Context(t), args, &out, &problems)
	return out.String(), problems.String(), err
}

var shop = map[string]string{
	"db/0001_shop.up.sql":    "CREATE TABLE orders (id serial PRIMARY KEY, note text, total int);",
	"db/0002_index.up.sql":   "CREATE INDEX orders_total ON orders (total);",
	"db/0002_index.down.sql": "DROP INDEX orders_total;",
	"db/0003_note.up.sql":    "ALTER TABLE orders ADD more text;",
}

func TestCheckAFolder(t *testing.T) {
	project(t, shop)
	fast := []string{"check", "-sizes", "1000,5000"}
	out, _, err := drydock(t, append(fast, "db")...)
	if err != nil || !strings.Contains(out, "0003_note") || strings.Contains(out, "0002_index") || !strings.Contains(out, "This migration can run, with care.") {
		t.Errorf("the newest one: %v\n%s", err, out)
	}
	// A warning is only a failure if that was asked for.
	if _, _, err := drydock(t, append(fast, "-no-advice", "-fail-on", "warning", "db")...); !errors.Is(err, errFindings) {
		t.Errorf("got %v", err)
	}

	out, _, err = drydock(t, append(fast, "-rows", "orders=300_000_000", "-json", "all.json", "-markdown", "all.md", "-sarif", "all.sarif", "-html", "all.html", "-write-safe", "safe", "db/0002_index.up.sql")...)
	if !errors.Is(err, errFindings) || !strings.Contains(out, "Nobody can change orders for") || !strings.Contains(out, "The way back works") {
		t.Errorf("one file: %v\n%s", err, out)
	}
	var r check.Report
	data, err := os.ReadFile("all.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &r); err != nil || len(r.Migrations) != 1 || r.Migrations[0].Safe.Verdict != "safe" {
		t.Errorf("the JSON says %v, %+v", err, r)
	}
	for name, want := range map[string]string{"all.md": report.Marker, "all.sarif": `"blocks-writes"`, "all.html": "<!doctype html>", "safe/0002_index.safe.sql": "CREATE INDEX CONCURRENTLY orders_total ON public.orders"} {
		if data, err := os.ReadFile(name); err != nil || !strings.Contains(string(data), want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestConfigurationAndExceptions(t *testing.T) {
	files := map[string]string{
		"drydock.json": `{"migrations": "db", "rows": {"orders": 300000000}, "sizes": [1000, 5000], "queries": "queries.sql",
			"allow": [{"rule": "blocks-writes", "migration": "0002_*", "reason": "the shop is closed at night"}, {"rule": "fails", "migration": "0002_*", "reason": "old"}]}`,
		"queries.sql": "SELECT total FROM orders WHERE id = $1;",
	}
	for name, content := range shop {
		if !strings.HasPrefix(name, "db/0003") {
			files[name] = content
		}
	}
	project(t, files)
	out, _, err := drydock(t, "check", "-no-advice")
	if err != nil || !strings.Contains(out, "Because: the shop is closed at night") || !strings.Contains(out, "of no use any more") {
		t.Errorf("got %v\n%s", err, out)
	}
}

func TestSinceARevision(t *testing.T) {
	project(t, shop)
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("git: %v\n%s", err, out)
		}
	}
	if err := os.Rename("db/0002_index.up.sql", "new.sql"); err != nil {
		t.Fatal(err)
	}
	git("init", "-q")
	git("add", "db/0001_shop.up.sql", "db/0003_note.up.sql")
	git("commit", "-q", "-m", "first")
	out, _, err := drydock(t, "check", "-since", "HEAD", "db")
	if err != nil || !strings.Contains(out, "nothing to check") {
		t.Errorf("nothing new: %v\n%s", err, out)
	}
	if err := os.Rename("new.sql", "db/0002_index.up.sql"); err != nil {
		t.Fatal(err)
	}
	earlier, targets, err := selection{paths: []string{"db"}, since: "HEAD"}.migrations(t.Context())
	if err != nil || len(earlier) != 2 || len(targets) != 1 || targets[0].Name != "0002_index" {
		t.Errorf("got %v, %v, %v", earlier, targets, err)
	}
	if _, _, err := drydock(t, "check", "-since", "--upload-pack=x", "db"); err == nil || !strings.Contains(err.Error(), "not a git revision") {
		t.Errorf("an option in the place of a revision: %v", err)
	}
	if _, _, err := drydock(t, "check", "-since", "nowhere", "db"); err == nil || errors.Is(err, errFindings) {
		t.Errorf("an unknown revision: %v", err)
	}
}

func TestSchemaFile(t *testing.T) {
	project(t, map[string]string{
		"structure.sql": "\\restrict x\nSET statement_timeout = 0;\nSELECT pg_catalog.set_config('search_path', '', false);\nCREATE TABLE public.orders (id bigint NOT NULL, total integer);\n" +
			"COPY public.orders (id, total) FROM stdin;\n1\t5\n\\.\n\nALTER TABLE ONLY public.orders ADD CONSTRAINT orders_pkey PRIMARY KEY (id);\n\\unrestrict x\n",
		"change.sql": "ALTER TABLE orders ADD CHECK (total > 0);",
	})
	out, _, err := drydock(t, "check", "-no-advice", "-sizes", "1000,5000", "-assume-rows", "5000", "-schema", "structure.sql", "change.sql")
	if err != nil || !strings.Contains(out, "SELECT count(*) FROM public.orders WHERE NOT (") {
		t.Errorf("got %v\n%s", err, out)
	}
}

func TestDemoExample(t *testing.T) {
	out, _, err := drydock(t, "demo", "-sizes", "1000,5000", "concurrently")
	if err != nil || !strings.Contains(out, "Statement 2 fails") || !strings.Contains(out, "A safer version, tested in the same way:") {
		t.Errorf("got %v\n%s", err, out)
	}
	if _, _, err := drydock(t, "demo", "nonsense"); err == nil || !strings.Contains(err.Error(), "bigint") {
		t.Errorf("got %v", err)
	}
}

func TestMistakesOnTheCommandLine(t *testing.T) {
	project(t, shop)
	t.Setenv("DATABASE_URL", "")
	for _, test := range []struct{ args, want string }{
		{"", "name a command"},
		{"chek", `no command "chek"`},
		{"check", "name a folder"},
		{"check nowhere", "no such file"},
		{"check -sizes x db", "not a list of numbers"},
		{"check -rows orders db", "write it as orders="},
		{"check -fail-on sometimes db", "not \"sometimes\""},
		{"check -config nowhere.json db", "nowhere.json"},
		{"check -pg-bin /nowhere db", "initdb"},
		{"snapshot", "set DATABASE_URL"},
	} {
		if test.args == "check -pg-bin /nowhere db" {
			t.Setenv("DRYDOCK_SERVER", "")
		}
		if _, _, err := drydock(t, strings.Fields(test.args)...); err == nil || errors.Is(err, errFindings) || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%q: got %v", test.args, err)
		}
	}
}

func TestExitCodes(t *testing.T) {
	for _, test := range []struct {
		args string
		code int
		says string
	}{
		{"rules", 0, ""},
		{"check -h", 0, "usage: drydock check"},
		{"check nowhere", exitTrouble, "drydock: stat nowhere: no such file"},
	} {
		var out, problems bytes.Buffer
		if code := execute(strings.Fields(test.args), &out, &problems); code != test.code || !strings.Contains(problems.String(), test.says) {
			t.Errorf("%s: exit code %d, %q", test.args, code, problems.String())
		}
	}
}

// On a server that is not ours, a migration must not reach out of its database.
func TestServerWideStatementsAreRefused(t *testing.T) {
	project(t, map[string]string{"1.sql": "CREATE TABLE t (a int);", "2.sql": "CREATE ROLE somebody;"})
	if os.Getenv("DRYDOCK_SERVER") == "" {
		c := pgtest.Connect(t, pgtest.Database(t, ""))
		t.Setenv("DRYDOCK_SERVER", "user=postgres host="+pgtest.Run(t, c, "SHOW unix_socket_directories").Rows[0].String(0)+" port="+pgtest.Run(t, c, "SHOW port").Rows[0].String(0))
	}
	if _, _, err := drydock(t, "check", "."); err == nil || !strings.Contains(err.Error(), "2, line 1: this statement is not run on a server that is not Drydock's own") {
		t.Errorf("got %v", err)
	}
}

func TestSnapshot(t *testing.T) {
	d := pgtest.Database(t, "CREATE TABLE orders (id int); INSERT INTO orders SELECT generate_series(1, 700); ANALYZE")
	c := pgtest.Connect(t, d)
	address := os.Getenv(pgtest.ServerEnv)
	if address == "" {
		address = "host=" + pgtest.Run(t, c, "SHOW unix_socket_directories").Rows[0].String(0) + " port=" + pgtest.Run(t, c, "SHOW port").Rows[0].String(0) +
			" user=postgres password=hunter2 dbname=" + d.Name()
	} else {
		at := strings.LastIndex(address, "/")
		address = address[:at+1] + d.Name()
	}
	project(t, shop)
	t.Setenv("DATABASE_URL", address)
	out, _, err := drydock(t, "snapshot", "-o", "stats.json")
	if err != nil || !strings.Contains(out, "sizes of 1 tables") || strings.Contains(out, "hunter2") {
		t.Fatalf("got %v, %s", err, out)
	}
	out, _, err = drydock(t, "check", "-no-advice", "-stats", "stats.json", "db/0002_index.up.sql")
	if err != nil || !strings.Contains(out, "Full size: orders 700 rows\n") || !strings.Contains(out, "at full size, measured") {
		t.Errorf("got %v\n%s", err, out)
	}
}
