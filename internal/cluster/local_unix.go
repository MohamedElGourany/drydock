//go:build unix

package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

const (
	dirPattern = "drydock-pg-*"
	// socketPort is only a part of the socket's file name. No port is opened.
	socketPort = 9690
)

// settings of the temporary server. Production writes its log to a real disk and
// waits for it. This server does not, so the volume of the log is reported
// instead of the time to flush it.
var settings = []string{
	"listen_addresses=",
	"unix_socket_permissions=0700",
	"fsync=off",
	"wal_level=replica", // with minimal, rewriting a table would skip the log
	"max_wal_size=4GB",
	"checkpoint_timeout=1h",
	"shared_buffers=256MB",
	"max_connections=60",
	"max_locks_per_transaction=512",
	// Autovacuum takes locks of its own, at times that nobody controls.
	"autovacuum=off",
	"timezone=UTC",
	"log_timezone=UTC",
}

// local is a server process that this process started.
type local struct {
	dir  string
	proc *exec.Cmd
	done chan struct{}
}

// Start creates a temporary server that is reachable through a Unix socket in a
// private directory, and nowhere else unless the options say so.
func Start(ctx context.Context, options Options) (*Server, error) {
	bin, err := findBinaries(options.BinDir)
	if err != nil {
		return nil, err
	}
	removeStale()
	dir, err := os.MkdirTemp("", dirPattern)
	if err != nil {
		return nil, err
	}
	l := &local{dir: dir, done: make(chan struct{})}
	s, err := l.start(ctx, bin, options.TCPPort)
	if err != nil {
		l.stop()
		return nil, fmt.Errorf("cannot start a temporary PostgreSQL server: %w", err)
	}
	return s, nil
}

func (l *local) start(ctx context.Context, bin string, tcpPort int) (*Server, error) {
	attr, err := serverUser(l.dir)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(l.dir, "owner"), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return nil, err
	}
	data := filepath.Join(l.dir, "data")
	initdb := exec.CommandContext(ctx, filepath.Join(bin, "initdb"), "-D", data, "-U", "postgres",
		"--auth=trust", "--encoding=UTF8", "--no-locale", "--no-sync")
	initdb.Dir, initdb.SysProcAttr = l.dir, attr
	if out, err := initdb.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("initdb failed: %w\n%s", err, bytes.TrimSpace(out))
	}
	port := socketPort
	if tcpPort != 0 {
		port = tcpPort
	}
	args := []string{"-D", data, "-k", l.dir, "-p", strconv.Itoa(port)}
	for _, s := range settings {
		args = append(args, "-c", s)
	}
	if tcpPort != 0 {
		args = append(args, "-c", "listen_addresses=127.0.0.1")
	}
	logPath := filepath.Join(l.dir, "log")
	log, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	// Not CommandContext: the server has to outlive a cancelled run for long
	// enough to be shut down in order.
	proc := exec.Command(filepath.Join(bin, "postgres"), args...)
	proc.Dir, proc.SysProcAttr, proc.Stdout, proc.Stderr = l.dir, attr, log, log
	if err := proc.Start(); err != nil {
		return nil, err
	}
	l.proc = proc
	go func() {
		proc.Wait()
		close(l.done)
	}()

	cfg := pgwire.Config{Host: l.dir, Port: port, User: "postgres", Database: "postgres", SSLMode: "disable",
		ConnectTimeout: 10 * time.Second, Params: map[string]string{"application_name": "drydock"}}
	deadline := time.Now().Add(30 * time.Second)
	for {
		s, err := newServer(ctx, cfg, l)
		if err == nil {
			return s, nil
		}
		select {
		case <-l.done:
			text, _ := os.ReadFile(logPath)
			return nil, fmt.Errorf("the server stopped right away:\n%s", bytes.TrimSpace(text))
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return nil, err
		}
	}
}

// stop ends the server the quick way, since its data is thrown away.
func (l *local) stop() error {
	if l.proc != nil {
		l.proc.Process.Signal(syscall.SIGQUIT)
		select {
		case <-l.done:
		case <-time.After(10 * time.Second):
			return fmt.Errorf("the temporary server in %s does not stop", l.dir)
		}
		l.proc = nil
	}
	return os.RemoveAll(l.dir)
}

