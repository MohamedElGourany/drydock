package observe

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

// Span is a time in milliseconds since the migration began.
type Span struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// Length of the span in milliseconds.
func (s Span) Length() float64 { return s.End - s.Start }

// StepSpan is when a step ran, from the point of view of the client.
type StepSpan struct {
	Step int `json:"step"`
	Span
}

// LockSpan is when the migration had a lock, or waited for it.
type LockSpan struct {
	Table   string        `json:"table"`
	Mode    lockmode.Mode `json:"mode"`
	Waiting bool          `json:"waiting,omitempty"`
	// Span is the likely time, for a drawing. Sure is the time in which it was
	// certainly there, which is negative if there was only one sample. Around is the
	// time in which it was seen at all.
	Span
	Sure   Span `json:"-"`
	Around Span `json:"-"`
}

// Within tells if a lock was taken by a statement that ran in the given time and
// that is not in a transaction with others, and for how long it was certainly held.
// A lock of the statement before is never mistaken for one of this statement, no
// matter how slow the samples were: whoever saw it had asked before it was gone.
func (l LockSpan) Within(step Span) (float64, bool) {
	if inside := min(l.Sure.End, step.End) - max(l.Sure.Start, step.Start); inside > 0 {
		return inside, true
	}
	return 0, l.Around.Start >= step.Start && l.Around.End <= step.End
}

// ProbeLine is what one query of the application went through.
type ProbeLine struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Table string `json:"table,omitempty"`
	Calls int    `json:"calls"`
	// Usual is the median time of the calls that did not have to wait.
	Usual float64 `json:"usual"`
	// Waits are the calls that stood behind the migration.
	Waits []Span `json:"waits,omitempty"`
	// Quick are when the other calls began.
	Quick []float64 `json:"quick,omitempty"`
	// Errors are calls that failed, because of what the migration changed.
	Errors     int     `json:"errors,omitempty"`
	FirstError string  `json:"first_error,omitempty"`
	ErrorsFrom float64 `json:"errors_from,omitempty"`
	// Deadlocks are calls that the server ended, because they and the migration
	// waited for each other.
	Deadlocks int `json:"deadlocks,omitempty"`
}

// Longest is the longest wait in milliseconds.
func (p ProbeLine) Longest() float64 {
	longest := 0.0
	for _, w := range p.Waits {
		longest = max(longest, w.Length())
	}
	return longest
}

// Timeline is a run of the migration next to an application.
type Timeline struct {
	Steps  []StepSpan  `json:"steps"`
	Locks  []LockSpan  `json:"locks"`
	Probes []ProbeLine `json:"probes"`
	// Bystander is when another transaction was open that the migration had to
	// wait for. It is empty unless that was asked for.
	Bystander []Span  `json:"bystander,omitempty"`
	End       float64 `json:"end"`
	// Error is why the migration did not get to the end.
	Error string `json:"error,omitempty"`
}

// Deadlocked tells if the migration and a query waited for each other, whichever
// of the two the server ended.
func (t *Timeline) Deadlocked() bool {
	return strings.Contains(t.Error, deadlockDetected) || slices.ContainsFunc(t.Probes, func(p ProbeLine) bool { return p.Deadlocks > 0 })
}

// Longest is the longest wait of any query in milliseconds, and whose it was.
func (t *Timeline) Longest() (float64, string) {
	longest, name := 0.0, ""
	for _, p := range t.Probes {
		if l := p.Longest(); l > longest {
			longest, name = l, p.Name
		}
	}
	return longest, name
}

// Bystander is a transaction of someone else that is open when a step begins. It
// has read from the tables, or, with Writes, changed something in them.
type Bystander struct {
	Tables []*catalog.Table
	Writes bool
}

const (
	deadlockDetected = "40P01"

	leadIn  = 100 * time.Millisecond
	leadOut = 60 * time.Millisecond
	// bystanderHold is how long the migration has to wait for the bystander.
	bystanderHold = 400 * time.Millisecond
)

