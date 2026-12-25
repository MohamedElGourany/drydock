package advise

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/observe"
)

// ops is what a statement did to one table.
type ops struct {
	before, after *catalog.Table

	addedColumns, droppedColumns []*catalog.Column // of after, of before
	// changed columns are pairs of the state before and after.
	renamed, retyped, required, optional, defaults [][2]*catalog.Column
	otherColumns                                   bool

	addedConstraints, droppedConstraints []*catalog.Constraint
	addedIndexes, droppedIndexes         []*catalog.Index
	renamedTable, attached, detached     bool
	otherTable                           bool
}

func compare(before, after *catalog.Table) *ops {
	o := &ops{before: before, after: after}
	for _, c := range after.Columns {
		was := before.ColumnAt(c.Num)
		if was == nil {
			o.addedColumns = append(o.addedColumns, c)
			continue
		}
		pair := [2]*catalog.Column{was, c}
		if was.Name != c.Name {
			o.renamed = append(o.renamed, pair)
		}
		if was.Type != c.Type {
			o.retyped = append(o.retyped, pair)
		}
		if !was.NotNull && c.NotNull {
			o.required = append(o.required, pair)
		}
		if was.NotNull && !c.NotNull {
			o.optional = append(o.optional, pair)
		}
		if was.Default != c.Default {
			o.defaults = append(o.defaults, pair)
		}
		if was.Generated != c.Generated || was.Identity != c.Identity || was.Extra != c.Extra {
			o.otherColumns = true
		}
	}
	for _, c := range before.Columns {
		if after.ColumnAt(c.Num) == nil {
			o.droppedColumns = append(o.droppedColumns, c)
		}
	}
	// A new type gives constraints and indexes new numbers, so they are matched by
	// name as well.
	for _, c := range after.Constraints {
		same := func(old *catalog.Constraint) bool { return old.OID == c.OID || old.Name == c.Name }
		if !slices.ContainsFunc(before.Constraints, same) {
			o.addedConstraints = append(o.addedConstraints, c)
		}
	}
	for _, c := range before.Constraints {
		same := func(now *catalog.Constraint) bool { return now.OID == c.OID || now.Name == c.Name }
		if !slices.ContainsFunc(after.Constraints, same) {
			o.droppedConstraints = append(o.droppedConstraints, c)
		}
	}
	for _, i := range after.Indexes {
		same := func(old *catalog.Index) bool { return old.OID == i.OID || old.Name == i.Name }
		if !slices.ContainsFunc(before.Indexes, same) && !backs(after, i) {
			o.addedIndexes = append(o.addedIndexes, i)
		}
	}
	for _, i := range before.Indexes {
		same := func(now *catalog.Index) bool { return now.OID == i.OID || now.Name == i.Name }
		if !slices.ContainsFunc(after.Indexes, same) && !backs(before, i) {
			o.droppedIndexes = append(o.droppedIndexes, i)
		}
	}
	o.renamedTable = before.Name != after.Name || before.Schema != after.Schema
	o.attached = before.Parent == 0 && after.Parent != 0
	o.detached = before.Parent != 0 && after.Parent == 0
	o.otherTable = before.Extra != after.Extra || before.Owner != after.Owner
	return o
}

// backs tells if an index belongs to a constraint.
func backs(t *catalog.Table, i *catalog.Index) bool {
	return slices.ContainsFunc(t.Constraints, func(c *catalog.Constraint) bool { return c.Index == i.OID && c.Type != "f" })
}

func (o *ops) empty() bool { return !o.otherTable && o.onlySettings() }

// onlySettings tells if nothing changed but the settings of the table itself.
// For a materialized view, that includes its query.
func (o *ops) onlySettings() bool {
	return len(o.addedColumns)+len(o.droppedColumns)+len(o.renamed)+len(o.retyped)+len(o.required)+len(o.optional)+len(o.defaults)+
		len(o.addedConstraints)+len(o.droppedConstraints)+len(o.addedIndexes)+len(o.droppedIndexes) == 0 &&
		!o.otherColumns && !o.renamedTable && !o.attached && !o.detached
}

