package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MohamedElGourany/drydock/internal/check"
	"github.com/MohamedElGourany/drydock/internal/config"
	"github.com/MohamedElGourany/drydock/internal/report"
	"github.com/MohamedElGourany/drydock/internal/source"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
	"github.com/MohamedElGourany/drydock/internal/stats"
)

type outputFlags struct {
	json, markdown, sarif, html, writeSafe string
}

func (o *outputFlags) register(flags *flag.FlagSet) {
	flags.StringVar(&o.json, "json", "", "write everything to this file as JSON, or to the terminal with -")
	flags.StringVar(&o.markdown, "markdown", "", "write a summary for a pull request to this file")
	flags.StringVar(&o.sarif, "sarif", "", "write the findings to this file as SARIF")
	flags.StringVar(&o.html, "html", "", "write a page with timelines to this file")
	flags.StringVar(&o.writeSafe, "write-safe", "", "write the safer versions as SQL files to this folder")
}

// write produces the files. It returns true if one of them went to the terminal,
// where nothing else should be mixed in.
func (o *outputFlags) write(r *check.Report, stdout io.Writer) (bool, error) {
	toTerminal := false
	for _, out := range []struct {
		path  string
		write func(io.Writer, *check.Report) error
	}{{o.json, report.JSON}, {o.markdown, report.Markdown}, {o.sarif, report.SARIF}, {o.html, report.HTML}} {
		if out.path == "" {
			continue
		}
		var b bytes.Buffer
		if err := out.write(&b, r); err != nil {
			return false, err
		}
		if out.path == "-" {
			toTerminal = true
			if _, err := stdout.Write(b.Bytes()); err != nil {
				return true, err
			}
		} else if err := os.WriteFile(out.path, b.Bytes(), 0o644); err != nil {
			return false, err
		}
	}
	if o.writeSafe == "" {
		return toTerminal, nil
	}
	return toTerminal, writeSafe(o.writeSafe, r)
}

