package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/check"
	"github.com/MohamedElGourany/drydock/internal/demo"
	"github.com/MohamedElGourany/drydock/internal/report"
	"github.com/MohamedElGourany/drydock/internal/source"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

const demoUsage = `usage: drydock demo [flags] [example]

Runs a few migrations of an invented shop that are not what they look like, and
says what really happened. With the name of an example, the full report is shown.

`

func runDemo(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("demo", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprint(stderr, demoUsage)
		flags.PrintDefaults()
	}
	var srv serverFlags
	var out outputFlags
	srv.register(flags)
	out.register(flags)
	sizes := flags.String("sizes", "1000,10000,60000", "rows to try with")
	if err := flags.Parse(args); err != nil {
		return err
	}
	schema, examples, err := demo.Load()
	if err != nil {
		return err
	}
	if name := flags.Arg(0); name != "" {
		all := examples
		examples = slices.DeleteFunc(slices.Clone(all), func(e demo.Example) bool { return e.Name != name })
		if len(examples) == 0 {
			var names []string
			for _, e := range all {
				names = append(names, e.Name)
			}
			return fmt.Errorf("there is no example %q, only %s", name, strings.Join(names, ", "))
		}
	}
	opt := check.Options{Schema: schema, Rows: demo.Rows}
	if opt.Sizes, err = parseSizes(*sizes); err != nil {
		return err
	}
	say, done := progress(stderr, false)
	defer done()
	opt.Progress = say
	say("Starting PostgreSQL")
	server, err := srv.open(ctx)
	if err != nil {
		return err
	}
	defer server.Close()
	bold := func(s string) string { return s }
	if useColor(stdout) {
		bold = func(s string) string { return "\x1b[1m" + s + "\x1b[0m" }
	}
	total := &check.Report{}
	for _, e := range examples {
		// Each example begins with the same schema, so they are separate runs.
		opt.Targets = []source.Migration{e.Migration}
		r, err := check.Run(ctx, server, opt)
		if err != nil {
			return errors.Join(err, server.Close())
		}
		done()
		migrations := append(total.Migrations, r.Migrations...)
		*total = *r
		total.Migrations = migrations
		if len(examples) == 1 {
			continue
		}
		m := r.Migrations[0]
		fmt.Fprintf(stdout, "%s\n  %s\n\n", bold(e.Name), e.Looks)
		for _, s := range e.Up {
			fmt.Fprintf(stdout, "    %s;\n", sqltext.Compact(s.Text))
		}
		fmt.Fprintf(stdout, "\n%s\n\n", report.Story(r, m))
	}
	taken, err := out.write(total, stdout)
	if err != nil {
		return err
	}
	switch {
	case taken:
	case len(examples) == 1:
		report.Text(stdout, total, useColor(stdout))
	default:
		fmt.Fprintf(stdout, "For everything about one of them: drydock demo %s\n", examples[len(examples)-1].Name)
	}
	return nil
}
