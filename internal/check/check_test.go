package check

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/observe"
	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/source"
	"github.com/MohamedElGourany/drydock/internal/stats"
)

func quick(t *testing.T, targets ...source.Migration) Options {
	return Options{Schema: split(t, shop), Targets: targets, Sizes: []int64{1000, 5000}, Repeats: 1, WithoutAdvice: true}
}

func (m *MigrationReport) finding(rule string) *Finding {
	for i := range m.Findings {
		if m.Findings[i].Rule == rule {
			return &m.Findings[i]
		}
	}
	return nil
}

func rules(m MigrationReport) []string {
	var list []string
	for _, f := range m.Findings {
		if s := string(f.Level) + " " + f.Rule; !slices.Contains(list, s) {
			list = append(list, s)
		}
	}
	slices.Sort(list)
	return list
}

// The same statement is harmless on a small table and not on a large one, and
// the size comes from the statistics of production.
func TestSizeDecides(t *testing.T) {
	index := migration(t, "m", "CREATE INDEX i ON orders (note)")
	for rows, want := range map[int64]string{3000: "warning brief-lock", 500_000_000: "error blocks-writes"} {
		opt := quick(t, index)
		opt.Stats = &stats.Stats{Tables: map[string]stats.Table{"public.orders": {Rows: rows}}}
		m := run(t, opt).Migrations[0]
		if got := rules(m); !slices.Equal(got, []string{want}) {
			t.Errorf("with %d rows: %q", rows, got)
		}
		s := m.Statements[0]
		if last := s.Measured[len(s.Measured)-1].Rows; last != min(rows, 5000) || m.Tables[0].Rows != rows || m.Tables[0].Assumed {
			t.Errorf("measured with %d rows, for a table with %+v", last, m.Tables[0])
		}
	}
}

func TestLockTimeoutIsRecognized(t *testing.T) {
	for sql, want := range map[string]Level{
		"ALTER TABLE orders ADD x int":                                                                      Warning,
		"SET lock_timeout = '1s'; ALTER TABLE orders ADD x int":                                             Note,
		"SET LOCAL lock_timeout TO 500; ALTER TABLE orders ADD x int":                                       Note,
		"SET lock_timeout = '1s'; SET lock_timeout = 0; ALTER TABLE orders ADD x int":                       Warning,
		"SET lock_timeout = '1s'; SET lock_timeout TO DEFAULT; ALTER TABLE orders ADD x int":                Warning,
		"SET statement_timeout = '1s'; ALTER TABLE orders ADD x int; SET lock_timeout = '1s'; SELECT 1":     Warning,
		"SET lock_timeout = '1s'; ALTER TABLE orders ADD x int; CREATE INDEX CONCURRENTLY i ON orders (id)": Note,
	} {
		m := run(t, quick(t, source.Migration{Name: "m", Up: split(t, sql)})).Migrations[0]
		if f := m.finding(BriefLock); f == nil || f.Level != want {
			t.Errorf("%s: got %+v", sql, f)
		}
	}
}

// A long transaction in the way has to show up in the text, with a time.
func TestQueueIsReported(t *testing.T) {
	m := run(t, quick(t, migration(t, "m", "ALTER TABLE orders ADD x int"))).Migrations[0]
	if longest, _ := m.Queue.Longest(); longest < 300 {
		t.Errorf("the longest wait was %.0f ms", longest)
	}
	if f := m.finding(BriefLock); !strings.Contains(f.Detail, "a query waited for") {
		t.Errorf("got %s", f.Detail)
	}
}

