package datagen

import (
	"slices"

	"github.com/MohamedElGourany/drydock/internal/catalog"
)

// withFuture returns a copy of a table with the constraints that the migration
// is going to add to it. Tables and columns are matched by their numbers, which
// a copy of a database keeps.
func (f *filler) withFuture(t *catalog.Table) *catalog.Table {
	if f.opt.Future == nil {
		return t
	}
	next := f.opt.Future.ByOID(t.OID)
	if next == nil {
		return t
	}
	merged := *t
	merged.Columns, merged.Constraints, merged.Indexes = nil, slices.Clone(t.Constraints), slices.Clone(t.Indexes)
	renamed := map[int]bool{}
	for _, c := range t.Columns {
		column := *c
		if later := next.ColumnAt(c.Num); later != nil {
			column.NotNull = column.NotNull || later.NotNull
			renamed[c.Num] = later.Name != c.Name
		}
		merged.Columns = append(merged.Columns, &column)
	}
	exist := func(table *catalog.Table, nums []int) bool {
		return !slices.ContainsFunc(nums, func(num int) bool { return num != 0 && table.ColumnAt(num) == nil })
	}
	for _, c := range next.Constraints {
		known := slices.ContainsFunc(t.Constraints, func(old *catalog.Constraint) bool { return old.OID == c.OID })
		switch {
		case known || !exist(t, c.Columns):
		case c.Type == "f":
			if parent := f.schema.ByOID(c.RefTable); parent != nil && exist(parent, c.RefColumns) {
				merged.Constraints = append(merged.Constraints, c)
			}
		case c.Type == "c":
			// The condition uses the new names.
			if !slices.ContainsFunc(c.Columns, func(num int) bool { return renamed[num] }) {
				merged.Constraints = append(merged.Constraints, c)
			}
		case c.Type == "x":
			merged.Constraints = append(merged.Constraints, c)
		}
	}
	if t.Parent == 0 && next.Parent != 0 && next.Belongs != "" {
		// It becomes a partition, so its rows have to fit there.
		merged.Constraints = append(merged.Constraints, &catalog.Constraint{Name: "bound", Type: "c", Expression: next.Belongs})
	}
	for _, i := range next.Indexes {
		known := slices.ContainsFunc(t.Indexes, func(old *catalog.Index) bool { return old.OID == i.OID })
		if !known && exist(t, i.Columns) {
			merged.Indexes = append(merged.Indexes, i)
		}
	}
	return &merged
}

// valueType is the type whose values go into a column. If the migration changes
// the type, the values have to survive that: text that becomes a number must
// look like one, and text that becomes shorter must be short.
func (f *filler) valueType(c *catalog.Column) *catalog.Column {
	if f.opt.Future == nil {
		return c
	}
	next := f.opt.Future.ByOID(f.current)
	if next == nil {
		return c
	}
	later := next.ColumnAt(c.Num)
	if later == nil || later.Type == c.Type {
		return c
	}
	now, then := f.types[c.TypeOID], f.types[later.TypeOID]
	if now.group == "S" || now.group == then.group && now.kind == "b" && then.kind == "b" {
		if _, ok := f.forType(later, 0); ok {
			return later
		}
	}
	return c
}
