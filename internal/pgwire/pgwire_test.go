package pgwire_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MohamedElGourany/drydock/internal/cluster"
	"github.com/MohamedElGourany/drydock/internal/pgtest"
	"github.com/MohamedElGourany/drydock/internal/pgwire"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

func TestQueryArguments(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, ""))
	r, err := c.Query(pgtest.Context(t), "SELECT $1::text, $2::bigint, $3::bool, $4::text, $5::text[], $6::int[], ''",
		`quote ' and \ and é`, int64(-7), true, nil, []string{`a"b`, `c\d`, "NULL", "", "e,f"}, []int{1, 2})
	if err != nil {
		t.Fatal(err)
	}
	row := r.Rows[0]
	if row.String(0) != `quote ' and \ and é` || row.Int(1) != -7 || !row.Bool(2) || !row.IsNull(3) || row.IsNull(6) || r.Tag != "SELECT 1" {
		t.Errorf("got %q", row)
	}
	if want := []string{`a"b`, `c\d`, "NULL", "", "e,f"}; !reflect.DeepEqual(row.Strings(4), want) {
		t.Errorf("got %q", row.Strings(4))
	}
}

func TestErrorsLeaveTheSessionUsable(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, "CREATE TABLE t (id int PRIMARY KEY)"))
	ctx := pgtest.Context(t)
	_, err := c.Query(ctx, "SELECT nothing")
	var e *pgwire.Error
	if !errors.As(err, &e) || e.Code != "42703" || e.Position != 8 {
		t.Errorf("got %#v", err)
	}
	// The first statement of a text is undone when the second one fails.
	results, err := c.Exec(ctx, "INSERT INTO t VALUES (1); INSERT INTO t VALUES (1)")
	if pgwire.Code(err) != "23505" || len(results) != 1 {
		t.Errorf("got %v and %d results", err, len(results))
	}
	if n := pgtest.Run(t, c, "SELECT count(*) FROM t").Rows[0].Int(0); n != 0 {
		t.Errorf("%d rows are left", n)
	}
	c.Exec(ctx, "BEGIN")
	c.Exec(ctx, "SELECT 1/0")
	if !c.InTransaction() || !c.Failed() {
		t.Error("the failed transaction was not noticed")
	}
	c.Exec(ctx, "ROLLBACK")
	if c.InTransaction() {
		t.Error("the end of the transaction was not noticed")
	}
}

func TestNotices(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, ""))
	var got []string
	c.OnNotice = func(e *pgwire.Error) { got = append(got, e.Severity+" "+e.Message) }
	pgtest.Run(t, c, "DO $$ BEGIN RAISE NOTICE 'hello'; RAISE WARNING 'careful'; END $$")
	if want := []string{"NOTICE hello", "WARNING careful"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestContextCancelsTheQuery(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, ""))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Exec(ctx, "SELECT pg_sleep(30)")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Errorf("got %v after %v", err, time.Since(start))
	}
	// The session lives on, and the cancel request does not hit a later query.
	for range 20 {
		pgtest.Run(t, c, "SELECT pg_sleep(0.001)")
	}
}

func TestCopy(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, "CREATE TABLE t (id int, name text)"))
	ctx := pgtest.Context(t)
	data := "1\tone\n2\t\\N\n"
	r, err := c.CopyFrom(ctx, "COPY t FROM STDIN", strings.NewReader(data))
	if err != nil || r.Affected() != 2 {
		t.Fatalf("got %v, %v", r, err)
	}
	var out bytes.Buffer
	if _, err := c.CopyTo(ctx, "COPY t TO STDOUT", &out); err != nil || out.String() != data {
		t.Errorf("got %q, %v", out.String(), err)
	}
	if _, err := c.Exec(ctx, "COPY t FROM STDIN"); err == nil {
		t.Error("COPY without data succeeded")
	}
	pgtest.Run(t, c, "SELECT 1")
}

func TestParamTypes(t *testing.T) {
	c := pgtest.Connect(t, pgtest.Database(t, "CREATE TABLE t (id bigint, name text)"))
	types, err := c.ParamTypes(pgtest.Context(t), "SELECT * FROM t WHERE id = $1 AND name = $2 LIMIT $3")
	if want := []uint32{20, 25, 20}; err != nil || !reflect.DeepEqual(types, want) {
		t.Errorf("got %v, %v", types, err)
	}
}

func TestKilledSession(t *testing.T) {
	d := pgtest.Database(t, "")
	victim, other := pgtest.Connect(t, d), pgtest.Connect(t, d)
	if !victim.Alive() {
		t.Error("a healthy session counts as dead")
	}
	if _, err := other.Query(pgtest.Context(t), "SELECT pg_terminate_backend($1)", victim.PID()); err != nil {
		t.Fatal(err)
	}
	if _, err := victim.Exec(pgtest.Context(t), "SELECT 1"); err == nil {
		t.Error("a killed session answered")
	}
	if _, err := victim.Exec(pgtest.Context(t), "SELECT 1"); err == nil || victim.Alive() {
		t.Error("a killed session came back")
	}
}