func TestFindingsAboutTheSchema(t *testing.T) {
	tests := []struct {
		name, sql string
		queries   []string
		want      []string
	}{
		{"new table", "CREATE TABLE extra (id int PRIMARY KEY); CREATE INDEX ON extra (id)", nil, nil},
		{"dropped table", "DROP TABLE logs", nil, []string{"warning breaks-queries", "warning brief-lock", "warning loses-data"}},
		{"truncate", "TRUNCATE logs", nil, []string{"warning brief-lock", "warning loses-data"}},
		{"a query of the user breaks", "ALTER TABLE orders RENAME note TO remark", []string{"SELECT note FROM orders WHERE id = $1 AND state = $2", "SELECT broken"},
			[]string{"error breaks-queries", "warning breaks-queries", "warning brief-lock"}},
		{"sequence", "ALTER TABLE orders ALTER id TYPE bigint", nil, []string{"warning brief-lock", "warning sequence-limit"}},
		{"required without a default", "ALTER TABLE orders ADD x int; ALTER TABLE orders ADD y int NOT NULL DEFAULT 0; ALTER TABLE orders ALTER y DROP DEFAULT", nil,
			[]string{"warning breaks-queries", "warning brief-lock"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			opt := quick(t, migration(t, "m", test.sql))
			opt.AssumedRows, opt.Queries = 5000, test.queries
			m := run(t, opt).Migrations[0]
			got := slices.DeleteFunc(rules(m), func(s string) bool { return strings.HasSuffix(s, Deadlock) }) // by chance
			if !slices.Equal(got, test.want) {
				t.Errorf("got  %q\nwant %q\n%+v", got, test.want, m.Findings)
			}
			if len(test.queries) > 0 && !slices.ContainsFunc(m.Notes, func(n string) bool { return strings.Contains(n, "does not work before the migration") }) {
				t.Errorf("nothing is said about the query that never worked: %q", m.Notes)
			}
		})
	}
}

// CREATE INDEX CONCURRENTLY fails in a file that a tool runs in one transaction.
// The advice takes the file apart, so that it works.
func TestFailingInATransaction(t *testing.T) {
	opt := quick(t, migration(t, "m", "ALTER TABLE orders ADD x int; CREATE INDEX CONCURRENTLY i ON orders (x)"))
	opt.WithoutAdvice = false
	m := run(t, opt).Migrations[0]
	f := m.finding(Fails)
	if f == nil || f.Statement != 2 || !strings.Contains(f.Detail, "cannot run inside a transaction block") {
		t.Fatalf("got %+v", m.Findings)
	}
	if m.Safe == nil || m.Safe.Verdict != "safe" || !strings.Contains(m.Safe.SQL, "SET lock_timeout = 0;\n\nCREATE INDEX CONCURRENTLY i") {
		t.Errorf("got %+v", m.Safe)
	}
}

// On an empty table, it is over too quickly for its locks to be seen.
func TestStatementsOutsideOfTransactionsNameTheirTables(t *testing.T) {
	for _, sql := range []string{"VACUUM FULL logs", "REINDEX INDEX CONCURRENTLY logs_pkey"} {
		m := run(t, quick(t, source.Migration{Name: "m", Up: split(t, sql)})).Migrations[0]
		if s := m.Statements[0]; len(m.Tables) != 1 || m.Tables[0].Name != "logs" || !s.Estimate.Grows || s.Estimate.Rows != DefaultAssumedRows ||
			len(s.Locks) == 0 || s.Locks[0].Table != "logs" {
			t.Errorf("%s: tables %+v, estimate %+v, locks %+v", sql, m.Tables, s.Estimate, s.Locks)
		}
	}
}

// Some locks of such statements are there for a moment only, or on something that
// nobody uses any more. Whether a sample catches them is chance, so here they are
// always caught.
func TestMomentaryLocksAreNotTakenForLongOnes(t *testing.T) {
	step := func(start, end float64) []observe.StepSpan {
		return []observe.StepSpan{{Step: 0, Span: observe.Span{Start: start, End: end}}}
	}
	exclusive := func(start, end float64, waiting bool) observe.LockSpan {
		s := observe.Span{Start: start, End: end}
		return observe.LockSpan{Table: "logs", Mode: lockmode.AccessExclusive, Waiting: waiting, Sure: s, Around: s}
	}
	for _, test := range []struct {
		name  string
		run   observe.Timeline
		share float64
	}{
		{"cutting off empty pages", observe.Timeline{Steps: step(0, 1000), Locks: []observe.LockSpan{exclusive(990, 996, false)}}, 0.01},
		{"the whole time", observe.Timeline{Steps: step(0, 1000), Locks: []observe.LockSpan{exclusive(2, 1000, false)}}, 1},
		{"after it had to wait", observe.Timeline{Steps: step(0, 450), Locks: []observe.LockSpan{exclusive(2, 400, true), exclusive(400, 450, false)}}, 1},
	} {
		ev := &evaluation{in: &observe.Inspection{Results: []observe.Result{{Alone: true}}}}
		ev.addSampledLocks(&test.run)
		if locks := ev.in.Results[0].Locks; len(locks) != 1 || math.Abs(locks[0].Share-test.share) > 0.001 {
			t.Errorf("%s: got %+v", test.name, locks)
		}
	}
}

