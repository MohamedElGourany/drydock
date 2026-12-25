// Package catalog reads the schema of a database and compares two of them.
//
// Drydock learns what a statement does from the difference it makes here, and
// not from its text. So a change made by a DO block or a function is seen as well
// as one that is spelled out.
package catalog

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Schema is everything in a database that a migration can change, apart from the
// objects of the system and of extensions.
type Schema struct {
	Tables []*Table
	// Others are objects that Drydock compares but does not look into.
	Others []Object

	byOID map[uint32]*Table
}

// Object is anything with a name and a definition.
type Object struct {
	Kind string // "function", "view", "trigger", ...
	Name string
	Def  string
}

// Table is a table or a materialized view.
type Table struct {
	OID    uint32
	Schema string
	Name   string
	// Kind is the relkind: r for a table, p for a partitioned one, m for a
	// materialized view, f for a foreign table.
	Kind  string
	Owner string
	// Extra lists settings that differ from the default, such as UNLOGGED.
	Extra string

	Parent       uint32 // of a partition
	Bound        string // of a partition: FOR VALUES ...
	PartitionKey string // of a partitioned table: RANGE (created_at)
	Belongs      string // of a partition: the condition that its rows meet

	Columns     []*Column
	Constraints []*Constraint
	Indexes     []*Index

	File  uint32 // changes when the table is rewritten
	Bytes int64
}

// Column of a table.
type Column struct {
	Num       int
	Name      string
	Type      string // with modifiers, such as character varying(20)
	TypeOID   uint32
	NotNull   bool
	Default   string // an expression, or ""
	Generated string // s for stored, v for virtual
	Identity  string // a for ALWAYS, d for BY DEFAULT
	Extra     string
}

// Constraint of a table.
type Constraint struct {
	OID        uint32
	Name       string
	Type       string // c, f, p, u or x as in pg_constraint
	Def        string
	Expression string // of a check
	Validated  bool
	Inherited  bool
	Columns    []int
	Index      uint32 // that a primary key, unique or exclusion constraint uses
	RefTable   uint32
	RefColumns []int
	Deferrable bool
}

// Index of a table.
type Index struct {
	OID     uint32
	Name    string
	Def     string
	Unique  bool
	Primary bool
	Valid   bool
	// Columns has a 0 for each expression. Partial tells if there is a WHERE.
	Columns []int
	KeyLen  int
	Partial bool
	Parent  uint32
	File    uint32
}

