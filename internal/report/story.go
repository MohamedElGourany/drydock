package report

import (
	"fmt"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/check"
)

// Story tells in a few lines what a migration did. It is made for the demo.
func Story(r *check.Report, m check.MigrationReport) string {
	var lines []string
	say := func(format string, args ...any) {
		lines = append(lines, "  "+wrap(printable(fmt.Sprintf(format, args...)), 2, textWidth))
	}
	worst, fails := false, false
	for _, f := range m.Findings {
		switch f.Rule {
		case check.BlocksReads, check.BlocksWrites, check.LocksRows, check.Fails, check.BreaksQueries:
			worst, fails = true, fails || f.Rule == check.Fails
			say("%s.", f.Title)
		}
	}
	if !worst {
		say("Fine for a table of any size: it takes %s.", total(m))
	}
	for _, s := range m.Statements {
		if work := Work(s); work != "" {
			what := "It"
			if len(m.Statements) > 1 {
				what = fmt.Sprintf("Statement %d", s.Number)
			}
			say("%s %s.", what, work)
		}
	}
	if m.Queue != nil {
		if longest, who := m.Queue.Longest(); longest > 200 && !worst {
			say("But with a long query open, it waits, and everyone behind it: %s waited for %s.", who, check.Duration(longest))
		}
	}
	if s := m.Safe; worst && s != nil {
		switch {
		case s.Verdict == "failed":
			say("There is no safer version that passed the tests.")
		case s.Phases > 1:
			say("A version in two parts, with a deployment in between, keeps old and new code working. Tested: same schema, same data.")
		case fails:
			say("A version that works was tested: same schema, same data, and no lock is held for longer than %s.", check.Duration(s.Blocking.High))
		default:
			say("A safer version was tested: same schema, same data, and no lock is held for longer than %s.", check.Duration(max(s.Blocking.High, s.Longest)))
		}
	}
	return strings.Join(lines, "\n")
}

func total(m check.MigrationReport) string {
	sum := 0.0
	for _, s := range m.Statements {
		if s.Estimate != nil {
			sum += s.Estimate.Mid
		}
	}
	return check.Duration(sum)
}
