// Package advise writes another version of a migration that gets to the same
// schema without stopping the application.
//
// It works from what a statement did to the catalog, not from its text, so it
// covers a change in a DO block as well. The recipes are well known. What makes
// them trustworthy is not this package: the result is run like the original, and
// only shown if it leaves the same schema and data and blocks nobody for long.
package advise

import (
	"fmt"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/observe"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

// Step is one step of the advice, which can be several statements.
type Step struct {
	SQL string `json:"sql"`
	Why string `json:"why"`
	// Phase counts deployments. Steps of phase 2 have to wait until no running
	// code uses the old names.
	Phase int `json:"phase"`
	// quick steps need a lock that blocks others, but only for a moment.
	quick bool
}

// Gap is a statement for which there is no better way.
type Gap struct {
	Statement int    `json:"statement"` // from 1
	Reason    string `json:"reason"`
}

// Advice is the other version of the migration.
type Advice struct {
	Steps []Step `json:"steps"`
	Gaps  []Gap  `json:"gaps,omitempty"`
	// Renumbered are columns whose values are handed out in another order.
	Renumbered []string `json:"-"`
	// Twins are tables with a column that a trigger keeps in step with another one,
	// so what is written during the migration needs a test of its own.
	Twins []string `json:"-"`
	// Changed tells if there is a real difference to the original, apart from
	// timeouts and transactions.
	Changed bool `json:"-"`
}

// lockTimeout is how long a step may wait for its lock. Others wait behind it for
// just as long.
const lockTimeout = "2s"

type builder struct {
	Advice
	phase     int
	statement int
}

// Rewrite makes an advice for a plan, given what each of its steps did.
func Rewrite(plan observe.Plan, results []observe.Result) (*Advice, bool) {
	b := &builder{phase: 1}
	for _, r := range results {
		if r.Err != nil {
			return nil, false
		}
		sql := plan.Steps[r.Step].SQL
		b.statement = r.Step + 1
		words := sqltext.Words(sql, 3)
		switch control := sqltext.TransactionControl(sql); {
		case control == sqltext.Inside || control == sqltext.Ends && (words[0] == "ROLLBACK" || words[0] == "ABORT"):
			return nil, false // what is undone depends on the transactions
		case control != sqltext.NoControl:
			continue
		case plan.Steps[r.Step].Data != nil:
			return nil, false
		case len(words) > 1 && words[0] == "SET":
			b.setting(sql, words)
			continue
		}
		b.rewrite(sql, words, r)
	}
	b.addTimeouts()
	return &b.Advice, len(b.Steps) > 0
}

// SQL is the advice as a file.
func (a *Advice) SQL() string {
	var b strings.Builder
	phase := 0
	for i, s := range a.Steps {
		if i > 0 {
			b.WriteString("\n")
		}
		if s.Phase != phase && a.Phases() > 1 {
			if phase > 0 {
				b.WriteString("-- Later: deploy the code that does without the old names first.\n\n")
			}
		}
		phase = s.Phase
		if s.Why != "" {
			b.WriteString("-- " + s.Why + "\n")
		}
		b.WriteString(s.SQL + ";\n")
	}
	return b.String()
}

// Phases is how many deployments the advice needs.
func (a *Advice) Phases() int {
	if len(a.Steps) == 0 {
		return 0
	}
	return a.Steps[len(a.Steps)-1].Phase
}

// Plan returns the statements up to a phase, each in its own transaction.
func (a *Advice) Plan(from, to int) (observe.Plan, error) {
	var parts []string
	for _, s := range a.Steps {
		if s.Phase >= from && s.Phase <= to {
			parts = append(parts, s.SQL)
		}
	}
	statements, err := sqltext.Split(strings.Join(parts, ";\n"))
	if err != nil {
		return observe.Plan{}, err
	}
	return observe.NewPlan(statements, false), nil
}

func (b *builder) add(why, sql string) {
	b.Steps = append(b.Steps, Step{SQL: sql, Why: why, Phase: b.phase})
}

func (b *builder) addQuick(why, sql string) {
	b.Steps = append(b.Steps, Step{SQL: sql, Why: why, Phase: b.phase, quick: true})
}

func (b *builder) gap(format string, args ...any) {
	b.Gaps = append(b.Gaps, Gap{b.statement, fmt.Sprintf(format, args...)})
}

// setting keeps SET, except for the timeout of locks, which has a rule of its own.
// Without a transaction around everything, SET LOCAL would have no effect.
func (b *builder) setting(sql string, words []string) {
	if slices.Contains(words, "LOCK_TIMEOUT") {
		return
	}
	if words[1] == "LOCAL" {
		tokens, _ := sqltext.Tokens(sql)
		for _, t := range tokens {
			if isName(sql, t, "local") {
				sql = sql[:t.Start] + strings.TrimLeft(sql[t.End:], " \t\r\n")
				break
			}
		}
	}
	b.add("", sql)
}

// addTimeouts limits how long quick steps may wait. Steps that block nobody must
// not have a limit: CREATE INDEX CONCURRENTLY would leave a broken index behind.
func (b *builder) addTimeouts() {
	var out []Step
	limited := false
	for _, s := range b.Steps {
		if s.quick != limited {
			limited = s.quick
			value, why := "0", ""
			if limited {
				value = "'" + lockTimeout + "'"
				why = "Rather give up than make others queue behind this. If that happens, try this step again."
			}
			out = append(out, Step{SQL: "SET lock_timeout = " + value, Why: why, Phase: s.Phase})
		}
		out = append(out, s)
	}
	b.Steps = out
}

// rewrite handles one statement.
func (b *builder) rewrite(sql string, words []string, r observe.Result) {
	first := words[0]
	switch {
	case (first == "UPDATE" || first == "DELETE") && writesMany(r):
		b.batch(sql, r)
		return
	case first == "REINDEX" && !r.Alone:
		b.Changed = true
		b.add("The index is built next to the old one, and then takes its place.", insertWord(sql, reindexObject(words), "CONCURRENTLY"))
		return
	case first == "REFRESH" && blocksReads(r):
		b.refresh(sql, r)
		return
	case first == "VACUUM" || first == "CLUSTER":
		if blocksReads(r) {
			b.gap("PostgreSQL itself cannot rewrite a table while it is in use. The extension pg_repack can")
		}
		b.add("", sql)
		return
	}
	done := false
	for _, before := range r.Before.Tables {
		after := r.After.ByOID(before.OID)
		if after == nil {
			continue // dropped
		}
		o := compare(before, after)
		if o.empty() || before.Parent != 0 && after.Parent == before.Parent || before.Kind == "m" && o.onlySettings() {
			continue // a partition follows its parent, and a view what it shows
		}
		if done {
			b.gap("it changes several tables at once. Split it, so that each can be looked at")
			break
		}
		if !b.table(sql, r, o) {
			break
		}
		done = true
	}
	if done {
		return
	}
	if droppedTable(r) {
		b.nextPhase()
	}
	if blocksWrites(r) {
		b.addQuick("", sql)
	} else {
		b.add("", sql)
	}
}

// writesMany tells if a statement changed more than a few rows of a table that was
// there before. That is also seen if a lock on the table hides the locks on rows.
func writesMany(r observe.Result) bool {
	for table, n := range r.Written {
		if n > 10 && r.Before.Table(table) != nil {
			return true
		}
	}
	return false
}

func reindexObject(words []string) string {
	for _, w := range words[1:] {
		if w == "TABLE" || w == "INDEX" || w == "SCHEMA" || w == "DATABASE" {
			return strings.ToLower(w)
		}
	}
	return "reindex"
}

func blocksReads(r observe.Result) bool {
	return slices.ContainsFunc(r.Locks, func(l observe.Lock) bool { return l.Mode.BlocksReads() })
}

func blocksWrites(r observe.Result) bool {
	return slices.ContainsFunc(r.Locks, func(l observe.Lock) bool { return l.Mode.BlocksWrites() })
}

func droppedTable(r observe.Result) bool {
	return slices.ContainsFunc(r.Changes, func(c catalog.Change) bool { return c.Op == catalog.Dropped && c.Kind == "table" })
}

// nextPhase begins the part that has to wait for a deployment.
func (b *builder) nextPhase() {
	if b.phase == 1 && len(b.Steps) > 0 {
		b.phase = 2
	}
}

func (b *builder) refresh(sql string, r observe.Result) {
	for _, l := range r.Locks {
		t := r.Before.Table(l.Table)
		if t == nil || !l.Mode.BlocksReads() {
			continue
		}
		if slices.ContainsFunc(t.Indexes, func(i *catalog.Index) bool { return i.Unique && !i.Partial && !slices.Contains(i.Columns, 0) }) {
			b.Changed = true
			b.add("The new content is compared with the old one, and only the differences are written.", insertWord(sql, "view", "CONCURRENTLY"))
			return
		}
		b.gap("%s needs a unique index on plain columns before it can be refreshed with CONCURRENTLY", t)
	}
	b.addQuick("", sql)
}

// batchSize is small enough that a batch takes a fraction of a second.
const batchSize = 5000

// batch splits an UPDATE or DELETE. Each part locks its rows for a moment only.
func (b *builder) batch(sql string, r observe.Result) {
	head, where, ok := clauses(sql)
	var table *catalog.Table
	for name, n := range r.Written {
		if t := r.Before.Table(name); t != nil && n > 0 {
			if table != nil {
				ok = false
			}
			table = t
		}
	}
	switch {
	case !ok || table == nil:
		b.gap("only an UPDATE or DELETE of one table, without FROM, USING, RETURNING or WITH, can be cut into batches")
	case len(table.PrimaryKey()) == 0:
		b.gap("%s has no primary key by which its rows could be cut into batches", table)
	default:
		b.Changed = true
		b.add(fmt.Sprintf("Change %d rows at a time, each batch in its own transaction, so that no row stays locked for long.", batchSize), batches(table, head, where))
		return
	}
	b.add("", sql)
}

// batches writes a loop over the primary key. It commits after each batch, so it
// has to run outside of a transaction. The conditions are plain ranges, because
// anything with OR would make the server read the whole table each time.
func batches(t *catalog.Table, head, where string) string {
	var keys, firsts, lasts, declare []string
	for i, c := range t.PrimaryKey() {
		suffix := ""
		if len(t.PrimaryKey()) > 1 {
			suffix = fmt.Sprintf("_%d", i+1)
		}
		keys = append(keys, catalog.Quote(c.Name))
		firsts = append(firsts, "batch_first"+suffix)
		lasts = append(lasts, "batch_last"+suffix)
		declare = append(declare, "  batch_first"+suffix+" "+c.Type+";\n  batch_last"+suffix+" "+c.Type+";\n")
	}
	list := func(names []string) string {
		if len(names) == 1 {
			return names[0]
		}
		return "(" + strings.Join(names, ", ") + ")"
	}
	key := strings.Join(keys, ", ")
	condition := fmt.Sprintf("%s BETWEEN %s AND %s", list(keys), list(firsts), list(lasts))
	if len(keys) > 1 {
		condition = fmt.Sprintf("%s >= %s AND %s <= %s", list(keys), list(firsts), list(keys), list(lasts))
	}
	if where != "" {
		condition += " AND (" + where + ")"
	}
	return fmt.Sprintf("DO %s", dollarQuote(fmt.Sprintf(`
DECLARE
%sBEGIN
  SELECT %s INTO %s FROM %s ORDER BY %s LIMIT 1;
  WHILE %s IS NOT NULL LOOP
    SELECT %s INTO %s FROM (SELECT %s FROM %s WHERE %s >= %s ORDER BY %s LIMIT %d) AS batch
      ORDER BY %s DESC LIMIT 1;
    %s
      WHERE %s;
    COMMIT;
    SELECT %s INTO %s FROM %s WHERE %s > %s ORDER BY %s LIMIT 1;
  END LOOP;
END `,
		strings.Join(declare, ""),
		key, strings.Join(firsts, ", "), t.SQL(), key,
		firsts[0],
		key, strings.Join(lasts, ", "), key, t.SQL(), list(keys), list(firsts), key, batchSize,
		strings.Join(keys, " DESC, "),
		head, condition,
		key, strings.Join(firsts, ", "), t.SQL(), list(keys), list(lasts), key)))
}
