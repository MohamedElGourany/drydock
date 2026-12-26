// Package datagen fills an empty schema with made-up rows.
//
// Every value is a function of the row number, computed by the server. That
// makes foreign keys simple: the row that a key points to can be computed as
// well, so a child knows its parent's key without looking it up. It also makes
// two runs give the same data.
package datagen

import (
	"context"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
	"github.com/MohamedElGourany/drydock/internal/stats"
)

// Options say what to generate.
type Options struct {
	// Rows returns how many rows a table should get.
	Rows func(*catalog.Table) int64
	// Stats may be nil.
	Stats *stats.Stats
	// Expressions replace the generator of a column, such as orders.code. They are
	// SQL, in which i is the number of the row.
	Expressions map[string]string
	// Future is the schema as the migration will leave it, or nil. The rows are
	// made to fit its constraints as well. Otherwise, a migration that adds a
	// unique key would fail on made-up duplicates.
	Future *catalog.Schema
}

// Data describes what was generated.
type Data struct {
	tables map[uint32]*tableData
	// Notes tell what could not be done, one sentence each.
	Notes []string
}

type tableData struct {
	table *catalog.Table
	// offset is added to the row number, so that generated rows stay clear of
	// those that earlier migrations inserted.
	offset int64
	rows   int64
	total  int64 // with the rows that were there before
	exprs  map[int]func(number string) string
	// computed tells if the key of every row can be computed. If rows were left
	// out because of a check, or came from a migration, keys are looked up.
	computed bool
	uneven   bool
}

// seedOffset is far away from ids that a person or a sequence would write.
const seedOffset = 1_000_000

type filler struct {
	c      *pgwire.Conn
	schema *catalog.Schema
	opt    Options
	types  map[uint32]typeInfo
	data   *Data
	// active are the tables that wait for the ones they refer to.
	active map[uint32]bool
	// current is the table that is being planned.
	current uint32
}

// Fill inserts rows into every table. The session must be able to do anything
// with the tables, and if it may, it turns triggers off for itself.
func Fill(ctx context.Context, c *pgwire.Conn, schema *catalog.Schema, opt Options) (*Data, error) {
	f := &filler{c: c, schema: schema, opt: opt, data: &Data{tables: map[uint32]*tableData{}}, active: map[uint32]bool{}}
	if err := f.readTypes(ctx); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(opt.Expressions)) {
		table, column, _ := cutLast(name, ".")
		if t := schema.Table(table); t == nil || t.Column(column) == nil {
			// It may be for a column that comes later, or is gone already.
			f.note("There is an expression for %s in the configuration, but no such column at this point.", name)
		}
	}
	// As a replica, the session fires no triggers and checks no foreign keys. The
	// keys are right by construction. Only a superuser may do this.
	if _, err := c.Exec(ctx, "SET session_replication_role = replica"); err != nil && pgwire.Code(err) != "42501" {
		return nil, err
	}
	for _, t := range schema.Tables {
		if err := f.fill(ctx, t); err != nil {
			return nil, err
		}
	}
	if _, err := c.Exec(ctx, "RESET session_replication_role"); err != nil && pgwire.Code(err) != "42501" {
		return nil, err
	}
	for _, t := range schema.Tables {
		if t.Kind == "m" {
			if _, err := c.Exec(ctx, "REFRESH MATERIALIZED VIEW "+t.SQL()); err != nil {
				f.note("The materialized view %s could not be refreshed: %v.", t, err)
			}
		}
	}
	if err := f.advanceSequences(ctx); err != nil {
		return nil, err
	}
	// VACUUM also marks rows as visible to all. Without that, the first statement
	// that reads the table would do it, and look slower than it is.
	if _, err := c.Exec(ctx, "VACUUM (ANALYZE)"); err != nil {
		return nil, err
	}
	return f.data, nil
}

func (f *filler) note(format string, args ...any) {
	f.data.Notes = append(f.data.Notes, fmt.Sprintf(format, args...))
}

func cutLast(s, sep string) (string, string, bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}

