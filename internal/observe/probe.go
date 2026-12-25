package observe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/datagen"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

// Probe is a query that an application could run during the migration. It always
// runs in a transaction that is rolled back.
type Probe struct {
	Name string
	// Kind is SELECT, INSERT, UPDATE, DELETE, or QUERY for one of the user.
	Kind  string
	Table string // empty for a query of the user
	SQL   string
	// Args has several sets of arguments, so that not every call asks for the
	// same row.
	Args [][]any
	// AfterOnly probes run only before and after the migration, to see if they
	// still work.
	AfterOnly bool
}

// keySamples is how many different rows the probes of a table ask for.
const keySamples = 48

// TableProbes writes the queries of an imaginary application that knows the table
// as it is now: it names every column, as most frameworks do.
func TableProbes(ctx context.Context, c *pgwire.Conn, t *catalog.Table, data *datagen.Data) ([]Probe, error) {
	if t.Kind == "f" || len(t.Columns) == 0 {
		return nil, nil
	}
	quoted := func(columns []*catalog.Column, format string) []string {
		var list []string
		for _, c := range columns {
			name := catalog.Quote(c.Name)
			list = append(list, strings.ReplaceAll(format, "%", name))
		}
		return list
	}
	from := " FROM " + t.SQL()
	selection := "SELECT " + strings.Join(quoted(t.Columns, "%"), ", ") + from
	name := func(kind string) string { return kind + " " + t.String() }
	if t.Kind == "m" {
		return []Probe{{Name: name("SELECT"), Kind: "SELECT", Table: t.String(), SQL: selection + " LIMIT 1"}}, nil
	}

	// The key is the primary key, or the place in the file if there is none.
	keys := quoted(t.PrimaryKey(), "%")
	var conditions []string
	for i, column := range t.PrimaryKey() {
		conditions = append(conditions, fmt.Sprintf("%s = $%d::%s", catalog.Quote(column.Name), i+1, column.Type))
	}
	if len(keys) == 0 {
		keys, conditions = []string{"ctid"}, []string{"ctid = $1::tid"}
	}
	where := " WHERE " + strings.Join(conditions, " AND ")
	args, err := sampleKeys(ctx, c, t, keys)
	if err != nil {
		return nil, err
	}
	probes := []Probe{{Name: name("SELECT"), Kind: "SELECT", Table: t.String(), SQL: selection + where, Args: args[0]}}
	if t.Kind == "p" {
		// Without the key, the query has to look at every partition.
		probes[0].SQL, probes[0].Args = selection+" LIMIT 1", nil
	}
	if insert, ok := data.NewRow(t, true, 1); ok {
		probes = append(probes, Probe{Name: name("INSERT"), Kind: "INSERT", Table: t.String(), SQL: insert})
	}
	if insert, ok := data.NewRow(t, false, 2); ok {
		probes = append(probes, Probe{Name: name("INSERT") + " without optional columns", Kind: "INSERT", Table: t.String(), SQL: insert, AfterOnly: true})
	}
	var values []*catalog.Column
	for _, column := range t.Columns {
		if column.Generated == "" && column.Identity != "a" && !slices.Contains(t.PrimaryKey(), column) {
			values = append(values, column)
		}
	}
	if len(args[1]) > 0 && len(values) > 0 {
		probes = append(probes, Probe{Name: name("UPDATE"), Kind: "UPDATE", Table: t.String(),
			SQL: "UPDATE " + t.SQL() + " SET " + strings.Join(quoted(values, "% = %"), ", ") + where, Args: args[1]})
	}
	if len(args[2]) > 0 {
		probes = append(probes, Probe{Name: name("DELETE"), Kind: "DELETE", Table: t.String(), SQL: "DELETE" + from + where, Args: args[2]})
	}
	return probes, nil
}

// sampleKeys returns three separate lists of existing keys, so that the probes of
// one table do not wait for each other.
func sampleKeys(ctx context.Context, c *pgwire.Conn, t *catalog.Table, keys []string) ([3][][]any, error) {
	var lists [3][][]any
	percent := 100.0
	if t.Bytes > 1<<20 {
		percent = max(100*float64(1<<20)/float64(t.Bytes), 0.01)
	}
	source := t.SQL()
	if t.Kind == "r" {
		source += fmt.Sprintf(" TABLESAMPLE SYSTEM (%g) REPEATABLE (1)", percent)
	}
	r, err := c.Query(ctx, fmt.Sprintf("SELECT %s FROM %s ORDER BY hashtextextended(%s::text, 1) LIMIT %d",
		strings.Join(keys, "::text, ")+"::text", source, keys[0], 3*keySamples))
	if err != nil {
		return lists, err
	}
	for i, row := range r.Rows {
		var args []any
		for j := range row {
			args = append(args, row.String(j))
		}
		lists[i%3] = append(lists[i%3], args)
	}
	return lists, nil
}