func TestMigrationsThatFail(t *testing.T) {
	broken := migration(t, "broken", "ALTER TABLE orders ADD x int; ALTER TABLE nothing ADD x int")
	report := run(t, quick(t, broken, migration(t, "next", "SELECT 1")))
	if len(report.Migrations) != 1 {
		t.Fatalf("%d reports", len(report.Migrations))
	}
	m := report.Migrations[0]
	if f := m.finding(Fails); f == nil || f.Statement != 2 || f.Level != Error || len(m.Notes) != 1 || m.Statements[1].Error == "" {
		t.Errorf("got %+v, notes %q", m.Findings, m.Notes)
	}
	opt := quick(t, migration(t, "m", "SELECT 1"))
	opt.Earlier = []source.Migration{broken}
	if _, err := Run(pgtest.Context(t), pgtest.Server(t), opt); err == nil || !strings.Contains(err.Error(), "the earlier migration broken cannot be applied") {
		t.Errorf("got %v", err)
	}
}

// Each migration sees what the one before it did.
func TestMigrationsBuildOnEachOther(t *testing.T) {
	report := run(t, quick(t, migration(t, "1", "CREATE TABLE extra (id int PRIMARY KEY)"), migration(t, "2", "ALTER TABLE extra ADD x int DEFAULT random()")))
	m := report.Migrations[1]
	if s := m.Statements[0]; s.Error != "" || !slices.Equal(s.Rewritten, []string{"extra"}) || len(m.Findings) == 0 {
		t.Errorf("got %+v and %+v", s, m.Findings)
	}
}

func TestReversal(t *testing.T) {
	tests := []struct {
		name, up, down string
		want           []string // rules, without those about locks
	}{
		{"clean", "ALTER TABLE users ADD x int", "ALTER TABLE users DROP x", nil},
		{"does not run", "ALTER TABLE users ADD x int", "ALTER TABLE users DROP y", []string{DownFails}},
		{"cannot go up again", "CREATE TABLE extra ()", "SELECT 1", []string{DownFails}},
		{"another schema", "ALTER TABLE users ALTER age SET NOT NULL", "ALTER TABLE users ALTER age DROP NOT NULL, ALTER name SET NOT NULL", []string{DownDiffers}},
		{"other values", "ALTER TABLE users DROP name", "ALTER TABLE users ADD name text", []string{BreaksQueries, LosesData, DownDiffers}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := migration(t, "m", test.up)
			m.Down, m.HasDown, m.DownOneTransaction = split(t, test.down), true, true
			opt := quick(t, m)
			opt.AssumedRows = 5000
			r := run(t, opt).Migrations[0]
			for _, rule := range []string{DownFails, DownDiffers, LosesData} {
				if (r.finding(rule) != nil) != slices.Contains(test.want, rule) {
					t.Errorf("%s: got %+v, reversal %+v", rule, r.Findings, r.Reversal)
				}
			}
		})
	}
}

func TestNothingIsLeftOnTheServer(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, ""))
	databases := func() int64 {
		return pgtest.Run(t, c, `SELECT count(*) FROM pg_database WHERE datname LIKE 'drydock\_%'`).Rows[0].Int(0)
	}
	before := databases()
	m := migration(t, "m", "CREATE INDEX ON logs (at)")
	m.Down, m.HasDown = split(t, "DROP INDEX logs_at_idx"), true
	opt := quick(t, m, migration(t, "next", "ALTER TABLE users ADD x int"))
	opt.WithoutAdvice = false
	run(t, opt)
	run(t, quick(t, migration(t, "fails", "SELECT nothing")))
	if after := databases(); after != before {
		t.Errorf("there were %d databases, and now there are %d", before, after)
	}
}

