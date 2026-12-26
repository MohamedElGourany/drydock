// Package demo holds a few migrations that are not what they look like.
package demo

import (
	"embed"
	"fmt"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/source"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

//go:embed examples/*.sql
var files embed.FS

// Rows are the sizes that the invented tables are supposed to have.
var Rows = map[string]int64{"customers": 2_000_000, "orders": 20_000_000, "order_lines": 60_000_000}

// Example is one migration.
type Example struct {
	source.Migration
	// Looks is what one might think of it.
	Looks string
}

// Load returns the schema and the examples.
func Load() ([]sqltext.Statement, []Example, error) {
	text, err := files.ReadFile("examples/schema.sql")
	if err != nil {
		return nil, nil, err
	}
	schema, err := sqltext.Split(string(text))
	if err != nil {
		return nil, nil, err
	}
	entries, err := files.ReadDir("examples")
	if err != nil {
		return nil, nil, err
	}
	var examples []Example
	for _, e := range entries {
		name, isExample := strings.CutSuffix(e.Name(), ".sql")
		if !isExample || name == "schema" {
			continue
		}
		text, err := files.ReadFile("examples/" + e.Name())
		if err != nil {
			return nil, nil, err
		}
		statements, err := sqltext.Split(string(text))
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		looks, _, _ := strings.Cut(strings.TrimPrefix(string(text), "-- "), "\n")
		_, name, _ = strings.Cut(name, "_")
		examples = append(examples, Example{Looks: looks, Migration: source.Migration{Name: name, Path: "internal/demo/examples/" + e.Name(), Up: statements, OneTransaction: true}})
	}
	return schema, examples, nil
}