// QueryProbes prepares queries of the user. Parameters such as $1 get a value
// that fits their type. Which rows are found hardly matters: the locks on tables
// are the same.
func QueryProbes(ctx context.Context, c *pgwire.Conn, queries []string) (probes []Probe, notes []string) {
	for i, sql := range queries {
		name := sql
		if len(name) > 60 {
			name = strings.ToValidUTF8(name[:57], "") + "..."
		}
		types, err := c.ParamTypes(ctx, sql)
		if err == nil && len(types) > 0 {
			var args []any
			if args, err = sampleArgs(ctx, c, types); err == nil {
				probes = append(probes, Probe{Name: name, Kind: "QUERY", SQL: sql, Args: [][]any{args}})
				continue
			}
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("Query %d was left out, as it does not work before the migration: %v (%s).", i+1, err, name))
			continue
		}
		probes = append(probes, Probe{Name: name, Kind: "QUERY", SQL: sql})
	}
	return probes, notes
}

func sampleArgs(ctx context.Context, c *pgwire.Conn, types []uint32) ([]any, error) {
	r, err := c.Query(ctx, `SELECT CASE
		WHEN t.typcategory = 'A' THEN '{}'
		WHEN t.typtype = 'e' THEN (SELECT enumlabel::text FROM pg_enum WHERE enumtypid = t.oid ORDER BY enumsortorder LIMIT 1)
		WHEN t.typcategory = 'N' THEN '1'
		WHEN t.typcategory = 'B' THEN 'true'
		WHEN t.typname IN ('time', 'timetz') THEN '12:00'
		WHEN t.typcategory = 'D' THEN '2024-01-01'
		WHEN t.typcategory = 'T' THEN '1 day'
		WHEN t.typcategory = 'I' THEN '10.0.0.1'
		WHEN t.typname = 'uuid' THEN '00000000-0000-0000-0000-000000000001'
		WHEN t.typname IN ('json', 'jsonb') THEN '{}'
		ELSE '1' END
		FROM unnest($1::oid[]) WITH ORDINALITY AS wanted(oid, n) JOIN pg_type t ON t.oid = wanted.oid ORDER BY wanted.n`, types)
	if err != nil {
		return nil, err
	}
	var args []any
	for _, row := range r.Rows {
		args = append(args, row.String(0))
	}
	return args, nil
}

// prober is a session that runs one probe.
type prober struct {
	Probe
	conn  *pgwire.Conn
	calls int
}

func openProbers(ctx context.Context, d *cluster.Scratch, probes []Probe) ([]*prober, error) {
	var all []*prober
	for _, p := range probes {
		if p.AfterOnly {
			continue
		}
		c, err := d.Connect(ctx, "drydock probe")
		if err != nil {
			closeProbers(all)
			return nil, err
		}
		all = append(all, &prober{Probe: p, conn: c})
	}
	return all, nil
}

func closeProbers(all []*prober) {
	for _, p := range all {
		p.conn.Close()
	}
}

// call runs the probe once and undoes it. It returns when the query itself began
// and ended.
func (p *prober) call(ctx context.Context) (began, ended time.Time, err error) {
	var args []any
	if len(p.Args) > 0 {
		args = p.Args[p.calls%len(p.Args)]
	}
	p.calls++
	if _, err = p.conn.Exec(context.WithoutCancel(ctx), "BEGIN"); err != nil {
		return time.Time{}, time.Time{}, err
	}
	began = time.Now()
	_, err = p.conn.Query(ctx, p.SQL, args...)
	ended = time.Now()
	if _, undoErr := p.conn.Exec(context.WithoutCancel(ctx), "ROLLBACK"); err == nil {
		err = undoErr
	}
	return began, ended, err
}

// ProbeFailure is a query that worked before the migration and does not after it.
type ProbeFailure struct {
	Probe string `json:"probe"`
	Kind  string `json:"kind"`
	Table string `json:"table,omitempty"`
	SQL   string `json:"sql"`
	Error string `json:"error"`
}

// TryProbes runs each probe once and returns those that fail. A key that is no
// longer there, or that others refer to, is not a failure of the query.
func TryProbes(ctx context.Context, d *cluster.Scratch, probes []Probe) ([]ProbeFailure, error) {
	c, err := d.Connect(ctx, "drydock probe")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var failures []ProbeFailure
	for _, probe := range probes {
		p := prober{Probe: probe, conn: c}
		_, _, err := p.call(ctx)
		var pgErr *pgwire.Error
		if errors.As(err, &pgErr) {
			if pgErr.Code == "23503" && probe.Kind == "DELETE" {
				continue
			}
			failures = append(failures, ProbeFailure{Probe: probe.Name, Kind: probe.Kind, Table: probe.Table, SQL: probe.SQL, Error: pgErr.Error()})
		} else if err != nil {
			return nil, err
		}
	}
	return failures, nil
}
