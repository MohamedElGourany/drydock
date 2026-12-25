// Package pgwire talks to PostgreSQL over its wire protocol, version 3.0, with
// the standard library only.
//
// It covers what Drydock needs and nothing more: the simple and the extended
// query protocol with values in text form, SCRAM-SHA-256 with channel binding,
// TLS, cancelling, notices and COPY. There is no pool and no database/sql driver.
package pgwire

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const (
	protocolVersion = 3 << 16
	sslRequestCode  = 80877103
	cancelCode      = 80877102

	// maxHandshake limits messages before the login, when anyone may be answering.
	maxHandshake = 64 << 10
	maxMessage   = 1 << 30

	// cancelGrace is how long a cancelled query may take to stop.
	cancelGrace = 5 * time.Second
)

// Conn is one session. It is not safe for concurrent use, except for Cancel.
type Conn struct {
	cfg    Config
	nc     net.Conn
	r      *bufio.Reader
	out    []byte
	pid    int
	secret []byte
	params map[string]string
	status byte
	// describedParams holds the answer to ParamTypes.
	describedParams []uint32
	// broken is set when the two sides may disagree about the state of the
	// protocol. Nothing can be sent after that.
	broken error

	// OnNotice receives notices and warnings, if set.
	OnNotice func(*Error)
}

// Connect opens a session.
func Connect(ctx context.Context, cfg Config) (*Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, cmpDuration(cfg.ConnectTimeout, 10*time.Second))
	defer cancel()
	c, err := connect(ctx, cfg, cfg.SSLMode)
	var pgErr *Error
	// prefer and allow try the other way when the server turns the first one down.
	if errors.As(err, &pgErr) && pgErr.Code == "28000" {
		switch cfg.SSLMode {
		case "allow":
			c, err = connect(ctx, cfg, "require")
		case "prefer":
			c, err = connect(ctx, cfg, "disable")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("cannot connect to %s: %w", cfg, err)
	}
	return c, nil
}

func cmpDuration(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

func dial(ctx context.Context, cfg Config) (net.Conn, error) {
	var d net.Dialer
	if cfg.unixSocket() {
		return d.DialContext(ctx, "unix", filepath.Join(cfg.Host, ".s.PGSQL."+strconv.Itoa(cfg.Port)))
	}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
}

func connect(ctx context.Context, cfg Config, sslMode string) (*Conn, error) {
	nc, err := dial(ctx, cfg)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { nc.SetDeadline(time.Unix(1, 0)) })
	c, err := handshake(ctx, cfg, sslMode, nc)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		nc.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return c, nil
}

func handshake(ctx context.Context, cfg Config, sslMode string, nc net.Conn) (*Conn, error) {
	var binding []byte
	if !cfg.unixSocket() && sslMode != "disable" && sslMode != "allow" {
		tlsConn, err := startTLS(ctx, cfg, sslMode, nc)
		if err != nil {
			return nil, err
		}
		if tlsConn != nil {
			binding = endpointBinding(tlsConn.ConnectionState())
			nc = tlsConn
		}
	}
	c := &Conn{cfg: cfg, nc: nc, r: bufio.NewReaderSize(nc, 32<<10), params: map[string]string{}}
	if err := c.login(binding); err != nil {
		return nil, err
	}
	return c, nil
}

// startTLS asks for TLS. It returns nil if the server has none and sslMode allows that.
func startTLS(ctx context.Context, cfg Config, sslMode string, nc net.Conn) (*tls.Conn, error) {
	request := binary.BigEndian.AppendUint32(nil, 8)
	request = binary.BigEndian.AppendUint32(request, sslRequestCode)
	if _, err := nc.Write(request); err != nil {
		return nil, err
	}
	// Exactly one byte is read, straight from the socket. Whatever someone in the
	// middle put behind it is then read by the TLS code, which rejects it.
	var answer [1]byte
	if _, err := io.ReadFull(nc, answer[:]); err != nil {
		return nil, err
	}
	switch {
	case answer[0] == 'N' && sslMode == "prefer":
		return nil, nil
	case answer[0] == 'N':
		return nil, fmt.Errorf("the server does not support TLS, and sslmode is %s", sslMode)
	case answer[0] != 'S':
		return nil, errors.New("the server does not speak the PostgreSQL protocol")
	}
	conf, err := tlsConfig(cfg, sslMode)
	if err != nil {
		return nil, err
	}
	conn := tls.Client(nc, conf)
	if err := conn.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return conn, nil
}

