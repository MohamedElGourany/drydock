// Package stats takes the few numbers about a production database that Drydock
// can use: how many rows and bytes its tables have, and the shape of its columns.
//
// It never reads a table. It also leaves out the parts of pg_stats that hold
// copies of real values, most_common_vals and histogram_bounds, because those are
// row contents under another name.
package stats

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

// Stats describe a database.
type Stats struct {
	Version       int              `json:"version"`
	Taken         time.Time        `json:"taken"`
	ServerVersion string           `json:"server_version"`
	Tables        map[string]Table `json:"tables"`
	// Queries come from pg_stat_statements, with constants replaced by $1, $2.
	Queries []Query `json:"queries,omitempty"`
}

// Table holds the estimates of the last ANALYZE.
type Table struct {
	Rows    int64             `json:"rows"`
	Bytes   int64             `json:"bytes"`
	Columns map[string]Column `json:"columns,omitempty"`
}

// Column is described as in pg_stats.
type Column struct {
	NullFraction float64 `json:"null_fraction"`
	// Distinct is a number of values, or, if negative, their share of the rows.
	Distinct float64 `json:"distinct"`
	Width    int     `json:"width"`
}

// Query is a statement that the application runs.
type Query struct {
	SQL   string `json:"sql"`
	Calls int64  `json:"calls"`
}

const fileVersion = 1

// guard makes sure that the session cannot write and does not get in the way.
const guard = `SET default_transaction_read_only = on; SET statement_timeout = '10s'; SET lock_timeout = '200ms'; SET idle_in_transaction_session_timeout = '30s'`

// Take reads the statistics of a database, in a single read-only transaction.
// maxQueries is how many of the most frequent queries are included. With 0,
// pg_stat_statements is not looked at.
func Take(ctx context.Context, cfg pgwire.Config, maxQueries int) (*Stats, error) {
	cfg = cfg.Copy()
	cfg.Params["application_name"] = "drydock snapshot"
	c, err := pgwire.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if _, err := c.Exec(ctx, guard); err != nil {
		return nil, err
	}
	if _, err := c.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
		return nil, err
	}
	s := &Stats{Version: fileVersion, Taken: time.Now().UTC().Truncate(time.Second), ServerVersion: c.Param("server_version"), Tables: map[string]Table{}}
	// Autovacuum does not analyze partitioned tables, so their size is the sum of
	// the partitions. A table that was never analyzed is left out, because -1 only
	// means that nobody knows.
	r, err := c.Query(ctx, `WITH RECURSIVE part(root, oid) AS (
			SELECT oid, oid FROM pg_catalog.pg_class WHERE relkind IN ('r', 'p', 'm')
			UNION ALL SELECT p.root, i.inhrelid FROM part p JOIN pg_catalog.pg_inherits i ON i.inhparent = p.oid
				JOIN pg_catalog.pg_class child ON child.oid = i.inhrelid AND child.relispartition)
		SELECT n.nspname || '.' || t.relname, sum(c.reltuples)::bigint, sum(c.relpages)::bigint * current_setting('block_size')::int
		FROM part JOIN pg_catalog.pg_class t ON t.oid = part.root JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_catalog.pg_class c ON c.oid = part.oid AND c.relkind <> 'p'
		WHERE c.reltuples >= 0 AND n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'
		GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	for _, row := range r.Rows {
		s.Tables[row.String(0)] = Table{Rows: row.Int(1), Bytes: row.Int(2)}
	}
	r, err = c.Query(ctx, `SELECT schemaname || '.' || tablename, attname, null_frac, n_distinct, avg_width
		FROM pg_catalog.pg_stats WHERE schemaname NOT LIKE 'pg\_%' AND schemaname <> 'information_schema'
		ORDER BY 1, 2, inherited DESC`)
	if err != nil {
		return nil, err
	}
	for _, row := range r.Rows {
		if t, ok := s.Tables[row.String(0)]; ok {
			if t.Columns == nil {
				t.Columns = map[string]Column{}
				s.Tables[row.String(0)] = t
			}
			t.Columns[row.String(1)] = Column{NullFraction: row.Float(2), Distinct: row.Float(3), Width: int(row.Int(4))}
		}
	}
	if maxQueries > 0 {
		if s.Queries, err = queries(ctx, c, maxQueries); err != nil {
			return nil, err
		}
	}
	_, err = c.Exec(ctx, "ROLLBACK")
	return s, err
}

func queries(ctx context.Context, c *pgwire.Conn, limit int) ([]Query, error) {
	r, err := c.Query(ctx, "SELECT extnamespace::regnamespace FROM pg_catalog.pg_extension WHERE extname = 'pg_stat_statements'")
	if err != nil {
		return nil, err
	}
	if len(r.Rows) == 0 {
		return nil, fmt.Errorf("the extension pg_stat_statements is not installed in this database")
	}
	// Only the four commands that take part in locking. Utility statements are
	// left out, because their constants are not always replaced.
	r, err = c.Query(ctx, `SELECT s.query, sum(s.calls) FROM `+r.Rows[0].String(0)+`.pg_stat_statements s
		JOIN pg_catalog.pg_database d ON d.oid = s.dbid
		WHERE d.datname = pg_catalog.current_database() AND s.query ~* '^\s*(select|insert|update|delete)\M'
		AND s.query !~* '\m(pg_catalog|information_schema|pg_[a-z_]+)\M'
		GROUP BY 1 ORDER BY 2 DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	var list []Query
	for _, row := range r.Rows {
		list = append(list, Query{SQL: row.String(0), Calls: row.Int(1)})
	}
	return list, nil
}

// Load reads a file that Save wrote.
func Load(path string) (*Stats, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Stats
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s.Version != fileVersion {
		return nil, fmt.Errorf("%s has version %d, and this program reads version %d", path, s.Version, fileVersion)
	}
	return &s, nil
}

// Save writes a file for people to read and to keep in version control.
func (s *Stats) Save(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// Rows returns the number of rows of a table, if known.
func (s *Stats) Rows(schema, table string) (int64, bool) {
	if s == nil {
		return 0, false
	}
	t, ok := s.Tables[schema+"."+table]
	return t.Rows, ok
}

// Column returns what is known about a column.
func (s *Stats) Column(schema, table, column string) (Column, bool) {
	if s == nil {
		return Column{}, false
	}
	c, ok := s.Tables[schema+"."+table].Columns[column]
	return c, ok
}
