// Package report writes the result of a check for people and for other programs.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/check"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

// JSON writes everything that is known.
func JSON(w io.Writer, r *check.Report) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(r)
}

// style colors text for a terminal, or leaves it alone.
type style bool

func (s style) paint(code, text string) string {
	if !s {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s style) bold(t string) string { return s.paint("1", t) }
func (s style) dim(t string) string  { return s.paint("2", t) }

func (s style) level(l check.Level) string {
	text := fmt.Sprintf("%-7s", l)
	switch l {
	case check.Error:
		return s.paint("1;31", text)
	case check.Warning:
		return s.paint("33", text)
	}
	return s.paint("36", text)
}

const textWidth = 92

// Text writes a report for a terminal.
func Text(w io.Writer, r *check.Report, color bool) {
	s := style(color)
	for i, m := range r.Migrations {
		if i > 0 {
			fmt.Fprintln(w)
		}
		writeMigration(w, s, r, m)
	}
	if len(r.UnusedAllowances) > 0 {
		fmt.Fprintln(w, "\nThese exceptions in the configuration are of no use any more:")
		for _, a := range r.UnusedAllowances {
			fmt.Fprintln(w, "  "+printable(a))
		}
	}
	fmt.Fprintln(w, "\n"+s.bold(Summary(r)))
}

func writeMigration(w io.Writer, s style, r *check.Report, m check.MigrationReport) {
	fmt.Fprintf(w, "%s  %s\n", s.bold(printable(m.Name)), s.dim(Transaction(m)))
	if size := FullSize(m); size != "" {
		fmt.Fprintf(w, "  %s\n", wrap("Full size: "+printable(size), 2, textWidth))
	}
	for _, st := range m.Statements {
		if len(m.Statements) > 30 && len(st.Locks) == 0 && st.Error == "" {
			continue // a long migration that mostly creates new things
		}
		fmt.Fprintf(w, "\n  %2d  %s\n", st.Number, shorten(st.SQL, textWidth-6))
		for _, line := range Facts(r, st) {
			fmt.Fprintf(w, "      %s %s\n", s.dim(fmt.Sprintf("%-7s", line[0])), wrap(line[1], 14, textWidth))
		}
	}
	fmt.Fprintln(w)
	if len(m.Findings) == 0 {
		fmt.Fprintln(w, "  Nothing to worry about.")
	}
	for _, f := range m.Findings {
		head := s.level(f.Level)
		if f.Allowed != "" {
			head = s.dim("allowed")
		}
		fmt.Fprintf(w, "  %s %s  %s\n", head, s.bold(printable(f.Title)), s.dim(f.Rule))
		if f.Allowed != "" {
			fmt.Fprintf(w, "          %s\n", wrap("Because: "+printable(f.Allowed), 10, textWidth))
			continue
		}
		fmt.Fprintf(w, "          %s\n", wrap(printable(f.Detail), 10, textWidth))
	}
	writeSafe(w, s, m)
	if m.Reversal != nil && m.Reversal.Works && m.Reversal.SchemaSame && len(m.Reversal.LostValues) == 0 {
		fmt.Fprintf(w, "\n  %s\n", wrap("The way back works: up, down and up again gave the same schema and the same data."+order(m.Reversal), 2, textWidth))
	}
	if len(m.Prechecks) > 0 {
		fmt.Fprintf(w, "\n  %s\n\n", wrap(PrecheckText, 2, textWidth))
		for _, q := range m.Prechecks {
			fmt.Fprintf(w, "    %s;\n", printable(q))
		}
	}
	for _, n := range m.Notes {
		fmt.Fprintf(w, "\n  %s\n", wrap("Note: "+printable(n), 2, textWidth))
	}
}

// PrecheckText comes before the queries for the real database.
const PrecheckText = "The made-up rows meet what the migration demands. Real ones may not, and then it fails. These queries find them. Each reads a whole table, so run them on a replica:"

func order(r *check.ReversalReport) string {
	if len(r.OrderChanged) == 0 {
		return ""
	}
	return " Only the order of the columns in " + strings.Join(r.OrderChanged, ", ") + " is another one."
}

func writeSafe(w io.Writer, s style, m check.MigrationReport) {
	safe := m.Safe
	if safe == nil {
		return
	}
	switch safe.Verdict {
	case "failed":
		fmt.Fprintf(w, "\n  %s\n", s.bold("There is no safer version that passed the tests."))
		for _, g := range safe.Gaps {
			fmt.Fprintf(w, "    %s\n", wrap(fmt.Sprintf("Statement %d: %s.", g.Statement, printable(g.Reason)), 4, textWidth))
		}
		for _, reason := range Failures(safe) {
			fmt.Fprintf(w, "    %s\n", wrap(printable(reason), 4, textWidth))
		}
		return
	case "better":
		fmt.Fprintf(w, "\n  %s\n\n", s.bold("A better version, tested, but not without problems:"))
	default:
		fmt.Fprintf(w, "\n  %s\n\n", s.bold("A safer version, tested in the same way:"))
	}
	for _, line := range strings.Split(strings.TrimRight(safe.SQL, "\n"), "\n") {
		line = printable(line)
		if strings.HasPrefix(line, "--") {
			line = s.dim(line)
		}
		if line != "" {
			line = "    " + line
		}
		fmt.Fprintln(w, line)
	}
	fmt.Fprintln(w)
	for _, c := range safe.Checks {
		mark := "ok"
		if !c.Passed {
			mark = "no"
		}
		fmt.Fprintf(w, "    %s  %s\n", s.bold(mark), wrap(printable(c.Text), 8, textWidth))
	}
	for _, l := range safe.Left {
		fmt.Fprintf(w, "    %s  %s\n", s.bold("no"), wrap("Still true: "+printable(l)+".", 8, textWidth))
	}
	for _, g := range safe.Gaps {
		fmt.Fprintf(w, "        %s\n", wrap(fmt.Sprintf("Statement %d stays as it is: %s.", g.Statement, printable(g.Reason)), 8, textWidth))
	}
}

// Failures lists why a version did not pass, if there is no better reason.
func Failures(s *check.SafeReport) []string {
	var list []string
	if len(s.Gaps) > 0 {
		return nil
	}
	for _, c := range s.Checks {
		if !c.Passed {
			list = append(list, c.Text)
		}
	}
	return list
}

// Transaction says how the statements of a migration ran.
func Transaction(m check.MigrationReport) string {
	switch {
	case len(m.Statements) < 2:
		return ""
	case m.OneTransaction:
		return "all statements in one transaction"
	}
	return "each statement on its own, unless the file says otherwise"
}

// Facts lists what was seen of a statement, as pairs of a word and a sentence.
func Facts(r *check.Report, s check.StatementReport) [][2]string {
	var facts [][2]string
	add := func(word, text string) { facts = append(facts, [2]string{word, printable(text)}) }
	if s.Error != "" {
		add("fails", s.Error)
	}
	var locks []string
	for i, l := range s.Locks {
		if i == 6 {
			locks = append(locks, fmt.Sprintf("and %d more", len(s.Locks)-i))
			break
		}
		if l.Mode == lockmode.AccessShare && i > 0 {
			break // the strongest come first, and this one bothers nobody
		}
		locks = append(locks, l.Mode.String()+" on "+l.Table)
	}
	if len(locks) > 0 {
		add("locks", strings.Join(locks, ", "))
	}
	if blocked := Blocked(s); blocked != "" {
		add("blocks", blocked)
	}
	if work := Work(s); work != "" {
		add("does", work)
	}
	if s.Estimate != nil && len(s.Locks)+len(s.Reads) > 0 {
		add("takes", Takes(s))
	}
	if s.WALEstimate > 100_000_000 {
		add("writes", "about "+check.Bytes(s.WALEstimate)+" of log, which replicas and backups have to take in")
	}
	for i, n := range s.Notices {
		if i < 3 {
			add("says", n)
		}
	}
	return facts
}

// Blocked lists the queries that could not get past a statement.
func Blocked(s check.StatementReport) string {
	kinds := map[string][]string{}
	var tables []string
	for _, b := range s.Blocked {
		if b.Since != s.Number-1 && !b.Rows {
			continue // because of an earlier statement
		}
		where := b.Table
		if b.Rows {
			where += " (locked rows)"
		}
		if kinds[where] == nil {
			tables = append(tables, where)
		}
		if !slices.Contains(kinds[where], b.Kind) {
			kinds[where] = append(kinds[where], b.Kind)
		}
	}
	var parts []string
	for _, t := range tables {
		slices.SortFunc(kinds[t], func(a, b string) int { return rankOf(a) - rankOf(b) })
		names := strings.Replace(strings.Join(kinds[t], ", "), "QUERY", "queries of yours", 1)
		parts = append(parts, names+" on "+t)
	}
	return strings.Join(parts, "; ")
}

func rankOf(kind string) int {
	return slices.Index([]string{"SELECT", "INSERT", "UPDATE", "DELETE", "QUERY"}, kind)
}

// Work says what a statement went through and wrote.
func Work(s check.StatementReport) string {
	var parts []string
	var reads []string
	for _, r := range s.Reads {
		if r.Tuples >= r.Rows {
			name := r.Table
			if r.Tuples >= 2*r.Rows {
				name += " twice"
			}
			reads = append(reads, name)
		}
	}
	if len(reads) > 0 {
		parts = append(parts, "reads all of "+strings.Join(reads, ", "))
	}
	if len(s.Rewritten) > 0 {
		parts = append(parts, "writes "+strings.Join(s.Rewritten, ", ")+" anew")
	}
	if len(s.Built) > 0 {
		parts = append(parts, "builds "+strings.Join(s.Built, ", "))
	}
	return strings.Join(parts, "; ")
}

// Takes gives the estimate and what it is based on. The sizes are those of the
// largest table that is involved. The others are smaller in proportion.
func Takes(s check.StatementReport) string {
	if !s.Estimate.Grows {
		return check.Range(*s.Estimate) + ", whatever the size"
	}
	var times, rows []string
	for _, m := range s.Measured {
		times = append(times, check.Duration(m.Milliseconds))
		rows = append(rows, check.Count(m.Rows))
	}
	if last := s.Measured[len(s.Measured)-1]; last.Rows >= s.Estimate.Rows {
		return times[len(times)-1] + " at full size, measured"
	}
	return fmt.Sprintf("%s at full size, estimated from %s with %s rows", check.Range(*s.Estimate), strings.Join(times, ", "), strings.Join(rows, ", "))
}

// FullSize lists how many rows the tables are taken to have in production.
func FullSize(m check.MigrationReport) string {
	var parts []string
	for i, t := range m.Tables {
		if i == 8 {
			parts = append(parts, fmt.Sprintf("and %d more", len(m.Tables)-i))
			break
		}
		part := t.Name + " " + check.Count(t.Rows) + " rows"
		if t.Assumed {
			part += " (assumed)"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

// Summary is the result in one sentence.
func Summary(r *check.Report) string {
	counts := map[check.Level]int{}
	for _, m := range r.Migrations {
		counts[m.Worst()]++
	}
	n := len(r.Migrations)
	switch {
	case n == 0:
		return "There was nothing to check."
	case n == 1 && counts[check.Error] == 1:
		return "This migration should not run like this."
	case n == 1 && counts[check.Warning] == 1:
		return "This migration can run, with care."
	case n == 1:
		return "This migration is fine."
	case counts[check.Error] > 0:
		return fmt.Sprintf("%d of %d migrations should not run like this.", counts[check.Error], n)
	case counts[check.Warning] > 0:
		return fmt.Sprintf("%d of %d migrations need some care.", counts[check.Warning], n)
	}
	return fmt.Sprintf("All %d migrations are fine.", n)
}

// printable keeps control characters of a migration out of the terminal, where
// they could rewrite what is on the screen.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' && r != '\t' || r >= 0x7f && r < 0xa0 || r == 0x202e || r == 0x2066 || r == 0x2067 || r == 0x2068 {
			return '?'
		}
		return r
	}, s)
}

func shorten(sql string, width int) string {
	line := []rune(printable(strings.Join(strings.Fields(sqltext.Compact(sql)), " ")))
	if len(line) > width {
		return string(line[:width-3]) + "..."
	}
	return string(line)
}

// wrap breaks lines between words, but not between a number and its unit. Lines
// after the first begin with an indent.
func wrap(text string, indent, width int) string {
	var b strings.Builder
	at := indent
	for i, word := range glued(strings.Fields(text)) {
		n := len([]rune(word))
		switch {
		case i == 0:
		case at+1+n > width:
			b.WriteString("\n" + strings.Repeat(" ", indent))
			at = indent
		default:
			b.WriteByte(' ')
			at++
		}
		b.WriteString(word)
		at += n
	}
	return b.String()
}

func glued(words []string) []string {
	var out []string
	for _, w := range words {
		unit := strings.TrimRight(w, ".,)")
		if n := len(out); n > 0 && (unit == "ms" || unit == "s" || unit == "min" || unit == "h" || unit == "rows") && out[n-1][len(out[n-1])-1] >= '0' && out[n-1][len(out[n-1])-1] <= '9' {
			out[n-1] += " " + w
			continue
		}
		out = append(out, w)
	}
	return out
}
