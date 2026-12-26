// Package check puts everything together: it prepares throwaway copies of the
// schema with made-up rows, runs each migration in several ways, judges what was
// seen, and tries out a safer version.
package check

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MohamedElGourany/drydock/internal/advise"
	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/datagen"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/observe"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
	"github.com/MohamedElGourany/drydock/internal/source"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
	"github.com/MohamedElGourany/drydock/internal/stats"
)

// Options say what to check, and how thoroughly.
type Options struct {
	// Schema and Earlier lead to the state before the first migration to check.
	Schema  []sqltext.Statement
	Earlier []source.Migration
	Targets []source.Migration

	// Stats may be nil. Rows, by table, count more than Stats. For the others,
	// AssumedRows is used.
	Stats       *stats.Stats
	Rows        map[string]int64
	AssumedRows int64

	// Sizes are the numbers of rows in the largest table that is involved.
	Sizes       []int64
	MaxBlocking time.Duration
	Queries     []string
	Expressions map[string]string
	// Repeats is how often each measurement is taken. The shortest time counts,
	// since other work on the machine can only make it longer.
	Repeats int
	// WithoutAdvice leaves out the safer version.
	WithoutAdvice bool

	// Progress is told what is going on. It may be nil.
	Progress func(string)
}

// DefaultSizes are used if nobody sets others.
var DefaultSizes = []int64{1000, 20_000, 200_000}

const (
	DefaultMaxBlocking = 500 * time.Millisecond
	DefaultAssumedRows = 1_000_000
	defaultRepeats     = 3
	// confirmations is how often a time without an explanation is checked.
	confirmations = 3
	// quietRows is for tables that the migration does not touch.
	quietRows = 1000
	// maxProbedTables keeps the number of sessions within reason.
	maxProbedTables = 8
)

// engine works on a list of migrations.
type engine struct {
	ctx context.Context
	srv *cluster.Server
	opt Options
	// state is the database as it is before the current migration, without
	// made-up rows.
	state *cluster.Scratch
}

// Run checks the migrations in order. Each is checked in the state that the ones
// before it leave behind.
func Run(ctx context.Context, srv *cluster.Server, opt Options) (*Report, error) {
	if len(opt.Sizes) == 0 {
		opt.Sizes = DefaultSizes
	}
	opt.Sizes = slices.Compact(slices.Sorted(slices.Values(opt.Sizes)))
	if opt.MaxBlocking == 0 {
		opt.MaxBlocking = DefaultMaxBlocking
	}
	if opt.AssumedRows == 0 {
		opt.AssumedRows = DefaultAssumedRows
	}
	if opt.Repeats == 0 {
		opt.Repeats = defaultRepeats
	}
	if opt.Progress == nil {
		opt.Progress = func(string) {}
	}
	if !srv.Own() {
		if err := refuseServerWide(opt); err != nil {
			return nil, err
		}
	}
	e := &engine{ctx: ctx, srv: srv, opt: opt}
	defer func() {
		// If this fails, closing the server tries again.
		if e.state != nil {
			e.state.Drop(context.WithoutCancel(ctx))
		}
	}()
	report := &Report{Version: 1, ServerVersion: srv.Version(), Sizes: opt.Sizes, Limit: float64(opt.MaxBlocking.Microseconds()) / 1000, AssumedRows: opt.AssumedRows}
	opt.Progress("Building the schema")
	if err := e.advance(func(c *pgwire.Conn) error {
		return observe.Apply(ctx, c, observe.NewPlan(opt.Schema, false))
	}); err != nil {
		return nil, fmt.Errorf("the schema cannot be created: %w", err)
	}
	for _, m := range opt.Earlier {
		if err := e.advance(func(c *pgwire.Conn) error { return observe.Apply(ctx, c, observe.PlanUp(&m)) }); err != nil {
			return nil, fmt.Errorf("the earlier migration %s cannot be applied: %w", m.Name, err)
		}
	}
	for i, m := range opt.Targets {
		mr, err := e.check(&m)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.Name, err)
		}
		report.Migrations = append(report.Migrations, *mr)
		if i == len(opt.Targets)-1 {
			break
		}
		if err := e.advance(func(c *pgwire.Conn) error { return observe.Apply(ctx, c, observe.PlanUp(&m)) }); err != nil {
			mr.Notes = append(mr.Notes, "The migrations after this one were not checked, because it fails.")
			report.Migrations[len(report.Migrations)-1] = *mr
			break
		}
	}
	return report, nil
}

func refuseServerWide(opt Options) error {
	refuse := func(where string, statements []sqltext.Statement) error {
		for _, s := range statements {
			if why := sqltext.BeyondDatabase(s.Text); why != "" {
				return fmt.Errorf("%s, line %d: this statement is not run on a server that is not Drydock's own, because %s", where, s.Line, why)
			}
		}
		return nil
	}
	if err := refuse("the schema", opt.Schema); err != nil {
		return err
	}
	for _, m := range slices.Concat(opt.Earlier, opt.Targets) {
		if err := refuse(m.Name, slices.Concat(m.Up, m.Down)); err != nil {
			return err
		}
	}
	return nil
}

