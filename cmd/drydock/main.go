// Command drydock runs a database migration in a throwaway copy of the schema and
// reports what it does there.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/MohamedElGourany/drydock/internal/check"
	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

const usage = `usage: drydock <command> [flags] [arguments]

  demo       run a few migrations that are not what they look like
  check      run migrations on a throwaway copy and report what they do
  snapshot   save the sizes of the tables of a real database, for check
  rules      list what check can find

drydock <command> -h lists the flags of a command.
`

// Exit codes: 1 means that there are findings, 2 that something went wrong.
const (
	exitFindings = 1
	exitTrouble  = 2
)

var errFindings = errors.New("there are findings")

func main() {
	os.Exit(execute(os.Args[1:], os.Stdout, os.Stderr))
}

// execute runs a command and returns the exit code.
func execute(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, args, stdout, stderr)
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errFindings):
		return exitFindings
	case ctx.Err() != nil:
		err = errors.New("interrupted")
	}
	fmt.Fprintln(stderr, "drydock:", err)
	return exitTrouble
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errors.New("name a command")
	}
	name, args := args[0], args[1:]
	switch name {
	case "demo":
		return runDemo(ctx, args, stdout, stderr)
	case "check":
		return runCheck(ctx, args, stdout, stderr)
	case "snapshot":
		return runSnapshot(ctx, args, stdout, stderr)
	case "rules":
		for _, r := range check.Rules {
			fmt.Fprintf(stdout, "%-15s %s\n", r.Name, r.Meaning)
		}
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}
	return fmt.Errorf("there is no command %q, see drydock help", name)
}

// serverFlags choose where the throwaway databases live.
type serverFlags struct {
	server, pgBin string
}

func (f *serverFlags) register(flags *flag.FlagSet) {
	flags.StringVar(&f.server, "server", "", "create the throwaway databases on this server, instead of starting one. DRYDOCK_SERVER does the same without showing up in the list of processes")
	flags.StringVar(&f.pgBin, "pg-bin", "", "directory with initdb and postgres, if it is not found")
}

func (f *serverFlags) open(ctx context.Context) (*cluster.Server, error) {
	dsn := f.server
	if dsn == "" {
		dsn = os.Getenv("DRYDOCK_SERVER")
	}
	if dsn == "" {
		return cluster.Start(ctx, cluster.Options{BinDir: f.pgBin})
	}
	cfg, err := pgwire.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return cluster.Attach(ctx, cfg)
}

// isTerminal tells if a person is watching.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func useColor(w io.Writer) bool { return isTerminal(w) && os.Getenv("NO_COLOR") == "" }

// progress shows the current step on one line that is overwritten.
func progress(w io.Writer, quiet bool) (say func(string), done func()) {
	if quiet || !isTerminal(w) {
		return func(string) {}, func() {}
	}
	return func(what string) { fmt.Fprintf(w, "\r\x1b[K%.100s ...", what) }, func() { fmt.Fprint(w, "\r\x1b[K") }
}
