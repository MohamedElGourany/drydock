package sqltext

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/MohamedElGourany/drydock/internal/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestSplit(t *testing.T) {
	tests := []struct {
		name, src string
		want      []string
	}{
		{"nothing", " ;; -- only a comment\n;/* and ; another */", nil},
		{"no semicolon at the end", "a; b", []string{"a", "b"}},
		{"strings", `SELECT 'a;b', 'it''s;', "x;""y"; b`, []string{`SELECT 'a;b', 'it''s;', "x;""y"`, "b"}},
		{"a backslash is an ordinary character", `SELECT 'a\'; b`, []string{`SELECT 'a\'`, "b"}},
		{"but not in an E string", `SELECT E'a\';'; b`, []string{`SELECT E'a\';'`, "b"}},
		{"an E string goes on in the next line", "SELECT E'a' -- c\n '\\';'; b", []string{"SELECT E'a' -- c\n '\\';'", "b"}},
		{"unicode strings have no backslash escapes", `SELECT U&'\0441;\'; b`, []string{`SELECT U&'\0441;\'`, "b"}},
		{"a name that ends in e", `SELECT date'a\'; b`, []string{`SELECT date'a\'`, "b"}},
		{"dollar quotes", "DO $$ a; $x$ b; $$; c", []string{"DO $$ a; $x$ b; $$", "c"}},
		{"dollar quotes with a tag", "DO $x$ $$ ; $y$ ; $x$; c", []string{"DO $x$ $$ ; $y$ ; $x$", "c"}},
		{"a dollar inside a name", "SELECT a$b$; c$b$", []string{"SELECT a$b$", "c$b$"}},
		{"parameters are not quotes", "SELECT $1$$;$$; b", []string{"SELECT $1$$;$$", "b"}},
		{"comments nest", "a /* ; /* ; */ ; */ b; c", []string{"a /* ; /* ; */ ; */ b", "c"}},
		{"a comment right behind an operator", "SELECT 1+--;\n2; b", []string{"SELECT 1+--;\n2", "b"}},
		{"rules have semicolons in parentheses", "CREATE RULE r AS ON INSERT TO t DO (a; b); c", []string{"CREATE RULE r AS ON INSERT TO t DO (a; b)", "c"}},
		{"a function with a body",
			"CREATE OR REPLACE FUNCTION f() RETURNS int BEGIN ATOMIC SELECT CASE WHEN a THEN 1 END; SELECT 2; END; b",
			[]string{"CREATE OR REPLACE FUNCTION f() RETURNS int BEGIN ATOMIC SELECT CASE WHEN a THEN 1 END; SELECT 2; END", "b"}},
		{"BEGIN is not always a body", "BEGIN; a; END; b", []string{"BEGIN", "a", "END", "b"}},
		{"a table called function", "CREATE TABLE function (a int); BEGIN; b; END", []string{"CREATE TABLE function (a int)", "BEGIN", "b", "END"}},
		{"what pg_dump adds", "\\restrict abc\na;\n\\unrestrict abc\n", []string{"a"}},
	}
	for _, test := range tests {
		statements, err := Split(test.src)
		if err != nil {
			t.Errorf("%s: %v", test.name, err)
			continue
		}
		var got []string
		for _, s := range statements {
			got = append(got, s.Text)
			if test.src[s.Offset:s.Offset+len(s.Text)] != s.Text {
				t.Errorf("%s: the offset of %q is wrong", test.name, s.Text)
			}
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s:\ngot  %q\nwant %q", test.name, got, test.want)
		}
	}
}

func TestSplitErrors(t *testing.T) {
	for src, want := range map[string]string{
		"a;\nSELECT 'x":  "line 2: this string never ends",
		"/* /* */":       "line 1: this comment never ends",
		"\n\nDO $a$ $b$": "line 3: this string never ends",
		`SELECT "a`:      "line 1: this quoted name never ends",
		"a;\n\\i other":  `line 2: the psql command \i is not supported, only SQL`,
	} {
		if _, err := Split(src); err == nil || err.Error() != want {
			t.Errorf("%q: got %v, want %s", src, err, want)
		}
	}
}

func TestSplitCopyData(t *testing.T) {
	statements, err := Split("a;\nCOPY t (x) FROM stdin;\n1;'\n2\n\\.\n\nb;")
	if err != nil || len(statements) != 3 {
		t.Fatalf("got %v, %v", statements, err)
	}
	if statements[1].Data == nil || *statements[1].Data != "1;'\n2\n" {
		t.Errorf("got %v", statements[1].Data)
	}
	if statements[2].Text != "b" || statements[2].Line != 7 || statements[2].Data != nil {
		t.Errorf("got %+v", statements[2])
	}
}

func TestCompact(t *testing.T) {
	got := Compact("ALTER  TABLE t -- why\n\tADD c text /* or */ DEFAULT 'a  b'")
	if want := "ALTER TABLE t ADD c text DEFAULT 'a  b'"; got != want {
		t.Errorf("got %q", got)
	}
}

