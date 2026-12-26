package check

import (
	"github.com/MohamedElGourany/drydock/internal/advise"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/observe"
)

// Level says how bad a finding is.
type Level string

const (
	// Error is for what stops an application, or a migration that does not work.
	Error Level = "error"
	// Warning is for what can hurt, depending on things that cannot be measured
	// here.
	Warning Level = "warning"
	// Note is for what is good to know.
	Note Level = "note"
)

// The rules, by the names that the configuration uses.
const (
	BlocksReads   = "blocks-reads"
	BlocksWrites  = "blocks-writes"
	LocksRows     = "locks-rows"
	BriefLock     = "brief-lock"
	Fails         = "fails"
	BreaksQueries = "breaks-queries"
	LosesData     = "loses-data"
	DownFails     = "down-fails"
	DownDiffers   = "down-differs"
	InvalidIndex  = "invalid-index"
	Deadlock      = "deadlock"
	NotMeasured   = "not-measured"
	SequenceLimit = "sequence-limit"
)

// Rules explains each rule in one sentence, in a fixed order.
var Rules = []struct{ Name, Meaning string }{
	{BlocksReads, "Queries that read a table have to wait for longer than the limit."},
	{BlocksWrites, "Queries that write to a table have to wait for longer than the limit."},
	{LocksRows, "Rows stay locked for longer than the limit, so queries that change them have to wait."},
	{BriefLock, "The lock is held for a moment only. But if the migration has to wait for it, everyone behind it waits as well."},
	{Fails, "The migration does not run to the end."},
	{BreaksQueries, "Queries that worked before the migration fail after it."},
	{LosesData, "Data is deleted for good."},
	{DownFails, "The way back does not run, or cannot be followed by the way forward again."},
	{DownDiffers, "The way back does not lead to the schema or the data that were there before."},
	{InvalidIndex, "An index is left behind that the server does not use."},
	{Deadlock, "The migration and a query waited for each other, and the server ended one of them."},
	{NotMeasured, "A table stayed empty, because no rows could be made up for it."},
	{SequenceLimit, "A column can hold larger numbers now, but its sequence still ends at the old limit."},
}

// Report is the result of a run.
type Report struct {
	Version       int               `json:"version"`
	ServerVersion int               `json:"server_version"`
	Sizes         []int64           `json:"sizes"`
	Limit         float64           `json:"max_blocking_ms"`
	AssumedRows   int64             `json:"assumed_rows"`
	Migrations    []MigrationReport `json:"migrations"`
	// UnusedAllowances are exceptions in the configuration that did not match.
	UnusedAllowances []string `json:"unused_allowances,omitempty"`
}

// MigrationReport is what is known about one migration.
type MigrationReport struct {
	Name string `json:"name"`
	Path string `json:"path"`
	// OneTransaction tells if all statements ran in one transaction.
	OneTransaction bool              `json:"one_transaction"`
	Statements     []StatementReport `json:"statements"`
	Findings       []Finding         `json:"findings"`
	Safe           *SafeReport       `json:"safe,omitempty"`
	Reversal       *ReversalReport   `json:"reversal,omitempty"`
	// Load ran next to an application, with LoadRows rows in the largest table.
	Load     *observe.Timeline `json:"load,omitempty"`
	LoadRows int64             `json:"load_rows,omitempty"`
	// Queue ran next to an application, with a long transaction in the way.
	Queue  *observe.Timeline `json:"queue,omitempty"`
	Tables []TableReport     `json:"tables,omitempty"`
	// Prechecks are queries for the real database that find rows on which the
	// migration would fail.
	Prechecks []string `json:"prechecks,omitempty"`
	Notes     []string `json:"notes,omitempty"`
}

// TableReport says how many rows a table is taken to have.
type TableReport struct {
	Name string `json:"name"`
	Rows int64  `json:"rows"`
	// Assumed is true if nobody said how many rows production has.
	Assumed bool `json:"assumed"`
}