var missingRole = regexp.MustCompile(`^role "(.*)" does not exist$`)

// withRoles runs something in a new copy of a database. If it fails for want of
// a role, the role is created and everything is done again.
func (e *engine) withRoles(from *cluster.Scratch, run func(*cluster.Scratch) error) (*cluster.Scratch, error) {
	for attempt := 0; ; attempt++ {
		d, err := e.srv.Create(e.ctx, from)
		if err != nil {
			return nil, err
		}
		err = run(d)
		if err == nil {
			return d, nil
		}
		if dropErr := d.Drop(e.ctx); dropErr != nil {
			return nil, dropErr
		}
		m := missingRole.FindStringSubmatch(messageOf(err))
		if pgwire.Code(err) != "42704" || m == nil || attempt == 100 {
			return nil, err
		}
		if err := e.srv.CreateRole(e.ctx, m[1]); err != nil {
			return nil, err
		}
	}
}

// advance moves the state on.
func (e *engine) advance(apply func(*pgwire.Conn) error) error {
	next, err := e.withRoles(e.state, func(d *cluster.Scratch) error {
		c, err := d.Connect(e.ctx, "drydock")
		if err != nil {
			return err
		}
		defer c.Close()
		return apply(c)
	})
	if err != nil {
		return err
	}
	if e.state != nil {
		if err := e.state.Drop(e.ctx); err != nil {
			return err
		}
	}
	e.state = next
	return nil
}

// base is a filled copy of the state.
type base struct {
	d      *cluster.Scratch
	schema *catalog.Schema
	data   *datagen.Data
	rows   int64 // in the largest table that is involved
	probes []observe.Probe
}

// job is the work on one migration.
type job struct {
	*engine
	m      *source.Migration
	report *MigrationReport
	// touched are the tables that the migration locks, partitions counted as
	// their parents, the strongest lock first.
	touched []*catalog.Table
	target  int64           // rows of the largest of them in production
	future  *catalog.Schema // after the migration
	bases   []*base
}

func (e *engine) check(m *source.Migration) (*MigrationReport, error) {
	say := func(what string) { e.opt.Progress(m.Name + ": " + what) }
	j := &job{engine: e, m: m, report: &MigrationReport{Name: m.Name, Path: m.Path, OneTransaction: m.OneTransaction, Findings: []Finding{}}}
	say("running it on empty tables")
	plan, in, stop, err := j.discover()
	if err != nil {
		return nil, err
	}
	if stop {
		j.describe(&evaluation{plan: plan, in: in})
		return j.report, nil
	}
	defer func() {
		for _, b := range j.bases {
			b.d.Drop(context.WithoutCancel(e.ctx))
		}
	}()
	sizes := j.sizes()
	for _, size := range sizes {
		say("making up " + plural(size, "row", "rows"))
		b, err := j.fill(size)
		if err != nil {
			return nil, err
		}
		j.bases = append(j.bases, b)
	}
	ev, err := j.evaluate([]observe.Plan{plan}, say)
	if err != nil {
		return nil, err
	}
	j.describe(ev)
	j.report.Findings = append(j.report.Findings, j.findings(ev)...)
	j.report.Load, j.report.Queue, j.report.LoadRows = ev.load, ev.queue, j.bases[len(j.bases)-1].rows
	if !e.opt.WithoutAdvice && ev.in.Err == nil && wantsAdvice(j.report.Findings) {
		if err := j.advise(plan, ev, say); err != nil {
			return nil, err
		}
	}
	if m.HasDown && ev.in.Err == nil {
		say("going back and forth")
		if err := j.reverse(); err != nil {
			return nil, err
		}
		j.report.Findings = append(j.report.Findings, reversalFindings(j.report.Reversal)...)
	}
	sortFindings(j.report.Findings)
	return j.report, nil
}

