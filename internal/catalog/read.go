package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

// Objects of the system and of extensions are not part of the schema.
const (
	ownSchemas  = `n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'`
	noExtension = `NOT EXISTS (SELECT FROM pg_depend e WHERE e.classid = '%s'::regclass AND e.objid = %s.oid AND e.deptype = 'e')`
)

func own(class, alias string) string {
	return ownSchemas + " AND " + fmt.Sprintf(noExtension, class, alias)
}

// Read takes a snapshot of the schema. If the session is in a transaction, the
// snapshot includes what the transaction has done so far.
//
// An empty search_path makes the server write every name with its schema.
func Read(ctx context.Context, c *pgwire.Conn) (*Schema, error) {
	r, err := c.Query(ctx, "SELECT current_setting('search_path')")
	if err != nil {
		return nil, err
	}
	path := r.Rows[0].String(0)
	// Inside a transaction, the setting is local, so that a SET LOCAL of the
	// migration does not outlive the transaction because of us.
	set := fmt.Sprintf("SELECT set_config('search_path', $1, %v)", c.InTransaction())
	if _, err := c.Query(ctx, set, ""); err != nil {
		return nil, err
	}
	s, err := read(ctx, c)
	if _, resetErr := c.Query(ctx, set, path); err == nil {
		err = resetErr
	}
	return s, err
}

