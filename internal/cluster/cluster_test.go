package cluster_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestCopyIsIndependent(t *testing.T) {
	ctx := pgtest.Context(t)
	base := pgtest.Database(t, "")
	c := pgtest.Connect(t, base)
	pgtest.Run(t, c, "CREATE TABLE t AS SELECT 1 AS a")
	c.Close()
	d, err := pgtest.Server(t).Create(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	pgtest.Run(t, pgtest.Connect(t, d), "DROP TABLE t")
	pgtest.Run(t, pgtest.Connect(t, base), "SELECT a FROM t")
	if err := d.Drop(ctx); err != nil {
		t.Error(err)
	}
	if err := d.Drop(ctx); err != nil {
		t.Errorf("dropping twice: %v", err)
	}
}

// A database that lost its mark could be anyone's, so nothing runs in it and it
// is not dropped.
func TestUnmarkedDatabaseIsLeftAlone(t *testing.T) {
	ctx := pgtest.Context(t)
	d := pgtest.Database(t, "")
	c := pgtest.Connect(t, d)
	mark := pgtest.Run(t, c, "SELECT shobj_description(oid, 'pg_database') FROM pg_database WHERE datname = current_database()").Rows[0].String(0)
	pgtest.Run(t, c, "COMMENT ON DATABASE "+d.Name()+" IS 'production'")
	if _, err := d.Connect(ctx, "test"); err == nil {
		t.Error("connected to a database without the mark")
	}
	if err := d.Drop(ctx); err == nil {
		t.Error("dropped a database without the mark")
	}
	pgtest.Run(t, c, "COMMENT ON DATABASE "+d.Name()+" IS '"+mark+"'")
}

func TestServerOfAKilledRunIsRemoved(t *testing.T) {
	if os.Getenv("DRYDOCK_TEST_ORPHAN") != "" {
		if _, err := cluster.Start(context.Background(), cluster.Options{}); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(os.Getenv("DRYDOCK_TEST_ORPHAN"), []byte("ready"), 0o600)
		select {} // until it is killed
	}
	if _, err := cluster.Start(pgtest.Context(t), cluster.Options{BinDir: "/nowhere"}); err == nil {
		t.Fatal("started a server without programs")
	}
	tmp := t.TempDir()
	if os.Geteuid() == 0 { // the server's user has to get in
		for dir := tmp; dir != os.TempDir() && dir != "/"; dir = filepath.Dir(dir) {
			os.Chmod(dir, 0o755)
		}
	}
	ready := filepath.Join(tmp, "ready")
	child := exec.Command(os.Args[0], "-test.run=^TestServerOfAKilledRunIsRemoved$")
	child.Env = append(os.Environ(), "DRYDOCK_TEST_ORPHAN="+ready, "TMPDIR="+tmp)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	died := make(chan struct{})
	go func() { child.Wait(); close(died) }()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case <-died:
			t.Skip("needs the PostgreSQL programs on this machine")
		case <-time.After(20 * time.Millisecond):
		}
	}
	child.Process.Kill()
	<-died
	dirs, _ := filepath.Glob(filepath.Join(tmp, "drydock-pg-*"))
	if len(dirs) != 1 {
		t.Fatalf("expected one directory, got %v", dirs)
	}
	pidfile, err := os.ReadFile(filepath.Join(dirs[0], "data", "postmaster.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.SplitN(string(pidfile), "\n", 2)[0])

	t.Setenv("TMPDIR", tmp)
	s, err := cluster.Start(pgtest.Context(t), cluster.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Error(err)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "drydock-pg-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
	if out, err := exec.Command("ps", "-p", strconv.Itoa(pid)).Output(); err == nil {
		t.Errorf("the server is still there:\n%s", out)
	}
}
