// Package cluster provides the databases that Drydock may damage.
//
// It is the only place that decides where migrations run. Everything that
// executes a migration takes a *Scratch, and a Scratch can only come from here:
// a database with a random name that this process has just created, on a
// temporary server or on one that the user named for this purpose.
package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

const (
	namePrefix = "drydock_"
	// MinVersion is the oldest major version that is supported.
	MinVersion = 14
	// objectInUse is what CREATE DATABASE says while someone uses the template.
	objectInUse = "55006"
)

// Options for a temporary server.
type Options struct {
	// BinDir holds initdb and postgres. If it is empty, the usual places are searched.
	BinDir string
	// TCPPort opens the server on the loopback address too. Only tests need that.
	TCPPort int
}

// Server is a PostgreSQL server on which scratch databases can be created.
type Server struct {
	admin   pgwire.Config
	version int
	local   *local // nil if the server is not ours

	mu      sync.Mutex
	scratch map[string]*Scratch
}

// Scratch is a throwaway database.
type Scratch struct {
	server *Server
	name   string
	// mark is stored as the comment of the database. Before anything runs, the
	// session checks that it is there.
	mark string
}

// Attach uses an existing server. Nothing but new databases is touched on it.
func Attach(ctx context.Context, cfg pgwire.Config) (*Server, error) {
	return newServer(ctx, cfg, nil)
}

func newServer(ctx context.Context, cfg pgwire.Config, l *local) (*Server, error) {
	c, err := pgwire.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	r, err := c.Query(ctx, "SELECT current_setting('server_version_num')::int / 10000, rolcreatedb OR rolsuper FROM pg_roles WHERE rolname = current_user")
	if err != nil {
		return nil, err
	}
	version := int(r.Rows[0].Int(0))
	if version < MinVersion {
		return nil, fmt.Errorf("the server is PostgreSQL %d, and Drydock needs %d or newer", version, MinVersion)
	}
	if !r.Rows[0].Bool(1) {
		return nil, fmt.Errorf("the user %s may not create databases, which Drydock needs for its throwaway copies", cfg.User)
	}
	return &Server{admin: cfg, version: version, local: l, scratch: map[string]*Scratch{}}, nil
}

// Version is the major version of the server.
func (s *Server) Version() int { return s.version }

// Own tells if this is a temporary server that nobody else uses.
func (s *Server) Own() bool { return s.local != nil }

// Create makes an empty database, or a copy of another scratch database that
// has no open sessions.
func (s *Server) Create(ctx context.Context, from *Scratch) (*Scratch, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	d := &Scratch{server: s, name: namePrefix + hex.EncodeToString(id[:6]), mark: "drydock scratch " + hex.EncodeToString(id)}
	c, err := pgwire.Connect(ctx, s.admin)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	sql := "CREATE DATABASE " + d.name + " TEMPLATE template0"
	if s.Own() {
		sql += " ENCODING 'UTF8'"
	}
	if from != nil {
		sql = "CREATE DATABASE " + d.name + " TEMPLATE " + from.name
	}
	s.mu.Lock()
	s.scratch[d.name] = d
	s.mu.Unlock()
	for attempt := 0; ; attempt++ {
		_, err = c.Exec(ctx, sql)
		// A session that was just closed can linger on the server for a moment.
		if pgwire.Code(err) != objectInUse || attempt == 100 {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err == nil {
		_, err = c.Exec(ctx, "COMMENT ON DATABASE "+d.name+" IS '"+d.mark+"'")
	}
	if err != nil {
		return nil, fmt.Errorf("cannot create a throwaway database: %w", err)
	}
	return d, nil
}

// Close drops every scratch database that is left, and stops the server if it
// is a temporary one.
func (s *Server) Close() error {
	if s.local != nil {
		return s.local.stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s.mu.Lock()
	var left []*Scratch
	for _, d := range s.scratch {
		left = append(left, d)
	}
	s.mu.Unlock()
	var errs []error
	for _, d := range left {
		errs = append(errs, d.Drop(ctx))
	}
	return errors.Join(errs...)
}

// Server returns the server of the database.
func (d *Scratch) Server() *Server { return d.server }

// Name returns the random name of the database.
func (d *Scratch) Name() string { return d.name }

// Connect opens a session, and makes sure that it is in this database and
// nowhere else.
func (d *Scratch) Connect(ctx context.Context, application string) (*pgwire.Conn, error) {
	cfg := d.server.admin.Copy()
	cfg.Database = d.name
	cfg.Params["application_name"] = application
	c, err := pgwire.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := d.check(ctx, c); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (d *Scratch) check(ctx context.Context, c *pgwire.Conn) error {
	r, err := c.Query(ctx, "SELECT d.datname, pg_catalog.shobj_description(d.oid, 'pg_database') FROM pg_catalog.pg_database d WHERE d.datname = pg_catalog.current_database()")
	if err != nil {
		return err
	}
	if len(r.Rows) != 1 || r.Rows[0].String(0) != d.name || r.Rows[0].String(1) != d.mark {
		return errors.New("this session is not in the throwaway database, so nothing is run in it")
	}
	return nil
}

// Drop removes the database, and only if it still carries the mark.
func (d *Scratch) Drop(ctx context.Context) error {
	c, err := pgwire.Connect(ctx, d.server.admin)
	if err != nil {
		return err
	}
	defer c.Close()
	r, err := c.Query(ctx, "SELECT shobj_description(oid, 'pg_database') FROM pg_database WHERE datname = $1", d.name)
	if err != nil {
		return err
	}
	if len(r.Rows) > 0 {
		if mark := r.Rows[0].String(0); mark != d.mark {
			return fmt.Errorf("the database %s does not look like the one Drydock created, so it was not dropped", d.name)
		}
		if _, err := c.Exec(ctx, "DROP DATABASE "+d.name+" WITH (FORCE)"); err != nil {
			return err
		}
	}
	d.server.mu.Lock()
	delete(d.server.scratch, d.name)
	d.server.mu.Unlock()
	return nil
}

// CreateRole makes a role that cannot log in. Schema dumps mention the roles of
// production in OWNER TO and GRANT. It is only done on a temporary server.
func (s *Server) CreateRole(ctx context.Context, name string) error {
	if !s.Own() {
		return fmt.Errorf("the role %q does not exist, and Drydock does not create roles on a server that is not its own", name)
	}
	c, err := pgwire.Connect(ctx, s.admin)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Exec(ctx, `CREATE ROLE "`+strings.ReplaceAll(name, `"`, `""`)+`"`)
	return err
}

// majorOf reads the version out of "postgres (PostgreSQL) 16.10".
func majorOf(output string) int {
	_, version, _ := strings.Cut(output, ") ")
	digits := version[:len(version)-len(strings.TrimLeft(version, "0123456789"))]
	n, _ := strconv.Atoi(digits)
	return n
}
