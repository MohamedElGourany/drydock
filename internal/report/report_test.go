package report

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/MohamedElGourany/drydock/internal/advise"
	"github.com/MohamedElGourany/drydock/internal/check"
	"github.com/MohamedElGourany/drydock/internal/lockmode"
	"github.com/MohamedElGourany/drydock/internal/observe"
)

// evil is what someone could put into the name of a table in a pull request, to
// get it onto a page or into a comment.
const evil = "x<script>alert(1)</script>`@everyone` [link](http://evil) \x1b[2J"

func sample() *check.Report {
	timeline := &observe.Timeline{End: 300,
		Steps: []observe.StepSpan{{Step: 0, Span: observe.Span{Start: 0, End: 290}}},
		Locks: []observe.LockSpan{{Table: evil, Mode: lockmode.Share, Span: observe.Span{Start: 2, End: 290}}},
		Probes: []observe.ProbeLine{
			{Name: "INSERT " + evil, Kind: "INSERT", Table: evil, Calls: 3, Waits: []observe.Span{{Start: 5, End: 291}}, Quick: []float64{-20, 320}},
			{Name: "SELECT orders", Kind: "SELECT", Calls: 9, Errors: 2, ErrorsFrom: 295, FirstError: evil},
		}}
	return &check.Report{Version: 1, ServerVersion: 16, Limit: 500, UnusedAllowances: []string{evil}, Migrations: []check.MigrationReport{
		{Name: evil, Path: "db/0001 a.sql", OneTransaction: true, Load: timeline, LoadRows: 1000, Notes: []string{evil},
			Tables: []check.TableReport{{Name: evil, Rows: 5_000_000, Assumed: true}},
			Statements: []check.StatementReport{
				{Number: 1, Line: 3, SQL: "CREATE INDEX i ON \"" + evil + "\" (a)\n-- ``` @team", Locks: []check.LockReport{{Table: evil, Mode: lockmode.Share}},
					Blocked:  []observe.Blocked{{Kind: "UPDATE", Table: evil}, {Kind: "INSERT", Table: evil}},
					Reads:    []observe.Read{{Table: evil, Tuples: 1000, Rows: 1000}},
					Measured: []check.Measurement{{Rows: 1000, Milliseconds: 4}}, Estimate: &check.Estimate{Rows: 5_000_000, Low: 3000, Mid: 5000, High: 9000, Grows: true}},
				{Number: 2, SQL: "SELECT 1", Error: evil}},
			Findings: []check.Finding{
				{Rule: check.BlocksWrites, Level: check.Error, Table: evil, Statement: 1, Line: 3, Title: evil, Detail: evil},
				{Rule: check.LosesData, Level: check.Warning, Title: "gone", Allowed: evil}},
			Safe: &check.SafeReport{Verdict: "better", Phases: 1, SQL: "SELECT '```', '" + evil + "';\n", Steps: []advise.Step{{SQL: evil}},
				Checks: []check.Check{{Passed: true, Text: evil}}, Left: []string{evil}, Gaps: []advise.Gap{{Statement: 1, Reason: evil}}, Load: timeline}},
		{Name: "0002", Path: "0002.sql", Findings: []check.Finding{}},
	}}
}