func read(ctx context.Context, c *pgwire.Conn) (*Schema, error) {
	s := &Schema{byOID: map[uint32]*Table{}}
	each := func(sql string, visit func(pgwire.Row)) error {
		r, err := c.Query(ctx, sql)
		if err != nil {
			return fmt.Errorf("cannot read the schema: %w", err)
		}
		for _, row := range r.Rows {
			visit(row)
		}
		return nil
	}
	table := func(row pgwire.Row, i int) *Table { return s.byOID[uint32(row.Int(i))] }
	steps := []struct {
		sql   string
		visit func(pgwire.Row)
	}{
		{`SELECT c.oid, n.nspname, c.relname, c.relkind, pg_get_userbyid(c.relowner),
			CASE c.relpersistence WHEN 'u' THEN ' UNLOGGED' ELSE '' END
			|| CASE WHEN c.relrowsecurity THEN ' ROW LEVEL SECURITY' ELSE '' END
			|| CASE WHEN c.relforcerowsecurity THEN ' FORCED' ELSE '' END
			|| CASE WHEN c.relreplident <> 'd' THEN ' REPLICA IDENTITY ' || c.relreplident::text ELSE '' END
			|| coalesce(' WITH (' || array_to_string(c.reloptions, ', ') || ')', '')
			|| coalesce(' TABLESPACE ' || s.spcname, '')
			|| coalesce(' GRANTS ' || (SELECT string_agg(a::text, ',' ORDER BY a::text) FROM unnest(c.relacl) a), '')
			|| coalesce(' COMMENT ' || quote_literal(obj_description(c.oid, 'pg_class')), '')
			|| CASE WHEN c.relkind = 'm' THEN ' AS ' || pg_get_viewdef(c.oid) ELSE '' END,
			CASE WHEN c.relispartition THEN i.inhparent END, pg_get_expr(c.relpartbound, c.oid),
			CASE WHEN c.relkind = 'p' THEN pg_get_partkeydef(c.oid) END,
			pg_relation_filenode(c.oid), pg_table_size(c.oid), CASE WHEN c.relispartition THEN pg_get_partition_constraintdef(c.oid) END
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			LEFT JOIN pg_inherits i ON i.inhrelid = c.oid AND c.relispartition
			LEFT JOIN pg_tablespace s ON s.oid = c.reltablespace
			WHERE c.relkind IN ('r', 'p', 'm', 'f') AND ` + own("pg_class", "c") + ` ORDER BY n.nspname, c.relname`,
			func(row pgwire.Row) {
				t := &Table{OID: uint32(row.Int(0)), Schema: row.String(1), Name: row.String(2), Kind: row.String(3), Owner: row.String(4),
					Extra: row.String(5), Parent: uint32(row.Int(6)), Bound: row.String(7), PartitionKey: row.String(8),
					File: uint32(row.Int(9)), Bytes: row.Int(10), Belongs: row.String(11)}
				s.Tables = append(s.Tables, t)
				s.byOID[t.OID] = t
			}},
		{`SELECT a.attrelid, a.attnum, a.attname, format_type(a.atttypid, a.atttypmod), a.atttypid, a.attnotnull,
			pg_get_expr(d.adbin, d.adrelid), a.attgenerated, a.attidentity,
			CASE WHEN a.attcollation <> t.typcollation THEN ' COLLATE ' || a.attcollation::regcollation ELSE '' END
			|| CASE WHEN a.attstorage <> t.typstorage THEN ' STORAGE ' || a.attstorage::text ELSE '' END
			|| coalesce(' COMPRESSION ' || nullif(a.attcompression::text, ''), '')
			|| CASE WHEN a.attstattarget >= 0 THEN ' STATISTICS ' || a.attstattarget ELSE '' END
			|| coalesce(' GRANTS ' || a.attacl::text, '')
			|| coalesce(' COMMENT ' || quote_literal(col_description(a.attrelid, a.attnum)), '')
			FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_type t ON t.oid = a.atttypid LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
			WHERE a.attnum > 0 AND NOT a.attisdropped AND c.relkind IN ('r', 'p', 'm', 'f') AND ` + own("pg_class", "c") + `
			ORDER BY a.attrelid, a.attnum`,
			func(row pgwire.Row) {
				if t := table(row, 0); t != nil {
					t.Columns = append(t.Columns, &Column{Num: int(row.Int(1)), Name: row.String(2), Type: row.String(3), TypeOID: uint32(row.Int(4)),
						NotNull: row.Bool(5), Default: row.String(6), Generated: row.String(7), Identity: row.String(8), Extra: row.String(9)})
				}
			}},
		// NOT NULL is a property of the column here, also in version 18, which
		// lists it as a constraint of type n.
		{`SELECT o.conrelid, o.oid, o.conname, o.contype, pg_get_constraintdef(o.oid), pg_get_expr(o.conbin, o.conrelid), o.convalidated,
			o.coninhcount > 0, o.conkey::text[], o.conindid, o.confrelid, o.confkey::text[], o.condeferrable
			FROM pg_constraint o JOIN pg_class c ON c.oid = o.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE o.contype IN ('c', 'f', 'p', 'u', 'x') AND ` + own("pg_class", "c") + ` ORDER BY o.conrelid, o.conname`,
			func(row pgwire.Row) {
				if t := table(row, 0); t != nil {
					t.Constraints = append(t.Constraints, &Constraint{OID: uint32(row.Int(1)), Name: row.String(2), Type: row.String(3), Def: row.String(4),
						Expression: row.String(5), Validated: row.Bool(6), Inherited: row.Bool(7), Columns: numbers(row.Strings(8)), Index: uint32(row.Int(9)),
						RefTable: uint32(row.Int(10)), RefColumns: numbers(row.Strings(11)), Deferrable: row.Bool(12)})
				}
			}},
		{`SELECT x.indrelid, x.indexrelid, i.relname, pg_get_indexdef(x.indexrelid), x.indisunique, x.indisprimary, x.indisvalid,
			string_to_array(x.indkey::text, ' '), x.indnkeyatts, x.indpred IS NOT NULL, coalesce(h.inhparent, 0), pg_relation_filenode(i.oid)
			FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class c ON c.oid = x.indrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace LEFT JOIN pg_inherits h ON h.inhrelid = i.oid
			WHERE c.relkind IN ('r', 'p', 'm') AND ` + own("pg_class", "c") + ` ORDER BY x.indrelid, i.relname`,
			func(row pgwire.Row) {
				if t := table(row, 0); t != nil {
					t.Indexes = append(t.Indexes, &Index{OID: uint32(row.Int(1)), Name: row.String(2), Def: row.String(3), Unique: row.Bool(4), Primary: row.Bool(5),
						Valid: row.Bool(6), Columns: numbers(row.Strings(7)), KeyLen: int(row.Int(8)), Partial: row.Bool(9), Parent: uint32(row.Int(10)), File: uint32(row.Int(11))})
				}
			}},
		{others, func(row pgwire.Row) {
			s.Others = append(s.Others, Object{Kind: row.String(0), Name: strings.TrimPrefix(row.String(1), "public."), Def: row.String(2)})
		}},
	}
	for _, step := range steps {
		if err := each(step.sql, step.visit); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// others are compared as text. Internal triggers belong to foreign keys, and
// rules named _RETURN to views.
var others = `
	SELECT 'schema', n.nspname, 'OWNER ' || pg_get_userbyid(n.nspowner) || coalesce(' GRANTS ' || n.nspacl::text, '')
	FROM pg_namespace n WHERE n.nspname <> 'public' AND ` + own("pg_namespace", "n") + `
	UNION ALL SELECT 'extension', x.extname, 'VERSION ' || x.extversion FROM pg_extension x WHERE x.extname <> 'plpgsql'
	UNION ALL SELECT 'view', c.oid::regclass::text, pg_get_viewdef(c.oid) || ' OWNER ' || pg_get_userbyid(c.relowner)
		|| coalesce(' WITH ' || c.reloptions::text, '') || coalesce(' GRANTS ' || c.relacl::text, '')
	FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'v' AND ` + own("pg_class", "c") + `
	UNION ALL SELECT 'sequence', c.oid::regclass::text, format('%s START %s INCREMENT %s RANGE %s TO %s CACHE %s%s',
		q.seqtypid::regtype, q.seqstart, q.seqincrement, q.seqmin, q.seqmax, q.seqcache, CASE WHEN q.seqcycle THEN ' CYCLE' ELSE '' END)
		|| coalesce((SELECT ' OWNED BY ' || d.refobjid::regclass || '.' || a.attname FROM pg_depend d
			JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
			WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a', 'i')), '')
	FROM pg_sequence q JOIN pg_class c ON c.oid = q.seqrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE ` + own("pg_class", "c") + `
	UNION ALL SELECT CASE p.prokind WHEN 'p' THEN 'procedure' WHEN 'a' THEN 'aggregate' ELSE 'function' END, p.oid::regprocedure::text,
		CASE WHEN p.prokind = 'a' THEN 'AGGREGATE' ELSE pg_get_functiondef(p.oid) END || coalesce(' GRANTS ' || p.proacl::text, '')
	FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE ` + own("pg_proc", "p") + `
	UNION ALL SELECT 'trigger', t.tgrelid::regclass || '.' || t.tgname, pg_get_triggerdef(t.oid) || CASE t.tgenabled WHEN 'O' THEN '' ELSE ' ENABLED ' || t.tgenabled::text END
	FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE NOT t.tgisinternal AND ` + own("pg_class", "c") + `
	UNION ALL SELECT 'rule', r.ev_class::regclass || '.' || r.rulename, pg_get_ruledef(r.oid)
	FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class JOIN pg_namespace n ON n.oid = c.relnamespace WHERE r.rulename <> '_RETURN' AND ` + own("pg_class", "c") + `
	UNION ALL SELECT 'policy', p.polrelid::regclass || '.' || p.polname, format('%s FOR %s TO %s USING %s CHECK %s', CASE WHEN p.polpermissive THEN 'PERMISSIVE' ELSE 'RESTRICTIVE' END,
		p.polcmd, p.polroles::regrole[], coalesce(pg_get_expr(p.polqual, p.polrelid), '-'), coalesce(pg_get_expr(p.polwithcheck, p.polrelid), '-'))
	FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE ` + own("pg_class", "c") + `
	UNION ALL SELECT 'type', t.oid::regtype::text, CASE t.typtype
		WHEN 'e' THEN 'ENUM ' || (SELECT string_agg(quote_literal(e.enumlabel), ', ' ORDER BY e.enumsortorder) FROM pg_enum e WHERE e.enumtypid = t.oid)
		WHEN 'c' THEN 'COMPOSITE ' || (SELECT string_agg(a.attname || ' ' || format_type(a.atttypid, a.atttypmod), ', ' ORDER BY a.attnum) FROM pg_attribute a WHERE a.attrelid = t.typrelid AND a.attnum > 0 AND NOT a.attisdropped)
		WHEN 'd' THEN 'DOMAIN ' || format_type(t.typbasetype, t.typtypmod) || CASE WHEN t.typnotnull THEN ' NOT NULL' ELSE '' END || coalesce(' DEFAULT ' || t.typdefault, '')
			|| coalesce((SELECT string_agg(' ' || o.conname || ' ' || pg_get_constraintdef(o.oid), '' ORDER BY o.conname) FROM pg_constraint o WHERE o.contypid = t.oid AND o.contype = 'c'), '')
		ELSE 'RANGE' END || ' OWNER ' || pg_get_userbyid(t.typowner)
	FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace LEFT JOIN pg_class c ON c.oid = t.typrelid
	WHERE (t.typtype IN ('e', 'd', 'r') OR t.typtype = 'c' AND c.relkind = 'c') AND ` + own("pg_type", "t") + `
	UNION ALL SELECT 'statistics', s.stxnamespace::regnamespace || '.' || s.stxname, pg_get_statisticsobjdef(s.oid)
	FROM pg_statistic_ext s JOIN pg_namespace n ON n.oid = s.stxnamespace WHERE ` + own("pg_statistic_ext", "s") + `
	UNION ALL SELECT 'publication', p.pubname, format('%s %s %s %s %s ', p.puballtables, p.pubinsert, p.pubupdate, p.pubdelete, p.pubtruncate)
		|| coalesce((SELECT string_agg(r.prrelid::regclass::text, ', ' ORDER BY r.prrelid::regclass::text) FROM pg_publication_rel r WHERE r.prpubid = p.oid), '')
	FROM pg_publication p
	ORDER BY 1, 2`

func numbers(list []string) []int {
	out := make([]int, len(list))
	for i, s := range list {
		fmt.Sscan(s, &out[i])
	}
	return out
}
