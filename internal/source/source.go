// Package source reads migrations from disk, in the layouts of common tools.
package source

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

// Migration is one step of the schema.
type Migration struct {
	Name string
	// Path is the file with the statements of Up.
	Path string
	Up   []sqltext.Statement
	// Down undoes Up. HasDown is false if there is none.
	Down    []sqltext.Statement
	HasDown bool
	// OneTransaction tells if the tool wraps Up in a transaction. If not, each
	// statement is on its own, except between a BEGIN and a COMMIT in the file.
	OneTransaction, DownOneTransaction bool
}

// Set is a folder of migrations in the order in which they run.
type Set struct {
	Layout     string
	Migrations []Migration
}

// file is a migration before it is read into statements.
type file struct {
	name     string
	up, down string // paths
}

var (
	flywayName  = regexp.MustCompile(`^([VUB])([0-9][0-9._]*)__(.*)\.sql$`)
	flywayAgain = regexp.MustCompile(`^R__(.*)\.sql$`)
	upName      = regexp.MustCompile(`^(.+)\.up\.sql$`)
	gooseMark   = regexp.MustCompile(`(?m)^\s*--\s*\+goose\s+(Up|Down|NO TRANSACTION)\b`)
	dbmateMark  = regexp.MustCompile(`(?m)^--\s*migrate:(up|down)\b(.*)$`)
	leading     = regexp.MustCompile(`^[0-9]+`)
)

// LoadDir reads a folder and finds out which tool it belongs to.
func LoadDir(dir string) (*Set, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var sqlFiles, folders []string
	for _, e := range entries {
		if e.IsDir() {
			if _, err := os.Stat(filepath.Join(dir, e.Name(), "migration.sql")); err == nil {
				folders = append(folders, e.Name())
			}
		} else if strings.HasSuffix(e.Name(), ".sql") {
			sqlFiles = append(sqlFiles, e.Name())
		}
	}
	layout, files, err := arrange(dir, sqlFiles, folders)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s contains no migrations in SQL", dir)
	}
	set := &Set{Layout: layout}
	for _, f := range files {
		m, err := load(f, &set.Layout)
		if err != nil {
			return nil, err
		}
		set.Migrations = append(set.Migrations, *m)
	}
	return set, nil
}

// LoadFile reads a single file.
func LoadFile(path string) (*Migration, error) {
	f := file{name: strings.TrimSuffix(filepath.Base(path), ".sql"), up: path}
	if f.name == "migration" { // Prisma and Drizzle name the folder
		f.name = filepath.Base(filepath.Dir(path))
	}
	layout := "sql"
	if down := strings.TrimSuffix(path, ".up.sql") + ".down.sql"; strings.HasSuffix(path, ".up.sql") {
		layout, f.name = "golang-migrate", strings.TrimSuffix(f.name, ".up")
		if exists(down) {
			f.down = down
		}
	} else if down := strings.TrimSuffix(path, ".sql") + ".down.sql"; exists(down) {
		f.down = down
	} else if down := filepath.Join(filepath.Dir(path), "down.sql"); filepath.Base(path) == "migration.sql" && exists(down) {
		f.down = down
	}
	return load(f, &layout)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func arrange(dir string, sqlFiles, folders []string) (string, []file, error) {
	path := func(parts ...string) string { return filepath.Join(append([]string{dir}, parts...)...) }
	journal, err := os.ReadFile(path("meta", "_journal.json"))
	switch {
	case err == nil:
		files, err := drizzle(dir, journal)
		return "drizzle", files, err
	case !errors.Is(err, fs.ErrNotExist):
		return "", nil, err
	case len(folders) > 0 && len(sqlFiles) == 0:
		layout := "prisma"
		var files []file
		for _, name := range folders {
			f := file{name: name, up: path(name, "migration.sql")}
			if exists(path(name, "down.sql")) {
				f.down = path(name, "down.sql")
			}
			if exists(path(name, "snapshot.json")) {
				layout = "drizzle"
			}
			files = append(files, f)
		}
		return layout, files, nil
	case slices.ContainsFunc(sqlFiles, func(n string) bool { return flywayName.MatchString(n) }):
		return "flyway", flyway(dir, sqlFiles), nil
	}
	layout := "sql"
	var files []file
	for _, name := range sqlFiles {
		if strings.HasSuffix(name, ".down.sql") {
			continue
		}
		f := file{name: strings.TrimSuffix(name, ".sql"), up: path(name)}
		if m := upName.FindStringSubmatch(name); m != nil {
			layout, f.name = "golang-migrate", m[1]
		}
		if down := path(f.name + ".down.sql"); exists(down) {
			f.down = down
		}
		files = append(files, f)
	}
	// 10_x comes after 9_x, whatever the alphabet says.
	slices.SortStableFunc(files, func(a, b file) int {
		return cmp.Or(compareVersions(leading.FindString(a.name), leading.FindString(b.name)), strings.Compare(a.name, b.name))
	})
	return layout, files, nil
}

func drizzle(dir string, journal []byte) ([]file, error) {
	var content struct {
		Dialect string
		Entries []struct {
			Idx int
			Tag string
		}
	}
	if err := json.Unmarshal(journal, &content); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, "meta", "_journal.json"), err)
	}
	if content.Dialect != "" && content.Dialect != "postgresql" && content.Dialect != "pg" {
		return nil, fmt.Errorf("these Drizzle migrations are for %s, not for PostgreSQL", content.Dialect)
	}
	slices.SortStableFunc(content.Entries, func(a, b struct {
		Idx int
		Tag string
	}) int {
		return cmp.Compare(a.Idx, b.Idx)
	})
	var files []file
	for _, e := range content.Entries {
		if e.Tag != filepath.Base(e.Tag) {
			return nil, fmt.Errorf("the journal of Drizzle has a strange entry: %q", e.Tag)
		}
		files = append(files, file{name: e.Tag, up: filepath.Join(dir, e.Tag+".sql")})
	}
	return files, nil
}