// discover runs the migration without any rows, to learn which tables it is about
// and how the schema looks afterwards.
func (j *job) discover() (plan observe.Plan, in *observe.Inspection, stop bool, err error) {
	plan = observe.PlanUp(j.m)
	inspect := func() error {
		d, err := j.withRoles(j.state, func(d *cluster.Scratch) (err error) {
			if in, err = observe.Inspect(j.ctx, d, plan, nil); err != nil {
				return err
			}
			if m := missingRole.FindStringSubmatch(messageOf(in.Err)); m != nil && j.srv.Own() {
				return in.Err
			}
			return nil
		})
		if err != nil {
			return err
		}
		return d.Drop(j.ctx)
	}
	if err := inspect(); err != nil {
		return plan, nil, false, err
	}
	if in.Err != nil {
		step := in.Results[len(in.Results)-1].Step
		f := Finding{Rule: Fails, Level: Error, Statement: step + 1, Line: plan.Steps[step].Line,
			Title: fmt.Sprintf("Statement %d fails", step+1), Detail: "The server says: " + messageOf(in.Err) + "."}
		if pgwire.Code(in.Err) != "25001" || !plan.OneTransaction {
			j.report.Findings = append(j.report.Findings, f)
			return plan, in, true, nil
		}
		f.Detail += " This tool runs the statements of a file in one transaction. The rest of this report shows what happens if each runs on its own."
		j.report.Findings = append(j.report.Findings, f)
		plan.OneTransaction = false
		j.report.OneTransaction = false
		if err := inspect(); err != nil {
			return plan, nil, false, err
		}
		if in.Err != nil {
			return plan, in, true, nil
		}
	}
	j.future = in.After
	j.report.Prechecks = prechecks(in.Before, in.After)
	j.findTouched(plan, in)
	return plan, in, false, nil
}

func messageOf(err error) string {
	for e := err; e != nil; {
		if pg, ok := e.(*pgwire.Error); ok {
			return strings.TrimSuffix(pg.Message, ".")
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return e.Error()
		}
		e = u.Unwrap()
	}
	return ""
}

// root returns the partitioned table that a partition belongs to.
func root(s *catalog.Schema, t *catalog.Table) *catalog.Table {
	for t.Parent != 0 && s.ByOID(t.Parent) != nil {
		t = s.ByOID(t.Parent)
	}
	return t
}

// named returns the tables whose name, or that of one of their indexes, appears in
// a statement.
func named(s *catalog.Schema, sql string) []*catalog.Table {
	words := map[string]bool{}
	for _, w := range sqltext.Words(sql, 0) {
		if name, quoted := strings.CutPrefix(w, `"`); quoted {
			words[strings.ReplaceAll(strings.TrimSuffix(name, `"`), `""`, `"`)] = true
		} else {
			words[strings.ToLower(w)] = true
		}
	}
	var tables []*catalog.Table
	for _, t := range s.Tables {
		if words[t.Name] || slices.ContainsFunc(t.Indexes, func(i *catalog.Index) bool { return words[i.Name] }) {
			tables = append(tables, t)
		}
	}
	return tables
}

func (j *job) findTouched(plan observe.Plan, in *observe.Inspection) {
	strongest := map[uint32]lockmode.Mode{}
	for _, r := range in.Results {
		if r.Alone {
			// On an empty table, such a statement is over before anyone can see its
			// locks. So the tables that it names count as well.
			for _, t := range named(in.Before, plan.Steps[r.Step].SQL) {
				oid := root(in.Before, t).OID
				strongest[oid] = max(strongest[oid], lockmode.ShareUpdateExclusive)
			}
		}
		for _, l := range r.Locks {
			if t := in.Before.Table(l.Table); t != nil && l.Mode > lockmode.AccessShare {
				oid := root(in.Before, t).OID
				strongest[oid] = max(strongest[oid], l.Mode)
			}
		}
	}
	for oid := range strongest {
		j.touched = append(j.touched, in.Before.ByOID(oid))
	}
	slices.SortFunc(j.touched, func(a, b *catalog.Table) int {
		if strongest[a.OID] != strongest[b.OID] {
			return int(strongest[b.OID] - strongest[a.OID])
		}
		return strings.Compare(a.String(), b.String())
	})
	for _, t := range j.touched {
		rows, known := j.production(t)
		j.target = max(j.target, rows)
		j.report.Tables = append(j.report.Tables, TableReport{t.String(), rows, !known})
	}
}

// production is the number of rows that a table has in real life.
func (j *job) production(t *catalog.Table) (int64, bool) {
	if n, ok := j.opt.Rows[t.String()]; ok {
		return n, true
	}
	if n, ok := j.opt.Stats.Rows(t.Schema, t.Name); ok {
		return n, true
	}
	return j.opt.AssumedRows, false
}

// sizes are the numbers of rows to try, but never more than production has.
func (j *job) sizes() []int64 {
	if len(j.touched) == 0 || j.target == 0 {
		return []int64{min(j.opt.Sizes[0], quietRows)}
	}
	var sizes []int64
	for _, s := range j.opt.Sizes {
		sizes = append(sizes, min(s, j.target))
	}
	return slices.Compact(sizes)
}

