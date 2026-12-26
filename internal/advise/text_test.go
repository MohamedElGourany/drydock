package advise

import (
	"strings"
	"testing"
)

func TestRename(t *testing.T) {
	for src, want := range map[string]string{
		"(total > 5)":                            "(x > 5)",
		`("total" > 5 AND name = 'total')`:       `(x > 5 AND name = 'total')`,
		"total(total) + t.total":                 "total(x) + t.total",
		"(totals > 0) /* total */ AND TOTAL = 1": "(totals > 0) /* total */ AND x = 1",
	} {
		if got := rename(src, "total", "x"); got != want {
			t.Errorf("%s: got %s, want %s", src, got, want)
		}
	}
}

func TestConcurrently(t *testing.T) {
	for _, test := range []struct{ def, from, to, want string }{
		{"CREATE INDEX i ON public.t USING btree (a)", "", "", "CREATE INDEX CONCURRENTLY new ON public.t USING btree (a)"},
		{`CREATE UNIQUE INDEX "index" ON public."on" USING gin (lower(a), b) WHERE (a > 0)`, "a", "A 2", `CREATE UNIQUE INDEX CONCURRENTLY new ON public."on" USING gin (lower("A 2"), b) WHERE ("A 2" > 0)`},
		{"CREATE INDEX i ON public.a USING btree (a)", "a", "b", "CREATE INDEX CONCURRENTLY new ON public.a USING btree (b)"},
	} {
		if got := concurrently(test.def, "new", test.from, test.to); got != test.want {
			t.Errorf("got  %s\nwant %s", got, test.want)
		}
	}
}

func TestUsing(t *testing.T) {
	for statement, want := range map[string]string{
		"ALTER TABLE t ALTER a TYPE int":                                        "",
		"ALTER TABLE t ALTER a TYPE int USING coalesce(a, '0')::int, ADD b int": "coalesce(a, '0')::int",
		"ALTER TABLE t ALTER a TYPE int USING (a::int) -- using b":              "(a::int) -- using b",
	} {
		if got, ok := using(statement); got != want || !ok {
			t.Errorf("%s: got %q", statement, got)
		}
	}
	if _, ok := using("ALTER TABLE t ALTER a TYPE int USING a::int, ALTER b TYPE int USING b::int"); ok {
		t.Error("two expressions were taken for one")
	}
}

func TestClauses(t *testing.T) {
	for statement, want := range map[string]string{
		"UPDATE t SET a = (SELECT 1 FROM u WHERE x) WHERE b = 'where'": "UPDATE t SET a = (SELECT 1 FROM u WHERE x)|b = 'where'",
		"UPDATE t SET a = 1":                       "UPDATE t SET a = 1|",
		"delete from t where a in (select 1)":      "delete from t|a in (select 1)",
		"UPDATE t SET a = u.a FROM u WHERE true":   "",
		"DELETE FROM t USING u WHERE true":         "",
		"UPDATE t SET a = 1 RETURNING a":           "",
		"WITH x AS (SELECT 1) UPDATE t SET a = 1":  "",
		"INSERT INTO t SELECT * FROM u WHERE true": "",
	} {
		got := ""
		if head, where, ok := clauses(statement); ok {
			got = head + "|" + where
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", statement, got, want)
		}
	}
}

func TestDerivedNamesFit(t *testing.T) {
	long := strings.Repeat("ä", 31) // 62 bytes
	if got := derived(long, "_new"); len(got) > maxName || !strings.HasSuffix(got, "ä_new") {
		t.Errorf("got %q with %d bytes", got, len(got))
	}
	if got := dollarQuote("a $$ b $x$ c"); !strings.HasPrefix(got, "$xx$") || !strings.HasSuffix(got, "$xx$") {
		t.Errorf("got %s", got)
	}
}