var plainName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// Quote writes a name so that SQL understands it, with quotes where they may be
// needed. Keywords are quoted if they are reserved.
func Quote(name string) string {
	if plainName.MatchString(name) && !reserved[name] {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// Literal writes a string constant.
func Literal(s string) string {
	quoted := "'" + strings.ReplaceAll(s, "'", "''") + "'"
	if strings.Contains(s, `\`) {
		return "E" + strings.ReplaceAll(quoted, `\`, `\\`)
	}
	return quoted
}

// SQL is the name of the table with its schema, ready to be used in SQL.
func (t *Table) SQL() string { return Quote(t.Schema) + "." + Quote(t.Name) }

// String is the name for people. The schema is left out if it is public.
func (t *Table) String() string {
	if t.Schema == "public" {
		return t.Name
	}
	return t.Schema + "." + t.Name
}

// Column finds a column by name, or returns nil.
func (t *Table) Column(name string) *Column {
	for _, c := range t.Columns {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// ColumnAt finds a column by number, or returns nil.
func (t *Table) ColumnAt(num int) *Column {
	for _, c := range t.Columns {
		if c.Num == num {
			return c
		}
	}
	return nil
}

// Constraint finds a constraint by name, or returns nil.
func (t *Table) Constraint(name string) *Constraint {
	for _, c := range t.Constraints {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// Index finds an index by name, or returns nil.
func (t *Table) Index(name string) *Index {
	for _, i := range t.Indexes {
		if i.Name == name {
			return i
		}
	}
	return nil
}

// PrimaryKey returns the columns of the primary key.
func (t *Table) PrimaryKey() []*Column {
	for _, c := range t.Constraints {
		if c.Type == "p" {
			return t.ColumnsAt(c.Columns)
		}
	}
	return nil
}

// ColumnsAt turns column numbers into columns.
func (t *Table) ColumnsAt(nums []int) []*Column {
	var columns []*Column
	for _, num := range nums {
		if c := t.ColumnAt(num); c != nil {
			columns = append(columns, c)
		}
	}
	return columns
}

// Table finds a table by its name as people write it: orders or sales.orders.
func (s *Schema) Table(name string) *Table {
	for _, t := range s.Tables {
		if t.String() == name || t.Schema+"."+t.Name == name {
			return t
		}
	}
	return nil
}

// ByOID finds a table by its number, or returns nil.
func (s *Schema) ByOID(oid uint32) *Table { return s.byOID[oid] }

// Partitions returns the tables directly below a partitioned one.
func (s *Schema) Partitions(parent *Table) []*Table {
	var children []*Table
	for _, t := range s.Tables {
		if t.Parent == parent.OID {
			children = append(children, t)
		}
	}
	return children
}

// OwnerOf finds the table that a relation belongs to: the table itself, or the
// one that an index is on.
func (s *Schema) OwnerOf(relation uint32) (*Table, *Index) {
	if t := s.byOID[relation]; t != nil {
		return t, nil
	}
	for _, t := range s.Tables {
		for _, i := range t.Indexes {
			if i.OID == relation {
				return t, i
			}
		}
	}
	return nil, nil
}

// describe writes a column as in CREATE TABLE.
func (c *Column) describe() string {
	s := c.Type
	if c.NotNull {
		s += " NOT NULL"
	}
	switch {
	case c.Generated == "s":
		s += " GENERATED ALWAYS AS (" + c.Default + ") STORED"
	case c.Generated == "v":
		s += " GENERATED ALWAYS AS (" + c.Default + ") VIRTUAL"
	case c.Identity == "a":
		s += " GENERATED ALWAYS AS IDENTITY"
	case c.Identity == "d":
		s += " GENERATED BY DEFAULT AS IDENTITY"
	case c.Default != "":
		s += " DEFAULT " + c.Default
	}
	return s + c.Extra
}

// Definition is the column as it is written in CREATE TABLE, or "" if it has
// settings that cannot be written there.
func (c *Column) Definition() string {
	if c.Extra != "" {
		return ""
	}
	return c.describe()
}

func (t *Table) describe() string {
	s := map[string]string{"r": "TABLE", "p": "PARTITIONED TABLE", "m": "MATERIALIZED VIEW", "f": "FOREIGN TABLE"}[t.Kind]
	if t.PartitionKey != "" {
		s += " BY " + t.PartitionKey
	}
	if t.Bound != "" {
		s += " " + t.Bound
	}
	return s + t.Extra + " OWNER " + t.Owner
}

func (i *Index) describe() string {
	if !i.Valid {
		return i.Def + " INVALID"
	}
	return i.Def
}

// flat lists every object of the schema with a definition that does not depend
// on numbers, which differ between databases.
func (s *Schema) flat() map[[2]string]string {
	all := map[[2]string]string{}
	for _, t := range s.Tables {
		name := t.String()
		def := t.describe()
		if parent := s.byOID[t.Parent]; parent != nil {
			def += " PARTITION OF " + parent.String()
		}
		all[[2]string{"table", name}] = def
		for _, c := range t.Columns {
			all[[2]string{"column", name + "." + c.Name}] = c.describe()
		}
		for _, c := range t.Constraints {
			all[[2]string{"constraint", name + "." + c.Name}] = c.Def
		}
		for _, i := range t.Indexes {
			all[[2]string{"index", name + "." + i.Name}] = i.describe()
		}
	}
	for _, o := range s.Others {
		all[[2]string{o.Kind, o.Name}] = o.Def
	}
	return all
}

// Op says how an object changed.
type Op string

const (
	Added   Op = "added"
	Dropped Op = "dropped"
	Changed Op = "changed"
	Renamed Op = "renamed"
)

// Change is one difference between two schemas.
type Change struct {
	Op   Op     `json:"op"`
	Kind string `json:"kind"`
	// Name is the new name, or the last one if the object is gone.
	Name   string `json:"name"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

func (c Change) String() string {
	switch c.Op {
	case Added:
		return fmt.Sprintf("%s %s added: %s", c.Kind, c.Name, c.After)
	case Dropped:
		return fmt.Sprintf("%s %s dropped", c.Kind, c.Name)
	case Renamed:
		return fmt.Sprintf("%s %s renamed to %s", c.Kind, c.Before, c.Name)
	}
	return fmt.Sprintf("%s %s changed from %s to %s", c.Kind, c.Name, c.Before, c.After)
}

// Compare lists what differs between two databases, by name. The order of columns
// is not a difference here, see SameColumnOrder.
func Compare(before, after *Schema) []Change {
	return compareFlat(before.flat(), after.flat())
}

func compareFlat(old, new map[[2]string]string) []Change {
	var changes []Change
	for key, def := range old {
		if now, ok := new[key]; !ok {
			changes = append(changes, Change{Dropped, key[0], key[1], def, ""})
		} else if now != def {
			changes = append(changes, Change{Changed, key[0], key[1], def, now})
		}
	}
	for key, def := range new {
		if _, ok := old[key]; !ok {
			changes = append(changes, Change{Added, key[0], key[1], "", def})
		}
	}
	slices.SortFunc(changes, func(a, b Change) int {
		return strings.Compare(string(a.Kind)+a.Name+string(a.Op), string(b.Kind)+b.Name+string(b.Op))
	})
	return changes
}

// Diff lists what changed in one database. Here, renames can be told from a drop
// and an add, as the numbers of tables, columns and so on stay the same.
func Diff(before, after *Schema) []Change {
	old := before.flat()
	var changes []Change
	// move gives an object its new name in the old state, so that what is left is
	// compared under the new name.
	move := func(kind, from, to string) {
		if def, ok := old[[2]string{kind, from}]; ok {
			delete(old, [2]string{kind, from})
			old[[2]string{kind, to}] = def
		}
	}
	for _, t := range after.Tables {
		was := before.byOID[t.OID]
		if was == nil {
			continue
		}
		if was.String() != t.String() {
			changes = append(changes, Change{Renamed, "table", t.String(), was.String(), ""})
			move("table", was.String(), t.String())
			for _, c := range was.Columns {
				move("column", was.String()+"."+c.Name, t.String()+"."+c.Name)
			}
			for _, c := range was.Constraints {
				move("constraint", was.String()+"."+c.Name, t.String()+"."+c.Name)
			}
			for _, i := range was.Indexes {
				move("index", was.String()+"."+i.Name, t.String()+"."+i.Name)
			}
		}
		rename := func(kind, from, to string) {
			if from != to {
				changes = append(changes, Change{Renamed, kind, t.String() + "." + to, from, ""})
				move(kind, t.String()+"."+from, t.String()+"."+to)
			}
		}
		for _, c := range t.Columns {
			if prev := was.ColumnAt(c.Num); prev != nil {
				rename("column", prev.Name, c.Name)
			}
		}
		for _, c := range t.Constraints {
			for _, prev := range was.Constraints {
				if prev.OID == c.OID {
					rename("constraint", prev.Name, c.Name)
				}
			}
		}
		for _, i := range t.Indexes {
			for _, prev := range was.Indexes {
				if prev.OID == i.OID {
					rename("index", prev.Name, i.Name)
				}
			}
		}
	}
	return append(changes, compareFlat(old, after.flat())...)
}

// SameColumnOrder tells which tables have the same columns in another order.
func SameColumnOrder(a, b *Schema) (differ []string) {
	for _, t := range a.Tables {
		other := b.Table(t.Schema + "." + t.Name)
		if other == nil || len(other.Columns) != len(t.Columns) {
			continue
		}
		for i := range t.Columns {
			if t.Columns[i].Name != other.Columns[i].Name {
				differ = append(differ, t.String())
				break
			}
		}
	}
	return differ
}
