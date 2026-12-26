package observe

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

// relation is a table, index, view or sequence that was there before the
// migration. Only locks on these can bother an application.
type relation struct {
	oid  uint32
	name string // without the schema if that is public
	kind string // relkind
	// table is the table that an index belongs to, or the relation itself.
	table string
}

func (r relation) isIndex() bool { return r.kind == "i" || r.kind == "I" }

type relations map[uint32]relation

func readRelations(ctx context.Context, c *pgwire.Conn) (relations, error) {
	r, err := c.Query(ctx, `SELECT c.oid, CASE n.nspname WHEN 'public' THEN '' ELSE n.nspname || '.' END || c.relname, c.relkind,
			coalesce(CASE tn.nspname WHEN 'public' THEN '' ELSE tn.nspname || '.' END || t.relname, '')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_index i ON i.indexrelid = c.oid LEFT JOIN pg_class t ON t.oid = i.indrelid LEFT JOIN pg_namespace tn ON tn.oid = t.relnamespace
		WHERE n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema' AND c.relkind <> 'c'`)
	if err != nil {
		return nil, err
	}
	all := relations{}
	for _, row := range r.Rows {
		rel := relation{uint32(row.Int(0)), row.String(1), row.String(2), row.String(3)}
		if rel.table == "" {
			rel.table = rel.name
		}
		all[rel.oid] = rel
	}
	return all, nil
}

func (r relations) oids() []uint32 {
	list := make([]uint32, 0, len(r))
	for oid := range r {
		list = append(list, oid)
	}
	return list
}

// span is a time between two looks at the server, counted from the beginning of
// the run.
type span struct{ start, end time.Duration }

// held is a lock of the migration, or one that it waits for.
type held struct {
	relation uint32
	mode     lockmode.Mode
	granted  bool
}

// seen says what samples prove about a lock. A sample shows the state at some
// moment between the question and the answer, and on a busy machine these can lie
// far apart. So the lock was certainly there from the first answer to the last
// question, and it was there at some time between the first question and the last
// answer.
type seen struct {
	asked, answered         time.Duration // of the first sample with the lock
	lastAsked, lastAnswered time.Duration
}

func (s seen) sure() span   { return span{s.answered, s.lastAsked} }
func (s seen) around() span { return span{s.asked, s.lastAnswered} }
func (s seen) likely() span { return span{s.answered, s.lastAnswered} }

type heldSpan struct {
	held
	seen
}

// wait is a session that stood still because of a lock, from the first to the last
// question whose answer showed that.
type wait struct {
	pid      int
	relation uint32 // 0 for a lock on a row
	mode     lockmode.Mode
	blockers []int
	span
}

// monitor looks at the locks of the server again and again, from a session of
// its own. A lock that is taken and released between two looks is missed. That
// only concerns statements that run outside of a transaction, since others keep
// what they take.
type monitor struct {
	conn  *pgwire.Conn
	pid   int // of the migration
	rels  relations
	start time.Time

	mu     sync.Mutex
	active map[held]seen
	locks  []heldSpan
	waits  map[int]*wait
	past   []wait
	err    error

	cancel context.CancelFunc
	done   chan struct{}
}

const pollInterval = 2 * time.Millisecond

// SampleMilliseconds is the time between two looks.
const SampleMilliseconds = float64(pollInterval) / float64(time.Millisecond)

func startMonitor(ctx context.Context, d *cluster.Scratch, pid int, rels relations, start time.Time) (*monitor, error) {
	conn, err := d.Connect(ctx, "drydock monitor")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	m := &monitor{conn: conn, pid: pid, rels: rels, start: start, active: map[held]seen{}, waits: map[int]*wait{}, cancel: cancel, done: make(chan struct{})}
	if err := m.look(ctx); err != nil {
		cancel()
		conn.Close()
		return nil, err
	}
	go func() {
		defer close(m.done)
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if err := m.look(ctx); err != nil {
				if ctx.Err() == nil {
					m.mu.Lock()
					m.err = err
					m.mu.Unlock()
				}
				return
			}
		}
	}()
	return m, nil
}

const lockQuery = `SELECT l.pid, l.locktype, l.relation, l.mode, l.granted, CASE WHEN NOT l.granted THEN pg_blocking_pids(l.pid) END
	FROM pg_locks l WHERE NOT l.granted OR l.pid = $1 AND l.locktype = 'relation' AND l.relation = ANY ($2::oid[])`

// look takes one sample.
func (m *monitor) look(ctx context.Context) error {
	asked := time.Since(m.start)
	r, err := m.conn.Query(ctx, lockQuery, m.pid, m.rels.oids())
	if err != nil {
		return err
	}
	answered := time.Since(m.start)
	m.mu.Lock()
	defer m.mu.Unlock()
	present := map[held]bool{}
	waiting := map[int]bool{}
	for _, row := range r.Rows {
		pid, rel, mode, granted := int(row.Int(0)), uint32(row.Int(2)), lockmode.Parse(row.String(3)), row.Bool(4)
		if pid == m.pid {
			// The migration may also wait for something other than a table, such as
			// the end of a transaction. That is kept with the relation 0.
			h := held{rel, mode, granted}
			present[h] = true
			s, known := m.active[h]
			if !known {
				s = seen{asked: asked, answered: answered}
			}
			s.lastAsked, s.lastAnswered = asked, answered
			m.active[h] = s
		}
		if granted {
			continue
		}
		waiting[pid] = true
		if m.waits[pid] == nil {
			m.waits[pid] = &wait{pid: pid, relation: rel, mode: mode, span: span{start: asked}}
		}
		m.waits[pid].end = asked
		for _, blocker := range numbers(row.Strings(5)) {
			if w := m.waits[pid]; !slices.Contains(w.blockers, blocker) {
				w.blockers = append(w.blockers, blocker)
			}
		}
	}
	for h, s := range m.active {
		if !present[h] {
			m.locks = append(m.locks, heldSpan{h, s})
			delete(m.active, h)
		}
	}
	for pid, w := range m.waits {
		if !waiting[pid] {
			m.past = append(m.past, *w)
			delete(m.waits, pid)
		}
	}
	return nil
}

func numbers(list []string) []int {
	var out []int
	for _, s := range list {
		n := 0
		for _, c := range s {
			n = n*10 + int(c-'0')
		}
		out = append(out, n)
	}
	return out
}

// waitingFor returns the sessions that stand behind the migration right now.
func (m *monitor) waitingFor() map[int]wait {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := map[int]wait{}
	for pid, w := range m.waits {
		if slices.Contains(w.blockers, m.pid) {
			found[pid] = *w
		}
	}
	return found
}

// stuck returns for how long the migration itself has been waiting for a lock.
func (m *monitor) stuck() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w := m.waits[m.pid]; w != nil {
		return time.Since(m.start) - w.start
	}
	return 0
}

// stop takes a last sample and ends the monitor.
func (m *monitor) stop() ([]heldSpan, []wait, error) {
	m.cancel()
	<-m.done
	defer m.conn.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, s := range m.active {
		m.locks = append(m.locks, heldSpan{h, s})
	}
	for _, w := range m.waits {
		m.past = append(m.past, *w)
	}
	return m.locks, m.past, m.err
}