// secureServer is a server with TLS and passwords, on the loopback address.
func secureServer(t *testing.T) (port int, certFile string) {
	port = 9691
	ctx := pgtest.Context(t)
	s, err := cluster.Start(ctx, cluster.Options{TCPPort: port})
	if err != nil {
		t.Skip("needs the PostgreSQL programs on this machine:", err)
	}
	t.Cleanup(func() { s.Close() })
	d, err := s.Create(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := pgtest.Connect(t, d)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "drydock test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	certFile = filepath.Join(t.TempDir(), "root.crt")
	if err := os.WriteFile(certFile, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	// The server writes its own files, since it may run as another user.
	for name, content := range map[string]string{
		"server.crt": string(cert),
		"server.key": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})),
		"pg_hba.conf": "local all all trust\n" +
			"hostssl all scram_user 127.0.0.1/32 scram-sha-256\n" +
			"host all md5_user 127.0.0.1/32 md5\n" +
			"host all plain_user 127.0.0.1/32 password\n",
	} {
		lines := "VALUES"
		for i, line := range strings.Split(strings.TrimSpace(content), "\n") {
			if i > 0 {
				lines += ","
			}
			lines += " ('" + line + "')"
		}
		pgtest.Run(t, c, "COPY ("+lines+") TO PROGRAM 'umask 077; cat > "+name+"'")
	}
	pgtest.Run(t, c, "CREATE ROLE scram_user LOGIN PASSWORD 'päss word'")
	pgtest.Run(t, c, "CREATE ROLE plain_user LOGIN PASSWORD 'plain'")
	pgtest.Run(t, c, "SET password_encryption = 'md5'; CREATE ROLE md5_user LOGIN PASSWORD 'old'")
	pgtest.Run(t, c, "ALTER SYSTEM SET ssl = on")
	pgtest.Run(t, c, "SELECT pg_reload_conf()")
	return port, certFile
}

func TestLogin(t *testing.T) {
	port, certFile := secureServer(t)
	ctx := pgtest.Context(t)
	tests := []struct {
		name string
		cfg  pgwire.Config
		fail string // part of the error, or "" for success
	}{
		{"scram with channel binding", pgwire.Config{User: "scram_user", Password: "päss word", SSLMode: "require", ChannelBinding: "require"}, ""},
		{"scram without channel binding", pgwire.Config{User: "scram_user", Password: "päss word", SSLMode: "require", ChannelBinding: "disable"}, ""},
		{"known certificate", pgwire.Config{User: "scram_user", Password: "päss word", SSLMode: "verify-full", SSLRootCert: certFile}, ""},
		{"unknown certificate", pgwire.Config{User: "scram_user", Password: "päss word", SSLMode: "verify-full"}, "certificate"},
		{"unknown authority", pgwire.Config{User: "scram_user", Password: "päss word", SSLMode: "verify-ca"}, "certificate"},
		{"wrong password", pgwire.Config{User: "scram_user", Password: "wrong", SSLMode: "require"}, "28P01"},
		{"tls required by the server", pgwire.Config{User: "scram_user", Password: "päss word", SSLMode: "disable"}, "28000"},
		{"allow moves on to tls", pgwire.Config{User: "scram_user", Password: "päss word", SSLMode: "allow"}, ""},
		{"md5", pgwire.Config{User: "md5_user", Password: "old", SSLMode: "disable"}, ""},
		{"md5 cannot bind the channel", pgwire.Config{User: "md5_user", Password: "old", SSLMode: "require", ChannelBinding: "require"}, "channel binding"},
		{"clear text over tls", pgwire.Config{User: "plain_user", Password: "plain", SSLMode: "require"}, ""},
		{"clear text without tls", pgwire.Config{User: "plain_user", Password: "plain", SSLMode: "disable"}, "clear text"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.cfg.Host, test.cfg.Port, test.cfg.Database = "127.0.0.1", port, "postgres"
			var c *pgwire.Conn
			var err error
			// The new settings take a moment to arrive.
			for range 50 {
				if c, err = pgwire.Connect(ctx, test.cfg); err == nil || test.fail != "" && strings.Contains(err.Error(), test.fail) {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if test.fail != "" {
				if err == nil || !strings.Contains(err.Error(), test.fail) {
					t.Fatalf("got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			if _, err := c.Exec(short, "SELECT pg_sleep(30)"); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("cancelling gave %v", err)
			}
			pgtest.Run(t, c, "SELECT 1")
		})
	}
}
