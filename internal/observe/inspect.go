package observe

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

// Lock is a table lock on something that existed before the migration.
type Lock struct {
	Relation string        `json:"relation"`
	Table    string        `json:"table"` // that an index belongs to, or the relation
	Mode     lockmode.Mode `json:"mode"`
	// Since is the step that took it.
	Since int `json:"since"`
	// Share is the part of the step during which it was held, for statements that
	// run outside of a transaction. They can take a lock for a moment only. It is 0
	// if that was not measured.
	Share float64 `json:"share,omitempty"`
}

// Blocked is a query that had to wait while the migration held its locks.
type Blocked struct {
	Probe string `json:"probe"`
	Kind  string `json:"kind"`
	Table string `json:"table"` // on which it waited
	// Rows tells that it waited for locked rows, and not for the table.
	Rows  bool          `json:"rows"`
	Wants lockmode.Mode `json:"wants"`
	Held  lockmode.Mode `json:"held"`
	// Since is the step that took the lock in the way.
	Since int `json:"since"`
}

// Read says how many rows of a table a statement went through.
type Read struct {
	Table  string `json:"table"`
	Tuples int64  `json:"tuples"`
	Rows   int64  `json:"rows"` // in the table
}

// Result is what one step did.
type Result struct {
	Step    int
	Tag     string
	Err     error
	Notices []string
	// Locks are those that the step added, Held all that are held after it.
	Locks, Held []Lock
	// Open tells that the transaction goes on, so that the locks stay.
	Open bool
	// Alone tells that the statement refuses to run in a transaction. Its locks
	// were found by looking while it ran.
	Alone     bool
	Blocked   []Blocked
	Reads     []Read
	Rewritten []string // tables with a new file
	Truncated bool
	Built     []string // indexes built on tables that had rows
	Written   map[string]int64
	Changes   []catalog.Change
	// Before and After are the schemas around the step. They are nil for BEGIN and
	// its relatives, and After is nil if the step failed.
	Before, After *catalog.Schema
	// TimeZone and DateStyle of the session decide how some types are converted.
	TimeZone, DateStyle string
}

// Inspection is the result of going through a migration step by step.
type Inspection struct {
	Results []Result
	// Before and After are the schemas around the whole migration.
	Before, After *catalog.Schema
	// Err is the first error. The migration was rolled back as far as possible.
	Err error
}

// Inspect runs a plan and stops after each step, with its transaction still
// open. Then it takes down the locks, the changes, and what was read, and has
// each probe try to run.
func Inspect(ctx context.Context, d *cluster.Scratch, plan Plan, probes []Probe) (*Inspection, error) {
	c, err := d.Connect(ctx, "drydock migration")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	watcher, err := d.Connect(ctx, "drydock watcher")
	if err != nil {
		return nil, err
	}
	defer watcher.Close()
	rels, err := readRelations(ctx, watcher)
	if err != nil {
		return nil, err
	}
	probers, err := openProbers(ctx, d, probes)
	if err != nil {
		return nil, err
	}
	defer closeProbers(probers)
	in := &inspector{d: d, c: c, watcher: watcher, rels: rels, probers: probers, plan: plan, rows: map[string]int64{}}
	if in.schema, err = catalog.Read(ctx, watcher); err != nil {
		return nil, err
	}
	for _, t := range in.schema.Tables {
		if t.Kind == "r" || t.Kind == "m" {
			r, err := watcher.Query(ctx, "SELECT reltuples::bigint FROM pg_class WHERE oid = $1", t.OID)
			if err != nil {
				return nil, err
			}
			in.rows[t.String()] = max(r.Rows[0].Int(0), 0)
		}
	}
	out := &Inspection{Before: in.schema}
	err = plan.each(ctx, c, func(i int) error {
		result, err := in.step(ctx, i)
		if result != nil {
			out.Results = append(out.Results, *result)
			if err == nil {
				err = result.Err
			}
		}
		return err
	})
	var pgErr *pgwire.Error
	if err != nil && !errors.As(err, &pgErr) {
		return nil, err
	}
	out.Err = err
	if out.After, err = catalog.Read(ctx, watcher); err != nil {
		return nil, err
	}
	return out, nil
}