func tlsConfig(cfg Config, sslMode string) (*tls.Config, error) {
	conf := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
	if cfg.SSLRootCert != "" && cfg.SSLRootCert != "system" {
		pem, err := os.ReadFile(cfg.SSLRootCert)
		if err != nil {
			return nil, err
		}
		conf.RootCAs = x509.NewCertPool()
		if !conf.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s contains no certificate", cfg.SSLRootCert)
		}
		if sslMode == "require" {
			sslMode = "verify-ca" // as libpq does
		}
	}
	if sslMode == "verify-full" {
		return conf, nil
	}
	conf.InsecureSkipVerify = true
	if sslMode == "verify-ca" {
		conf.VerifyConnection = func(state tls.ConnectionState) error {
			options := x509.VerifyOptions{Roots: conf.RootCAs, Intermediates: x509.NewCertPool()}
			for _, cert := range state.PeerCertificates[1:] {
				options.Intermediates.AddCert(cert)
			}
			_, err := state.PeerCertificates[0].Verify(options)
			return err
		}
	}
	return conf, nil
}

func (c *Conn) login(binding []byte) error {
	body := binary.BigEndian.AppendUint32(nil, protocolVersion)
	params := map[string]string{"user": c.cfg.User, "database": c.cfg.Database, "client_encoding": "UTF8"}
	for k, v := range c.cfg.Params {
		params[k] = v
	}
	for k, v := range params {
		body = append(append(append(append(body, k...), 0), v...), 0)
	}
	body = append(body, 0)
	message := binary.BigEndian.AppendUint32(nil, uint32(len(body)+4))
	if _, err := c.nc.Write(append(message, body...)); err != nil {
		return err
	}
	if err := c.authenticate(binding); err != nil {
		return err
	}
	for {
		kind, m, err := c.receive(maxHandshake)
		if err != nil {
			return err
		}
		switch kind {
		case 'K':
			c.pid = int(int32(m.uint32()))
			c.secret = append([]byte(nil), m.rest()...)
		case 'Z':
			c.status = m.byte()
			return m.err
		case 'E':
			return parseError(m)
		}
		if m.err != nil {
			return m.err
		}
	}
}

func (c *Conn) authenticate(binding []byte) error {
	var exchange *scram
	verified := false
	for {
		kind, m, err := c.receive(maxHandshake)
		if err != nil {
			return err
		}
		if kind == 'E' {
			return parseError(m)
		}
		if kind != 'R' {
			return fmt.Errorf("unexpected message %q during the login", kind)
		}
		switch method := m.uint32(); method {
		case 0:
			if exchange != nil && !verified {
				return errors.New("the server skipped proving that it knows the password")
			}
			if c.cfg.ChannelBinding == "require" && (exchange == nil || exchange.mechanism != scramSHA256Plus) {
				return errors.New("channel binding is required, but the server did not use it")
			}
			return m.err
		case 3:
			if _, secure := c.nc.(*tls.Conn); !secure && !c.cfg.unixSocket() {
				return errors.New("the server asks for the password in clear text over a connection without TLS")
			}
			err = c.sendNow('p', append([]byte(c.cfg.Password), 0))
		case 5:
			salt := m.bytes(4)
			inner := md5.Sum([]byte(string(c.cfg.Password) + c.cfg.User))
			outer := md5.Sum(append([]byte(hex.EncodeToString(inner[:])), salt...))
			err = c.sendNow('p', append([]byte("md5"+hex.EncodeToString(outer[:])), 0))
		case 10:
			var offered []string
			for name := m.string(); name != "" && m.err == nil; name = m.string() {
				offered = append(offered, name)
			}
			if exchange, err = newScram(offered, c.cfg.Password, binding, c.cfg.ChannelBinding); err != nil {
				return err
			}
			first := exchange.first()
			body := append([]byte(exchange.mechanism), 0)
			body = binary.BigEndian.AppendUint32(body, uint32(len(first)))
			err = c.sendNow('p', append(body, first...))
		case 11, 12:
			if exchange == nil {
				return errors.New("the server continues a login that was not started")
			}
			if method == 12 {
				if err := exchange.verify(m.rest()); err != nil {
					return err
				}
				verified = true
				continue
			}
			var final []byte
			if final, err = exchange.final(m.rest()); err == nil {
				err = c.sendNow('p', final)
			}
		default:
			return fmt.Errorf("the server asks for login method %d, which is not supported", method)
		}
		if err != nil {
			return err
		}
	}
}

// PID is the process on the server that serves this session.
func (c *Conn) PID() int { return c.pid }

// Param returns a setting that the server reported, such as server_version.
func (c *Conn) Param(name string) string { return c.params[name] }

// InTransaction tells if a transaction block is open, also a failed one.
func (c *Conn) InTransaction() bool { return c.status == 'T' || c.status == 'E' }

// Failed tells if the open transaction block can only be rolled back.
func (c *Conn) Failed() bool { return c.status == 'E' }

// Close ends the session.
func (c *Conn) Close() error {
	if c.broken == nil {
		c.nc.SetWriteDeadline(time.Now().Add(time.Second))
		c.sendNow('X', nil)
		c.broken = errors.New("the connection is closed")
	}
	return c.nc.Close()
}

