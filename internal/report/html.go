package report

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/check"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/observe"
)

var (
	//go:embed assets/report.html
	pageSource string
	//go:embed assets/report.css
	pageStyle string
	//go:embed assets/report.js
	pageScript string
	//go:embed assets/barlow-semi-condensed-latin-400-normal.woff2
	fontRegular []byte
	//go:embed assets/barlow-semi-condensed-latin-600-normal.woff2
	fontBold []byte
)

var page = template.Must(template.New("report").Funcs(template.FuncMap{
	"count":    check.Count,
	"duration": check.Duration,
	"range":    check.Range,
	"facts":    Facts,
	"failures": Failures,
	"mode": func(m check.MigrationReport) string {
		s := Transaction(m)
		return strings.ToUpper(s[:min(1, len(s))]) + s[min(1, len(s)):]
	},
	"size":     func(m check.MigrationReport) string { return printable(FullSize(m)) },
	"precheck": func() string { return PrecheckText },
	"clean":    printable,
	"trim":     func(s string) string { return strings.TrimRight(printable(s), "\n") },
}).Parse(pageSource))

// pageData is what the template sees.
type pageData struct {
	Report     *check.Report
	Summary    string
	Style      template.CSS
	Script     template.JS
	Policy     string
	Migrations []pageMigration
}

type pageMigration struct {
	check.MigrationReport
	ID     string
	Charts []chart
}

// HTML writes a page that needs nothing else: no server, no network, and without
// scripts it still shows everything.
func HTML(w io.Writer, r *check.Report) error {
	style := strings.NewReplacer(
		"FONT_REGULAR", base64.StdEncoding.EncodeToString(fontRegular),
		"FONT_BOLD", base64.StdEncoding.EncodeToString(fontBold),
	).Replace(pageStyle)
	hash := sha256.Sum256([]byte(pageScript))
	data := pageData{Report: r, Summary: Summary(r), Style: template.CSS(style), Script: template.JS(pageScript),
		Policy: "default-src 'none'; style-src 'unsafe-inline'; font-src data:; script-src 'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'"}
	for i, m := range r.Migrations {
		data.Migrations = append(data.Migrations, pageMigration{m, fmt.Sprintf("m%d", i+1), charts(m)})
	}
	return page.Execute(w, data)
}

// chart is one timeline: lanes above each other on a common axis of time.
type chart struct {
	Title, Text string
	Ticks       []tick
	Lanes       []lane
	Table       []observe.ProbeLine
	Hidden      int // lanes that were left out
}

type tick struct {
	Place template.CSS
	Label string
}

// lane is one row: the statements, a table, or a query.
type lane struct {
	Name, Detail string
	Kind         string // migration, bystander, lock or query
	Bars         []bar
	Dots         []template.CSS
}

type bar struct {
	Place template.CSS
	Class string
	Label string // inside the bar, if there is room
	Tip   string
}

func charts(m check.MigrationReport) []chart {
	var all []chart
	if m.Load != nil {
		all = append(all, draw(m.Load, statementNames(m), "Next to an application",
			fmt.Sprintf("The migration runs while an application keeps sending queries. The largest table has %s rows here.", check.Count(m.LoadRows))))
	}
	if m.Queue != nil {
		if longest, _ := m.Queue.Longest(); longest > 0 {
			all = append(all, draw(m.Queue, statementNames(m), "While a long transaction is open",
				"The same, but someone else already uses the table, as a report or a backup does. The migration has to wait, and everyone who comes after it waits as well."))
		}
	}
	if m.Safe != nil && m.Safe.Load != nil && m.Safe.Verdict != "failed" {
		all = append(all, draw(m.Safe.Load, nil, "The safer version, next to an application", "Under the same conditions as the first one."))
	}
	return all
}

func statementNames(m check.MigrationReport) []string {
	var names []string
	for _, s := range m.Statements {
		names = append(names, shorten(s.SQL, 90))
	}
	return names
}

const maxLanes = 12

