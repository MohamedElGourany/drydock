package advise

import (
	"fmt"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/observe"
)

// A column that changes its name or its type is replaced by a second one. Both
// are kept in step by a trigger while the second one is filled in batches and
// gets the same indexes and constraints. Then they change places.

// twin is the second column while it is being prepared.
type twin struct {
	b     *builder
	table *catalog.Table // as it is during the work, with the old column
	final *catalog.Table // as it has to be in the end
	old   *catalog.Column
	want  *catalog.Column
	name  string // of the second column for now
	// swap holds what has to happen in the one short transaction.
	swap []string
	// after are steps behind it.
	after []Step
}

func (w *twin) alter() string { return "ALTER TABLE " + w.table.SQL() + " " }

// functionName is the name of the trigger and of its function.
func (w *twin) functionName() string { return derived(w.table.Name+"_"+w.old.Name, "_in_step") }

// follow creates the trigger. settings are fixed for the function, because it runs
// in the sessions of the application, which may have others.
func (w *twin) follow(body, settings string) {
	w.b.Twins = append(w.b.Twins, w.table.String())
	name := catalog.Quote(w.functionName())
	w.b.addQuick("The trigger keeps both columns in step while code writes to the table.",
		fmt.Sprintf("BEGIN;\nCREATE FUNCTION %s.%s() RETURNS trigger LANGUAGE plpgsql%s AS %s;\nCREATE TRIGGER %s BEFORE INSERT OR UPDATE ON %s FOR EACH ROW EXECUTE FUNCTION %s.%s();\nCOMMIT",
			catalog.Quote(w.table.Schema), name, settings, dollarQuote("\nBEGIN\n"+body+"  RETURN NEW;\nEND "), name, w.table.SQL(), catalog.Quote(w.table.Schema), name))
	w.swap = append(w.swap, fmt.Sprintf("DROP TRIGGER %s ON %s", name, w.table.SQL()))
}

// uses tells if an index or a constraint has to do with the column.
func (w *twin) uses(nums []int, def string) bool {
	return slices.Contains(nums, w.want.Num) || slices.Contains(nums, 0) && rename(def, w.want.Name, "\x00") != def
}

// equip gives the second column the indexes and constraints that the first one
// has, under other names, and notes what is left for the swap.
func (w *twin) equip() {
	b, alter := w.b, w.alter()
	from := ""
	if w.name != w.want.Name {
		from = w.want.Name // definitions of the final table have the final name
	}
	column := func(expr string) string {
		if from == "" {
			return expr
		}
		return rename(expr, from, catalog.Quote(w.name))
	}
	var after []string // things that need the final names
	for _, i := range w.final.Indexes {
		if !w.uses(i.Columns, i.Def) {
			continue
		}
		temporary := derived(i.Name, "_new")
		b.add("", concurrently(i.Def, temporary, from, w.name))
		k := slices.IndexFunc(w.final.Constraints, func(c *catalog.Constraint) bool { return c.Index == i.OID && c.Type != "f" })
		if k < 0 {
			after = append(after, fmt.Sprintf("ALTER INDEX %s.%s RENAME TO %s", catalog.Quote(w.table.Schema), catalog.Quote(temporary), catalog.Quote(i.Name)))
			continue
		}
		c := w.final.Constraints[k]
		if c.Type == "x" {
			b.gap("%s is part of an exclusion constraint, which cannot be built while the table is in use", w.old.Name)
			return
		}
		after = append(after, alter+"ADD CONSTRAINT "+catalog.Quote(c.Name)+" "+keyClause(c, temporary))
	}
	if w.want.NotNull {
		name := catalog.Quote(derived(w.table.Name+"_"+w.old.Name, "_present"))
		b.addQuick("", alter+"ADD CONSTRAINT "+name+" CHECK ("+catalog.Quote(w.name)+" IS NOT NULL) NOT VALID")
		b.add("", alter+"VALIDATE CONSTRAINT "+name)
		w.swap = append(w.swap, alter+"ALTER COLUMN "+catalog.Quote(w.name)+" SET NOT NULL", alter+"DROP CONSTRAINT "+name)
	}
	for _, c := range w.final.Constraints {
		if c.Type != "c" && c.Type != "f" || !slices.Contains(c.Columns, w.want.Num) {
			continue
		}
		temporary := catalog.Quote(derived(c.Name, "_new"))
		def := strings.TrimSuffix(c.Def, " NOT VALID")
		if keys, target, ok := strings.Cut(def, " REFERENCES "); ok && c.Type == "f" {
			def = column(keys) + " REFERENCES " + target
		} else {
			def = column(def)
		}
		b.addQuick("", alter+"ADD CONSTRAINT "+temporary+" "+def+" NOT VALID")
		if c.Validated {
			b.add("", alter+"VALIDATE CONSTRAINT "+temporary)
		}
		after = append(after, alter+"RENAME CONSTRAINT "+temporary+" TO "+catalog.Quote(c.Name))
	}
	w.swap = append(w.swap, w.replace()...)
	w.swap = append(w.swap, after...)
}