// touches tells if a statement read, rewrote or indexed a table or its partitions,
// so that the time it takes depends on the number of rows.
func touches(r observe.Result, t *catalog.Table) bool {
	names := []string{t.String()}
	for _, schema := range []*catalog.Schema{r.Before, r.After} {
		for _, p := range schema.Partitions(t) {
			names = append(names, p.String())
		}
	}
	for _, name := range names {
		if slices.Contains(r.Rewritten, name) || slices.ContainsFunc(r.Reads, func(read observe.Read) bool { return read.Table == name }) {
			return true
		}
		if after := r.After.Table(name); after != nil && slices.ContainsFunc(after.Indexes, func(i *catalog.Index) bool { return slices.Contains(r.Built, i.Name) }) {
			return true
		}
	}
	return false
}

// table writes the steps for a statement that changes one existing table. It
// returns false if the statement should stay as it is.
func (b *builder) table(sql string, r observe.Result, o *ops) bool {
	t := o.before
	slow := touches(r, t)
	switch {
	case o.attached && slow:
		b.attach(sql, o)
		return true
	case o.renamedTable && t.Kind != "m":
		b.renameTable(sql, o)
		return true
	case len(o.renamed) > 0:
		return b.renameColumn(r, o)
	case len(o.droppedColumns) > 0 && !slow:
		b.nextPhase()
		b.addQuick("The data of a dropped column cannot be brought back. Do this when no running code uses it.", sql)
		return true
	case len(o.droppedIndexes) > 0 && len(o.addedIndexes) == 0 && !r.Alone && t.Kind == "r":
		b.Changed = true
		for _, i := range o.droppedIndexes {
			b.add("Without CONCURRENTLY, this would wait for every query on the table, and make new ones wait.",
				"DROP INDEX CONCURRENTLY "+catalog.Quote(t.Schema)+"."+catalog.Quote(i.Name))
		}
		return true
	case r.Alone || !slow:
		return false
	}
	if o.otherTable || o.otherColumns || len(o.droppedColumns) > 0 || slices.Contains(r.Rewritten, t.String()) && len(o.retyped)+len(o.addedColumns) == 0 {
		b.gap("there is no recipe for this combination of changes")
		return false
	}
	// Everything the statement did is done again, one by one. If a part has no
	// recipe, the statement stays as it is.
	steps, gaps := len(b.Steps), len(b.Gaps)
	b.pieces(sql, r, o)
	if len(b.Gaps) > gaps {
		b.Steps = b.Steps[:steps]
		return false
	}
	b.Changed = true
	return true
}

func (b *builder) pieces(sql string, r observe.Result, o *ops) {
	t := o.after
	alter := "ALTER TABLE " + t.SQL() + " "
	for _, c := range o.addedColumns {
		b.addColumn(r, o, c)
	}
	for _, pair := range o.retyped {
		b.changeType(sql, r, o, pair[0], pair[1])
	}
	for _, pair := range o.optional {
		b.addQuick("", alter+"ALTER COLUMN "+catalog.Quote(pair[1].Name)+" DROP NOT NULL")
	}
	for _, pair := range o.defaults {
		if pair[0].Type == pair[1].Type { // otherwise that is a part of the new type
			b.addQuick("", alter+"ALTER COLUMN "+catalog.Quote(pair[1].Name)+" "+defaultClause(pair[1]))
		}
	}
	primary := map[int]bool{}
	for _, c := range o.addedConstraints {
		if c.Type == "p" {
			for _, num := range c.Columns {
				primary[num] = true
			}
		}
	}
	for _, pair := range o.required {
		b.require(t, pair[1].Name, primary[pair[1].Num])
	}
	for _, i := range o.addedIndexes {
		b.addIndex(r, t, i)
	}
	for _, c := range o.droppedConstraints {
		b.addQuick("", alter+"DROP CONSTRAINT "+catalog.Quote(c.Name))
	}
	for _, i := range o.droppedIndexes {
		b.add("", "DROP INDEX CONCURRENTLY "+catalog.Quote(t.Schema)+"."+catalog.Quote(i.Name))
	}
	for _, c := range o.addedConstraints {
		b.addConstraint(t, c)
	}
}