// Load runs a plan while an application runs its queries over and over. With
// bystanders, a transaction of somebody else is in the way of these steps. That
// shows the queue: everyone who comes after the waiting migration waits as well,
// even if they would get along with the transaction that holds the lock.
func Load(ctx context.Context, d *cluster.Scratch, plan Plan, probes []Probe, bystanders map[int]Bystander) (*Timeline, error) {
	c, err := d.Connect(ctx, "drydock migration")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	probers, err := openProbers(ctx, d, probes)
	if err != nil {
		return nil, err
	}
	defer closeProbers(probers)
	rels, err := readRelations(ctx, c)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	mon, err := startMonitor(ctx, d, c.PID(), rels, start)
	if err != nil {
		return nil, err
	}
	workers := startWorkers(ctx, probers, start)
	sleep(ctx, leadIn)

	begin := time.Since(start)
	t := &Timeline{}
	run := &loadRun{d: d, c: c, mon: mon, start: start}
	planErr := plan.each(ctx, c, func(i int) error {
		from := time.Since(start)
		err := run.step(ctx, plan.Steps[i], bystanders[i])
		t.Steps = append(t.Steps, StepSpan{i, since(begin, from, time.Since(start))})
		return err
	})
	end := time.Since(start)
	sleep(ctx, leadOut)
	calls, workErr := workers.stop()
	locks, waits, monErr := mon.stop()
	var pgErr *pgwire.Error
	if planErr != nil {
		if !errors.As(planErr, &pgErr) {
			return nil, planErr
		}
		t.Error = planErr.Error()
	}
	if err := errors.Join(workErr, monErr, ctx.Err()); err != nil {
		return nil, err
	}
	t.End = milliseconds(end - begin)
	for _, s := range run.bystander {
		t.Bystander = append(t.Bystander, since(begin, s.start, s.end))
	}
	for _, l := range locks {
		at := func(s span) Span { return since(begin, s.start, s.end) }
		found := LockSpan{Mode: l.mode, Waiting: !l.granted, Span: at(l.likely()), Sure: at(l.sure()), Around: at(l.around())}
		if rel, ok := rels[l.relation]; ok && rel.name == rel.table {
			found.Table = rel.name
		} else if l.granted || l.relation != 0 {
			continue
		} else {
			// It waits for a transaction to end, as CREATE INDEX CONCURRENTLY does.
			found.Mode = lockmode.None
		}
		t.Locks = append(t.Locks, found)
	}
	slices.SortFunc(t.Locks, func(a, b LockSpan) int {
		return cmpFloat(a.Start, b.Start, strings.Compare(a.Table, b.Table))
	})
	for i, p := range probers {
		t.Probes = append(t.Probes, line(p, calls[i], waits, c.PID(), begin))
	}
	return t, nil
}

func cmpFloat(a, b float64, otherwise int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return otherwise
}