func (f *filler) readTypes(ctx context.Context) error {
	r, err := f.c.Query(ctx, `SELECT t.oid, CASE WHEN t.typtype = 'd' THEN format_type(t.typbasetype, t.typtypmod) ELSE t.typname::text END,
		format_type(t.oid, NULL), t.typtype, t.typbasetype, t.typelem, (SELECT count(*) FROM pg_enum e WHERE e.enumtypid = t.oid),
		(SELECT array_agg(pg_get_expr(o.conbin, 0)) FROM pg_constraint o WHERE o.contypid = t.oid AND o.contype = 'c'), t.typcategory FROM pg_type t`)
	if err != nil {
		return err
	}
	f.types = map[uint32]typeInfo{}
	for _, row := range r.Rows {
		t := typeInfo{oid: uint32(row.Int(0)), name: row.String(1), sql: row.String(2), kind: row.String(3), base: uint32(row.Int(4)),
			elem: uint32(row.Int(5)), labels: int(row.Int(6)), checks: row.Strings(7), group: row.String(8)}
		f.types[t.oid] = t
	}
	return nil
}

// fill inserts the rows of one table, after those of the tables it refers to.
func (f *filler) fill(ctx context.Context, t *catalog.Table) error {
	if f.data.tables[t.OID] != nil || f.active[t.OID] || t.Parent != 0 || t.Kind != "r" && t.Kind != "p" {
		return nil
	}
	f.active[t.OID] = true
	defer delete(f.active, t.OID)
	t = f.withFuture(t)
	for _, fk := range t.Constraints {
		if parent := f.schema.ByOID(fk.RefTable); fk.Type == "f" && parent != nil {
			if err := f.fill(ctx, f.root(parent)); err != nil {
				return err
			}
		}
	}
	d := &tableData{table: t, exprs: map[int]func(string) string{}, computed: true}
	r, err := f.c.Query(ctx, "SELECT count(*) FROM "+t.SQL())
	if err != nil {
		return err
	}
	d.total = r.Rows[0].Int(0)
	if d.total > 0 {
		d.offset, d.computed = seedOffset, false
	}
	d.rows = max(f.opt.Rows(t), 0)
	f.data.tables[t.OID] = d
	if len(t.Columns) == 0 {
		return nil
	}
	if problem := f.plan(d); problem != "" {
		f.note("%s was left empty: %s. What is measured on it says little.", t, problem)
		d.rows = 0
		return nil
	}
	if d.rows == 0 {
		return nil
	}
	return f.insert(ctx, d)
}

// root returns the partitioned table that a partition belongs to in the end.
func (f *filler) root(t *catalog.Table) *catalog.Table {
	for t.Parent != 0 && f.schema.ByOID(t.Parent) != nil {
		t = f.schema.ByOID(t.Parent)
	}
	return t
}

// digit is one part of a unique key: a column, or a foreign key as a whole. set
// makes it use a given number.
type digit struct {
	size int64
	set  func(number func(row string) string)
	free bool // it can tell all rows apart on its own
}

// plan decides how to compute each column. It returns the reason if there is no way.
func (f *filler) plan(d *tableData) string {
	t := d.table
	f.current = t.OID
	var checks []string
	for _, c := range t.Constraints {
		if c.Type == "c" {
			checks = append(checks, c.Expression)
		}
	}
	unique := map[int]bool{} // columns that are a part of a unique key
	for _, index := range t.Indexes {
		if index.Unique {
			for _, num := range index.Columns {
				unique[num] = true
			}
		}
	}
	digits := map[int]*digit{}
	for _, c := range t.Columns {
		if c.Generated != "" {
			continue
		}
		if expr, ok := f.expression(t, c); ok {
			d.exprs[c.Num] = func(row string) string {
				return "(SELECT " + expr + " FROM (SELECT " + row + ") AS drydock(i))::" + c.Type
			}
			continue
		}
		known := shape(f.opt.Stats, t, c)
		g, ok := f.forType(f.valueType(c), known.Width)
		if !ok {
			if c.NotNull && c.Default == "" {
				return fmt.Sprintf("the column %s has the type %s, for which there is no generator", c.Name, c.Type)
			}
			d.exprs[c.Num] = func(string) string { return cmpOr(c.Default, "NULL") }
			continue
		}
		g.expr = "(" + g.expr + ")::" + c.Type
		if h := readChecks(c.Name, checks); len(checks) > 0 {
			before := g
			if g = h.apply(g, f.types[c.TypeOID].name); g != before {
				g.expr = "(" + g.expr + ")::" + c.Type
			}
		}
		nulls := known.NullFraction
		if c.NotNull || unique[c.Num] {
			nulls = 0
		}
		use := func(number func(string) string) {
			d.exprs[c.Num] = func(row string) string { return withNulls(g.at(number(row)), nulls, row, c.Num) }
		}
		// Unless it has to be unique, a column takes its values in no order.
		values := spread(known.Distinct, d.rows, g.size)
		if g.size == 1 {
			values = d.rows // a range of dates, which cannot tell rows apart
		}
		use(func(row string) string { return scattered(row, c.Num, values) })
		digits[c.Num] = &digit{size: g.size, set: use, free: g.size == 0 || g.size > d.offset+d.rows}
	}
	if problem := f.planPartitions(d, digits); problem != "" {
		return problem
	}
	for _, fk := range t.Constraints {
		if fk.Type == "f" {
			if problem := f.planForeignKey(d, fk, digits, unique); problem != "" {
				return problem
			}
		}
	}
	f.planUnique(d, digits)
	return ""
}