type inspector struct {
	d       *cluster.Scratch
	c       *pgwire.Conn // runs the migration
	watcher *pgwire.Conn
	rels    relations
	probers []*prober
	plan    Plan
	schema  *catalog.Schema // before the current step
	rows    map[string]int64
	held    []Lock
}

// Statements that end or refuse transactions have to run without ours around them.
const (
	activeTransaction  = "25001"
	invalidTermination = "2D000"
)

func (in *inspector) step(ctx context.Context, i int) (*Result, error) {
	step := in.plan.Steps[i]
	if step.control() != sqltext.NoControl {
		return in.control(ctx, i)
	}
	if in.c.InTransaction() {
		result, err := in.inside(ctx, i)
		if result != nil {
			result.Open = true
		}
		return result, err
	}
	if !sqltext.OutsideTransaction(step.SQL) {
		// The statement is its own transaction. Doing that by hand makes it
		// possible to stop before the end and look at its locks.
		if _, err := in.c.Exec(ctx, "BEGIN"); err != nil {
			return nil, err
		}
		result, err := in.inside(ctx, i)
		if err != nil {
			return nil, err
		}
		in.held = nil
		if code := pgwire.Code(result.Err); code != activeTransaction && code != invalidTermination {
			if result.Err == nil {
				_, result.Err = in.c.Exec(ctx, "COMMIT")
			}
			rollback(in.c)
			return result, nil
		}
		rollback(in.c)
	}
	return in.alone(ctx, i)
}

// control runs BEGIN, COMMIT and the like.
func (in *inspector) control(ctx context.Context, i int) (*Result, error) {
	r, err := in.plan.Steps[i].run(ctx, in.c)
	result := &Result{Step: i, Err: err, Open: in.c.InTransaction()}
	if err != nil {
		return result, nil
	}
	result.Tag = r.Tag
	if !result.Open {
		in.held = nil
		// After a ROLLBACK, the schema is another one than after the last step.
		if in.schema, err = catalog.Read(ctx, in.watcher); err != nil {
			return nil, err
		}
	}
	result.Held = in.held
	return result, nil
}

// inside runs a step in an open transaction and looks around before going on.
func (in *inspector) inside(ctx context.Context, i int) (*Result, error) {
	step, result := in.plan.Steps[i], &Result{Step: i}
	in.c.OnNotice = func(e *pgwire.Error) { result.Notices = append(result.Notices, e.Severity+": "+e.Message) }
	before, err := in.counters(ctx, in.c, true)
	if err != nil {
		return nil, err
	}
	r, err := step.run(ctx, in.c)
	in.c.OnNotice = nil
	if err != nil {
		result.Err = err
		return result, nil
	}
	result.Tag = r.Tag
	// The locks come first, before our own queries can add any.
	if err := in.newLocks(ctx, result); err != nil {
		return nil, err
	}
	after, err := in.counters(ctx, in.c, true)
	if err != nil {
		return nil, err
	}
	in.compareCounters(result, before, after)
	schema, err := catalog.Read(ctx, in.c)
	if err != nil {
		return nil, err
	}
	in.compareSchemas(result, step, schema)
	result.Blocked, err = in.tryProbes(ctx)
	return result, err
}

// alone runs a statement that cannot be stopped halfway. Its locks are sampled
// while it runs. Whether anyone has to wait is for Load to find out.
func (in *inspector) alone(ctx context.Context, i int) (*Result, error) {
	step, result := in.plan.Steps[i], &Result{Step: i, Alone: true}
	before, err := in.flushedCounters(ctx)
	if err != nil {
		return nil, err
	}
	monitor, err := startMonitor(ctx, in.d, in.c.PID(), in.rels, time.Now())
	if err != nil {
		return nil, err
	}
	in.c.OnNotice = func(e *pgwire.Error) { result.Notices = append(result.Notices, e.Severity+": "+e.Message) }
	r, runErr := step.run(ctx, in.c)
	in.c.OnNotice = nil
	locks, _, err := monitor.stop()
	if err != nil {
		return nil, err
	}
	if runErr != nil {
		result.Err = runErr
	} else {
		result.Tag = r.Tag
	}
	after, err := in.flushedCounters(ctx)
	if err != nil {
		return nil, err
	}
	in.compareCounters(result, before, after)
	schema, err := catalog.Read(ctx, in.watcher)
	if err != nil {
		return nil, err
	}
	in.compareSchemas(result, step, schema)
	for _, l := range locks {
		rel, ok := in.rels[l.relation]
		if !ok || !l.granted {
			continue
		}
		// REINDEX and DROP INDEX with CONCURRENTLY lock the old index exclusively at
		// the very end, to remove it. By then they have waited until nobody uses it
		// any more, so this lock is in nobody's way.
		if _, index := schema.OwnerOf(rel.oid); index == nil && rel.isIndex() {
			continue
		}
		lock := Lock{Relation: rel.name, Table: rel.table, Mode: l.mode, Since: i}
		if !slices.Contains(result.Locks, lock) {
			result.Locks = append(result.Locks, lock)
		}
	}
	SortLocks(result.Locks)
	return result, nil
}