func TestHTMLIsSafeAndComplete(t *testing.T) {
	var b bytes.Buffer
	if err := HTML(&b, sample()); err != nil {
		t.Fatal(err)
	}
	page := b.String()
	if strings.Contains(page, "<script>alert") || strings.Contains(page, "ZgotmplZ") || strings.Contains(page, "\x1b") {
		t.Error("something of the migration got through to the page")
	}
	if n := strings.Count(page, "<script"); n != 1 {
		t.Errorf("the page has %d scripts", n)
	}
	// Nothing may be loaded from elsewhere.
	if m := regexp.MustCompile(`(?:src|href)="(?:https?:)?//[^"]*`).FindString(page); m != "" {
		t.Errorf("the page refers to %s", m)
	}
	for _, want := range []string{"1 of 2 migrations should not run like this.", "Next to an application", "The safer version, next to an application", "class=\"bar wait\"", "Queries as a table", "5,000,000 rows (assumed)"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	// Every bar lies inside of its lane.
	for _, m := range regexp.MustCompile(`left:([0-9.-]+)%;width:([0-9.-]+)%`).FindAllStringSubmatch(page, -1) {
		var left, width float64
		if json.Unmarshal([]byte(m[1]), &left) != nil || json.Unmarshal([]byte(m[2]), &width) != nil || left < 0 || left+width > 100.01 {
			t.Errorf("a bar is out of place: %s", m[0])
		}
	}
}

func TestMarkdownIsSafe(t *testing.T) {
	var b bytes.Buffer
	if err := Markdown(&b, sample()); err != nil {
		t.Fatal(err)
	}
	text := b.String()
	if !strings.HasPrefix(text, Marker+"\n") {
		t.Error("the marker is not in the first line")
	}
	// Code is taken literally by GitHub. What is left has to be harmless.
	rest := regexp.MustCompile("(?s)````sql.*?````").ReplaceAllString(text, "")
	rest = regexp.MustCompile("`` .*? ``").ReplaceAllString(rest, "")
	rest = strings.ReplaceAll(rest, `\]`, "") // an escaped bracket makes no link
	for _, bad := range []string{"<script", "@", "](", "http://"} {
		if strings.Contains(rest, bad) {
			t.Errorf("%q got through:\n%s", bad, rest)
		}
	}
}

func TestLongReportsFitIntoAComment(t *testing.T) {
	r := sample()
	r.Migrations[0].Safe.SQL = strings.Repeat("SELECT 1;\n", 20_000)
	var b bytes.Buffer
	if err := Markdown(&b, r); err != nil || b.Len() > 65_536 {
		t.Errorf("%d bytes, %v", b.Len(), err)
	}
	if !strings.Contains(b.String(), "too long for this comment") {
		t.Error("it does not say that something is missing")
	}
}

func TestSARIF(t *testing.T) {
	var b bytes.Buffer
	if err := SARIF(&b, sample()); err != nil {
		t.Fatal(err)
	}
	var log struct {
		Version string
		Runs    []struct {
			Tool struct {
				Driver struct{ Rules []struct{ ID string } }
			}
			Results []struct {
				RuleID       string
				RuleIndex    int
				Level        string
				Suppressions []any
				Locations    []struct {
					PhysicalLocation struct {
						ArtifactLocation struct{ URI string }
						Region           struct{ StartLine int }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(b.Bytes(), &log); err != nil {
		t.Fatal(err)
	}
	run := log.Runs[0]
	first := run.Results[0]
	place := first.Locations[0].PhysicalLocation
	if log.Version != "2.1.0" || first.Level != "error" || run.Tool.Driver.Rules[first.RuleIndex].ID != first.RuleID ||
		place.ArtifactLocation.URI != "db/0001%20a.sql" || place.Region.StartLine != 3 {
		t.Errorf("got %+v", first)
	}
	if len(first.Suppressions) != 0 || len(run.Results[1].Suppressions) != 1 {
		t.Error("the allowed finding is not suppressed, or the other one is")
	}
}

func TestText(t *testing.T) {
	var b bytes.Buffer
	Text(&b, sample(), false)
	text := b.String()
	if strings.Contains(text, "\x1b") {
		t.Error("control characters of the migration reach the terminal")
	}
	for _, want := range []string{"blocks  INSERT, UPDATE on x", "takes   3.0 to 9.0 s at full size, estimated from 4 ms with 1,000 rows", "error  ", "allowed", "1 of 2 migrations should not run like this."} {
		if !strings.Contains(text, want) {
			t.Errorf("the text lacks %q:\n%s", want, text)
		}
	}
	Text(io.Discard, &check.Report{}, true)
}

func TestWrapKeepsNumbersWithTheirUnits(t *testing.T) {
	got := wrap("it takes about 410 ms, or 5 min", 0, 18)
	if want := "it takes about\n410 ms, or 5 min"; got != want {
		t.Errorf("got %q", got)
	}
}

// The script is small enough to check with the engine that is at hand.
func TestScriptParses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs Node.js")
	}
	cmd := exec.Command(node, "--check", "-")
	cmd.Stdin = strings.NewReader(pageScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}
