// Package config reads drydock.json.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"time"

	"github.com/MohamedElGourany/drydock/internal/check"
)

// FileName is where the configuration is looked for.
const FileName = "drydock.json"

// Config is the content of the file. Everything is optional, and flags on the
// command line count more.
type Config struct {
	// Migrations is the folder with the migrations, Schema a dump to begin with.
	Migrations string `json:"migrations"`
	Schema     string `json:"schema"`
	Stats      string `json:"stats"`
	Queries    string `json:"queries"`

	// Rows is the number of rows in production, by table.
	Rows        map[string]int64 `json:"rows"`
	AssumedRows int64            `json:"assumed_rows"`
	Sizes       []int64          `json:"sizes"`
	MaxBlocking Duration         `json:"max_blocking"`
	// Columns are SQL expressions that make up a value for row i, by column.
	Columns map[string]string `json:"columns"`
	Allow   []Allowance       `json:"allow"`
}

// Allowance accepts findings, for a reason that others can read.
type Allowance struct {
	Rule string `json:"rule"`
	// Migration and Table may have * as a placeholder. Empty means any.
	Migration string `json:"migration"`
	Table     string `json:"table"`
	Reason    string `json:"reason"`
	// Until is the last day, as 2027-01-31. Empty means forever.
	Until string `json:"until"`
}

// Duration is written as "500ms" or "2s".
type Duration time.Duration

// UnmarshalJSON reads a duration.
func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return errors.New(`a duration is written as "500ms" or "2s"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil || v <= 0 {
		return fmt.Errorf(`%q is not a duration such as "500ms" or "2s"`, s)
	}
	*d = Duration(v)
	return nil
}

// Load reads the file. If name is empty, the usual file is read if it is there.
func Load(name string) (*Config, error) {
	optional := name == ""
	if optional {
		name = FileName
	}
	data, err := os.ReadFile(name)
	if optional && errors.Is(err, fs.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields() // a typo in "allow" must not pass unnoticed
	if err := decoder.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	for i, a := range c.Allow {
		known := slices.ContainsFunc(check.Rules, func(r struct{ Name, Meaning string }) bool { return r.Name == a.Rule })
		if !known {
			return fmt.Errorf("allow entry %d: there is no rule %q", i+1, a.Rule)
		}
		if a.Reason == "" {
			return fmt.Errorf("allow entry %d: say why %s is acceptable, in \"reason\"", i+1, a.Rule)
		}
		for _, pattern := range []string{a.Migration, a.Table} {
			if _, err := path.Match(pattern, ""); err != nil {
				return fmt.Errorf("allow entry %d: the pattern %q is not valid", i+1, pattern)
			}
		}
		if a.Until != "" {
			if _, err := time.Parse(time.DateOnly, a.Until); err != nil {
				return fmt.Errorf("allow entry %d: %q is not a day such as 2027-01-31", i+1, a.Until)
			}
		}
	}
	for _, size := range c.Sizes {
		if size < 1 {
			return fmt.Errorf("%d is not a number of rows", size)
		}
	}
	return nil
}

func (a Allowance) covers(m *check.MigrationReport, f check.Finding) bool {
	match := func(pattern, name string) bool {
		if pattern == "" {
			return true
		}
		ok, _ := path.Match(pattern, name)
		return ok
	}
	return a.Rule == f.Rule && match(a.Migration, m.Name) && match(a.Table, f.Table)
}

func (a Allowance) String() string {
	s := a.Rule
	if a.Migration != "" {
		s += " in " + a.Migration
	}
	if a.Table != "" {
		s += " on " + a.Table
	}
	return s
}

// Apply marks the findings that are allowed. It also lists allowances for the
// migrations of this run that did not match anything, or that have expired, so
// that they do not pile up.
func (c *Config) Apply(report *check.Report, today time.Time) {
	for _, a := range c.Allow {
		expired := a.Until != "" && today.Format(time.DateOnly) > a.Until
		used, concerned := false, false
		for i := range report.Migrations {
			m := &report.Migrations[i]
			if ok, _ := path.Match(a.Migration, m.Name); ok {
				concerned = true
			}
			for k := range m.Findings {
				if !a.covers(m, m.Findings[k]) {
					continue
				}
				used = true
				if !expired {
					m.Findings[k].Allowed = a.Reason
				}
			}
		}
		switch {
		case used && expired:
			report.UnusedAllowances = append(report.UnusedAllowances, fmt.Sprintf("%s (expired on %s)", a, a.Until))
		case !used && concerned:
			report.UnusedAllowances = append(report.UnusedAllowances, a.String())
		}
	}
}