// fill makes a copy of the state with rows. All tables that the migration locks
// are scaled by the same factor, so that their proportions stay those of
// production.
func (j *job) fill(size int64) (*base, error) {
	d, err := j.srv.Create(j.ctx, j.state)
	if err != nil {
		return nil, err
	}
	b := &base{d: d, rows: size}
	c, err := d.Connect(j.ctx, "drydock")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if b.schema, err = catalog.Read(j.ctx, c); err != nil {
		return nil, err
	}
	touched := map[uint32]bool{}
	for _, t := range j.touched {
		touched[t.OID] = true
	}
	rows := func(t *catalog.Table) int64 {
		have, _ := j.production(t)
		if !touched[t.OID] {
			return min(have, quietRows, max(size, 100))
		}
		scaled := int64(float64(size) * float64(have) / float64(max(j.target, 1)))
		return max(scaled, min(have, 100))
	}
	b.data, err = datagen.Fill(j.ctx, c, b.schema, datagen.Options{Rows: rows, Stats: j.opt.Stats, Expressions: j.opt.Expressions, Future: j.future})
	if err != nil {
		return nil, err
	}
	for _, t := range j.touched[:min(len(j.touched), maxProbedTables)] {
		probes, err := observe.TableProbes(j.ctx, c, b.schema.ByOID(t.OID), b.data)
		if err != nil {
			return nil, err
		}
		b.probes = append(b.probes, probes...)
	}
	queries, notes := observe.QueryProbes(j.ctx, c, j.opt.Queries)
	b.probes = append(b.probes, queries...)
	failures, err := observe.TryProbes(j.ctx, d, b.probes)
	if err != nil {
		return nil, err
	}
	for _, f := range failures {
		if f.Kind == "QUERY" {
			notes = append(notes, fmt.Sprintf("A query was left out, as it does not work before the migration: %s (%s).", f.Error, f.Probe))
		}
		b.probes = slices.DeleteFunc(b.probes, func(p observe.Probe) bool { return p.Name == f.Probe })
	}
	if len(j.bases) == 0 {
		j.report.Notes = append(append(j.report.Notes, b.data.Notes...), notes...)
		if n := len(j.touched) - maxProbedTables; n > 0 {
			j.report.Notes = append(j.report.Notes, fmt.Sprintf("The migration locks %d tables. Queries were tried on %d of them.", len(j.touched), maxProbedTables))
		}
	}
	return b, nil
}

// evaluation is what the runs of one version of the migration showed.
type evaluation struct {
	plan      observe.Plan
	in        *observe.Inspection
	measured  [][]Measurement // by step
	wal       []int64         // by step, with the largest size
	estimates []Estimate      // by step
	load      *observe.Timeline
	queue     *observe.Timeline
	broken    []observe.ProbeFailure
	// halfway are failures after the first part, if there are several.
	halfway []observe.ProbeFailure
	// digests are the contents after two separate runs. Where they differ, the
	// values are different every time, and cannot be compared.
	digests [2]map[string]string
	// timeErr is set if a run with more rows failed where a small one did not.
	timeErr error
}

func (j *job) copyOf(b *base, use func(*cluster.Scratch) error) error {
	d, err := j.srv.Create(j.ctx, b.d)
	if err != nil {
		return err
	}
	err = use(d)
	if dropErr := d.Drop(context.WithoutCancel(j.ctx)); err == nil {
		err = dropErr
	}
	return err
}

// evaluate runs a version of the migration in every way. A version can have
// several parts, with a deployment between them.
func (j *job) evaluate(parts []observe.Plan, say func(string)) (*evaluation, error) {
	ev := &evaluation{plan: parts[0]}
	for _, p := range parts[1:] {
		ev.plan.Steps = slices.Concat(ev.plan.Steps, p.Steps)
	}
	small, large := j.bases[0], j.bases[len(j.bases)-1]
	say("stopping after each statement to look at its locks")
	err := j.copyOf(small, func(d *cluster.Scratch) error {
		for i, part := range parts {
			in, err := observe.Inspect(j.ctx, d, part, small.probes)
			if err != nil {
				return err
			}
			if i == 0 {
				ev.in = in
			} else {
				for _, r := range in.Results {
					r.Step += len(ev.in.Results)
					ev.in.Results = append(ev.in.Results, r)
				}
				ev.in.After, ev.in.Err = in.After, in.Err
			}
			if in.Err != nil {
				return nil
			}
			if i == 0 && len(parts) > 1 {
				if ev.halfway, err = observe.TryProbes(j.ctx, d, small.probes); err != nil {
					return err
				}
			}
		}
		var err error
		if ev.broken, err = observe.TryProbes(j.ctx, d, small.probes); err != nil {
			return err
		}
		ev.digests[0], err = observe.Digest(j.ctx, d)
		return err
	})
	if err != nil || ev.in.Err != nil {
		return ev, err
	}
	ev.measured = make([][]Measurement, len(ev.plan.Steps))
	for i, b := range j.bases {
		say("measuring with " + plural(b.rows, "row", "rows"))
		if err := j.measure(ev, b, i == 0); err != nil {
			return nil, err
		}
		if ev.timeErr != nil {
			break
		}
	}
	if ev.timeErr == nil {
		if err := ev.confirm(func() (timings []observe.Timing, err error) {
			err = j.copyOf(large, func(d *cluster.Scratch) error {
				timings, err = observe.Time(j.ctx, d, ev.plan)
				return err
			})
			return timings, err
		}); err != nil {
			if pgwire.Code(err) == "" {
				return nil, err
			}
			ev.timeErr = err
		}
	}
	for i := range ev.plan.Steps {
		ev.estimates = append(ev.estimates, j.estimate(ev, i))
	}
	if len(j.touched) == 0 || ev.timeErr != nil {
		return ev, nil
	}
	say("running it next to an application")
	if err := j.copyOf(large, func(d *cluster.Scratch) (err error) {
		ev.load, err = observe.Load(j.ctx, d, ev.plan, large.probes, nil)
		return err
	}); err != nil {
		return nil, err
	}
	ev.addSampledLocks(ev.load)
	if bystanders := j.bystanders(ev); len(bystanders) > 0 {
		say("running it while a long transaction is open")
		if err := j.copyOf(small, func(d *cluster.Scratch) (err error) {
			ev.queue, err = observe.Load(j.ctx, d, ev.plan, small.probes, bystanders)
			return err
		}); err != nil {
			return nil, err
		}
		ev.addSampledLocks(ev.queue)
	}
	return ev, nil
}

