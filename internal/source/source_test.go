package source

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func folder(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLayouts(t *testing.T) {
	const index = "CREATE INDEX CONCURRENTLY i ON t (a)"
	tests := []struct {
		layout string
		files  map[string]string
		// each entry: name, * if in one transaction, - if it can be undone
		want []string
	}{
		{"sql", map[string]string{"9_b.sql": "b", "10_c.sql": index, "9_a.sql": "a", "9_a.down.sql": "x", "README.md": ""}, []string{"9_a*-", "9_b*", "10_c"}},
		{"golang-migrate", map[string]string{"1_a.up.sql": "a;b", "1_a.down.sql": "", "2_b.up.sql": index, "3_c.up.sql": index + ";b", "4_d.up.sql": "BEGIN;a;COMMIT"},
			[]string{"1_a*-", "2_b", "3_c*", "4_d"}},
		{"flyway", map[string]string{"V1__a.sql": "a", "V10__c.sql": "c", "V2.1__b.sql": index, "V2__b.sql": "b", "U2__b.sql": "x", "R__view.sql": "v", "notes.sql": ""},
			[]string{"V1__a*", "V2__b*-", "V2.1__b", "V10__c*", "R__view*"}},
		{"flyway", map[string]string{"V1__a.sql": "a", "V2__b.sql": "b", "B2__base.sql": "ab", "V3__c.sql": "c"}, []string{"B2__base*", "V3__c*"}},
		{"prisma", map[string]string{"2024_a/migration.sql": "a;b", "2025_b/migration.sql": "b", "2025_b/down.sql": "x", "migration_lock.toml": ""}, []string{"2024_a*", "2025_b-"}},
		{"drizzle", map[string]string{"meta/_journal.json": `{"dialect":"postgresql","entries":[{"idx":1,"tag":"0001_b"},{"idx":0,"tag":"0000_a"}]}`,
			"0000_a.sql": "a;--> statement-breakpoint\nb", "0001_b.sql": index}, []string{"0000_a*", "0001_b*"}},
		{"drizzle", map[string]string{"2025_a/migration.sql": "a", "2025_a/snapshot.json": "{}"}, []string{"2025_a*"}},
		{"goose", map[string]string{"1_a.sql": "-- +goose Up\na;\n-- +goose Down\nx;", "2_b.sql": "-- +goose NO TRANSACTION\n-- +goose Up\nb;"}, []string{"1_a*-", "2_b"}},
		{"dbmate", map[string]string{"1_a.sql": "-- migrate:up\na;\n-- migrate:down\nx;", "2_b.sql": "-- migrate:up transaction:false\nb;\n-- migrate:down\n"}, []string{"1_a*-", "2_b-"}},
	}
	for _, test := range tests {
		set, err := LoadDir(folder(t, test.files))
		if err != nil {
			t.Errorf("%s: %v", test.layout, err)
			continue
		}
		var got []string
		for _, m := range set.Migrations {
			name := m.Name
			if m.OneTransaction {
				name += "*"
			}
			if m.HasDown {
				name += "-"
			}
			got = append(got, name)
		}
		if set.Layout != test.layout || !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: got %s %q, want %q", test.layout, set.Layout, got, test.want)
		}
	}
}

func TestSectionsKeepLineNumbers(t *testing.T) {
	dir := folder(t, map[string]string{"1.sql": "-- +goose Up\n-- +goose StatementBegin\nup1;\n-- +goose StatementEnd\nup2;\n-- +goose Down\ndown1;\n"})
	m, err := LoadFile(filepath.Join(dir, "1.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Up) != 2 || m.Up[1].Text != "up2" || m.Up[1].Line != 5 || len(m.Down) != 1 || m.Down[0].Line != 7 {
		t.Errorf("got %+v", m)
	}
}

func TestLoadFileFindsTheWayBack(t *testing.T) {
	dir := folder(t, map[string]string{"1_a.up.sql": "a", "1_a.down.sql": "x", "2_b.sql": "b", "2_b.down.sql": "x", "3_c/migration.sql": "c", "3_c/down.sql": "x", "4_d.sql": "d"})
	for path, want := range map[string]string{"1_a.up.sql": "1_a true", "2_b.sql": "2_b true", "3_c/migration.sql": "3_c true", "4_d.sql": "4_d false"} {
		m, err := LoadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		if got := m.Name + map[bool]string{true: " true", false: " false"}[m.HasDown]; got != want {
			t.Errorf("%s: got %s", path, got)
		}
	}
}

func TestErrors(t *testing.T) {
	for want, files := range map[string]map[string]string{
		"contains no migrations":    {"notes.txt": ""},
		"1.sql: line 2":             {"1.sql": "a;\n'"},
		"not for PostgreSQL":        {"meta/_journal.json": `{"dialect":"sqlite"}`},
		"strange entry":             {"meta/_journal.json": `{"entries":[{"tag":"../../secret"}]}`},
		"no such file":              {"meta/_journal.json": `{"entries":[{"tag":"0000_gone"}]}`},
		"unexpected end of JSON":    {"meta/_journal.json": `{`},
		`\include is not supported`: {"1.sql": `\include x`},
	} {
		if _, err := LoadDir(folder(t, files)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %s", err, want)
		}
	}
}