func TestClassify(t *testing.T) {
	for text, want := range map[string]bool{
		"CREATE INDEX CONCURRENTLY i ON t (a)":              true,
		"create /* x */ unique index concurrently on t (a)": true,
		"CREATE INDEX concurrently_ish ON t (a)":            false,
		`CREATE INDEX "CONCURRENTLY" ON t (a)`:              false,
		"REINDEX (VERBOSE) TABLE CONCURRENTLY t":            true,
		"REINDEX TABLE t":                                   false,
		"ALTER TABLE p DETACH PARTITION c CONCURRENTLY":     true,
		"ALTER TABLE p DETACH PARTITION c":                  false,
		"VACUUM t":                                          true,
		"CLUSTER t USING i":                                 false,
		"ALTER TYPE e ADD VALUE 'x'":                        false,
	} {
		if OutsideTransaction(text) != want {
			t.Errorf("%s: want %v", text, want)
		}
	}
	for text, want := range map[string]Transaction{
		"BEGIN ISOLATION LEVEL SERIALIZABLE": Begins, "start transaction": Begins, "COMMIT": Ends, "END": Ends,
		"ROLLBACK": Ends, "ROLLBACK TO a": Inside, "ROLLBACK WORK TO SAVEPOINT a": Inside, "SELECT 1": NoControl,
	} {
		if got := TransactionControl(text); got != want {
			t.Errorf("%s: got %v", text, got)
		}
	}
	for text, refused := range map[string]bool{
		"ALTER SYSTEM SET a = 1": true, "COPY t TO PROGRAM 'rm -rf /'": true, "COPY t FROM STDIN": false, "COPY t TO STDOUT": false,
		"COPY t FROM '/etc/passwd'": true, "CREATE USER MAPPING FOR a SERVER b": false, "CREATE USER a": true, "CREATE TABLE t ()": false,
	} {
		if got := BeyondDatabase(text) != ""; got != refused {
			t.Errorf("%s: refused %v", text, got)
		}
	}
}

func FuzzSplit(f *testing.F) {
	for _, seed := range []string{
		"SELECT 'a''b', E'\\'', $$x$$, $a$b$a$, \"q\"; -- c\n/* /* */ */ SELECT $1",
		"CREATE FUNCTION f() BEGIN ATOMIC SELECT CASE 1 END; END; COPY t FROM STDIN;\n1\n\\.\n", "1..2 1e-5 0x1F .5 a$b", "U&'a' u&\"b\" b'1'",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		tokens, err := Tokens(src)
		pos := 0
		for _, token := range tokens {
			if token.Start != pos || token.End <= pos {
				t.Fatalf("a gap or an empty token at %d", pos)
			}
			pos = token.End
		}
		if err == nil && pos != len(src) {
			t.Fatal("the tokens do not cover the text")
		}
		statements, err := Split(src)
		if err != nil {
			return
		}
		end := 0
		for _, s := range statements {
			if s.Offset < end || s.Text == "" || src[s.Offset:s.Offset+len(s.Text)] != s.Text {
				t.Fatalf("a statement in the wrong place: %+v", s)
			}
			end = s.Offset + len(s.Text)
			// A statement on its own is still the same single statement.
			again, err := Split(s.Text)
			if err != nil || len(again) != 1 || again[0].Text != s.Text {
				t.Fatalf("%q splits again into %+v, %v", s.Text, again, err)
			}
		}
	})
}

// The server is asked whether it sees the same boundaries. Each statement selects
// a random mixture of awkward literals, comments and operators. All of them are
// sent as one text, so a boundary in the wrong place changes the number of results.
func TestSplitAgreesWithTheServer(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, ""))
	ctx := pgtest.Context(t)
	pieces := []string{
		`'a;b'`, `'it''s;'`, `E'\';'`, `E'\\'`, `'\'`, "E'a'\n';\\''", "'a'\n';'", `U&'\0441;'`, `B'01'`, `X'1F'`, `$$;$$`, `$a$;$$;$a$`, `$é$;$é$`,
		`1.5e-3`, `.5`, `0::int`, `1 -- ;` + "\n", `/* ; /* ' */ " */ 2`, `(SELECT 1 AS "a;""b")`, `3-/*;*/-4`, `5 --'` + "\n" + `+6`, `date'2024-01-01'`,
		`(CASE WHEN true THEN 1 END)`, `'x' AS a$b$c`, `N'é;'`,
	}
	random := rand.New(rand.NewPCG(1, 2))
	for range 300 {
		var want []string
		for range 1 + random.IntN(4) {
			var fields []string
			for range 1 + random.IntN(4) {
				fields = append(fields, pieces[random.IntN(len(pieces))])
			}
			want = append(want, "SELECT "+strings.Join(fields, ", "))
		}
		src := strings.Join(want, ";") + "\n;"
		results, err := c.Exec(ctx, src)
		if err != nil {
			t.Fatalf("%v\nin %s", err, src)
		}
		statements, err := Split(src)
		if err != nil {
			t.Fatalf("%v\nin %s", err, src)
		}
		if len(statements) != len(results) || len(results) != len(want) {
			t.Fatalf("%d statements, but the server sees %d in %s", len(statements), len(results), src)
		}
		for i, s := range statements {
			alone, err := c.Exec(ctx, s.Text)
			if err != nil || len(alone) != 1 || fmt.Sprint(alone[0].Rows) != fmt.Sprint(results[i].Rows) {
				t.Fatalf("statement %d of %s gives another result alone: %v", i, src, err)
			}
			compact, err := c.Exec(ctx, Compact(s.Text))
			if strings.Contains(s.Text, "'\n'") {
				continue // on one line these are two strings, which is an error
			}
			if err != nil || fmt.Sprint(compact[0].Rows) != fmt.Sprint(results[i].Rows) {
				t.Fatalf("%q means something else when compact: %v", s.Text, err)
			}
		}
	}
}
