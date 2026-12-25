// Package pgtest gives tests a real PostgreSQL server.
package pgtest

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

// ServerEnv names a server to test against, for example one in a container. If
// it is not set, a temporary server is started.
const ServerEnv = "DRYDOCK_TEST_SERVER"

var (
	once   sync.Once
	server *cluster.Server
	failed error
)

// Main runs the tests of a package and stops the server afterwards.
func Main(m *testing.M) {
	code := m.Run()
	if server != nil {
		if err := server.Close(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

// Server returns the server that the tests of a package share.
func Server(t testing.TB) *cluster.Server {
	t.Helper()
	once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		dsn := os.Getenv(ServerEnv)
		if dsn == "" {
			server, failed = cluster.Start(ctx, cluster.Options{})
			return
		}
		cfg, err := pgwire.ParseConfig(dsn)
		if err != nil {
			failed = err
			return
		}
		server, failed = cluster.Attach(ctx, cfg)
	})
	if failed != nil {
		t.Fatal(failed)
	}
	return server
}

// Context ends with the test, or after two minutes.
func Context(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// Database creates a scratch database, runs sql in it, and drops it after the test.
func Database(t testing.TB, sql string) *cluster.Scratch {
	t.Helper()
	ctx := Context(t)
	d, err := Server(t).Create(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Drop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if sql != "" {
		c := Connect(t, d)
		Run(t, c, sql)
		c.Close()
	}
	return d
}

// Connect opens a session that is closed after the test.
func Connect(t testing.TB, d *cluster.Scratch) *pgwire.Conn {
	t.Helper()
	c, err := d.Connect(Context(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Run executes SQL and returns the last result.
func Run(t testing.TB, c *pgwire.Conn, sql string) *pgwire.Result {
	t.Helper()
	results, err := c.Exec(Context(t), sql)
	if err != nil {
		t.Fatalf("%v\nin: %s", err, sql)
	}
	if len(results) == 0 {
		return &pgwire.Result{}
	}
	return results[len(results)-1]
}