// replace drops the first column and puts the second one in its place.
func (w *twin) replace() []string {
	alter := w.alter()
	var sql []string
	sequence := ""
	if m := sequenceName.FindStringSubmatch(w.old.Default); m != nil {
		// Otherwise, the sequence would disappear with the column.
		sequence = strings.ReplaceAll(m[1], "''", "'")
		sql = append(sql, "ALTER SEQUENCE "+sequence+" OWNED BY "+w.table.SQL()+"."+catalog.Quote(w.name))
	}
	sql = append(sql, alter+"DROP COLUMN "+catalog.Quote(w.old.Name))
	if w.name != w.want.Name {
		sql = append(sql, alter+"RENAME COLUMN "+catalog.Quote(w.name)+" TO "+catalog.Quote(w.want.Name))
	}
	name := catalog.Quote(w.want.Name)
	switch {
	case w.want.Identity != "":
		kind := map[string]string{"a": "ALWAYS", "d": "BY DEFAULT"}[w.want.Identity]
		sql = append(sql, alter+"ALTER COLUMN "+name+" ADD GENERATED "+kind+" AS IDENTITY",
			fmt.Sprintf("SELECT setval(pg_get_serial_sequence(%s, %s), max(%s)) FROM %s", catalog.Literal(w.table.SQL()), catalog.Literal(w.want.Name), name, w.table.SQL()))
	case w.want.Default != "":
		sql = append(sql, alter+"ALTER COLUMN "+name+" SET DEFAULT "+w.want.Default)
	}
	return sql
}

// finish writes the short transaction and what comes behind it.
func (w *twin) finish(why string) {
	w.b.addQuick(why, "BEGIN;\n"+strings.Join(w.swap, ";\n")+";\nCOMMIT")
	w.b.Steps = append(w.b.Steps, w.after...)
	w.b.add("", "DROP FUNCTION "+catalog.Quote(w.table.Schema)+"."+catalog.Quote(w.functionName())+"()")
}

// possible names the reason if a column cannot be replaced.
func (w *twin) possible() bool {
	switch {
	case w.table.Kind != "r":
		w.b.gap("replacing a column of a partitioned table step by step is not worked out here")
	case len(w.table.PrimaryKey()) == 0:
		w.b.gap("%s has no primary key by which its rows could be filled in batches", w.table)
	case w.old.Generated != "" || w.old.Extra != w.want.Extra || w.old.Extra != "":
		w.b.gap("the column %s has settings for which there is no recipe", w.old.Name)
	default:
		return true
	}
	return false
}

