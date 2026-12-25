package pgwire

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Secret is a string that does not end up in logs, errors or reports by accident.
type Secret string

func (Secret) String() string               { return "[hidden]" }
func (Secret) GoString() string             { return "[hidden]" }
func (Secret) MarshalText() ([]byte, error) { return []byte("[hidden]"), nil }

// Config says how to reach a server.
type Config struct {
	// Host is a name, an address, or a directory with a Unix socket.
	Host     string
	Port     int
	Database string
	User     string
	Password Secret

	// SSLMode has the meaning it has in libpq: disable, allow, prefer, require,
	// verify-ca or verify-full.
	SSLMode     string
	SSLRootCert string
	// ChannelBinding is disable, prefer or require.
	ChannelBinding string

	ConnectTimeout time.Duration
	// Params are sent when the session starts, for example application_name.
	Params map[string]string
}

// Copy returns a config that can be changed without changing c.
func (c Config) Copy() Config {
	params := make(map[string]string, len(c.Params))
	for k, v := range c.Params {
		params[k] = v
	}
	c.Params = params
	return c
}

// String describes the target without the password.
func (c Config) String() string {
	return fmt.Sprintf("%s@%s/%s", c.User, net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), c.Database)
}

func (c Config) unixSocket() bool { return strings.HasPrefix(c.Host, "/") }

// ParseConfig reads a postgres:// URL or a list of key=value pairs. What it does
// not mention comes from the PG* environment variables and ~/.pgpass, as in psql.
//
// One default differs from libpq: a server on another machine must use TLS,
// unless sslmode says otherwise.
func ParseConfig(dsn string) (Config, error) {
	settings := map[string]string{}
	for key, env := range map[string]string{
		"host": "PGHOST", "port": "PGPORT", "dbname": "PGDATABASE", "user": "PGUSER",
		"password": "PGPASSWORD", "sslmode": "PGSSLMODE", "sslrootcert": "PGSSLROOTCERT",
		"channel_binding": "PGCHANNELBINDING", "connect_timeout": "PGCONNECT_TIMEOUT",
	} {
		if v := os.Getenv(env); v != "" {
			settings[key] = v
		}
	}
	var err error
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		err = parseURL(dsn, settings)
	} else {
		err = parsePairs(dsn, settings)
	}
	if err != nil {
		return Config{}, err
	}
	return fromSettings(settings)
}

func parseURL(dsn string, settings map[string]string) error {
	u, err := url.Parse(dsn)
	if err != nil {
		// The error of url.Parse repeats the URL, and with it the password.
		return errors.New("the connection URL is not valid")
	}
	set := func(key, value string) {
		if value != "" {
			settings[key] = value
		}
	}
	set("host", u.Hostname())
	set("port", u.Port())
	set("dbname", strings.TrimPrefix(u.Path, "/"))
	if u.User != nil {
		set("user", u.User.Username())
		password, _ := u.User.Password()
		set("password", password)
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return errors.New("the parameters of the connection URL are not valid")
	}
	for key, values := range query {
		settings[key] = values[len(values)-1]
	}
	return nil
}

// parsePairs reads key=value pairs, where a value may be in single quotes.
func parsePairs(dsn string, settings map[string]string) error {
	s := strings.TrimSpace(dsn)
	for s != "" {
		key, rest, ok := strings.Cut(s, "=")
		if !ok {
			return errors.New("the connection string must be a postgres:// URL or key=value pairs")
		}
		key, rest = strings.TrimSpace(key), strings.TrimLeft(rest, " ")
		var value strings.Builder
		quoted := strings.HasPrefix(rest, "'")
		i := 0
		if quoted {
			i = 1
		}
		closed := !quoted
		for ; i < len(rest); i++ {
			c := rest[i]
			if c == '\\' && i+1 < len(rest) {
				i++
				value.WriteByte(rest[i])
				continue
			}
			if quoted && c == '\'' {
				i, closed = i+1, true
				break
			}
			if !quoted && c == ' ' {
				break
			}
			value.WriteByte(c)
		}
		if !closed {
			return fmt.Errorf("the value of %q in the connection string has no closing quote", key)
		}
		settings[key] = value.String()
		s = strings.TrimSpace(rest[i:])
	}
	return nil
}

func fromSettings(settings map[string]string) (Config, error) {
	c := Config{Host: "localhost", Port: 5432, ChannelBinding: "prefer", ConnectTimeout: 10 * time.Second, Params: map[string]string{}}
	for key, value := range settings {
		switch key {
		case "host":
			c.Host = value
		case "port":
			port, err := strconv.Atoi(value)
			if err != nil || port < 1 || port > 65535 {
				return Config{}, fmt.Errorf("%q is not a port", value)
			}
			c.Port = port
		case "dbname":
			c.Database = value
		case "user":
			c.User = value
		case "password":
			c.Password = Secret(value)
		case "sslmode":
			c.SSLMode = value
		case "sslrootcert":
			c.SSLRootCert = value
		case "channel_binding":
			c.ChannelBinding = value
		case "connect_timeout":
			seconds, err := strconv.Atoi(value)
			if err != nil || seconds < 0 {
				return Config{}, fmt.Errorf("connect_timeout %q is not a number of seconds", value)
			}
			if seconds > 0 {
				c.ConnectTimeout = time.Duration(seconds) * time.Second
			}
		case "application_name", "options":
			c.Params[key] = value
		default:
			return Config{}, fmt.Errorf("the connection setting %q is not supported", key)
		}
	}
	if c.User == "" {
		if u, err := user.Current(); err == nil {
			c.User = u.Username
		}
	}
	if c.Database == "" {
		c.Database = c.User
	}
	if c.SSLMode == "" {
		c.SSLMode = "require"
		if ip := net.ParseIP(c.Host); c.Host == "localhost" || (ip != nil && ip.IsLoopback()) {
			c.SSLMode = "prefer"
		}
	}
	switch c.SSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return Config{}, fmt.Errorf("sslmode %q is not known", c.SSLMode)
	}
	switch c.ChannelBinding {
	case "disable", "prefer", "require":
	default:
		return Config{}, fmt.Errorf("channel_binding %q is not known", c.ChannelBinding)
	}
	if c.Password == "" {
		c.Password = fromPassfile(c)
	}
	return c, nil
}

// fromPassfile looks up the password in ~/.pgpass. Like psql, it does not trust
// a file that others can read.
func fromPassfile(c Config) Secret {
	path := os.Getenv("PGPASSFILE")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		path = filepath.Join(home, ".pgpass")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	host := c.Host
	if c.unixSocket() {
		host = "localhost"
	}
	want := []string{host, strconv.Itoa(c.Port), c.Database, c.User}
	lines := bufio.NewScanner(f)
next:
	for lines.Scan() {
		fields := splitPassLine(lines.Text())
		if len(fields) != 5 {
			continue
		}
		for i, w := range want {
			if fields[i] != "*" && fields[i] != w {
				continue next
			}
		}
		return Secret(fields[4])
	}
	return ""
}

func splitPassLine(line string) []string {
	if strings.HasPrefix(line, "#") {
		return nil
	}
	fields := []string{""}
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\\' && i+1 < len(line):
			i++
			fields[len(fields)-1] += string(line[i])
		case line[i] == ':':
			fields = append(fields, "")
		default:
			fields[len(fields)-1] += string(line[i])
		}
	}
	return fields
}
