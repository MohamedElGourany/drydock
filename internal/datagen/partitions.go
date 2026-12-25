package datagen

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
)

var (
	keyPattern   = regexp.MustCompile(`^(RANGE|LIST|HASH) \((.*)\)$`)
	rangePattern = regexp.MustCompile(`^FOR VALUES FROM \((.*)\) TO \((.*)\)$`)
	inPattern    = regexp.MustCompile(`^FOR VALUES IN \((.*)\)$`)
)

// leaf is a partition that holds rows, with the value of each key column on the
// way to it. A value is SQL with %s in the place of a number.
type leaf map[int]string

// planPartitions spreads the rows evenly over the partitions, by computing the
// partition key from the bounds.
func (f *filler) planPartitions(d *tableData, digits map[int]*digit) string {
	if d.table.Kind != "p" {
		return ""
	}
	leaves, problem := f.leaves(d.table, leaf{})
	if problem != "" {
		return problem
	}
	if len(leaves) == 0 {
		return "it has no partitions"
	}
	columns := map[int]bool{}
	for _, l := range leaves {
		for num := range l {
			columns[num] = true
		}
	}
	for num := range columns {
		c := d.table.ColumnAt(num)
		if c == nil {
			return "a partition key could not be read"
		}
		// Not every partition depends on every key column.
		otherwise := d.exprs[num]
		d.exprs[num] = func(row string) string {
			var b strings.Builder
			fmt.Fprintf(&b, "CASE %s %% %d", row, len(leaves))
			for i, l := range leaves {
				if value, ok := l[num]; ok {
					fmt.Fprintf(&b, " WHEN %d THEN (%s)", i, strings.ReplaceAll(value, "%s", scattered(row, num, 1_000_000)))
				}
			}
			return b.String() + " ELSE " + otherwise(row) + " END::" + c.Type
		}
		delete(digits, num)
	}
	return ""
}

func (f *filler) leaves(t *catalog.Table, above leaf) ([]leaf, string) {
	if t.Kind != "p" {
		return []leaf{above}, ""
	}
	m := keyPattern.FindStringSubmatch(t.PartitionKey)
	if m == nil {
		return nil, "its partition key is not understood"
	}
	if m[1] == "HASH" {
		return []leaf{above}, "" // any value has a place
	}
	name := strings.Trim(m[2], `"`)
	column := t.Column(name)
	if column == nil {
		return nil, fmt.Sprintf("it is partitioned by %s, and only a single column is supported", m[2])
	}
	info := f.types[column.TypeOID]
	var all []leaf
	for _, child := range f.schema.Partitions(t) {
		value := ""
		if r := rangePattern.FindStringSubmatch(child.Bound); r != nil {
			value = between(info.name, r[1], r[2])
			if value == "" {
				return nil, fmt.Sprintf("it is partitioned by ranges of the type %s, which is not supported", column.Type)
			}
		} else if r := inPattern.FindStringSubmatch(child.Bound); r != nil {
			values := splitLiterals(r[1])
			value = fmt.Sprintf("(ARRAY[%s])[1 + %%s %% %d]", strings.Join(values, ", "), len(values))
		} else {
			continue // the default partition stays empty
		}
		here := leaf{column.Num: value}
		for num, v := range above {
			here[num] = v
		}
		below, problem := f.leaves(child, here)
		if problem != "" {
			return nil, problem
		}
		all = append(all, below...)
	}
	return all, ""
}

// between picks a value from low up to, but not including, high. %s is a number
// from 1 to a million.
func between(kind, low, high string) string {
	const share = "((%s - 1) / 1000000.0)"
	var step string
	switch kind {
	case "date":
		step = "30"
	case "timestamp", "timestamptz":
		step = "interval '30 days'"
	case "int2", "int4", "int8", "numeric":
		step = "100000"
	default:
		return ""
	}
	cast := func(v string) string { return strings.Trim(v, " ") + "::" + kind }
	switch {
	case low == "MINVALUE" && high == "MAXVALUE":
		low, high = "'0'", "'100000'"
		if step != "100000" {
			low, high = "'2020-01-01'", "'2021-01-01'"
		}
		low, high = cast(low), cast(high)
	case low == "MINVALUE":
		high = cast(high)
		low = "(" + high + " - " + step + ")"
	case high == "MAXVALUE":
		low = cast(low)
		high = "(" + low + " + " + step + ")"
	default:
		low, high = cast(low), cast(high)
	}
	if step == "interval '30 days'" {
		return fmt.Sprintf("%s + (%s - %s) * %s", low, high, low, share)
	}
	return fmt.Sprintf("%s + floor((%s - %s) * %s)::int", low, high, low, share)
}