func milliseconds(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func since(begin, from, to time.Duration) Span {
	return Span{milliseconds(from - begin), milliseconds(to - begin)}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

type loadRun struct {
	d         *cluster.Scratch
	c         *pgwire.Conn
	mon       *monitor
	start     time.Time
	bystander []span
}

// step runs a step, with a bystander in its way if there is one. The bystander
// leaves when the migration has waited for long enough, or is through.
func (r *loadRun) step(ctx context.Context, step Step, b Bystander) error {
	if len(b.Tables) == 0 {
		_, err := step.run(ctx, r.c)
		return err
	}
	other, err := r.d.Connect(ctx, "drydock bystander")
	if err != nil {
		return err
	}
	defer other.Close()
	// Repeatable read keeps the snapshot, as a report or a backup would.
	sql := "SET lock_timeout = '100ms'; BEGIN ISOLATION LEVEL REPEATABLE READ"
	for _, t := range b.Tables {
		if b.Writes {
			sql += "; LOCK TABLE " + t.SQL() + " IN ROW EXCLUSIVE MODE"
		}
		sql += "; SELECT 1 FROM " + t.SQL() + " LIMIT 1"
	}
	from := time.Since(r.start)
	if _, err := other.Exec(ctx, sql); err != nil {
		if pgwire.Code(err) == "" {
			return err
		}
		// The migration already has a lock that keeps the bystander out.
		_, err := step.run(ctx, r.c)
		return err
	}
	done := make(chan error, 1)
	go func() {
		_, err := step.run(ctx, r.c)
		done <- err
	}()
	leave := func() error {
		_, err := other.Exec(context.WithoutCancel(ctx), "COMMIT")
		r.bystander = append(r.bystander, span{from, time.Since(r.start)})
		return err
	}
	for {
		select {
		case err := <-done:
			return errors.Join(err, leave())
		case <-time.After(pollInterval):
			if r.mon.stuck() > bystanderHold {
				if err := leave(); err != nil {
					return err
				}
				return <-done
			}
		}
	}
}

// call is one run of a probe.
type call struct {
	span
	err *pgwire.Error
}

type workers struct {
	cancel context.CancelFunc
	wait   sync.WaitGroup
	calls  [][]call
	errs   []error
}

// startWorkers runs each probe in a session of its own, with a pause between two
// calls that leaves most of the processor to the migration.
func startWorkers(ctx context.Context, probers []*prober, start time.Time) *workers {
	ctx, cancel := context.WithCancel(ctx)
	w := &workers{cancel: cancel, calls: make([][]call, len(probers)), errs: make([]error, len(probers))}
	pause := max(10*time.Millisecond, time.Duration(len(probers))*3*time.Millisecond)
	for i, p := range probers {
		w.wait.Go(func() {
			sleep(ctx, pause*time.Duration(i)/time.Duration(len(probers)))
			for ctx.Err() == nil {
				began, ended, err := p.call(ctx)
				var pgErr *pgwire.Error
				if err != nil && !errors.As(err, &pgErr) {
					if ctx.Err() == nil {
						w.errs[i] = err
					}
					return
				}
				if pgErr != nil && pgErr.Code == "23503" && p.Kind == "DELETE" {
					pgErr = nil // others refer to this row, which says nothing here
				}
				w.calls[i] = append(w.calls[i], call{span{began.Sub(start), ended.Sub(start)}, pgErr})
				sleep(ctx, pause)
			}
		})
	}
	return w
}

func (w *workers) stop() ([][]call, error) {
	w.cancel()
	w.wait.Wait()
	return w.calls, errors.Join(w.errs...)
}

// line sorts the calls of a probe into those that stood behind the migration and
// the others. The server said who waited for whom, so a call that was merely slow
// is not blamed on the migration.
func line(p *prober, calls []call, waits []wait, pid int, begin time.Duration) ProbeLine {
	l := ProbeLine{Name: p.Name, Kind: p.Kind, Table: p.Table, Calls: len(calls)}
	var usual []float64
	for _, c := range calls {
		s := since(begin, c.start, c.end)
		waited := slices.ContainsFunc(waits, func(w wait) bool {
			// The pause between two calls is longer than the one between two samples.
			return w.pid == p.conn.PID() && w.start < c.end && w.end+pollInterval > c.start && slices.Contains(w.blockers, pid)
		})
		if waited {
			l.Waits = append(l.Waits, s)
		} else {
			l.Quick = append(l.Quick, s.Start)
			usual = append(usual, s.Length())
		}
		if c.err != nil && c.err.Code == deadlockDetected {
			l.Deadlocks++
		} else if c.err != nil {
			if l.Errors == 0 {
				l.FirstError, l.ErrorsFrom = c.err.Error(), s.End
			}
			l.Errors++
		}
	}
	if len(usual) > 0 {
		slices.Sort(usual)
		l.Usual = usual[len(usual)/2]
	}
	return l
}
