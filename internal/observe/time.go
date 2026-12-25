package observe

import (
	"context"
	"time"

	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

// Timing is how long one step took when nothing else was going on.
type Timing struct {
	Duration time.Duration
	// WAL is how many bytes the step added to the log that replicas and backups
	// have to take in.
	WAL int64
}

// Time runs a plan alone and measures each step.
func Time(ctx context.Context, d *cluster.Scratch, plan Plan) ([]Timing, error) {
	c, err := d.Connect(ctx, "drydock migration")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	watcher, err := d.Connect(ctx, "drydock watcher")
	if err != nil {
		return nil, err
	}
	defer watcher.Close()
	position := func() (int64, error) {
		r, err := watcher.Query(ctx, "SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(), '0/0')::bigint")
		if err != nil {
			return 0, err
		}
		return r.Rows[0].Int(0), nil
	}
	timings := make([]Timing, len(plan.Steps))
	err = plan.each(ctx, c, func(i int) error {
		before, err := position()
		if err != nil {
			return err
		}
		start := time.Now()
		_, runErr := plan.Steps[i].run(ctx, c)
		timings[i].Duration = time.Since(start)
		after, err := position()
		timings[i].WAL = after - before
		if runErr != nil {
			return runErr
		}
		return err
	})
	return timings, err
}

// Digest boils the content of every column down to one number, to find out
// whether two databases hold the same data. Rows are matched by primary key.
func Digest(ctx context.Context, d *cluster.Scratch) (map[string]string, error) {
	c, err := d.Connect(ctx, "drydock digest")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return digest(ctx, c)
}

func digest(ctx context.Context, c *pgwire.Conn) (map[string]string, error) {
	r, err := c.Query(ctx, `SELECT format('%s.%s', c.oid::regclass, a.attname), format('%s', c.oid::regclass), quote_ident(a.attname),
			(SELECT string_agg(quote_ident(k.attname) || '::text', ' || ''|'' || ' ORDER BY k.attnum) FROM pg_index i
				JOIN pg_attribute k ON k.attrelid = c.oid AND k.attnum = ANY (i.indkey) WHERE i.indrelid = c.oid AND i.indisprimary)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = c.oid
		WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'
			AND a.attnum > 0 AND NOT a.attisdropped ORDER BY c.oid, a.attnum`)
	if err != nil {
		return nil, err
	}
	type column struct{ name, sql string }
	columns := map[string][]column{}
	keys := map[string]string{}
	for _, row := range r.Rows {
		table := row.String(1)
		columns[table] = append(columns[table], column{row.String(0), row.String(2)})
		keys[table] = "0"
		if !row.IsNull(3) {
			keys[table] = "hashtextextended(" + row.String(3) + ", 0)"
		}
	}
	sums := map[string]string{}
	for table, list := range columns {
		sql := "SELECT count(*)"
		for _, col := range list {
			sql += ", sum(hashtextextended(coalesce('=' || " + col.sql + "::text, ''), drydock_key)::numeric)"
		}
		r, err := c.Query(ctx, sql+" FROM (SELECT *, "+keys[table]+" AS drydock_key FROM "+table+") AS content")
		if err != nil {
			return nil, err
		}
		for i, col := range list {
			sums[col.name] = r.Rows[0].String(0) + ":" + r.Rows[0].String(i+1)
		}
	}
	return sums, nil
}
