package check

import (
	"fmt"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
)

// prechecks writes queries that find real rows which do not meet what the
// migration demands. The made-up rows are chosen to meet it, so a run in here
// cannot find out.
func prechecks(before, after *catalog.Schema) []string {
	var queries []string
	add := func(format string, args ...any) { queries = append(queries, fmt.Sprintf(format, args...)) }
	for _, was := range before.Tables {
		now := after.ByOID(was.OID)
		if now == nil || was.Parent != 0 || was.Kind == "m" {
			continue
		}
		// The queries run before the migration, so they use the names of before.
		old := func(nums []int) []string {
			var names []string
			for _, num := range nums {
				c := was.ColumnAt(num)
				if c == nil {
					return nil // a new column, or an expression
				}
				names = append(names, catalog.Quote(c.Name))
			}
			return names
		}
		for _, c := range now.Columns {
			if prev := was.ColumnAt(c.Num); prev != nil && c.NotNull && !prev.NotNull {
				add("SELECT count(*) FROM %s WHERE %s IS NULL", was.SQL(), catalog.Quote(prev.Name))
			}
		}
		for _, c := range now.Constraints {
			if slices.ContainsFunc(was.Constraints, func(p *catalog.Constraint) bool { return p.OID == c.OID || p.Name == c.Name }) || !c.Validated {
				continue
			}
			names := old(c.Columns)
			if names == nil {
				continue
			}
			switch c.Type {
			case "c":
				if slices.Equal(names, quotedNames(now.ColumnsAt(c.Columns))) {
					add("SELECT count(*) FROM %s WHERE NOT (%s)", was.SQL(), c.Expression)
				}
			case "f":
				parent := before.ByOID(c.RefTable)
				if parent == nil {
					continue
				}
				var filled, equal []string
				for i, ref := range parent.ColumnsAt(c.RefColumns) {
					filled = append(filled, "child."+names[i]+" IS NOT NULL")
					equal = append(equal, "parent."+catalog.Quote(ref.Name)+" = child."+names[i])
				}
				add("SELECT count(*) FROM %s AS child WHERE %s AND NOT EXISTS (SELECT FROM %s AS parent WHERE %s)",
					was.SQL(), strings.Join(filled, " AND "), parent.SQL(), strings.Join(equal, " AND "))
			}
		}
		for _, i := range now.Indexes {
			known := slices.ContainsFunc(was.Indexes, func(p *catalog.Index) bool { return p.OID == i.OID || p.Name == i.Name })
			if known || !i.Unique || i.Partial {
				continue
			}
			if names := old(i.Columns[:i.KeyLen]); names != nil {
				add("SELECT %[1]s, count(*) FROM %[2]s WHERE (%[1]s) IS NOT NULL GROUP BY %[1]s HAVING count(*) > 1", strings.Join(names, ", "), was.SQL())
			}
		}
	}
	return queries
}

func quotedNames(columns []*catalog.Column) []string {
	var names []string
	for _, c := range columns {
		names = append(names, catalog.Quote(c.Name))
	}
	return names
}