// flyway sorts by version, starts at the newest baseline, and puts repeatable
// migrations last.
func flyway(dir string, names []string) []file {
	type versioned struct {
		file
		version string
	}
	var ups []versioned
	var again []file
	downs := map[string]string{}
	baseline := ""
	for _, name := range names {
		path := filepath.Join(dir, name)
		if m := flywayAgain.FindStringSubmatch(name); m != nil {
			again = append(again, file{name: strings.TrimSuffix(name, ".sql"), up: path})
			continue
		}
		m := flywayName.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		version := strings.ReplaceAll(m[2], "_", ".")
		switch m[1] {
		case "U":
			downs[version] = path
			continue
		case "B":
			if baseline == "" || compareVersions(version, baseline) > 0 {
				baseline = version
			}
		}
		ups = append(ups, versioned{file{name: strings.TrimSuffix(name, ".sql"), up: path}, version})
	}
	slices.SortStableFunc(ups, func(a, b versioned) int { return compareVersions(a.version, b.version) })
	var files []file
	for _, v := range ups {
		isBaseline := strings.HasPrefix(v.name, "B")
		if baseline != "" {
			order := compareVersions(v.version, baseline)
			if order < 0 || (order == 0) != isBaseline {
				continue
			}
		}
		v.down = downs[v.version]
		files = append(files, v.file)
	}
	return append(files, again...)
}

// compareVersions compares numbers with dots, of any length.
func compareVersions(a, b string) int {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(x), len(y)) {
		part := func(list []string) string {
			if i < len(list) {
				return strings.TrimLeft(list[i], "0")
			}
			return ""
		}
		p, q := part(x), part(y)
		if order := cmp.Or(cmp.Compare(len(p), len(q)), strings.Compare(p, q)); order != 0 {
			return order
		}
	}
	return 0
}

// load reads the statements and decides how the tool would run them.
func load(f file, layout *string) (*Migration, error) {
	text, err := read(f.up)
	if err != nil {
		return nil, err
	}
	m := &Migration{Name: f.name, Path: f.up}
	upText, downText := text, ""
	wrapped := true
	if f.down != "" {
		if downText, err = read(f.down); err != nil {
			return nil, err
		}
		m.HasDown = true
	}
	switch {
	case gooseMark.MatchString(text):
		*layout = "goose"
		upText, downText, m.HasDown = sections(text, gooseMark, "Up", "Down")
		wrapped = !strings.Contains(text, "+goose NO TRANSACTION")
	case dbmateMark.MatchString(text):
		*layout = "dbmate"
		upText, downText, m.HasDown = sections(text, dbmateMark, "up", "down")
		wrapped = !strings.Contains(dbmateMark.FindString(text), "transaction:false")
	}
	if m.Up, err = split(f.up, upText); err != nil {
		return nil, err
	}
	m.OneTransaction = wrapped && oneTransaction(*layout, m.Up)
	if m.HasDown {
		path := f.down
		if path == "" {
			path = f.up
		}
		if m.Down, err = split(path, downText); err != nil {
			return nil, err
		}
		m.DownOneTransaction = wrapped && oneTransaction(*layout, m.Down)
	}
	return m, nil
}

func split(path, text string) ([]sqltext.Statement, error) {
	statements, err := sqltext.Split(text)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return statements, nil
}

func read(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimPrefix(string(data), "\ufeff"), err
}

// oneTransaction tells if a tool runs these statements in one transaction.
//
// golang-migrate, Prisma and Drizzle always do: the first two send the file as
// one text, which the server treats that way. So with them, CREATE INDEX
// CONCURRENTLY next to another statement fails, and Drydock shows that it does.
// The others notice such statements, or are told to by hand.
func oneTransaction(layout string, statements []sqltext.Statement) bool {
	outside := false
	for _, s := range statements {
		if sqltext.TransactionControl(s.Text) == sqltext.Begins {
			return false // the file knows best
		}
		outside = outside || sqltext.OutsideTransaction(s.Text)
	}
	switch layout {
	case "golang-migrate", "prisma":
		return len(statements) > 1
	case "drizzle", "goose", "dbmate":
		return true
	}
	return !outside
}

// sections cuts a file with both directions in it. What belongs to the other
// direction is blanked, so that line numbers stay right.
func sections(text string, mark *regexp.Regexp, up, down string) (upText, downText string, hasDown bool) {
	blank := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r == '\n' {
				return r
			}
			return ' '
		}, s)
	}
	var ups, downs strings.Builder
	pos, current := 0, ""
	add := func(end int) {
		part := text[pos:end]
		if current == up {
			ups.WriteString(part)
		} else {
			ups.WriteString(blank(part))
		}
		if current == down {
			downs.WriteString(part)
		} else {
			downs.WriteString(blank(part))
		}
		pos = end
	}
	for _, m := range mark.FindAllStringSubmatchIndex(text, -1) {
		name := text[m[2]:m[3]]
		if name != up && name != down {
			continue
		}
		add(m[0])
		current = name
		hasDown = hasDown || name == down
	}
	add(len(text))
	return ups.String(), downs.String(), hasDown
}
