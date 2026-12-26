package report

import (
	"fmt"
	"io"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/check"
)

// Marker is the first line of the summary. The GitHub Action finds its own
// comment by it, and updates that instead of writing another one.
const Marker = "<!-- drydock -->"

// maxComment is a little less than what GitHub accepts in a comment.
const maxComment = 60_000

// Markdown writes a summary for a pull request.
func Markdown(w io.Writer, r *check.Report) error {
	full := markdown(r, true)
	if len(full) > maxComment {
		full = markdown(r, false)
	}
	if len(full) > maxComment {
		full = strings.ToValidUTF8(full[:maxComment], "") + "\n\n(cut off)\n"
	}
	_, err := io.WriteString(w, full)
	return err
}

// escape makes text of a migration harmless in Markdown. It must not create
// links, HTML or mentions of people.
func escape(s string) string {
	return strings.NewReplacer("\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "&", "&amp;",
		"|", "\\|", "@", "&#64;", "#", "\\#", "~", "\\~", "://", "&#58;//", "\n", " ").Replace(printable(s))
}

// code writes inline code, which ends at the longest run of backticks in it.
func code(s string) string {
	s = strings.Join(strings.Fields(printable(s)), " ")
	fence := "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if len(fence) > 1 {
		s = " " + s + " "
	}
	return fence + s + fence
}

func block(sql string) string {
	fence := "```"
	for strings.Contains(sql, fence) {
		fence += "`"
	}
	return fence + "sql\n" + strings.TrimRight(printable(sql), "\n") + "\n" + fence + "\n"
}

func markdown(r *check.Report, details bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n### Drydock: %s\n", Marker, Summary(r))
	for _, m := range r.Migrations {
		fmt.Fprintf(&b, "\n#### %s\n\n", code(m.Name))
		if len(m.Findings) == 0 {
			b.WriteString("Nothing to worry about.\n")
		}
		for _, f := range m.Findings {
			place := ""
			if f.Line > 0 {
				place = fmt.Sprintf(" (line %d)", f.Line)
			}
			if f.Allowed != "" {
				fmt.Fprintf(&b, "- Allowed: %s%s. Because: %s\n", escape(f.Title), place, escape(f.Allowed))
				continue
			}
			fmt.Fprintf(&b, "- **%s: %s**%s `%s`<br>%s\n", strings.ToUpper(string(f.Level[:1]))+string(f.Level[1:]), escape(f.Title), place, f.Rule, escape(f.Detail))
		}
		if s := m.Safe; s != nil && s.Verdict != "failed" {
			title := "A safer version, tested in the same way"
			if s.Verdict == "better" {
				title = "A better version, tested, but not without problems"
			}
			fmt.Fprintf(&b, "\n<details><summary>%s</summary>\n\n", title)
			for _, c := range s.Checks {
				mark := "x"
				if !c.Passed {
					mark = " "
				}
				fmt.Fprintf(&b, "- [%s] %s\n", mark, escape(c.Text))
			}
			for _, l := range s.Left {
				fmt.Fprintf(&b, "- [ ] Still true: %s.\n", escape(l))
			}
			for _, g := range s.Gaps {
				fmt.Fprintf(&b, "- Statement %d stays as it is: %s.\n", g.Statement, escape(g.Reason))
			}
			b.WriteString("\n")
			if details {
				b.WriteString("Run it outside of a transaction.\n\n" + block(s.SQL))
			} else {
				b.WriteString("It is too long for this comment. The HTML report has it.\n")
			}
			b.WriteString("\n</details>\n")
		} else if s != nil {
			for _, g := range s.Gaps {
				fmt.Fprintf(&b, "\nThere is no safer version of statement %d: %s.\n", g.Statement, escape(g.Reason))
			}
		}
		if details && len(m.Prechecks) > 0 {
			b.WriteString("\n<details><summary>Queries that find real rows on which it would fail</summary>\n\n" + escape(PrecheckText) + "\n\n" +
				block(strings.Join(m.Prechecks, ";\n")+";") + "\n</details>\n")
		}
		if details && len(m.Statements) > 0 {
			b.WriteString("\n<details><summary>What each statement did</summary>\n\n")
			for i, st := range m.Statements {
				if i == 40 {
					fmt.Fprintf(&b, "\nand %d more.\n", len(m.Statements)-i)
					break
				}
				fmt.Fprintf(&b, "%d. %s\n", st.Number, code(shorten(st.SQL, 200)))
				for _, f := range Facts(r, st) {
					fmt.Fprintf(&b, "   - %s: %s\n", f[0], escape(f[1]))
				}
			}
			b.WriteString("\n</details>\n")
		}
	}
	if len(r.UnusedAllowances) > 0 {
		b.WriteString("\nThese exceptions in the configuration are of no use any more: " + escape(strings.Join(r.UnusedAllowances, ", ")) + ".\n")
	}
	fmt.Fprintf(&b, "\n<sub>PostgreSQL %d, on made-up rows. Limit for blocking: %s. Times for production are estimates.</sub>\n", r.ServerVersion, check.Duration(r.Limit))
	return b.String()
}