// Cancel asks the server to stop what this session is doing. It uses a connection
// of its own, and may be called from another goroutine.
func (c *Conn) Cancel(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, cancelGrace)
	defer cancel()
	nc, err := dial(ctx, c.cfg)
	if err != nil {
		return err
	}
	defer nc.Close()
	deadline, _ := ctx.Deadline()
	nc.SetDeadline(deadline)
	if _, secure := c.nc.(*tls.Conn); secure {
		mode := c.cfg.SSLMode
		if mode == "allow" {
			mode = "prefer"
		}
		if tlsConn, err := startTLS(ctx, c.cfg, mode, nc); err != nil {
			return err
		} else if tlsConn != nil {
			nc = tlsConn
		}
	}
	m := binary.BigEndian.AppendUint32(nil, uint32(12+len(c.secret)))
	m = binary.BigEndian.AppendUint32(m, cancelCode)
	m = binary.BigEndian.AppendUint32(m, uint32(c.pid))
	if _, err := nc.Write(append(m, c.secret...)); err != nil {
		return err
	}
	// The server closes the connection after it has sent the signal. Waiting for
	// that keeps the signal from hitting the next query instead.
	io.Copy(io.Discard, nc)
	return nil
}

// watch cancels the running query when ctx ends. The returned function must be
// called when the query is over.
func (c *Conn) watch(ctx context.Context) (done func()) {
	if ctx.Done() == nil {
		return func() {}
	}
	var wait sync.WaitGroup
	wait.Add(1)
	stop := context.AfterFunc(ctx, func() {
		defer wait.Done()
		if err := c.Cancel(context.WithoutCancel(ctx)); err != nil {
			c.nc.SetReadDeadline(time.Now())
			return
		}
		c.nc.SetReadDeadline(time.Now().Add(cancelGrace))
	})
	return func() {
		if stop() {
			return
		}
		wait.Wait()
		c.nc.SetReadDeadline(time.Time{})
	}
}

// receive reads one message. Settings and notices, which may come at any time,
// are dealt with here.
func (c *Conn) receive(limit int) (byte, *message, error) {
	for {
		var head [5]byte
		if _, err := io.ReadFull(c.r, head[:]); err != nil {
			return 0, nil, err
		}
		size := int(binary.BigEndian.Uint32(head[1:])) - 4
		if size < 0 || size > limit {
			return 0, nil, fmt.Errorf("the server sent a message of %d bytes, which is not valid here", size)
		}
		body, err := readBody(c.r, size)
		if err != nil {
			return 0, nil, err
		}
		m := &message{data: body}
		switch head[0] {
		case 'S':
			name, value := m.string(), m.string()
			c.params[name] = value
		case 'N':
			if c.OnNotice != nil {
				c.OnNotice(parseError(m))
			}
		case 'A': // NOTIFY, which nothing here listens to
		default:
			return head[0], m, nil
		}
		if m.err != nil {
			return 0, nil, m.err
		}
	}
}

// readBody does not trust the size: memory grows only as data arrives.
func readBody(r io.Reader, size int) ([]byte, error) {
	const step = 1 << 20
	body := make([]byte, min(size, step))
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	for len(body) < size {
		part := make([]byte, min(size-len(body), len(body)))
		if _, err := io.ReadFull(r, part); err != nil {
			return nil, err
		}
		body = append(body, part...)
	}
	return body, nil
}

func (c *Conn) send(kind byte, body []byte) {
	c.out = append(c.out, kind)
	c.out = binary.BigEndian.AppendUint32(c.out, uint32(len(body)+4))
	c.out = append(c.out, body...)
}

func (c *Conn) flush() error {
	_, err := c.nc.Write(c.out)
	c.out = c.out[:0]
	return err
}

func (c *Conn) sendNow(kind byte, body []byte) error {
	c.send(kind, body)
	return c.flush()
}

// message reads the fields of a message. After the first error it returns zeros.
type message struct {
	data []byte
	err  error
}

func (m *message) bytes(n int) []byte {
	if n < 0 || n > len(m.data) {
		m.fail()
		return nil
	}
	b := m.data[:n]
	m.data = m.data[n:]
	return b
}

func (m *message) fail() {
	m.data = nil
	if m.err == nil {
		m.err = errors.New("the server sent a message that is too short")
	}
}

func (m *message) rest() []byte { return m.bytes(len(m.data)) }

func (m *message) byte() byte {
	if b := m.bytes(1); b != nil {
		return b[0]
	}
	return 0
}

func (m *message) uint16() int {
	if b := m.bytes(2); b != nil {
		return int(binary.BigEndian.Uint16(b))
	}
	return 0
}

func (m *message) uint32() uint32 {
	if b := m.bytes(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (m *message) string() string {
	for i, b := range m.data {
		if b == 0 {
			s := string(m.data[:i])
			m.data = m.data[i+1:]
			return s
		}
	}
	m.fail()
	return ""
}
