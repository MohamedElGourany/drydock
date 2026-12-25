package pgwire

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clearEnv(t *testing.T) {
	for _, name := range []string{"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGSSLMODE"} {
		t.Setenv(name, "")
	}
	t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "none"))
}

func TestParseConfig(t *testing.T) {
	clearEnv(t)
	tests := []struct {
		dsn  string
		want string
		mode string
		pass string
	}{
		{"postgres://ann:s%40cret@db.example.com:6432/shop", "ann@db.example.com:6432/shop", "require", "s@cret"},
		{"postgresql://ann@localhost/shop?sslmode=disable", "ann@localhost:5432/shop", "disable", ""},
		{"postgres://ann@127.0.0.1", "ann@127.0.0.1:5432/ann", "prefer", ""},
		{"postgres://ann@/shop?host=/run/postgresql", "ann@/run/postgresql:5432/shop", "require", ""},
		{`host=db user=ann password='it\'s a \\ secret' dbname=shop sslmode=verify-full`, "ann@db:5432/shop", "verify-full", `it's a \ secret`},
	}
	for _, test := range tests {
		c, err := ParseConfig(test.dsn)
		if err != nil {
			t.Errorf("%s: %v", test.dsn, err)
			continue
		}
		if c.String() != test.want || c.SSLMode != test.mode || string(c.Password) != test.pass {
			t.Errorf("%s: got %s, sslmode %s, password %q", test.dsn, c, c.SSLMode, string(c.Password))
		}
	}
}

func TestParseConfigErrorsHideThePassword(t *testing.T) {
	clearEnv(t)
	for _, dsn := range []string{
		"postgres://ann:hunter2@db:port/shop",
		"postgres://ann:hunter2@db/shop?nonsense=1",
		"postgres://ann:hunter2@db/shop?sslmode=maybe",
		"postgres://ann:hunter2@db/%zz",
		"password='hunter2",
		"hunter2",
	} {
		_, err := ParseConfig(dsn)
		if err == nil {
			t.Errorf("%s was accepted", dsn)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows the password: %v", err)
		}
	}
}

func TestConfigNeverPrintsThePassword(t *testing.T) {
	c := Config{User: "ann", Password: "hunter2", Host: "db", Port: 5432}
	encoded, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{fmt.Sprint(c), fmt.Sprintf("%v %+v %#v %s", c, c, c, c.Password), string(encoded)} {
		if strings.Contains(text, "hunter2") {
			t.Errorf("shows the password: %s", text)
		}
	}
}

func TestPassfile(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "pgpass")
	t.Setenv("PGPASSFILE", path)
	content := "# comment\nother:5432:*:ann:wrong\ndb:*:shop:ann:a\\:b\\\\c\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := ParseConfig("postgres://ann@db/shop")
	if err != nil || string(c.Password) != `a:b\c` {
		t.Errorf("got %q, %v", string(c.Password), err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if c, _ := ParseConfig("postgres://ann@db/shop"); c.Password != "" {
		t.Error("used a password file that everyone can read")
	}
}