// draw places everything in percent of the width, so that the page can be of any
// size without a script.
func draw(t *observe.Timeline, statements []string, title, text string) chart {
	c := chart{Title: title, Text: text, Table: t.Probes}
	// A little of the time before and after shows how it usually is.
	margin := min(max(t.End*0.12, 50), 100)
	from, to := -margin, t.End+margin
	for _, p := range t.Probes {
		for _, w := range p.Waits {
			to = max(to, w.End+margin/4)
		}
	}
	place := func(s observe.Span) template.CSS {
		start, end := max(s.Start, from), min(s.End, to)
		return template.CSS(fmt.Sprintf("left:%.3f%%;width:%.3f%%", 100*(start-from)/(to-from), max(100*(end-start)/(to-from), 0)))
	}
	at := func(ms float64) template.CSS {
		return template.CSS(fmt.Sprintf("left:%.3f%%", 100*(ms-from)/(to-from)))
	}
	step := niceStep(to - from)
	// A label too close to the edge would stick out of the page.
	for ms := 0.0; ms < to-0.08*(to-from); ms += step {
		c.Ticks = append(c.Ticks, tick{at(ms), axisLabel(ms, step)})
	}

	steps := lane{Name: "Migration", Kind: "migration-lane"}
	for _, s := range t.Steps {
		name := fmt.Sprintf("Statement %d", s.Step+1)
		tip := name
		if s.Step < len(statements) {
			tip += "\n" + statements[s.Step]
		}
		label := ""
		if (s.End-s.Start)/(to-from) > 0.03 {
			label = fmt.Sprint(s.Step + 1)
		}
		steps.Bars = append(steps.Bars, bar{place(s.Span), "statement", label, tip + "\n" + length(s.Span)})
	}
	for _, l := range t.Locks {
		if l.Waiting && l.Length() > 5 {
			steps.Bars = append(steps.Bars, bar{place(l.Span), "standstill", "", "The migration waits for a lock\n" + length(l.Span)})
		}
	}
	c.Lanes = append(c.Lanes, steps)
	if len(t.Bystander) > 0 {
		b := lane{Name: "Long transaction", Kind: "bystander"}
		for _, s := range t.Bystander {
			b.Bars = append(b.Bars, bar{place(s), "bystander", "", "A transaction of someone else\n" + length(s)})
		}
		c.Lanes = append(c.Lanes, b)
	}
	c.Lanes = append(c.Lanes, lockLanes(t, place)...)

	// If there are too many queries, those that had to wait stay.
	probes := slices.Clone(t.Probes)
	slices.SortStableFunc(probes, func(a, b observe.ProbeLine) int {
		switch x, y := a.Longest() > 0 || a.Errors > 0, b.Longest() > 0 || b.Errors > 0; {
		case x == y:
			return 0
		case x:
			return -1
		}
		return 1
	})
	for i, p := range probes {
		if i >= maxLanes {
			c.Hidden = len(probes) - i
			break
		}
		q := lane{Name: p.Name, Kind: "query"}
		for _, ms := range p.Quick {
			if ms >= from && ms <= to {
				q.Dots = append(q.Dots, at(ms))
			}
		}
		for _, w := range p.Waits {
			q.Bars = append(q.Bars, bar{place(w), "wait", "", p.Name + " waits for the migration\n" + length(w)})
		}
		if longest := p.Longest(); longest > 0 {
			q.Detail = "waited " + check.Duration(longest)
		}
		if p.Errors > 0 {
			if p.ErrorsFrom < to {
				q.Bars = append(q.Bars, bar{place(observe.Span{Start: p.ErrorsFrom, End: to}), "broken", "", p.Name + " fails from here on\n" + printable(p.FirstError)})
			}
			q.Detail = "stops working"
		}
		if p.Deadlocks > 0 {
			q.Detail = "deadlock with the migration"
		}
		c.Lanes = append(c.Lanes, q)
	}
	return c
}

// lockLanes has one lane for each table that is locked in a way that others can
// notice. Where several locks are held at once, the strongest is shown.
func lockLanes(t *observe.Timeline, place func(observe.Span) template.CSS) []lane {
	var lanes []lane
	byTable := map[string][]observe.LockSpan{}
	var tables []string
	for _, l := range t.Locks {
		if l.Waiting || l.Mode <= lockmode.RowShare {
			continue
		}
		if byTable[l.Table] == nil {
			tables = append(tables, l.Table)
		}
		byTable[l.Table] = append(byTable[l.Table], l)
	}
	for _, table := range tables {
		if len(lanes) == maxLanes/2 {
			break
		}
		locks := byTable[table]
		// Weak ones first, so that strong ones are drawn over them.
		slices.SortStableFunc(locks, func(a, b observe.LockSpan) int { return int(a.Mode - b.Mode) })
		l := lane{Name: table, Kind: "lock", Detail: strings.ToLower(locks[len(locks)-1].Mode.String())}
		for _, lock := range locks {
			class, effect := "weak", "queries go on"
			if lock.Mode.BlocksReads() {
				class, effect = "all", "nobody else can use the table"
			} else if lock.Mode.BlocksWrites() {
				class, effect = "writes", "nobody else can write to the table"
			}
			l.Bars = append(l.Bars, bar{place(lock.Span), "lock-" + class, "", fmt.Sprintf("%s on %s\n%s, %s", lock.Mode, table, length(lock.Span), effect)})
		}
		lanes = append(lanes, l)
	}
	return lanes
}

func length(s observe.Span) string { return check.Duration(s.Length()) }

// niceStep divides a width into about six steps of a round length.
func niceStep(width float64) float64 {
	raw := max(width, 1) / 6
	unit := math.Pow(10, math.Floor(math.Log10(raw)))
	for _, m := range []float64{1, 2, 5, 10} {
		if m*unit >= raw {
			return m * unit
		}
	}
	return 10 * unit
}

func axisLabel(ms, step float64) string {
	switch {
	case ms == 0:
		return "0"
	case step >= 1000:
		return fmt.Sprintf("%.0f s", ms/1000)
	case step >= 100 && ms >= 1000:
		return fmt.Sprintf("%.1f s", ms/1000)
	}
	return fmt.Sprintf("%g ms", ms)
}
