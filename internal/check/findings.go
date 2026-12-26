package check

import (
	"fmt"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/observe"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

// window is the time in which a lock keeps others out of a table: from the
// statement that takes it to the end of the transaction.
type window struct {
	table       string
	mode        lockmode.Mode
	first, last int // steps
	est         Estimate
	// slowest is the step that takes most of the time.
	slowest int
	// share is the part of the time in which the lock is held, if that is known.
	share float64
}

type windows struct {
	reads, writes map[string]*window
	order         []string
}

// findWindows follows the locks through the transactions.
func (j *job) findWindows(ev *evaluation) windows {
	w := windows{map[string]*window{}, map[string]*window{}, nil}
	type key struct {
		table string
		reads bool
	}
	open := map[key]*window{}
	keep := func(k key, win *window) {
		for i := win.first; i <= win.last && i < len(ev.estimates); i++ {
			win.est = win.est.plus(ev.estimates[i])
			if ev.estimates[i].Mid > ev.estimates[win.slowest].Mid {
				win.slowest = i
			}
		}
		if win.share > 0 {
			win.est = win.est.times(win.share)
		}
		into := w.writes
		if k.reads {
			into = w.reads
		}
		if have := into[k.table]; have == nil || win.est.Mid > have.est.Mid {
			into[k.table] = win
		}
		if !slices.Contains(w.order, k.table) {
			w.order = append(w.order, k.table)
		}
	}
	closeAll := func(last int) {
		for k, win := range open {
			win.last = last
			keep(k, win)
		}
		clear(open)
	}
	for _, r := range ev.in.Results {
		for _, l := range r.Locks {
			t := ev.in.Before.Table(l.Table)
			if t == nil {
				continue // it did not exist before, so nobody uses it
			}
			name := root(ev.in.Before, t).String()
			for _, reads := range []bool{true, false} {
				if reads && !l.Mode.BlocksReads() || !l.Mode.BlocksWrites() || !reads && t.Kind == "m" {
					continue // nobody writes to a materialized view
				}
				k := key{name, reads}
				if r.Alone {
					keep(k, &window{table: name, mode: l.Mode, first: r.Step, last: r.Step, slowest: r.Step, share: l.Share})
				} else if open[k] == nil {
					open[k] = &window{table: name, mode: l.Mode, first: r.Step, slowest: r.Step}
				}
			}
		}
		if !r.Open {
			closeAll(r.Step)
		}
	}
	if n := len(ev.in.Results); n > 0 {
		closeAll(n - 1)
	}
	slices.Sort(w.order)
	return w
}

// longestBlock is the longest time for which queries on a table are kept out, or
// rows stay locked.
func (j *job) longestBlock(ev *evaluation) Estimate {
	var longest Estimate
	w := j.findWindows(ev)
	for _, group := range []map[string]*window{w.reads, w.writes} {
		for _, win := range group {
			if win.est.Mid > longest.Mid {
				longest = win.est
			}
		}
	}
	for _, r := range j.rowWindows(ev) {
		if r.est.Mid > longest.Mid {
			longest = r.est
		}
	}
	return longest
}

// findings judges a run.
func (j *job) findings(ev *evaluation) []Finding {
	var all []Finding
	add := func(f Finding) {
		if f.Statement > 0 && f.Statement <= len(ev.plan.Steps) {
			f.Line = ev.plan.Steps[f.Statement-1].Line
		}
		all = append(all, f)
	}
	if ev.in.Err != nil {
		step := ev.in.Results[len(ev.in.Results)-1].Step
		add(Finding{Rule: Fails, Level: Error, Statement: step + 1, Title: fmt.Sprintf("Statement %d fails on made-up data", step+1),
			Detail: "It works on empty tables. With rows in them, the server says: " + messageOf(ev.in.Err) + ". This can be a problem of the made-up rows, or one that real rows have as well."})
		return all
	}
	limit := float64(j.opt.MaxBlocking.Microseconds()) / 1000
	w := j.findWindows(ev)
	for _, table := range w.order {
		reads, writes := w.reads[table], w.writes[table]
		switch {
		case reads != nil && reads.est.Mid > limit:
			add(j.blocking(ev, BlocksReads, reads))
		case writes != nil && writes.est.Mid > limit:
			add(j.blocking(ev, BlocksWrites, writes))
		case reads != nil:
			add(j.brief(ev, reads, true))
		case writes != nil:
			add(j.brief(ev, writes, false))
		}
	}
	j.rowLocks(ev, limit, add)
	j.schemaFindings(ev, add)
	for _, t := range j.touched {
		if have, _ := j.production(t); have > 0 && j.bases[0].data.Rows(t) == 0 && t.Kind != "m" && len(t.Columns) > 0 {
			add(Finding{Rule: NotMeasured, Level: Warning, Table: t.String(), Title: fmt.Sprintf("%s could not be filled with rows", t),
				Detail: "So the times for it say nothing. The notes say why, and an expression for a column in the configuration may help."})
		}
	}
	if ev.timeErr != nil {
		add(Finding{Rule: Fails, Level: Warning, Title: "The migration fails with more rows", Detail: "The server says: " + messageOf(ev.timeErr) + ". It worked with fewer rows, so this may be a problem of the made-up ones."})
	}
	if ev.load != nil && ev.load.Deadlocked() || ev.queue != nil && ev.queue.Deadlocked() {
		add(Finding{Rule: Deadlock, Level: Warning, Title: "The migration got into a deadlock with a query",
			Detail: "It locks several tables in one transaction, and a query took them in another order, so both waited for each other. After a second, the server ends one of the two with an error. This happens by chance, and more often on a busy system."})
	}
	return all
}

// blocking describes a lock that is held for too long.
func (j *job) blocking(ev *evaluation, rule string, w *window) Finding {
	who := "read or change"
	if rule == BlocksWrites {
		who = "change"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Statement %d takes the lock %s on %s", w.first+1, w.mode, w.table)
	switch {
	case w.slowest != w.first:
		fmt.Fprintf(&b, " and keeps it until the end of the transaction, while statement %d does most of the work", w.slowest+1)
	case w.last > w.first:
		b.WriteString(" and keeps it until the end of the transaction")
	}
	b.WriteString("." + j.work(ev, w.slowest) + j.evidence(ev, w))
	return Finding{Rule: rule, Level: Error, Table: w.table, Statement: w.first + 1,
		Title: fmt.Sprintf("Nobody can %s %s for %s", who, w.table, Range(w.est)), Detail: b.String()}
}

// work says what a statement spends its time on.
func (j *job) work(ev *evaluation, step int) string {
	r := ev.in.Results[step]
	var did []string
	if len(r.Rewritten) > 0 {
		did = append(did, "writes "+list(r.Rewritten)+" anew, with all indexes")
	} else {
		var read []string
		for _, reading := range r.Reads {
			if reading.Tuples >= reading.Rows {
				read = append(read, reading.Table)
			}
		}
		if len(read) > 0 {
			did = append(did, "reads "+list(read)+" from one end to the other")
		}
		if len(r.Built) > 0 {
			did = append(did, "builds "+list(r.Built))
		}
	}
	if len(did) == 0 {
		return ""
	}
	return " It " + list(did) + "."
}

// evidence says who had to wait, and for how long.
func (j *job) evidence(ev *evaluation, w *window) string {
	var probes []string
	for _, r := range ev.in.Results[w.first : w.last+1] {
		for _, b := range r.Blocked {
			if b.Table == w.table && !slices.Contains(probes, b.Kind) {
				probes = append(probes, b.Kind)
			}
		}
	}
	slices.SortFunc(probes, func(a, b string) int { return kindOrder(a) - kindOrder(b) })
	if n := len(probes); n > 0 && probes[n-1] == "QUERY" {
		probes[n-1] = "queries of yours"
	}
	longest := longestWait(ev.load, w.table)
	size := Count(j.bases[len(j.bases)-1].rows)
	switch {
	case len(probes) == 0 && ev.in.Results[w.first].Alone && longest > 0:
		return fmt.Sprintf(" With %s rows, a query waited for %s.", size, Duration(longest))
	case len(probes) == 0:
		return " No query was tried, so this follows from the kind of lock."
	case longest > 0:
		return fmt.Sprintf(" Tried and blocked: %s. With %s rows, a query waited for %s.", list(probes), size, Duration(longest))
	}
	return fmt.Sprintf(" Tried and blocked: %s.", list(probes))
}

func kindOrder(kind string) int {
	return slices.Index([]string{"SELECT", "INSERT", "UPDATE", "DELETE", "QUERY"}, kind)
}

// brief describes a lock that is held for a moment, which still can do harm.
func (j *job) brief(ev *evaluation, w *window, reads bool) Finding {
	f := Finding{Rule: BriefLock, Level: Warning, Table: w.table, Statement: w.first + 1}
	who := "writes to"
	if reads {
		who = "queries on"
	}
	f.Title = fmt.Sprintf("A short lock on %s, for %s", w.table, Range(w.est))
	f.Detail = fmt.Sprintf("Statement %d needs the lock %s on %s. That is quick once it has it.", w.first+1, w.mode, w.table)
	if limited(ev.plan, w.first) {
		f.Level = Note
		f.Detail += " Because of lock_timeout, it gives up if it has to wait for too long."
		return f
	}
	longest := longestWait(ev.queue, w.table)
	if longest >= 100 && len(ev.queue.Bystander) > 0 {
		f.Detail += fmt.Sprintf(" But a transaction that uses the table makes it wait, and then all new %s %s wait behind it. With such a transaction open for %s, a query waited for %s. Set lock_timeout.",
			who, w.table, Duration(ev.queue.Bystander[0].Length()), Duration(longest))
	} else {
		f.Detail += fmt.Sprintf(" But a transaction that uses the table makes it wait, and then all new %s %s wait behind it. Set lock_timeout.", who, w.table)
	}
	return f
}

// limited tells if lock_timeout is set before a step.
func limited(plan observe.Plan, step int) bool {
	on := false
	for _, s := range plan.Steps[:step] {
		words := sqltext.Words(s.SQL, 3)
		if len(words) > 1 && words[0] == "SET" && slices.Contains(words, "LOCK_TIMEOUT") {
			value := strings.Trim(s.SQL[strings.LastIndexAny(s.SQL, "=oO ")+1:], " '")
			on = strings.TrimLeft(value, "0") != "" && !strings.EqualFold(value, "default")
		}
	}
	return on
}

// rowWindow is a statement that locks rows of a table until the transaction ends.
type rowWindow struct {
	table string
	step  int
	est   Estimate
}

func (j *job) rowWindows(ev *evaluation) []rowWindow {
	var all []rowWindow
	seen := map[string]bool{}
	for _, r := range ev.in.Results {
		for _, b := range r.Blocked {
			if !b.Rows || seen[b.Table] || r.Written[b.Table] == 0 {
				continue
			}
			seen[b.Table] = true
			w := rowWindow{table: b.Table, step: r.Step}
			for i := r.Step; i < len(ev.estimates); i++ {
				w.est = w.est.plus(ev.estimates[i])
				if !ev.in.Results[i].Open {
					break
				}
			}
			all = append(all, w)
		}
	}
	return all
}

// rowLocks finds statements that lock many rows for too long.
func (j *job) rowLocks(ev *evaluation, limit float64, add func(Finding)) {
	for _, w := range j.rowWindows(ev) {
		if w.est.Mid <= limit {
			continue
		}
		detail := fmt.Sprintf("Statement %d changes many rows of %s in one go. Each stays locked until the end of the transaction, and a query that changes one of them has to wait.", w.step+1, w.table)
		if longest := longestWait(ev.load, w.table); longest > 0 {
			detail += fmt.Sprintf(" With %s rows, one waited for %s.", Count(j.bases[len(j.bases)-1].rows), Duration(longest))
		}
		add(Finding{Rule: LocksRows, Level: Error, Table: w.table, Statement: w.step + 1,
			Title: fmt.Sprintf("Rows of %s stay locked for %s", w.table, Range(w.est)), Detail: detail})
	}
}

// longestWait is the longest wait of a query on a table in a run.
func longestWait(t *observe.Timeline, table string) float64 {
	longest := 0.0
	if t != nil {
		for _, p := range t.Probes {
			if p.Table == table {
				longest = max(longest, p.Longest())
			}
		}
	}
	return longest
}

// schemaFindings are about what is different afterwards.
func (j *job) schemaFindings(ev *evaluation, add func(Finding)) {
	byTable := map[string][]observe.ProbeFailure{}
	var tables []string
	for _, b := range ev.broken {
		if byTable[b.Table] == nil {
			tables = append(tables, b.Table)
		}
		byTable[b.Table] = append(byTable[b.Table], b)
	}
	for _, table := range tables {
		broken := byTable[table]
		f := Finding{Rule: BreaksQueries, Level: Warning, Table: table, Statement: guilty(ev, table),
			Title:  fmt.Sprintf("Code that knows %s as it was stops working", table),
			Detail: fmt.Sprintf("After the migration, %s fails: %s. Code that is still running then, or is rolled back to, does not survive that.", broken[0].Probe, broken[0].Error)}
		if table != "" && !slices.ContainsFunc(broken, func(b observe.ProbeFailure) bool { return !strings.HasSuffix(b.Probe, "without optional columns") }) {
			f.Title = fmt.Sprintf("An INSERT into %s that leaves out what was optional stops working", table)
		}
		if table == "" {
			f.Level, f.Title = Error, plural(int64(len(broken)), "query", "queries")+" of yours stop working"
			f.Detail = fmt.Sprintf("After the migration, this fails: %s. The server says: %s.", broken[0].Probe, broken[0].Error)
		} else if len(broken) > 1 {
			f.Detail = strings.Replace(f.Detail, " fails:", fmt.Sprintf(" fails, and %d more with it:", len(broken)-1), 1)
		}
		add(f)
	}
	for _, r := range ev.in.Results {
		if r.Before == nil {
			continue
		}
		var lost []string
		for _, c := range r.Changes {
			if c.Op != catalog.Dropped || c.Kind != "column" && c.Kind != "table" {
				continue
			}
			table, column := c.Name, ""
			if c.Kind == "column" {
				table, column = c.Name[:strings.LastIndexByte(c.Name, '.')], c.Name
			}
			if ev.in.Before.Table(table) == nil {
				continue
			}
			if column == "" {
				lost = append(lost, "the table "+table)
			} else if r.After.Table(table) != nil {
				lost = append(lost, "the column "+column)
			}
		}
		if r.Truncated {
			lost = append(lost, "the rows of "+list(r.Rewritten))
		}
		if len(lost) > 0 {
			add(Finding{Rule: LosesData, Level: Warning, Statement: r.Step + 1, Title: "This deletes " + list(lost),
				Detail: "No migration can bring the data back, only a backup."})
		}
	}
	for _, t := range ev.in.After.Tables {
		for _, i := range t.Indexes {
			if was := ev.in.Before.ByOID(t.OID); !i.Valid && (was == nil || was.Index(i.Name) == nil || was.Index(i.Name).Valid) {
				add(Finding{Rule: InvalidIndex, Level: Warning, Table: t.String(), Title: fmt.Sprintf("The index %s is left invalid", i.Name),
					Detail: "The server keeps it up to date on every write, but does not use it for queries."})
			}
		}
		was := ev.in.Before.ByOID(t.OID)
		if was == nil {
			continue
		}
		for _, c := range t.Columns {
			old := was.ColumnAt(c.Num)
			if old == nil || old.Type == c.Type || c.Type != "bigint" || !strings.HasPrefix(c.Default, "nextval(") {
				continue
			}
			for _, o := range ev.in.After.Others {
				if o.Kind == "sequence" && strings.HasPrefix(o.Def, old.Type+" ") && strings.Contains(o.Def, " OWNED BY "+t.SQL()+"."+c.Name) {
					add(Finding{Rule: SequenceLimit, Level: Warning, Table: t.String(), Title: fmt.Sprintf("The sequence %s still ends where %s does", o.Name, old.Type),
						Detail: fmt.Sprintf("The column %s can hold larger numbers now, but its sequence cannot hand them out. Add: ALTER SEQUENCE %s AS bigint.", c.Name, o.Name)})
				}
			}
		}
	}
}

// guilty finds the last statement that changed a table, to have a place in the
// file for a finding about it.
func guilty(ev *evaluation, table string) int {
	for _, r := range slices.Backward(ev.in.Results) {
		for _, l := range r.Locks {
			if l.Table == table && l.Mode.BlocksWrites() {
				return r.Step + 1
			}
		}
	}
	return 0
}

// reversalFindings are about the way back.
func reversalFindings(rr *ReversalReport) []Finding {
	var all []Finding
	switch {
	case rr == nil:
	case !rr.Works:
		all = append(all, Finding{Rule: DownFails, Level: Error, Title: "The way back does not work", Detail: rr.Error + "."})
	default:
		if !rr.SchemaSame {
			all = append(all, Finding{Rule: DownDiffers, Level: Warning, Title: "The way back leads to another schema",
				Detail: "First difference: " + rr.Differences[0] + "."})
		}
		if len(rr.LostValues) > 0 {
			all = append(all, Finding{Rule: DownDiffers, Level: Warning, Title: "The way back does not bring the data back",
				Detail: "Other values than before: " + list(rr.LostValues) + "."})
		}
	}
	return all
}

func sortFindings(all []Finding) {
	slices.SortStableFunc(all, func(a, b Finding) int {
		if a.Level != b.Level {
			return rank(b.Level) - rank(a.Level)
		}
		return a.Statement - b.Statement
	})
}