func cmpOr(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

func (f *filler) expression(t *catalog.Table, c *catalog.Column) (string, bool) {
	if e, ok := f.opt.Expressions[t.String()+"."+c.Name]; ok {
		return e, true
	}
	e, ok := f.opt.Expressions[t.Schema+"."+t.Name+"."+c.Name]
	return e, ok
}

// scattered maps a row to a number from 1 to n that looks random.
func scattered(row string, salt int, n int64) string {
	return fmt.Sprintf("(1 + abs(hashint8extended(%s, %d) %% %d))", row, salt, max(n, 1))
}

func withNulls(expr string, share float64, row string, salt int) string {
	if share <= 0 {
		return expr
	}
	return fmt.Sprintf("CASE WHEN %s > %d THEN %s END", scattered(row, salt+5000, 10000), int64(math.Round(share*10000)), expr)
}

// spread is how many different values a column gets.
func spread(distinct float64, rows, size int64) int64 {
	n := rows
	switch {
	case distinct > 0:
		n = min(int64(distinct), rows)
	case distinct < 0:
		n = int64(-distinct * float64(rows))
	}
	if size > 0 {
		n = min(n, size)
	}
	return max(n, 1)
}

func (f *filler) planForeignKey(d *tableData, fk *catalog.Constraint, digits map[int]*digit, unique map[int]bool) string {
	t := d.table
	columns := t.ColumnsAt(fk.Columns)
	nullable := !slices.ContainsFunc(columns, func(c *catalog.Column) bool { return c.NotNull })
	parentTable := f.schema.ByOID(fk.RefTable)
	if parentTable == nil {
		return "the foreign key " + fk.Name + " refers to a table that cannot be read"
	}
	setNull := func() {
		for _, c := range columns {
			d.exprs[c.Num] = func(string) string { return "NULL::" + c.Type }
			delete(digits, c.Num)
		}
	}
	parent := f.data.tables[f.root(parentTable).OID]
	switch {
	case parent == nil && nullable:
		// The other table waits for this one, in a circle.
		setNull()
		return ""
	case parent == nil:
		return "the foreign key " + fk.Name + " is a part of a circle of required references"
	case parent == d:
		// Each row points to an earlier one, which gives a tree. If the reference
		// is required, a row points to itself.
		for i, c := range columns {
			ref := fk.RefColumns[i]
			d.exprs[c.Num] = func(row string) string {
				if !nullable || d.exprs[ref] == nil {
					return d.exprs[ref](row)
				}
				first := d.offset + 1
				above := fmt.Sprintf("(%d + (%s - %d) / 4)", first, row, first)
				return fmt.Sprintf("CASE WHEN %s > %d THEN %s END", row, first, d.exprs[ref](above))
			}
			delete(digits, c.Num)
		}
		return ""
	case parent.total+parent.rows == 0 && nullable:
		setNull()
		return ""
	case parent.total+parent.rows == 0:
		return "it needs rows in " + parentTable.String() + ", which has none"
	}
	size := parent.rows
	if !parent.computed {
		size = min(parent.total, 10000)
	}
	nulls := 0.0
	if nullable && !slices.ContainsFunc(fk.Columns, func(num int) bool { return unique[num] }) {
		nulls = shape(f.opt.Stats, t, columns[0]).NullFraction
	}
	use := func(number func(string) string) {
		for i, c := range columns {
			ref := fk.RefColumns[i]
			d.exprs[c.Num] = func(row string) string {
				return withNulls(f.keyOf(parent, ref, number(row)), nulls, row, columns[0].Num)
			}
		}
	}
	salt := columns[0].Num
	use(func(row string) string { return scattered(row, salt, size) })
	shared := &digit{size: size, set: use}
	for _, c := range columns {
		digits[c.Num] = shared
	}
	return ""
}

// keyOf returns the value of a column in a given row of a table.
func (f *filler) keyOf(d *tableData, column int, number string) string {
	if d.computed {
		return d.exprs[column](fmt.Sprintf("(%d + %s)", d.offset, number))
	}
	c := catalog.Quote(d.table.ColumnAt(column).Name)
	return fmt.Sprintf("(ARRAY(SELECT %s FROM %s ORDER BY tableoid, ctid LIMIT 10000))[%s]", c, d.table.SQL(), number)
}

const spareKeys = 4

// planUnique makes each unique key different in every row. If one of its columns
// can do that alone, it takes the row number. If not, the row number is written
// with one digit for each column, as with the pairs of a table that joins two
// others. That limits how many rows there can be.
func (f *filler) planUnique(d *tableData, digits map[int]*digit) {
	settled := map[*digit]bool{}
	position := func(row string) string { return fmt.Sprintf("(%s - %d)", row, d.offset) }
	var keys [][]*digit
	for _, index := range d.table.Indexes {
		// Different values are also enough for an exclusion constraint, as those of
		// ranges do not overlap.
		exclusion := slices.ContainsFunc(d.table.Constraints, func(c *catalog.Constraint) bool { return c.Type == "x" && c.Index == index.OID })
		if !index.Unique && !exclusion {
			continue
		}
		var key []*digit
		nums := index.Columns[:min(index.KeyLen, len(index.Columns))]
		for _, c := range d.table.Columns {
			in := slices.Contains(nums, c.Num)
			if !in && slices.Contains(nums, 0) {
				// The key has an expression, such as lower(email).
				in = regexp.MustCompile(`\W` + regexp.QuoteMeta(catalog.Quote(c.Name)) + `\W`).MatchString(index.Def)
			}
			if g := digits[c.Num]; in && g != nil && !slices.Contains(key, g) {
				key = append(key, g)
			}
		}
		keys = append(keys, key)
	}
	// Keys that one column can carry come first, as that column may help others.
	for _, key := range keys {
		if i := slices.IndexFunc(key, func(g *digit) bool { return g.free }); i >= 0 {
			if !slices.ContainsFunc(key, func(g *digit) bool { return settled[g] }) {
				key[i].set(func(row string) string { return row })
				settled[key[i]] = true
			}
		}
	}
	for _, key := range keys {
		if len(key) == 0 || slices.ContainsFunc(key, func(g *digit) bool { return settled[g] && g.free }) {
			continue
		}
		weight := int64(1)
		for _, g := range key {
			w := weight
			g.set(func(row string) string {
				return fmt.Sprintf("(1 + (%s - 1) / %d %% %d)", position(row), w, max(g.size, 1))
			})
			if g.size > 0 && weight < math.MaxInt64/g.size {
				weight *= g.size
			}
		}
		// A few keys stay free, so that there are rows left to insert later.
		if limit := max(weight-spareKeys, 1); limit < d.rows {
			f.note("%s has %d rows instead of %d, as a unique key allows no more.", d.table, limit, d.rows)
			d.rows = limit
		}
	}
}

func (d *tableData) columns() []*catalog.Column {
	var columns []*catalog.Column
	for _, c := range d.table.Columns {
		if d.exprs[c.Num] != nil {
			columns = append(columns, c)
		}
	}
	return columns
}

func names(columns []*catalog.Column) string {
	var list []string
	for _, c := range columns {
		list = append(list, catalog.Quote(c.Name))
	}
	return strings.Join(list, ", ")
}

func (d *tableData) values(columns []*catalog.Column, row string) string {
	var list []string
	for _, c := range columns {
		list = append(list, d.exprs[c.Num](row))
	}
	return strings.Join(list, ", ")
}

func (f *filler) insert(ctx context.Context, d *tableData) error {
	t := d.table
	var checks []string
	for _, c := range t.Constraints {
		if c.Type == "c" {
			checks = append(checks, "("+c.Expression+") IS NOT FALSE")
		}
	}
	columns := d.columns()
	candidates := func(from, to int64) string {
		s := fmt.Sprintf("SELECT %s FROM generate_series(%d::bigint, %d) AS g(i)", d.values(columns, "g.i"), from, to)
		if len(checks) > 0 {
			s = fmt.Sprintf("SELECT * FROM (%s) AS candidate(%s) WHERE %s", s, names(columns), strings.Join(checks, " AND "))
		}
		return s
	}
	first, last := d.offset+1, d.offset+d.rows
	limit := ""
	if len(checks) > 0 {
		passed, tried, err := f.tryChecks(ctx, d, columns, candidates)
		if err != nil {
			return err
		}
		if passed == 0 {
			f.note("%s was left empty: no generated row passes its checks. An expression for the column in the configuration helps. What is measured on it says little.", t)
			d.rows = 0
			return nil
		}
		if passed < tried {
			d.computed = false
			last = first + d.rows*tried/passed*5/4
			limit = fmt.Sprintf(" LIMIT %d", d.rows)
		}
	}
	r, err := f.c.Query(ctx, fmt.Sprintf("INSERT INTO %s (%s) OVERRIDING SYSTEM VALUE %s%s", t.SQL(), names(columns), candidates(first, last), limit))
	if err != nil {
		if pgwire.Code(err) == "" {
			return err
		}
		f.note("%s was left empty, as inserting rows failed: %v. An expression for the column in the configuration may help. What is measured on it says little.", t, err)
		d.rows = 0
		return nil
	}
	d.rows = r.Affected()
	d.total += d.rows
	return nil
}

// tryChecks counts how many of a sample of rows pass the checks. If none does,
// columns that may be NULL are set to that, as NULL satisfies most checks.
func (f *filler) tryChecks(ctx context.Context, d *tableData, columns []*catalog.Column, candidates func(from, to int64) string) (passed, tried int64, err error) {
	tried = min(d.rows, 1000)
	count := func() (int64, error) {
		r, err := f.c.Query(ctx, "SELECT count(*) FROM ("+candidates(d.offset+1, d.offset+tried)+") AS sample")
		if err != nil {
			if pgwire.Code(err) == "" {
				return 0, err
			}
			return 0, nil // the check may use something that cannot be computed here
		}
		return r.Rows[0].Int(0), nil
	}
	if passed, err = count(); passed > 0 || err != nil {
		return passed, tried, err
	}
	for _, check := range d.table.Constraints {
		if check.Type != "c" {
			continue
		}
		for _, c := range d.table.ColumnsAt(check.Columns) {
			if !c.NotNull && d.exprs[c.Num] != nil {
				d.exprs[c.Num] = func(string) string { return "NULL::" + c.Type }
			}
		}
	}
	passed, err = count()
	return passed, tried, err
}

var nextval = regexp.MustCompile(`nextval\('((?:[^']|'')+)'::regclass\)`)

// advanceSequences moves sequences behind the generated keys, so that an INSERT
// of the application does not collide with them.
func (f *filler) advanceSequences(ctx context.Context) error {
	for _, d := range f.data.tables {
		for _, c := range d.table.Columns {
			sequence := ""
			if m := nextval.FindStringSubmatch(c.Default); m != nil {
				sequence = "'" + m[1] + "'"
			} else if c.Identity != "" {
				sequence = fmt.Sprintf("pg_get_serial_sequence(%s, %s)", catalog.Literal(d.table.SQL()), catalog.Literal(c.Name))
			}
			if sequence == "" || !isNumber(f.types[c.TypeOID].name) {
				continue
			}
			sql := fmt.Sprintf("SELECT setval(%s, m::bigint) FROM (SELECT max(%s) FROM %s) AS top(m) WHERE m > 0", sequence, catalog.Quote(c.Name), d.table.SQL())
			if _, err := f.c.Query(ctx, sql); err != nil && pgwire.Code(err) == "" {
				return err
			}
		}
	}
	return nil
}

// Rows returns how many rows a table has, partitions included.
func (d *Data) Rows(t *catalog.Table) int64 {
	if td := d.tables[t.OID]; td != nil {
		return td.total
	}
	return 0
}

// NewRow writes an INSERT of the nth row, from 1 to 4, that is not there yet.
// With all, it fills every column. Without, it leaves out what the table can fill
// in itself, as an application would.
func (d *Data) NewRow(t *catalog.Table, all bool, nth int64) (string, bool) {
	td := d.tables[t.OID]
	if td == nil || len(td.exprs) == 0 {
		return "", false
	}
	var columns []*catalog.Column
	for _, made := range td.columns() {
		c := t.ColumnAt(made.Num) // without what the migration is going to demand
		if c == nil {
			continue
		}
		if c.Identity != "" || nextval.MatchString(c.Default) || !all && (!c.NotNull || c.Default != "") {
			continue
		}
		columns = append(columns, c)
	}
	if len(columns) == 0 {
		return "INSERT INTO " + t.SQL() + " DEFAULT VALUES", true
	}
	row := fmt.Sprintf("%d::bigint", td.offset+td.rows+nth)
	return fmt.Sprintf("INSERT INTO %s (%s) SELECT %s", t.SQL(), names(columns), td.values(columns, row)), true
}