// newLocks finds out what the migration holds now that it did not hold before.
func (in *inspector) newLocks(ctx context.Context, result *Result) error {
	r, err := in.watcher.Query(ctx, "SELECT DISTINCT relation, mode FROM pg_locks WHERE pid = $1 AND locktype = 'relation' AND granted AND relation = ANY ($2::oid[])",
		in.c.PID(), in.rels.oids())
	if err != nil {
		return err
	}
	for _, row := range r.Rows {
		rel := in.rels[uint32(row.Int(0))]
		lock := Lock{Relation: rel.name, Table: rel.table, Mode: lockmode.Parse(row.String(1)), Since: result.Step}
		if !slices.ContainsFunc(in.held, func(h Lock) bool { return h.Relation == lock.Relation && h.Mode == lock.Mode }) {
			result.Locks = append(result.Locks, lock)
		}
	}
	SortLocks(result.Locks)
	in.held = slices.Concat(in.held, result.Locks)
	result.Held = in.held
	return nil
}

// SortLocks puts the strongest first.
func SortLocks(locks []Lock) {
	slices.SortFunc(locks, func(a, b Lock) int {
		if a.Mode != b.Mode {
			return int(b.Mode - a.Mode)
		}
		return strings.Compare(a.Relation, b.Relation)
	})
}

type counter struct{ read, written int64 }

// counters reads how many rows were read, from the tables or from their indexes,
// and how many were written. The server counts that for every statement, also for
// what ALTER TABLE does inside. With own, only this transaction counts.
func (in *inspector) counters(ctx context.Context, c *pgwire.Conn, own bool) (map[string]counter, error) {
	view, function := "pg_stat_all_tables", "pg_stat_get_tuples_returned"
	if own {
		view, function = "pg_stat_xact_all_tables", "pg_stat_get_xact_tuples_returned"
	}
	r, err := c.Query(ctx, `SELECT CASE schemaname WHEN 'public' THEN '' ELSE schemaname || '.' END || relname,
			seq_tup_read + coalesce((SELECT sum(`+function+`(i.indexrelid)) FROM pg_index i WHERE i.indrelid = relid), 0)::bigint, n_tup_ins + n_tup_upd + n_tup_del
		FROM `+view+` WHERE schemaname NOT LIKE 'pg\_%' AND schemaname <> 'information_schema'`)
	if err != nil {
		return nil, err
	}
	all := map[string]counter{}
	for _, row := range r.Rows {
		all[row.String(0)] = counter{row.Int(1), row.Int(2)}
	}
	return all, nil
}

// flushedCounters reads the counters that all sessions share. A session reports
// to them with a delay, which has to be waited for.
func (in *inspector) flushedCounters(ctx context.Context) (map[string]counter, error) {
	if in.d.Server().Version() >= 15 {
		if _, err := in.c.Query(ctx, "SELECT pg_stat_force_next_flush()"); err != nil {
			return nil, err
		}
	} else {
		// Version 14 has no such function. A session only reports at the end of a
		// transaction, and not more often than twice a second, and what is read can be
		// half a second old. So: wait, have it report, and wait again.
		sleep(ctx, 600*time.Millisecond)
		if _, err := in.c.Query(ctx, "SELECT 1"); err != nil {
			return nil, err
		}
		sleep(ctx, 600*time.Millisecond)
	}
	if _, err := in.watcher.Query(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
		return nil, err
	}
	return in.counters(ctx, in.watcher, false)
}

