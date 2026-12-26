package check

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/MohamedElGourany/drydock/internal/observe"
	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/source"
)

// TestTrial finds out how far off the estimates are: it measures small sizes as
// usual, extrapolates, and then runs the statement at the size it guessed for.
//
//	DRYDOCK_TRIAL=3000000 go test -run TestTrial -v -timeout 30m ./internal/check
func TestTrial(t *testing.T) {
	rows, err := strconv.ParseInt(os.Getenv("DRYDOCK_TRIAL"), 10, 64)
	if err != nil {
		t.Skip("set DRYDOCK_TRIAL to a number of rows, such as 3000000")
	}
	ctx := t.Context()
	fmt.Printf("%-34s %22s %10s %10s\n", "with "+Count(rows)+" rows", "estimated range", "middle", "measured")
	for _, test := range []struct{ name, sql string }{
		{"create an index on numbers", "CREATE INDEX i ON orders (total)"},
		{"create an index on text", "CREATE INDEX i ON orders (note)"},
		{"set not null", "ALTER TABLE orders ALTER note SET NOT NULL"},
		{"add a foreign key", "ALTER TABLE orders ADD FOREIGN KEY (user_id) REFERENCES users"},
		{"int to bigint, with two indexes", "ALTER TABLE orders ALTER total TYPE bigint"},
		{"change every row", "UPDATE orders SET total = 1"},
	} {
		opt := Options{Schema: split(t, `CREATE TABLE users (id int PRIMARY KEY); CREATE TABLE orders (id serial PRIMARY KEY, user_id int, total int, note text);
			CREATE INDEX ON orders (user_id)`), Targets: []source.Migration{migration(t, "m", test.sql)}, AssumedRows: rows, WithoutAdvice: true}
		report, err := Run(ctx, pgtest.Server(t), opt)
		if err != nil {
			t.Fatal(err)
		}
		e := &engine{ctx: ctx, srv: pgtest.Server(t), opt: opt}
		e.opt.Progress = func(string) {}
		if e.state, err = e.srv.Create(ctx, nil); err != nil {
			t.Fatal(err)
		}
		c := pgtest.Connect(t, e.state)
		if err := observe.Apply(ctx, c, observe.NewPlan(opt.Schema, false)); err != nil {
			t.Fatal(err)
		}
		c.Close()
		j := &job{engine: e, m: &opt.Targets[0], report: &MigrationReport{}}
		if _, _, _, err := j.discover(); err != nil {
			t.Fatal(err)
		}
		b, err := j.fill(rows)
		if err != nil {
			t.Fatal(err)
		}
		timings, err := observe.Time(ctx, b.d, observe.PlanUp(j.m))
		if err != nil {
			t.Fatal(err)
		}
		est := report.Migrations[0].Statements[0].Estimate
		fmt.Printf("%-34s %22s %10s %10s\n", test.name, Range(*est), Duration(est.Mid), Duration(float64(timings[0].Duration.Microseconds())/1000))
		if err := b.d.Drop(ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.state.Drop(ctx); err != nil {
			t.Fatal(err)
		}
	}
}