func defaultClause(c *catalog.Column) string {
	if c.Default == "" {
		return "DROP DEFAULT"
	}
	return "SET DEFAULT " + c.Default
}

// require makes a column NOT NULL. The server skips the scan under the exclusive
// lock if a check that was validated before proves that there are no NULLs.
func (b *builder) require(t *catalog.Table, column string, forKey bool) {
	alter := "ALTER TABLE " + t.SQL() + " "
	name := catalog.Quote(derived(t.Name+"_"+column, "_present"))
	b.addQuick("From here on, new rows are checked. Those that are there already are not looked at yet.",
		alter+"ADD CONSTRAINT "+name+" CHECK ("+catalog.Quote(column)+" IS NOT NULL) NOT VALID")
	b.add("This reads the whole table, but lets reads and writes go on.", alter+"VALIDATE CONSTRAINT "+name)
	why := "The check proves that there are no NULLs, so the table is not read again."
	if forKey {
		why = "The primary key needs this. " + why
	}
	b.addQuick(why, "BEGIN;\n"+alter+"ALTER COLUMN "+catalog.Quote(column)+" SET NOT NULL;\n"+alter+"DROP CONSTRAINT "+name+";\nCOMMIT")
}

func (b *builder) addIndex(r observe.Result, t *catalog.Table, i *catalog.Index) {
	if t.Kind != "p" {
		b.add("Building takes longer this way, as the table is read twice. Reads and writes go on.", concurrently(i.Def, i.Name, "", ""))
		return
	}
	partitions := r.After.Partitions(t)
	if slices.ContainsFunc(partitions, func(p *catalog.Table) bool { return p.Kind == "p" }) {
		b.gap("an index on several levels of partitions has to be built level by level, which is not worked out here")
		return
	}
	parent := catalog.Quote(t.Schema) + "." + catalog.Quote(i.Name)
	head, name, rest := indexParts(i.Def)
	b.addQuick("An index on the parent alone. It becomes valid when every partition has one.", head+name+" ON ONLY"+strings.TrimPrefix(strings.TrimPrefix(rest, " ON"), " ONLY"))
	for _, p := range partitions {
		for _, child := range p.Indexes {
			if child.Parent == i.OID {
				b.add("", concurrently(child.Def, child.Name, "", ""))
				b.add("", "ALTER INDEX "+parent+" ATTACH PARTITION "+catalog.Quote(p.Schema)+"."+catalog.Quote(child.Name))
			}
		}
	}
}

func (b *builder) addConstraint(t *catalog.Table, c *catalog.Constraint) {
	alter := "ALTER TABLE " + t.SQL() + " "
	name := catalog.Quote(c.Name)
	switch c.Type {
	case "p", "u":
		index := t.Index(c.Name)
		if t.Kind == "p" || index == nil {
			b.gap("a unique key on a partitioned table cannot be built with CONCURRENTLY")
			return
		}
		b.add("The index takes most of the time. This way, reads and writes go on.", concurrently(index.Def, index.Name, "", ""))
		b.addQuick("The index is there already, so this takes a moment.", alter+"ADD CONSTRAINT "+name+" "+keyClause(c, index.Name))
	case "c", "f":
		if !c.Validated {
			b.addQuick("", alter+"ADD CONSTRAINT "+name+" "+c.Def)
			return
		}
		if c.Type == "f" && t.Kind == "p" {
			b.gap("before version 18, PostgreSQL cannot add a foreign key to a partitioned table without checking it at once")
			return
		}
		b.addQuick("From here on, new rows are checked. Those that are there already are not looked at yet.", alter+"ADD CONSTRAINT "+name+" "+c.Def+" NOT VALID")
		b.add("This reads the whole table, but lets reads and writes go on.", alter+"VALIDATE CONSTRAINT "+name)
	default:
		b.gap("PostgreSQL cannot build an exclusion constraint while the table is in use")
	}
}