func TestMissingRolesAreCreated(t *testing.T) {
	if !pgtest.Server(t).Own() {
		t.Skip("only on a temporary server")
	}
	opt := quick(t, migration(t, "m", "ALTER TABLE t OWNER TO \"App User\"; GRANT SELECT ON t TO report"))
	opt.Schema = split(t, "CREATE TABLE t (id int PRIMARY KEY); ALTER TABLE t OWNER TO shop_owner")
	if m := run(t, opt).Migrations[0]; m.finding(Fails) != nil {
		t.Errorf("got %+v", m.Findings)
	}
}

func TestPrechecksFindBadRows(t *testing.T) {
	ctx := pgtest.Context(t)
	d := pgtest.Database(t, `CREATE TABLE users (id int PRIMARY KEY, email text, age int); CREATE TABLE orders (id int, user_id int);
		INSERT INTO users VALUES (1, 'a', 20), (2, 'a', 10), (3, NULL, NULL), (4, NULL, 30); INSERT INTO orders VALUES (1, 1), (2, 9), (3, NULL)`)
	c := pgtest.Connect(t, d)
	before, err := catalog.Read(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	pgtest.Run(t, c, `BEGIN; DELETE FROM orders; DELETE FROM users; ALTER TABLE users ALTER age SET NOT NULL, ADD CHECK (age > 17), ADD UNIQUE (email);
		ALTER TABLE orders ADD FOREIGN KEY (user_id) REFERENCES users`)
	after, err := catalog.Read(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	pgtest.Run(t, c, "ROLLBACK")
	queries := prechecks(before, after)
	if len(queries) != 4 {
		t.Fatalf("got %q", queries)
	}
	for _, q := range queries {
		// Each finds exactly one problem: a row, or a group of equal ones.
		r := pgtest.Run(t, c, q)
		if len(r.Rows) != 1 || len(r.Rows[0]) == 1 && r.Rows[0].Int(0) != 1 {
			t.Errorf("%s: got %q", q, r.Rows)
		}
	}
}

func TestExtrapolate(t *testing.T) {
	line := []Measurement{{1000, 1.5}, {10_000, 6}, {100_000, 51}} // 1 ms and 0.5 ms for 1,000 rows
	e := extrapolate(line, 10_000_000, true, false)
	if !e.Grows || math.Abs(e.Mid-5001) > 60 || e.Low > e.Mid/1.5 || e.High < e.Mid*1.5 {
		t.Errorf("got %+v", e)
	}
	near := extrapolate(line, 200_000, true, false)
	if near.High/near.Low >= e.High/e.Low {
		t.Error("the range does not get wider with the distance")
	}
	if e := extrapolate([]Measurement{{1000, 1.2}, {100_000, 1.1}}, 10_000_000, false, false); e.Grows || e.High > 2 {
		t.Errorf("a constant time became %+v", e)
	}
	// Even if nothing in the statistics of the server says so, growth is growth.
	if e := extrapolate([]Measurement{{1000, 1}, {100_000, 80}}, 10_000_000, false, false); !e.Grows || e.Mid < 5000 {
		t.Errorf("got %+v", e)
	}
	// Noise must not lead to negative times or worse.
	for _, points := range [][]Measurement{{{1000, 9}, {2000, 3}}, {{1000, 0}, {2000, 0}}, {{5, 1}}, nil} {
		e := extrapolate(points, 1_000_000, true, true)
		if e.Low < 0 || e.Low > e.Mid || e.Mid > e.High || math.IsNaN(e.Mid) || math.IsInf(e.High, 0) {
			t.Errorf("%v gave %+v", points, e)
		}
	}
}

func TestWords(t *testing.T) {
	for ms, want := range map[float64]string{0.4: "under 1 ms", 3.4: "3 ms", 317: "320 ms", 4210: "4.2 s", 65_000: "65 s", 400_000: "7 min", 9 * 3600_000: "9 h"} {
		if got := Duration(ms); got != want {
			t.Errorf("%v: got %s, want %s", ms, got, want)
		}
	}
	if got := Range(Estimate{Low: 3000, High: 9100}); got != "3.0 to 9.1 s" {
		t.Errorf("got %s", got)
	}
	if got := Count(1234567) + " " + Count(12) + " " + Bytes(5_900_000_000); got != "1,234,567 12 5.9 GB" {
		t.Errorf("got %s", got)
	}
}

// What a statement keeps locked is only over at the end of the transaction, so
// the time of later statements counts as well.
func TestWindowsAddUp(t *testing.T) {
	opt := quick(t, migration(t, "m", "ALTER TABLE users ADD x int; SELECT pg_sleep(0.4); SELECT pg_sleep(0.3)"))
	opt.MaxBlocking = 600 * time.Millisecond
	m := run(t, opt).Migrations[0]
	f := m.finding(BlocksReads)
	if f == nil || f.Table != "users" || f.Statement != 1 || !strings.Contains(f.Detail, "while statement 2 does most of the work") {
		t.Errorf("got %+v", m.Findings)
	}
	if got := slices.IndexFunc(m.Load.Probes, func(p observe.ProbeLine) bool { return p.Name == "SELECT users" && p.Longest() > 600 }); got < 0 {
		t.Errorf("no reader waited for all of it: %+v", m.Load.Probes)
	}
}

// Between the two parts of a rename, old and new code run at the same time.
func TestRenameServesOldAndNewCode(t *testing.T) {
	opt := quick(t, migration(t, "m", "ALTER TABLE orders RENAME state TO status"))
	opt.WithoutAdvice, opt.AssumedRows = false, 1000
	safe := run(t, opt).Migrations[0].Safe
	if safe == nil || safe.Verdict != "safe" || safe.Phases != 2 {
		t.Fatalf("got %+v", safe)
	}
	d := pgtest.Database(t, shop+"INSERT INTO users (email) VALUES ('a'); INSERT INTO orders (user_id, state) VALUES (1, 'open'), (1, 'paid')")
	c := pgtest.Connect(t, d)
	for phase := 1; phase <= 2; phase++ {
		for _, step := range safe.Steps {
			if step.Phase == phase {
				for _, s := range split(t, step.SQL) {
					pgtest.Run(t, c, s.Text)
				}
			}
		}
		if phase == 1 {
			for _, sql := range []string{
				"INSERT INTO orders (user_id, state) VALUES (1, 'old')", "INSERT INTO orders (user_id, status) VALUES (1, 'new')", "INSERT INTO orders (user_id) VALUES (1)",
				"UPDATE orders SET state = 'by old' WHERE id = 1", "UPDATE orders SET status = 'by new' WHERE id = 2",
			} {
				pgtest.Run(t, c, sql)
			}
			if r := pgtest.Run(t, c, "SELECT id FROM orders WHERE state IS DISTINCT FROM status"); len(r.Rows) > 0 {
				t.Errorf("the columns differ in %d rows", len(r.Rows))
			}
		}
	}
	if got := pgtest.Run(t, c, "SELECT string_agg(status, ', ' ORDER BY id) FROM orders").Rows[0].String(0); got != "by old, by new, old, new, open" {
		t.Errorf("got %s", got)
	}
}

// A machine that is busy for a moment must not make a quick statement look like
// one that takes longer the more rows there are.
func TestHiccupIsMeasuredAgain(t *testing.T) {
	for _, c := range []struct {
		name  string
		again []time.Duration
		runs  int
		grows bool
	}{
		{"one hiccup", []time.Duration{time.Millisecond}, 1, false},
		{"two in a row", []time.Duration{50 * time.Millisecond, time.Millisecond}, 2, false},
		{"slow each time", []time.Duration{60 * time.Millisecond, 55 * time.Millisecond, 70 * time.Millisecond}, 3, true},
	} {
		ev := &evaluation{
			in:       &observe.Inspection{Results: make([]observe.Result, 1)},
			measured: [][]Measurement{{{1000, 1}, {5000, 80}}},
		}
		runs := 0
		err := ev.confirm(func() ([]observe.Timing, error) {
			runs++
			return []observe.Timing{{Duration: c.again[runs-1]}}, nil
		})
		e := extrapolate(ev.measured[0], 1_000_000, false, false)
		if err != nil || runs != c.runs || e.Grows != c.grows {
			t.Errorf("%s: %d more runs, %+v, %v", c.name, runs, e, err)
		}
	}
}
