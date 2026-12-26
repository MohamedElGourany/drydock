package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MohamedElGourany/drydock/internal/check"
)

func write(t *testing.T, content string) string {
	path := filepath.Join(t.TempDir(), "drydock.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	c, err := Load(write(t, `{"migrations": "db", "max_blocking": "2s", "rows": {"orders": 5}, "allow": [{"rule": "loses-data", "reason": "unused since May"}]}`))
	if err != nil || c.Migrations != "db" || time.Duration(c.MaxBlocking) != 2*time.Second || c.Rows["orders"] != 5 {
		t.Errorf("got %+v, %v", c, err)
	}
	t.Chdir(t.TempDir())
	if c, err := Load(""); err != nil || c.Migrations != "" {
		t.Errorf("without a file: %+v, %v", c, err)
	}
	if _, err := Load("drydock.json"); err == nil {
		t.Error("a file that was named and is missing was accepted")
	}
}

func TestLoadRejects(t *testing.T) {
	for content, want := range map[string]string{
		`{"alow": []}`: "unknown field",
		`{"allow": [{"rule": "nonsense", "reason": "x"}]}`:                 "no rule",
		`{"allow": [{"rule": "fails"}]}`:                                   "say why",
		`{"allow": [{"rule": "fails", "reason": "x", "until": "soon"}]}`:   "not a day",
		`{"allow": [{"rule": "fails", "reason": "x", "migration": "[a"}]}`: "pattern",
		`{"max_blocking": 5}`: "a duration is written as",
		`{"sizes": [0]}`:      "not a number of rows",
	} {
		if _, err := Load(write(t, content)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", content, err)
		}
	}
}

func TestApply(t *testing.T) {
	c := &Config{Allow: []Allowance{
		{Rule: "blocks-writes", Migration: "0007_*", Table: "logs", Reason: "nobody writes at night"},
		{Rule: "blocks-reads", Migration: "0007_*", Reason: "never seen"},
		{Rule: "blocks-reads", Migration: "0006_*", Reason: "not checked this time"},
		{Rule: "fails", Reason: "old", Until: "2026-01-31"},
	}}
	report := &check.Report{Migrations: []check.MigrationReport{{Name: "0007_index", Findings: []check.Finding{
		{Rule: "blocks-writes", Level: check.Error, Table: "logs"},
		{Rule: "blocks-writes", Level: check.Warning, Table: "orders"},
		{Rule: "fails", Level: check.Error},
	}}}}
	c.Apply(report, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	var allowed []string
	for _, f := range report.Migrations[0].Findings {
		allowed = append(allowed, f.Allowed)
	}
	if want := []string{"nobody writes at night", "", ""}; !reflect.DeepEqual(allowed, want) {
		t.Errorf("allowed: %q", allowed)
	}
	if want := []string{"blocks-reads in 0007_*", "fails (expired on 2026-01-31)"}; !reflect.DeepEqual(report.UnusedAllowances, want) {
		t.Errorf("unused: %q", report.UnusedAllowances)
	}
	if report.Worst() != check.Error {
		t.Errorf("worst: %s", report.Worst())
	}
	c.Allow[3].Until = "2026-02-01"
	c.Apply(report, time.Date(2026, 2, 1, 23, 0, 0, 0, time.UTC))
	if report.Worst() != check.Warning {
		t.Errorf("on its last day, the exception does not count: %s", report.Worst())
	}
}