// addSampledLocks completes the locks of statements that run outside of a
// transaction. With the few rows of the inspection, they can be over before a
// sample is taken. With many rows they take longer, and with a long transaction in
// the way they stand still, with a lock in hand or waiting for one.
//
// Such a statement does not keep every lock to its end. VACUUM, for example, needs
// an exclusive one for a moment, to cut off empty pages. So the share of the time
// is noted. If the statement had to wait for the lock, it needs it for its work, and
// that counts as all of the time.
func (ev *evaluation) addSampledLocks(run *observe.Timeline) {
	for i := range ev.in.Results {
		r := &ev.in.Results[i]
		at := slices.IndexFunc(run.Steps, func(s observe.StepSpan) bool { return s.Step == r.Step })
		if !r.Alone || at < 0 {
			continue
		}
		step := run.Steps[at]
		type key struct {
			table string
			mode  lockmode.Mode
		}
		held, waited := map[key]float64{}, map[key]bool{}
		for _, l := range run.Locks {
			inside, ok := l.Within(step.Span)
			if l.Table == "" || !ok {
				continue
			}
			held[key{l.Table, l.Mode}] += inside
			waited[key{l.Table, l.Mode}] = waited[key{l.Table, l.Mode}] || l.Waiting
		}
		for k, inside := range held {
			same := func(have observe.Lock) bool { return have.Relation == k.table && have.Mode == k.mode }
			// Rounded up by a sample at each end.
			share := min((inside+2*observe.SampleMilliseconds)/max(step.Length(), 1), 1)
			if waited[k] {
				share = 1
			}
			if known := slices.IndexFunc(r.Locks, same); known >= 0 {
				if r.Locks[known].Share == 0 {
					r.Locks[known].Share = share
				}
				continue
			}
			r.Locks = append(r.Locks, observe.Lock{Relation: k.table, Table: k.table, Mode: k.mode, Since: r.Step, Share: share})
		}
		observe.SortLocks(r.Locks)
	}
}

func (j *job) measure(ev *evaluation, b *base, digest bool) error {
	best := make([]observe.Timing, len(ev.plan.Steps))
	for i := range j.opt.Repeats {
		err := j.copyOf(b, func(d *cluster.Scratch) error {
			timings, err := observe.Time(j.ctx, d, ev.plan)
			if err != nil {
				if pgwire.Code(err) == "" {
					return err
				}
				ev.timeErr = err
				return nil
			}
			for s, t := range timings {
				if i == 0 || t.Duration < best[s].Duration {
					best[s].Duration = t.Duration
				}
				if i == 0 || t.WAL < best[s].WAL {
					best[s].WAL = t.WAL
				}
			}
			if digest && i == 0 {
				ev.digests[1], err = observe.Digest(j.ctx, d)
			}
			return err
		})
		if err != nil || ev.timeErr != nil {
			return err
		}
	}
	ev.wal = nil
	for s, t := range best {
		ev.measured[s] = append(ev.measured[s], Measurement{b.rows, milliseconds(t.Duration)})
		ev.wal = append(ev.wal, t.WAL)
	}
	return nil
}

// confirm measures the largest size again if a step was slow there without a
// reason to be. One hiccup of the machine would otherwise be taken for work that
// grows with the table, and be multiplied by the size of production.
func (ev *evaluation) confirm(again func() ([]observe.Timing, error)) error {
	suspicious := func() bool {
		for i, points := range ev.measured {
			if slowerWithRows(points) && !ev.worksOnRows(i) {
				return true
			}
		}
		return false
	}
	for range confirmations {
		if !suspicious() {
			return nil
		}
		timings, err := again()
		if err != nil {
			return err
		}
		for i, t := range timings {
			last := &ev.measured[i][len(ev.measured[i])-1]
			last.Milliseconds = min(last.Milliseconds, milliseconds(t.Duration))
		}
	}
	return nil
}