// keyClause attaches a constraint to an index.
func keyClause(c *catalog.Constraint, index string) string {
	kind := "UNIQUE"
	if c.Type == "p" {
		kind = "PRIMARY KEY"
	}
	clause := kind + " USING INDEX " + catalog.Quote(index)
	if i := strings.Index(c.Def, " DEFERRABLE"); i >= 0 {
		clause += c.Def[i:]
	}
	return clause
}

var sequenceName = regexp.MustCompile(`^nextval\('((?:[^']|'')+)'::regclass\)$`)

// addColumn adds a column that the original filled by writing the table anew.
func (b *builder) addColumn(r observe.Result, o *ops, c *catalog.Column) {
	t := o.after
	alter := "ALTER TABLE " + t.SQL() + " "
	name := catalog.Quote(c.Name)
	definition := c.Definition()
	switch {
	case definition == "":
		b.gap("the column %s has settings for which there is no recipe", c.Name)
		return
	case c.Generated == "s":
		b.gap("PostgreSQL cannot add a stored generated column without writing the table anew. An ordinary column that a trigger fills, or a view, does without")
		return
	case c.Identity != "":
		b.gap("a new identity column numbers every row, which writes the table anew")
		return
	case !slices.Contains(r.Rewritten, t.String()) || c.Default == "":
		b.addQuick("", alter+"ADD COLUMN "+name+" "+definition)
		return
	case len(o.before.PrimaryKey()) == 0:
		b.gap("%s has no primary key by which its rows could be filled in batches", t)
		return
	}
	b.addQuick("An empty column costs nothing.", alter+"ADD COLUMN "+name+" "+c.Type)
	if m := sequenceName.FindStringSubmatch(c.Default); m != nil {
		sequence := strings.ReplaceAll(m[1], "''", "'")
		b.add("", "CREATE SEQUENCE "+sequence+" AS "+c.Type+" OWNED BY "+t.SQL()+"."+name)
		b.Renumbered = append(b.Renumbered, t.String()+"."+c.Name)
	}
	b.addQuick("New rows get a value from now on.", alter+"ALTER COLUMN "+name+" SET DEFAULT "+c.Default)
	b.add("Fill the rows that were there before, a few at a time.", batches(o.before, "UPDATE "+t.SQL()+" SET "+name+" = DEFAULT", name+" IS NULL"))
	if c.NotNull {
		b.require(t, c.Name, false)
	}
}

func (b *builder) attach(sql string, o *ops) {
	b.Changed = true
	child := o.before
	alter := "ALTER TABLE " + child.SQL() + " "
	name := catalog.Quote(derived(child.Name, "_bound"))
	b.addQuick("The same condition that the partition has to meet.", alter+"ADD CONSTRAINT "+name+" CHECK ("+o.after.Belongs+") NOT VALID")
	b.add("This reads the new partition while nobody has to wait for it.", alter+"VALIDATE CONSTRAINT "+name)
	// The partition needs an index for each one of the parent. Attaching would build
	// those that are missing, under its lock.
	for _, i := range o.after.Indexes {
		if i.Parent == 0 || o.before.Index(i.Name) != nil {
			continue
		}
		b.add("The parent has this index, so the partition needs it too.", concurrently(i.Def, i.Name, "", ""))
		k := slices.IndexFunc(o.after.Constraints, func(c *catalog.Constraint) bool { return c.Index == i.OID && c.Type != "f" })
		if k >= 0 {
			c := o.after.Constraints[k]
			b.addQuick("", alter+"ADD CONSTRAINT "+catalog.Quote(c.Name)+" "+keyClause(c, i.Name))
		}
	}
	b.addQuick("The check proves that all rows belong here, so they are not read again.", sql)
	b.addQuick("", alter+"DROP CONSTRAINT "+name)
}

func (b *builder) renameTable(sql string, o *ops) {
	b.Changed = true
	old := o.before
	b.addQuick("The view keeps queries with the old name working, also those that write.",
		fmt.Sprintf("BEGIN;\n%s;\nCREATE VIEW %s AS SELECT * FROM %s;\nCOMMIT", sql, old.SQL(), o.after.SQL()))
	b.phase = 2
	b.addQuick("Do this when no running code uses the old name.", "DROP VIEW "+old.SQL())
}
