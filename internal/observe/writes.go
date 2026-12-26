package observe

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/datagen"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

// Writes makes up what an application changes in a table, in rounds. The same
// round has the same effect on any copy of the data, whenever it happens.
func Writes(t *catalog.Table, data *datagen.Data, rounds int) [][]string {
	var keys, columns []string
	for _, c := range t.PrimaryKey() {
		keys = append(keys, catalog.Quote(c.Name))
	}
	for _, c := range t.Columns {
		inKey := slices.ContainsFunc(t.Indexes, func(i *catalog.Index) bool { return i.Unique && slices.Contains(i.Columns, c.Num) })
		if c.Generated == "" && c.Identity != "a" && !inKey {
			columns = append(columns, catalog.Quote(c.Name))
		}
	}
	all := make([][]string, rounds)
	for i := range all {
		if insert, ok := data.NewRow(t, true, int64(i+1)); ok {
			all[i] = append(all[i], insert)
		}
		if len(keys) == 0 || len(columns) == 0 {
			continue
		}
		// One row takes over the values of another one.
		key, list := strings.Join(keys, ", "), strings.Join(columns, ", ")
		row := func(n int) string {
			return fmt.Sprintf("(%s) = (SELECT %s FROM %s ORDER BY %s OFFSET %d LIMIT 1)", key, key, t.SQL(), key, n)
		}
		all[i] = append(all[i], fmt.Sprintf("UPDATE %s SET (%s) = (SELECT %s FROM %s WHERE %s) WHERE %s", t.SQL(), list, list, t.SQL(), row(i+50), row(i)))
	}
	return all
}

// ApplyBetween runs a plan, and after each step outside of a transaction the next
// round of writes, from another session. Rounds that are left over come at the
// end. It returns the writes that failed.
func ApplyBetween(ctx context.Context, d *cluster.Scratch, plan Plan, rounds [][]string) ([]string, error) {
	c, err := d.Connect(ctx, "drydock migration")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	app, err := d.Connect(ctx, "drydock application")
	if err != nil {
		return nil, err
	}
	defer app.Close()
	var failed []string
	next := func() error {
		if len(rounds) == 0 {
			return nil
		}
		for _, sql := range rounds[0] {
			if _, err := app.Exec(ctx, sql); err != nil {
				if pgwire.Code(err) == "" {
					return err
				}
				failed = append(failed, fmt.Sprintf("%s: %v", sql, err))
			}
		}
		rounds = rounds[1:]
		return nil
	}
	err = plan.each(ctx, c, func(i int) error {
		if _, err := plan.Steps[i].run(ctx, c); err != nil {
			return err
		}
		if c.InTransaction() {
			return nil
		}
		return next()
	})
	for err == nil && len(rounds) > 0 {
		err = next()
	}
	return failed, err
}