func writeSafe(dir string, r *check.Report) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, m := range r.Migrations {
		if m.Safe == nil || m.Safe.Verdict == "failed" {
			continue
		}
		const note = "-- Written and tested by drydock. Run it outside of a transaction, as with psql -f.\n\n"
		path := filepath.Join(dir, filepath.Base(m.Name)+".safe.sql")
		if err := os.WriteFile(path, []byte(note+m.Safe.SQL), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// rowsFlag collects table=number pairs.
type rowsFlag map[string]int64

func (r rowsFlag) String() string { return "" }

func (r rowsFlag) Set(s string) error {
	table, number, ok := strings.Cut(s, "=")
	n, err := strconv.ParseInt(strings.NewReplacer("_", "", ",", "").Replace(number), 10, 64)
	if !ok || err != nil || n < 0 {
		return errors.New("write it as orders=5000000")
	}
	r[table] = n
	return nil
}

func parseSizes(s string) ([]int64, error) {
	var sizes []int64
	for _, part := range strings.Split(s, ",") {
		n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("%q is not a list of numbers such as 1000,20000,200000", s)
		}
		sizes = append(sizes, n)
	}
	return sizes, nil
}

const checkUsage = `usage: drydock check [flags] [folder or files]

Runs migrations on throwaway copies of the schema and reports what they do. With
a folder, the newest migration is checked, and the ones before it lead there. With
files, these are checked, and the ones before them in the same folder lead there.

`

func runCheck(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("check", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprint(stderr, checkUsage)
		flags.PrintDefaults()
	}
	var srv serverFlags
	var out outputFlags
	srv.register(flags)
	out.register(flags)
	rows := rowsFlag{}
	var (
		configPath  = flags.String("config", "", "configuration (default drydock.json, if it is there)")
		schema      = flags.String("schema", "", "SQL file with the schema before the migrations that are checked, such as structure.sql or the output of pg_dump --schema-only")
		last        = flags.Int("last", 0, "check this many of the newest migrations of a folder (default 1)")
		all         = flags.Bool("all", false, "check all migrations of a folder")
		since       = flags.String("since", "", "check the migrations that are not in this git revision, such as origin/main")
		statsPath   = flags.String("stats", "", "sizes of the tables in production, from drydock snapshot")
		assumed     = flags.Int64("assume-rows", 0, fmt.Sprintf("rows of tables whose size is not known (default %d)", check.DefaultAssumedRows))
		sizes       = flags.String("sizes", "", "rows to try with (default 1000,20000,200000)")
		maxBlocking = flags.Duration("max-blocking", 0, fmt.Sprintf("how long queries may have to wait (default %v)", check.DefaultMaxBlocking))
		queries     = flags.String("queries", "", "SQL file with queries of your application to run next to the migration")
		noAdvice    = flags.Bool("no-advice", false, "do not look for a safer version, which takes about half of the time")
		failOn      = flags.String("fail-on", "error", "exit with 1 if there are findings of this level: error, warning or never")
		quiet       = flags.Bool("quiet", false, "do not show progress")
	)
	flags.Var(rows, "rows", "rows of a table in production, as orders=5000000. Can be repeated")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *failOn != "error" && *failOn != "warning" && *failOn != "never" {
		return fmt.Errorf("-fail-on is error, warning or never, not %q", *failOn)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	opt := check.Options{
		Rows: map[string]int64{}, AssumedRows: cmp.Or(*assumed, cfg.AssumedRows), Sizes: cfg.Sizes,
		MaxBlocking: cmp.Or(*maxBlocking, time.Duration(cfg.MaxBlocking)), Expressions: cfg.Columns, WithoutAdvice: *noAdvice,
	}
	maps.Copy(opt.Rows, cfg.Rows)
	maps.Copy(opt.Rows, rows)
	if *sizes != "" {
		if opt.Sizes, err = parseSizes(*sizes); err != nil {
			return err
		}
	}
	if path := cmp.Or(*statsPath, cfg.Stats); path != "" {
		if opt.Stats, err = stats.Load(path); err != nil {
			return err
		}
		for _, q := range opt.Stats.Queries {
			opt.Queries = append(opt.Queries, q.SQL)
		}
	}
	if path := cmp.Or(*queries, cfg.Queries); path != "" {
		list, err := statementsOf(path)
		if err != nil {
			return err
		}
		for _, s := range list {
			opt.Queries = append(opt.Queries, s.Text)
		}
	}
	paths := flags.Args()
	if len(paths) == 0 && cfg.Migrations != "" {
		paths = []string{cfg.Migrations}
	}
	pick := selection{paths: paths, hasSchema: cmp.Or(*schema, cfg.Schema) != "", last: *last, all: *all, since: *since}
	if opt.Earlier, opt.Targets, err = pick.migrations(ctx); err != nil {
		return err
	}
	if pick.hasSchema {
		if opt.Schema, err = statementsOf(cmp.Or(*schema, cfg.Schema)); err != nil {
			return err
		}
	}

	say, done := progress(stderr, *quiet)
	opt.Progress = say
	r := &check.Report{Version: 1, Migrations: []check.MigrationReport{}}
	if len(opt.Targets) > 0 {
		say("Starting PostgreSQL")
		server, err := srv.open(ctx)
		if err != nil {
			done()
			return err
		}
		r, err = check.Run(ctx, server, opt)
		err = errors.Join(err, server.Close())
		done()
		if err != nil {
			return err
		}
	}
	cfg.Apply(r, time.Now())
	taken, err := out.write(r, stdout)
	if err != nil {
		return err
	}
	if !taken {
		report.Text(stdout, r, useColor(stdout))
	}
	if *failOn != "never" && r.Worst().AtLeast(check.Level(*failOn)) {
		return errFindings
	}
	return nil
}

func statementsOf(path string) ([]sqltext.Statement, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	list, err := sqltext.Split(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return list, nil
}

// selection decides which migrations are checked, and which only lead there.
type selection struct {
	paths     []string
	hasSchema bool
	last      int
	all       bool
	since     string
}

func (s selection) migrations(ctx context.Context) (earlier, targets []source.Migration, err error) {
	if len(s.paths) == 0 {
		return nil, nil, errors.New("name a folder with migrations or a file, or set \"migrations\" in drydock.json")
	}
	info, err := os.Stat(s.paths[0])
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() || len(s.paths) > 1 {
		return s.files()
	}
	set, err := source.LoadDir(s.paths[0])
	if err != nil {
		return nil, nil, err
	}
	first := 0
	switch {
	case s.since != "":
		known, err := filesAt(ctx, s.paths[0], s.since)
		if err != nil {
			return nil, nil, err
		}
		for _, m := range set.Migrations {
			rel, err := filepath.Rel(s.paths[0], m.Path)
			if err != nil {
				return nil, nil, err
			}
			if known[filepath.ToSlash(rel)] {
				earlier = append(earlier, m)
			} else {
				targets = append(targets, m)
			}
		}
		if s.hasSchema {
			earlier = nil
		}
		return earlier, targets, nil
	case !s.all:
		first = max(len(set.Migrations)-max(s.last, 1), 0)
	}
	if !s.hasSchema {
		earlier = set.Migrations[:first]
	}
	return earlier, set.Migrations[first:], nil
}

// files takes the files as they are named. Without a schema, the migrations in
// front of them in the same folder lead there.
func (s selection) files() (earlier, targets []source.Migration, err error) {
	for _, path := range s.paths {
		m, err := source.LoadFile(path)
		if err != nil {
			return nil, nil, err
		}
		targets = append(targets, *m)
	}
	if s.hasSchema {
		return nil, targets, nil
	}
	dir := filepath.Dir(s.paths[0])
	if filepath.Base(s.paths[0]) == "migration.sql" {
		dir = filepath.Dir(dir)
	}
	set, err := source.LoadDir(dir)
	if err != nil {
		return nil, targets, nil // the file stands alone
	}
	at := slices.IndexFunc(set.Migrations, func(m source.Migration) bool { return filepath.Clean(m.Path) == filepath.Clean(s.paths[0]) })
	if at < 0 {
		return nil, targets, nil
	}
	// The folder knows better how its tool runs a file.
	for i, t := range targets {
		for _, m := range set.Migrations {
			if filepath.Clean(m.Path) == filepath.Clean(t.Path) {
				targets[i] = m
			}
		}
	}
	return set.Migrations[:at], targets, nil
}

// filesAt lists the files of a folder in a git revision.
func filesAt(ctx context.Context, dir, revision string) (map[string]bool, error) {
	if strings.HasPrefix(revision, "-") {
		return nil, fmt.Errorf("%q is not a git revision", revision)
	}
	cmd := exec.CommandContext(ctx, "git", "ls-tree", "-r", "-z", "--name-only", revision, "--", ".")
	cmd.Dir = dir
	var problems bytes.Buffer
	cmd.Stderr = &problems
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cannot list the files of %s: %s", revision, strings.TrimSpace(problems.String()))
	}
	files := map[string]bool{}
	for _, name := range strings.Split(string(out), "\x00") {
		files[name] = true
	}
	return files, nil
}