// StatementReport is what one statement did.
type StatementReport struct {
	Number int    `json:"number"`
	Line   int    `json:"line,omitempty"`
	SQL    string `json:"sql"`
	Error  string `json:"error,omitempty"`
	// Locks has the strongest lock on each table that the statement took.
	Locks []LockReport `json:"locks,omitempty"`
	// Alone tells that the statement runs outside of any transaction.
	Alone     bool              `json:"alone,omitempty"`
	Blocked   []observe.Blocked `json:"blocked,omitempty"`
	Reads     []observe.Read    `json:"reads,omitempty"`
	Rewritten []string          `json:"rewritten,omitempty"`
	Built     []string          `json:"built,omitempty"`
	Changes   []string          `json:"changes,omitempty"`
	Notices   []string          `json:"notices,omitempty"`
	Measured  []Measurement     `json:"measured,omitempty"`
	Estimate  *Estimate         `json:"estimate,omitempty"`
	// WAL is the volume of the log with the largest size, WALEstimate the same for
	// the size of production.
	WAL         int64 `json:"wal,omitempty"`
	WALEstimate int64 `json:"wal_estimate,omitempty"`
}

// LockReport is a lock on a table.
type LockReport struct {
	Table string        `json:"table"`
	Mode  lockmode.Mode `json:"mode"`
	// Kept tells that it is held until the end of a transaction that goes on.
	Kept bool `json:"kept"`
}

// Finding is something that a person should know before the migration runs.
type Finding struct {
	Rule      string `json:"rule"`
	Level     Level  `json:"level"`
	Table     string `json:"table,omitempty"`
	Statement int    `json:"statement,omitempty"` // from 1
	Line      int    `json:"line,omitempty"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	// Allowed is the reason from the configuration, if there is one.
	Allowed string `json:"allowed,omitempty"`
}

// SafeReport is the other version of the migration, and how it did.
type SafeReport struct {
	Steps  []advise.Step `json:"steps"`
	SQL    string        `json:"sql"`
	Phases int           `json:"phases"`
	Gaps   []advise.Gap  `json:"gaps,omitempty"`
	// Verdict is "safe" if nothing blocks for longer than the limit any more,
	// "better" if something still does, and "failed" if the version did not pass
	// the tests. In that case it is not shown to people.
	Verdict string   `json:"verdict"`
	Checks  []Check  `json:"checks"`
	Left    []string `json:"left,omitempty"` // findings that remain
	// Blocking is the longest time for which a lock keeps queries out, with the
	// rows of production, and OriginalBlocking the same for the original.
	Blocking         Estimate `json:"blocking"`
	OriginalBlocking Estimate `json:"original_blocking"`
	// Longest is the longest wait of a query in milliseconds that was measured,
	// and OriginalLongest the same for the original.
	Longest         float64           `json:"longest_wait"`
	OriginalLongest float64           `json:"original_longest_wait"`
	Duration        *Estimate         `json:"duration,omitempty"`
	Load            *observe.Timeline `json:"load,omitempty"`
}

// Check is one test of the other version.
type Check struct {
	Passed bool   `json:"passed"`
	Text   string `json:"text"`
}

// ReversalReport is the result of going up, down and up again.
type ReversalReport struct {
	Works        bool     `json:"works"`
	SchemaSame   bool     `json:"schema_same"`
	Differences  []string `json:"differences,omitempty"`
	LostValues   []string `json:"lost_values,omitempty"` // columns
	Error        string   `json:"error,omitempty"`
	OrderChanged []string `json:"order_changed,omitempty"` // tables
}

// Worst returns the highest level of the findings that are not allowed.
func (r *Report) Worst() Level {
	worst := Level("")
	for _, m := range r.Migrations {
		if w := m.Worst(); rank(w) > rank(worst) {
			worst = w
		}
	}
	return worst
}

// Worst returns the highest level of the findings that are not allowed.
func (m *MigrationReport) Worst() Level {
	worst := Level("")
	for _, f := range m.Findings {
		if f.Allowed == "" && rank(f.Level) > rank(worst) {
			worst = f.Level
		}
	}
	return worst
}

func rank(l Level) int {
	switch l {
	case Note:
		return 1
	case Warning:
		return 2
	case Error:
		return 3
	}
	return 0
}

// AtLeast tells if a level is as high as another.
func (l Level) AtLeast(other Level) bool { return l != "" && rank(l) >= rank(other) }