func (in *inspector) compareCounters(result *Result, before, after map[string]counter) {
	result.Written = map[string]int64{}
	for table, now := range after {
		if n := now.read - before[table].read; n > 0 && in.rows[table] > 0 {
			result.Reads = append(result.Reads, Read{table, n, in.rows[table]})
		}
		if n := now.written - before[table].written; n > 0 {
			result.Written[table] = n
		}
	}
	slices.SortFunc(result.Reads, func(a, b Read) int { return strings.Compare(a.Table, b.Table) })
}

// compareSchemas notes the changes and the new files. A table with the same
// number and another file was written anew.
func (in *inspector) compareSchemas(result *Result, step Step, now *catalog.Schema) {
	result.Before, result.After = in.schema, now
	result.TimeZone, result.DateStyle = in.c.Param("TimeZone"), in.c.Param("DateStyle")
	result.Changes = catalog.Diff(in.schema, now)
	files := map[uint32]bool{}
	for _, t := range in.schema.Tables {
		for _, i := range t.Indexes {
			files[i.File] = true
		}
	}
	result.Truncated = slices.Equal(sqltext.Words(step.SQL, 1), []string{"TRUNCATE"})
	for _, t := range now.Tables {
		was := in.schema.ByOID(t.OID)
		if was == nil {
			continue
		}
		if was.File != t.File && t.Kind != "p" {
			result.Rewritten = append(result.Rewritten, t.String())
		}
		for _, i := range t.Indexes {
			if i.File != 0 && !files[i.File] && in.rows[was.String()] > 0 {
				result.Built = append(result.Built, i.Name)
			}
		}
	}
	in.schema = now
}

// probeLimit ends a probe that is not blocked, only slow.
const probeLimit = 10 * time.Second

// tryProbes has every probe run at the same time. The server says which of them
// wait for the migration. These are cancelled, as they would wait forever.
func (in *inspector) tryProbes(ctx context.Context) ([]Blocked, error) {
	if len(in.probers) == 0 {
		return nil, nil
	}
	type running struct {
		p      *prober
		cancel context.CancelFunc
		done   chan error
	}
	active := map[int]*running{}
	for _, p := range in.probers {
		callCtx, cancel := context.WithTimeout(ctx, probeLimit)
		defer cancel()
		run := &running{p, cancel, make(chan error, 1)}
		active[p.conn.PID()] = run
		go func() {
			_, _, err := p.call(callCtx)
			run.done <- err
		}()
	}
	var blocked []Blocked
	seen := map[int]bool{}
	for len(active) > 0 {
		for pid, run := range active {
			select {
			case err := <-run.done:
				// The queries were tried before the migration, so an error here is
				// about the row, or because of the cancel.
				var pgErr *pgwire.Error
				if err != nil && !errors.As(err, &pgErr) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				delete(active, pid)
			default:
			}
		}
		r, err := in.watcher.Query(ctx, "SELECT l.pid, l.locktype, l.relation, l.mode FROM pg_locks l WHERE NOT l.granted AND $1::int = ANY (pg_blocking_pids(l.pid))", in.c.PID())
		if err != nil {
			return nil, err
		}
		for _, row := range r.Rows {
			pid := int(row.Int(0))
			run := active[pid]
			if run == nil || seen[pid] {
				continue
			}
			seen[pid] = true
			blocked = append(blocked, in.explain(run.p, row.String(1), uint32(row.Int(2)), lockmode.Parse(row.String(3))))
			run.cancel()
		}
		time.Sleep(time.Millisecond)
	}
	slices.SortFunc(blocked, func(a, b Blocked) int { return strings.Compare(a.Probe, b.Probe) })
	return blocked, nil
}

// explain finds the lock of the migration that a probe waits for.
func (in *inspector) explain(p *prober, lockType string, oid uint32, wants lockmode.Mode) Blocked {
	b := Blocked{Probe: p.Name, Kind: p.Kind, Table: p.Table, Wants: wants}
	if lockType != "relation" {
		// It waits for a transaction to end, because a row was changed by it.
		b.Rows, b.Wants = true, lockmode.None
		return b
	}
	rel := in.rels[oid]
	b.Table = rel.table
	for _, l := range in.held {
		if l.Relation == rel.name && l.Mode.Conflicts(wants) && l.Mode > b.Held {
			b.Held, b.Since = l.Mode, l.Since
		}
	}
	return b
}