// serverUser hands dir to the user that will run the server. PostgreSQL refuses
// to run as root, which is what many CI containers are, so then it is another one.
func serverUser(dir string) (*syscall.SysProcAttr, error) {
	// A process group of its own keeps Ctrl-C away from the server. It is stopped
	// when the run has cleaned up.
	attr := &syscall.SysProcAttr{Setpgid: true}
	if os.Geteuid() != 0 {
		return attr, nil
	}
	for _, name := range []string{"postgres", "nobody"} {
		u, err := user.Lookup(name)
		if err != nil {
			continue
		}
		uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
		gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
		if err1 != nil || err2 != nil {
			continue
		}
		attr.Credential = &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
		return attr, os.Chown(dir, int(uid), int(gid))
	}
	return nil, errors.New("PostgreSQL does not run as root, and there is no user postgres or nobody to use instead")
}

// removeStale stops servers whose Drydock was killed before it could do so.
func removeStale() {
	dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), dirPattern))
	for _, dir := range dirs {
		text, err := os.ReadFile(filepath.Join(dir, "owner"))
		if err != nil {
			continue // it may be just starting, or belong to someone else
		}
		owner, err := strconv.Atoi(string(text))
		if err != nil || !errors.Is(syscall.Kill(owner, 0), syscall.ESRCH) {
			continue
		}
		if pidfile, err := os.ReadFile(filepath.Join(dir, "data", "postmaster.pid")); err == nil {
			lines := strings.Split(string(pidfile), "\n")
			// The second line is the data directory. The process is only touched if
			// it is really the server of this directory.
			pid, err := strconv.Atoi(lines[0])
			if err != nil || len(lines) < 2 || lines[1] != filepath.Join(dir, "data") {
				continue
			}
			if serves(pid, dir) {
				syscall.Kill(pid, syscall.SIGQUIT)
				for range 100 {
					if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
		}
		os.RemoveAll(dir)
	}
}

// serves tells if the command line of a process mentions the directory. A process
// id alone proves nothing, as numbers are used again.
func serves(pid int, dir string) bool {
	out, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.Contains(string(out), dir)
}

// findBinaries looks for a directory with initdb and postgres.
func findBinaries(dir string) (string, error) {
	usable := func(dir string) bool {
		for _, name := range []string{"initdb", "postgres"} {
			if _, err := exec.LookPath(filepath.Join(dir, name)); err != nil {
				return false
			}
		}
		return true
	}
	if dir != "" {
		if !usable(dir) {
			return "", fmt.Errorf("%s does not contain initdb and postgres", dir)
		}
		return dir, nil
	}
	var candidates []string
	if path, err := exec.LookPath("initdb"); err == nil {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			candidates = append(candidates, filepath.Dir(real))
		}
	}
	var found []string
	for _, pattern := range []string{
		"/usr/lib/postgresql/*/bin", "/usr/pgsql-*/bin", "/usr/libexec/postgresql*", "/usr/local/pgsql/bin",
		"/opt/homebrew/opt/postgresql*/bin", "/usr/local/opt/postgresql*/bin",
		"/Applications/Postgres.app/Contents/Versions/*/bin",
	} {
		matches, _ := filepath.Glob(pattern)
		found = append(found, matches...)
	}
	// The newest version first.
	slices.SortStableFunc(found, func(a, b string) int { return versionOf(b) - versionOf(a) })
	for _, dir := range append(candidates, found...) {
		if usable(dir) {
			return dir, nil
		}
	}
	return "", errors.New("no PostgreSQL server programs were found. Install PostgreSQL, point --pg-bin at the directory with initdb and postgres, or use --server with a server that Drydock may create databases on")
}

func versionOf(dir string) int {
	out, err := exec.Command(filepath.Join(dir, "postgres"), "--version").Output()
	if err != nil {
		return 0
	}
	return majorOf(string(out))
}