func milliseconds(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// worksOnRows judges by what a step did whether its time depends on the rows.
func (ev *evaluation) worksOnRows(step int) bool {
	r := ev.in.Results[step]
	written := int64(0)
	for table, n := range r.Written {
		if t := ev.in.Before.Table(table); t != nil {
			written += n
		}
	}
	grows := len(r.Rewritten) > 0 && !r.Truncated || len(r.Built) > 0 || written > 10
	for _, read := range r.Reads {
		grows = grows || read.Tuples >= read.Rows/2 && read.Rows > 10
	}
	return grows
}

func (j *job) estimate(ev *evaluation, step int) Estimate {
	r := ev.in.Results[step]
	target := j.target
	if target == 0 {
		target = j.bases[len(j.bases)-1].rows
	}
	return extrapolate(ev.measured[step], target, ev.worksOnRows(step), len(r.Built) > 0 && len(r.Rewritten) == 0)
}

// bystanders puts a transaction of someone else in front of each step that takes
// a lock. It has read from the tables if the step needs to be alone with them,
// and written otherwise.
func (j *job) bystanders(ev *evaluation) map[int]observe.Bystander {
	all := map[int]observe.Bystander{}
	for _, r := range ev.in.Results {
		reads := false
		tables := map[uint32]*catalog.Table{}
		if r.Alone {
			for _, t := range named(ev.in.Before, ev.plan.Steps[r.Step].SQL) {
				t = root(ev.in.Before, t)
				tables[t.OID] = t
			}
		}
		for _, l := range r.Locks {
			t := ev.in.Before.Table(l.Table)
			if t == nil || l.Mode < lockmode.ShareUpdateExclusive || !r.Alone && !l.Mode.BlocksWrites() {
				continue
			}
			t = root(ev.in.Before, t)
			tables[t.OID] = t
			reads = reads || l.Mode.BlocksReads()
		}
		if len(tables) > 0 && len(all) < 30 {
			list := slices.SortedFunc(maps.Values(tables), func(a, b *catalog.Table) int { return strings.Compare(a.String(), b.String()) })
			all[r.Step] = observe.Bystander{Tables: list, Writes: !reads}
		}
	}
	return all
}

// describe fills in the statements of the report.
func (j *job) describe(ev *evaluation) {
	for _, r := range ev.in.Results {
		step := ev.plan.Steps[r.Step]
		s := StatementReport{Number: r.Step + 1, Line: step.Line, SQL: step.SQL, Alone: r.Alone, Blocked: r.Blocked,
			Reads: r.Reads, Rewritten: r.Rewritten, Built: r.Built, Notices: r.Notices}
		if r.Err != nil {
			s.Error = messageOf(r.Err)
		}
		for _, c := range r.Changes {
			s.Changes = append(s.Changes, c.String())
		}
		s.Locks = locksOf(r)
		if r.Step < len(ev.estimates) && r.Step < len(ev.wal) {
			s.Measured = ev.measured[r.Step]
			s.Estimate = &ev.estimates[r.Step]
			s.WAL = ev.wal[r.Step]
			if largest := j.bases[len(j.bases)-1].rows; s.Estimate.Grows && largest > 0 {
				s.WALEstimate = int64(float64(s.WAL) * float64(j.target) / float64(largest))
			}
		}
		j.report.Statements = append(j.report.Statements, s)
	}
}

// locksOf returns the strongest new lock on each table.
func locksOf(r observe.Result) []LockReport {
	var locks []LockReport
	for _, l := range r.Locks { // the strongest come first
		if !slices.ContainsFunc(locks, func(have LockReport) bool { return have.Table == l.Table }) {
			locks = append(locks, LockReport{l.Table, l.Mode, r.Open})
		}
	}
	return locks
}

func wantsAdvice(findings []Finding) bool {
	return slices.ContainsFunc(findings, func(f Finding) bool {
		switch f.Rule {
		case BlocksReads, BlocksWrites, LocksRows, Fails, BreaksQueries:
			return true
		}
		return f.Rule == BriefLock && f.Level.AtLeast(Warning)
	})
}

// advise writes a safer version, and has it go through everything that the
// original went through.
func (j *job) advise(plan observe.Plan, original *evaluation, say func(string)) error {
	advice, ok := advise.Rewrite(plan, original.in.Results)
	if !ok {
		return nil
	}
	onlyBreaks := !slices.ContainsFunc(j.report.Findings, func(f Finding) bool { return f.Rule != BreaksQueries && wantsAdvice([]Finding{f}) })
	if onlyBreaks && !advice.Changed {
		return nil
	}
	var parts []observe.Plan
	for phase := 1; phase <= advice.Phases(); phase++ {
		part, err := advice.Plan(phase, phase)
		if err != nil {
			return err
		}
		if len(part.Steps) > 0 {
			parts = append(parts, part)
		}
	}
	safe := &SafeReport{Steps: advice.Steps, SQL: advice.SQL(), Phases: advice.Phases(), Gaps: advice.Gaps}
	j.report.Safe = safe
	ev, err := j.evaluate(parts, func(what string) { say("safer version, " + what) })
	if err != nil {
		return err
	}
	add := func(passed bool, format string, args ...any) {
		safe.Checks = append(safe.Checks, Check{passed, fmt.Sprintf(format, args...)})
	}
	safe.Verdict = "failed"
	if err := ev.in.Err; err != nil || ev.timeErr != nil {
		if err == nil {
			err = ev.timeErr
		}
		add(false, "It does not run to the end: %v.", err)
		return nil
	}
	if !j.sameResult(original, ev, advice, add) {
		return nil
	}
	if len(advice.Twins) > 0 {
		say("safer version, writing to the table between its steps")
		if ok, err := j.sameWithWrites(plan, parts, advice, original, add); !ok {
			return err
		}
	}
	if original.load != nil && ev.load != nil {
		if ev.load.Error != "" {
			add(false, "Next to an application, it does not run to the end: %s.", ev.load.Error)
			return nil
		}
		safe.OriginalBlocking, safe.Blocking = j.longestBlock(original), j.longestBlock(ev)
		text := "The longest lock that keeps queries out is held for " + Range(safe.Blocking)
		if !safe.Blocking.Grows {
			text += ", whatever the size of the table"
		}
		add(safe.Blocking.Mid <= float64(j.opt.MaxBlocking.Milliseconds()), "%s. With the original it is %s.", text, Range(safe.OriginalBlocking))
		safe.OriginalLongest, _ = original.load.Longest()
		safe.Longest, _ = ev.load.Longest()
		safe.Load = ev.load
		grows := ""
		if safe.OriginalBlocking.Grows {
			grows = ", and that grows with the table"
		}
		add(safe.Longest <= float64(j.opt.MaxBlocking.Milliseconds()), "Next to an application and with %s rows, a query waited for %s at most. With the original it was %s%s.", Count(j.bases[len(j.bases)-1].rows), Duration(safe.Longest), Duration(safe.OriginalLongest), grows)
	}
	if len(parts) > 1 {
		before := len(original.broken)
		add(len(ev.halfway) == 0, "After the first part, %d of the %d queries that the original breaks still fail.", len(ev.halfway), before)
	}
	total := Estimate{}
	for _, e := range ev.estimates {
		total = total.plus(e)
	}
	safe.Duration = &total
	safe.Verdict = "safe"
	for _, f := range j.findings(ev) {
		if f.Level == Error && f.Rule != BreaksQueries {
			safe.Verdict = "better"
			safe.Left = append(safe.Left, f.Title)
		}
	}
	if len(safe.Left) >= countErrors(j.report.Findings) && len(safe.Left) > 0 {
		safe.Verdict = "failed"
		add(false, "It blocks as long as the original.")
	}
	return nil
}

func countErrors(findings []Finding) int {
	n := 0
	for _, f := range findings {
		if f.Level == Error && f.Rule != BreaksQueries {
			n++
		}
	}
	return n
}

func (j *job) apply(d *cluster.Scratch, plan observe.Plan) error {
	c, err := d.Connect(j.ctx, "drydock migration")
	if err != nil {
		return err
	}
	defer c.Close()
	return observe.Apply(j.ctx, c, plan)
}

// sameWithWrites has an application write to the table between the steps of the
// first part. In the end, every row has to be as if it had been written before the
// original ran. This is what the triggers in the advice are for.
func (j *job) sameWithWrites(plan observe.Plan, parts []observe.Plan, advice *advise.Advice, original *evaluation, add func(bool, string, ...any)) (bool, error) {
	small := j.bases[0]
	// When the columns have changed places, the table is a new one, and what the
	// application wrote before may not fit any more. So the writes end there.
	first, rest := parts[0], parts[1:]
	for i, step := range slices.Backward(first.Steps) {
		if strings.HasPrefix(step.SQL, "DROP TRIGGER ") {
			first.Steps = parts[0].Steps[:i-1] // without the BEGIN
			rest = slices.Concat([]observe.Plan{{Steps: parts[0].Steps[i-1:]}}, rest)
			break
		}
	}
	rounds := make([][]string, len(first.Steps))
	for _, name := range slices.Compact(slices.Sorted(slices.Values(advice.Twins))) {
		if t := small.schema.Table(name); t != nil {
			for i, writes := range observe.Writes(t, small.data, len(rounds)) {
				rounds[i] = append(rounds[i], writes...)
			}
		}
	}
	var contents [2]map[string]string
	if err := j.copyOf(small, func(d *cluster.Scratch) error {
		// All writes come first here. Those that do not work even so are left out.
		failed, err := observe.ApplyBetween(j.ctx, d, observe.Plan{}, rounds)
		if err != nil {
			return err
		}
		for i := range rounds {
			rounds[i] = slices.DeleteFunc(rounds[i], func(sql string) bool {
				return slices.ContainsFunc(failed, func(f string) bool { return strings.HasPrefix(f, sql+": ") })
			})
		}
		if err := j.apply(d, plan); err != nil {
			return err
		}
		contents[0], err = observe.Digest(j.ctx, d)
		return err
	}); err != nil {
		return false, err
	}
	var failed []string
	if err := j.copyOf(small, func(d *cluster.Scratch) (err error) {
		if failed, err = observe.ApplyBetween(j.ctx, d, first, rounds); err != nil {
			return err
		}
		for _, part := range rest {
			if err := j.apply(d, part); err != nil {
				return err
			}
		}
		contents[1], err = observe.Digest(j.ctx, d)
		return err
	}); err != nil {
		if pgwire.Code(err) == "" {
			return false, err
		}
		add(false, "It fails if the table is written to in the meantime: %v.", err)
		return false, nil
	}
	if len(failed) > 0 {
		add(false, "Between its steps, this fails: %s.", failed[0])
		return false, nil
	}
	for name, sum := range contents[0] {
		if sum != contents[1][name] && original.digests[0][name] == original.digests[1][name] {
			add(false, "What is written to %s between its steps gets lost.", name)
			return false, nil
		}
	}
	add(true, "Rows that are written between its steps end up the same as with the original.")
	return true, nil
}

// sameResult compares schema and content after the two versions.
func (j *job) sameResult(original, safe *evaluation, advice *advise.Advice, add func(bool, string, ...any)) bool {
	if differences := catalog.Compare(original.in.After, safe.in.After); len(differences) > 0 {
		add(false, "It leads to another schema: %s.", differences[0])
		return false
	}
	if tables := catalog.SameColumnOrder(original.in.After, safe.in.After); len(tables) > 0 {
		add(true, "The schema is the same as with the original, except for the order of the columns in %s.", list(tables))
	} else {
		add(true, "The schema is the same as with the original.")
	}
	var differ, skipped []string
	for _, name := range slices.Sorted(maps.Keys(original.digests[0])) {
		switch {
		case original.digests[0][name] == safe.digests[0][name]:
		case original.digests[0][name] != original.digests[1][name], slices.Contains(advice.Renumbered, name):
			skipped = append(skipped, name)
		default:
			differ = append(differ, name)
		}
	}
	if len(differ) > 0 {
		add(false, "It leaves other values in %s.", list(differ))
		return false
	}
	text := "The data is the same as with the original."
	if len(skipped) > 0 {
		text = fmt.Sprintf("The data is the same as with the original, except for %s, where the values differ in every run.", list(skipped))
	}
	add(true, "%s", text)
	return true
}

// reverse goes up, down and up again, and compares.
func (j *job) reverse() error {
	rr := &ReversalReport{}
	j.report.Reversal = rr
	return j.copyOf(j.bases[0], func(d *cluster.Scratch) error {
		c, err := d.Connect(j.ctx, "drydock")
		if err != nil {
			return err
		}
		defer c.Close()
		look := func() (*catalog.Schema, map[string]string, error) {
			s, err := catalog.Read(j.ctx, c)
			if err != nil {
				return nil, nil, err
			}
			content, err := observe.Digest(j.ctx, d)
			return s, content, err
		}
		run := func(what string, plan observe.Plan) (bool, error) {
			err := observe.Apply(j.ctx, c, plan)
			if err != nil && pgwire.Code(err) == "" {
				return false, err
			}
			if err != nil {
				rr.Error = what + ": " + err.Error()
			}
			return err == nil, nil
		}
		up := observe.PlanUp(j.m)
		up.OneTransaction = j.report.OneTransaction
		schema, content, err := look()
		if err != nil {
			return err
		}
		if ok, err := run("The way forward fails", up); !ok {
			return err
		}
		after, _, err := look()
		if err != nil {
			return err
		}
		if ok, err := run("The way back fails", observe.PlanDown(j.m)); !ok {
			return err
		}
		back, contentBack, err := look()
		if err != nil {
			return err
		}
		if ok, err := run("After the way back, the way forward fails", up); !ok {
			return err
		}
		again, _, err := look()
		if err != nil {
			return err
		}
		rr.Works = true
		for _, d := range catalog.Compare(schema, back) {
			rr.Differences = append(rr.Differences, d.String())
		}
		for _, d := range catalog.Compare(after, again) {
			rr.Differences = append(rr.Differences, "after going up again: "+d.String())
		}
		rr.SchemaSame = len(rr.Differences) == 0
		rr.OrderChanged = catalog.SameColumnOrder(schema, back)
		for _, name := range slices.Sorted(maps.Keys(content)) {
			if now, ok := contentBack[name]; ok && now != content[name] {
				rr.LostValues = append(rr.LostValues, name)
			}
		}
		return nil
	})
}
