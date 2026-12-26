package observe

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/pgtest"
)

func load(t *testing.T, d *cluster.Scratch, plan Plan, probes []Probe, bystanders map[int]Bystander) *Timeline {
	t.Helper()
	timeline, err := Load(pgtest.Context(t), d, plan, probes, bystanders)
	if err != nil {
		t.Fatal(err)
	}
	return timeline
}

func (t *Timeline) probe(name string) ProbeLine {
	for _, p := range t.Probes {
		if p.Name == name {
			return p
		}
	}
	return ProbeLine{}
}

// The queries wait for as long as the lock is held, which is until the end of the
// transaction and not of the statement.
func TestLoadShowsWhoWaits(t *testing.T) {
	d, probes := prepare(t, shop, 500, "orders", "users")
	timeline := load(t, d, planOf(t, "ALTER TABLE orders ADD note text; SELECT pg_sleep(0.3); CREATE INDEX ON users (email); SELECT pg_sleep(0.2)", true), probes, nil)
	if timeline.Error != "" || len(timeline.Steps) != 4 {
		t.Fatalf("got %+v", timeline)
	}
	for name, want := range map[string][2]float64{
		"SELECT orders": {350, 1000}, "UPDATE orders": {350, 1000}, "SELECT users": {0, 0}, "INSERT users": {100, 1000},
	} {
		if got := timeline.probe(name).Longest(); got < want[0] || got > want[1] {
			t.Errorf("%s waited for %.0f ms", name, got)
		}
	}
	if p := timeline.probe("SELECT users"); p.Calls < 5 || p.Usual <= 0 || p.Usual > 50 || p.Errors > 0 {
		t.Errorf("got %+v", p)
	}
	found := false
	for _, l := range timeline.Locks {
		if l.Table == "orders" && l.Mode.BlocksReads() && !l.Waiting {
			found = l.Length() > 400
		}
	}
	if !found {
		t.Errorf("locks: %+v", timeline.Locks)
	}
}

// A statement that takes no time still stops everyone, readers too, if it has to
// wait for a transaction that only reads.
func TestQueueBehindAWaitingMigration(t *testing.T) {
	d, probes := prepare(t, shop, 500, "orders", "users")
	c := pgtest.Connect(t, d)
	schema, err := catalog.Read(pgtest.Context(t), c)
	if err != nil {
		t.Fatal(err)
	}
	orders := []*catalog.Table{schema.Table("orders")}
	plan := planOf(t, "ALTER TABLE orders ADD note text", false)
	timeline := load(t, d, plan, probes, map[int]Bystander{0: {Tables: orders}})
	if got := timeline.probe("SELECT orders").Longest(); got < 300 {
		t.Errorf("the reader waited for only %.0f ms", got)
	}
	if got := timeline.probe("SELECT users").Longest(); got > 0 {
		t.Errorf("a query on another table waited for %.0f ms", got)
	}
	if len(timeline.Bystander) != 1 || timeline.Bystander[0].Length() < 400 {
		t.Errorf("the bystander: %+v", timeline.Bystander)
	}
	// Building an index with CONCURRENTLY waits as well, but nobody waits for it.
	timeline = load(t, d, planOf(t, "CREATE INDEX CONCURRENTLY i ON orders (user_id)", false), probes, map[int]Bystander{0: {Tables: orders, Writes: true}})
	if longest, name := timeline.Longest(); longest > 0 || timeline.End < 400 {
		t.Errorf("%s waited for %.0f ms, the migration took %.0f ms", name, longest, timeline.End)
	}
	// With a timeout, the migration gives up instead.
	timeline = load(t, d, planOf(t, "SET lock_timeout = '100ms'; ALTER TABLE orders ADD more text", false), probes, map[int]Bystander{1: {Tables: orders}})
	if longest, _ := timeline.Longest(); !strings.Contains(timeline.Error, "55P03") || longest > 350 {
		t.Errorf("got %q, and a wait of %.0f ms", timeline.Error, longest)
	}
}

func TestLoadNoticesBrokenQueries(t *testing.T) {
	d, probes := prepare(t, shop, 500, "orders")
	timeline := load(t, d, planOf(t, "ALTER TABLE orders DROP code", false), probes, nil)
	if p := timeline.probe("SELECT orders"); p.Errors == 0 || !strings.Contains(p.FirstError, "42703") {
		t.Errorf("got %+v", p)
	}
	if p := timeline.probe("DELETE orders"); p.Errors != 0 {
		t.Errorf("got %+v", p)
	}
}

func TestTimeAndDigest(t *testing.T) {
	ctx := pgtest.Context(t)
	base, _ := prepare(t, shop, 2000, "orders")
	before, err := Digest(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	d, err := base.Server().Create(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Drop(ctx)
	timings, err := Time(ctx, d, planOf(t, "ALTER TABLE orders ALTER total TYPE bigint; ALTER TABLE orders ADD extra int; UPDATE orders SET code = 'x' WHERE id = 7", true))
	if err != nil {
		t.Fatal(err)
	}
	if len(timings) != 3 || timings[0].Duration <= 0 || timings[0].WAL < 100_000 || timings[1].WAL > timings[0].WAL/2 {
		t.Errorf("got %+v", timings)
	}
	after, err := Digest(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	// Another type with the same values is no difference, and one changed row is.
	var differ []string
	for name, sum := range before {
		if after[name] != sum {
			differ = append(differ, name)
		}
	}
	if !reflect.DeepEqual(differ, []string{"orders.code"}) || after["orders.extra"] == "" {
		t.Errorf("different: %q", differ)
	}
}

// A sample can take a long time on a busy machine. The answer then shows a lock
// that is long gone, and it must not be blamed on the statement that runs now.
func TestSlowSamplesDoNotBlameTheNextStatement(t *testing.T) {
	ms := func(asked, answered, lastAsked, lastAnswered time.Duration) LockSpan {
		s := seen{asked * time.Millisecond, answered * time.Millisecond, lastAsked * time.Millisecond, lastAnswered * time.Millisecond}
		return LockSpan{Sure: since(0, s.sure().start, s.sure().end), Around: since(0, s.around().start, s.around().end)}
	}
	step := Span{Start: 100, End: 900}
	for _, test := range []struct {
		name   string
		lock   LockSpan
		inside float64
		found  bool
	}{
		{"asked before the statement, answered long after", ms(98, 400, 98, 400), 0, false},
		{"seen often before it, and once late", ms(10, 12, 99, 500), 0, false},
		{"a lock of the statement after it", ms(850, 1200, 1300, 1301), 0, false},
		{"held by the statement", ms(110, 112, 600, 602), 488, true},
		{"seen once", ms(500, 502, 500, 502), 0, true},
	} {
		if inside, found := test.lock.Within(step); inside != test.inside || found != test.found {
			t.Errorf("%s: got %v, %v", test.name, inside, found)
		}
	}
}