// changeType replaces a column by one of another type.
func (b *builder) changeType(sql string, r observe.Result, o *ops, old, want *catalog.Column) {
	w := &twin{b: b, table: o.before, final: o.after, old: old, want: want, name: derived(old.Name, "_new")}
	if !w.possible() {
		return
	}
	expression, single := using(sql)
	if expression == "" {
		expression = catalog.Quote(old.Name) + "::" + want.Type
	} else if !single || len(o.retyped) > 1 {
		b.gap("it changes several types with USING. Split it, so that each can be looked at")
		return
	}
	if len(o.addedColumns) > 0 {
		b.gap("it adds a column and changes a type at once. Split it, so that each can be looked at")
		return
	}
	inTrigger := expression
	for _, c := range o.before.Columns {
		inTrigger = rename(inTrigger, c.Name, "NEW."+catalog.Quote(c.Name))
	}
	name := catalog.Quote(w.name)
	b.addQuick("A second column with the new type.", w.alter()+"ADD COLUMN "+name+" "+want.Type)
	settings := ""
	if types := old.Type + " " + want.Type; strings.Contains(types, "time") || strings.Contains(types, "date") {
		settings = fmt.Sprintf(" SET timezone = %s SET datestyle = %s", catalog.Literal(r.TimeZone), catalog.Literal(r.DateStyle))
	}
	w.follow("  NEW."+name+" := "+inTrigger+";\n", settings)
	b.add("Fill it for the rows that were there before, a few at a time.",
		batches(o.before, "UPDATE "+o.before.SQL()+" SET "+name+" = "+expression, name+" IS NULL AND "+catalog.Quote(old.Name)+" IS NOT NULL"))

	// Foreign keys of other tables point to the first column. They move over.
	type incoming struct {
		child *catalog.Table
		key   *catalog.Constraint
	}
	var pointing []incoming
	for _, child := range r.After.Tables {
		for _, c := range child.Constraints {
			if c.Type == "f" && c.RefTable == o.after.OID && slices.Contains(c.RefColumns, want.Num) && !c.Inherited {
				pointing = append(pointing, incoming{child, c})
			}
		}
	}
	for _, p := range pointing {
		if p.child.OID == o.after.OID || p.child.Kind == "p" {
			b.gap("%s is referred to by %s, and there is no recipe for that", want.Name, p.child)
			return
		}
		w.swap = append(w.swap, "ALTER TABLE "+p.child.SQL()+" DROP CONSTRAINT "+catalog.Quote(p.key.Name))
	}
	w.equip()
	for _, p := range pointing {
		alter, name := "ALTER TABLE "+p.child.SQL()+" ", catalog.Quote(p.key.Name)
		w.swap = append(w.swap, alter+"ADD CONSTRAINT "+name+" "+strings.TrimSuffix(p.key.Def, " NOT VALID")+" NOT VALID")
		if p.key.Validated {
			w.after = append(w.after, Step{SQL: alter + "VALIDATE CONSTRAINT " + name, Why: "Check the foreign key again, without blocking anyone.", Phase: b.phase})
		}
	}
	w.finish("The columns change places. This touches only the catalog, so it takes a moment.")
}

// renameColumn keeps both names alive until the code has moved over.
func (b *builder) renameColumn(r observe.Result, o *ops) bool {
	rest := *o
	rest.renamed = nil
	if len(o.renamed) > 1 || !rest.empty() {
		b.gap("it renames a column and does something else at once. Split it, so that each can be looked at")
		return false
	}
	old, want := o.renamed[0][0], o.renamed[0][1]
	w := &twin{b: b, table: o.before, final: o.after, old: old, want: want, name: want.Name}
	steps, gaps := len(b.Steps), len(b.Gaps)
	if w.possible() {
		if old.Identity != "" || slices.ContainsFunc(r.After.Tables, func(t *catalog.Table) bool {
			return slices.ContainsFunc(t.Constraints, func(c *catalog.Constraint) bool {
				return c.Type == "f" && c.RefTable == o.after.OID && slices.Contains(c.RefColumns, want.Num)
			})
		}) {
			b.gap("%s is a key that other things depend on, and there is no recipe for that", old.Name)
		}
	}
	if len(b.Gaps) > gaps {
		return false
	}
	from, to := catalog.Quote(old.Name), catalog.Quote(want.Name)
	b.addQuick("The new name is a second column for now, so that old and new code work at the same time.", w.alter()+"ADD COLUMN "+to+" "+want.Type)
	w.follow(fmt.Sprintf(`  IF TG_OP = 'INSERT' AND NEW.%[2]s IS NOT NULL
     OR TG_OP = 'UPDATE' AND NEW.%[2]s IS DISTINCT FROM OLD.%[2]s THEN
    NEW.%[1]s := NEW.%[2]s; -- written by new code
  ELSE
    NEW.%[2]s := NEW.%[1]s;
  END IF;
`, from, to), "")
	b.add("Fill it for the rows that were there before, a few at a time.",
		batches(o.before, "UPDATE "+o.before.SQL()+" SET "+to+" = "+from, to+" IS NULL AND "+from+" IS NOT NULL"))
	w.equip()
	if len(b.Gaps) > gaps {
		b.Steps = b.Steps[:steps]
		return false
	}
	b.Changed = true
	b.phase = 2
	w.finish("Do this when no running code uses the old name.")
	return true
}
