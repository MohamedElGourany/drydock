package pgwire

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Row is one row of a result, in the text form of the server.
type Row [][]byte

// IsNull tells if field i is NULL.
func (r Row) IsNull(i int) bool { return r[i] == nil }

// String returns field i, or "" for NULL.
func (r Row) String(i int) string { return string(r[i]) }

// Bool returns field i, or false for NULL.
func (r Row) Bool(i int) bool { return string(r[i]) == "t" }

// Int returns field i, or 0 for NULL and for what is not a whole number.
func (r Row) Int(i int) int64 {
	n, _ := strconv.ParseInt(string(r[i]), 10, 64)
	return n
}

// Float returns field i, or 0 for NULL and for what is not a number.
func (r Row) Float(i int) float64 {
	f, _ := strconv.ParseFloat(string(r[i]), 64)
	return f
}

// Strings splits field i, an array of text such as {a,"b c"}.
func (r Row) Strings(i int) []string { return parseArray(string(r[i])) }

// Result is what one statement returned.
type Result struct {
	Columns []string
	Rows    []Row
	// Tag names the command and usually the number of rows, such as UPDATE 5.
	Tag string
}

// Affected is the number of rows in the tag, or 0.
func (r *Result) Affected() int64 {
	n, _ := strconv.ParseInt(r.Tag[strings.LastIndexByte(r.Tag, ' ')+1:], 10, 64)
	return n
}

// Exec runs one or more statements with the simple protocol. As in psql -c,
// several statements in one text form a single transaction, unless the text
// controls transactions itself.
func (c *Conn) Exec(ctx context.Context, sql string) ([]*Result, error) {
	return c.simple(ctx, sql, nil, nil)
}

// CopyFrom runs a COPY ... FROM STDIN and feeds it from r.
func (c *Conn) CopyFrom(ctx context.Context, sql string, r io.Reader) (*Result, error) {
	return last(c.simple(ctx, sql, r, nil))
}

// CopyTo runs a COPY ... TO STDOUT and writes the data to w.
func (c *Conn) CopyTo(ctx context.Context, sql string, w io.Writer) (*Result, error) {
	return last(c.simple(ctx, sql, nil, w))
}

func last(results []*Result, err error) (*Result, error) {
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return &Result{}, nil
	}
	return results[len(results)-1], nil
}

func (c *Conn) simple(ctx context.Context, sql string, in io.Reader, out io.Writer) ([]*Result, error) {
	if strings.IndexByte(sql, 0) >= 0 {
		return nil, errors.New("SQL cannot contain a zero byte")
	}
	return c.roundTrip(ctx, in, out, func() { c.send('Q', append([]byte(sql), 0)) })
}

// Query runs one statement with the extended protocol. Arguments replace $1, $2
// and so on. They can be strings, numbers, booleans, nil and lists of these.
func (c *Conn) Query(ctx context.Context, sql string, args ...any) (*Result, error) {
	values := make([]*string, len(args))
	for i, arg := range args {
		var err error
		if values[i], err = encode(arg); err != nil {
			return nil, fmt.Errorf("argument %d: %w", i+1, err)
		}
	}
	if len(values) > 65535 {
		return nil, errors.New("a statement can have at most 65535 arguments")
	}
	if strings.IndexByte(sql, 0) >= 0 {
		return nil, errors.New("SQL cannot contain a zero byte")
	}
	return last(c.roundTrip(ctx, nil, nil, func() {
		parse := append(append([]byte{0}, sql...), 0, 0, 0) // no name, no types
		bind := []byte{0, 0, 0, 0}                          // no names, all text
		bind = binary.BigEndian.AppendUint16(bind, uint16(len(values)))
		for _, v := range values {
			if v == nil {
				bind = binary.BigEndian.AppendUint32(bind, 0xFFFFFFFF)
				continue
			}
			bind = binary.BigEndian.AppendUint32(bind, uint32(len(*v)))
			bind = append(bind, *v...)
		}
		c.send('P', parse)
		c.send('B', append(bind, 0, 0))
		c.send('D', []byte{'P', 0})
		c.send('E', []byte{0, 0, 0, 0, 0})
		c.send('S', nil)
	}))
}

// ParamTypes asks the server which types the parameters of a statement have.
func (c *Conn) ParamTypes(ctx context.Context, sql string) ([]uint32, error) {
	c.describedParams = nil
	_, err := c.roundTrip(ctx, nil, nil, func() {
		c.send('P', append(append([]byte{0}, sql...), 0, 0, 0))
		c.send('D', []byte{'S', 0})
		c.send('S', nil)
	})
	return c.describedParams, err
}

// roundTrip sends what write queues and reads until the server is ready again.
func (c *Conn) roundTrip(ctx context.Context, in io.Reader, out io.Writer, write func()) ([]*Result, error) {
	if c.broken != nil {
		return nil, c.broken
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	done := c.watch(ctx)
	write()
	err := c.flush()
	var results []*Result
	if err == nil {
		results, err = c.collect(in, out)
	}
	done()
	var pgErr *Error
	var local localError
	switch {
	case err == nil:
		return results, nil
	case errors.As(err, &pgErr) || errors.As(err, &local):
		// The protocol is in order, only the statement failed.
	default:
		c.broken = fmt.Errorf("the connection was lost: %w", err)
		c.nc.Close()
		err = c.broken
	}
	// 57014 is query_canceled. The caller wants to know that this was the context.
	if ctx.Err() != nil && (pgErr == nil || pgErr.Code == "57014") {
		return results, ctx.Err()
	}
	return results, err
}

// localError is a problem on this side that leaves the connection usable.
type localError struct{ error }

func (e localError) Unwrap() error { return e.error }

func (c *Conn) collect(in io.Reader, out io.Writer) ([]*Result, error) {
	var results []*Result
	var failure error
	current := &Result{}
	for {
		kind, m, err := c.receive(maxMessage)
		if err != nil {
			return results, err
		}
		switch kind {
		case 'T':
			current.Columns = make([]string, m.uint16())
			for i := range current.Columns {
				current.Columns[i] = m.string()
				m.bytes(18)
			}
		case 'D':
			row := make(Row, m.uint16())
			for i := range row {
				if size := int32(m.uint32()); size >= 0 {
					row[i] = m.bytes(int(size))
				}
			}
			current.Rows = append(current.Rows, row)
		case 't':
			c.describedParams = make([]uint32, m.uint16())
			for i := range c.describedParams {
				c.describedParams[i] = m.uint32()
			}
		case 'C', 'I':
			if kind == 'C' {
				current.Tag = m.string()
			}
			results = append(results, current)
			current = &Result{}
		case 'E':
			// A FATAL error is followed by the end of the connection, not by 'Z'.
			e := parseError(m)
			failure = e
			if e.Severity == "FATAL" || e.Severity == "PANIC" {
				c.broken = e
				c.nc.Close()
				return results, e
			}
		case 'G':
			if err := c.copyIn(in); err != nil {
				return results, err
			}
		case 'd':
			if out != nil && failure == nil {
				if _, err := out.Write(m.rest()); err != nil {
					failure = localError{err}
				}
			}
		case 'W':
			return results, errors.New("the server wants to replicate, which is not supported")
		case 'Z':
			c.status = m.byte()
			return results, failure
		}
		if m.err != nil {
			return results, m.err
		}
	}
}

func (c *Conn) copyIn(in io.Reader) error {
	if in == nil {
		return c.sendNow('f', []byte("COPY FROM STDIN needs data\x00"))
	}
	buf := make([]byte, 64<<10)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			if err := c.sendNow('d', buf[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return c.sendNow('c', nil)
		}
		if err != nil {
			return c.sendNow('f', append([]byte("the data could not be read: "+err.Error()), 0))
		}
	}
}

// encode turns an argument into the text form of the server.
func encode(arg any) (*string, error) {
	var s string
	switch v := arg.(type) {
	case nil:
		return nil, nil
	case string:
		if strings.IndexByte(v, 0) >= 0 {
			return nil, errors.New("text cannot contain a zero byte")
		}
		s = v
	case bool:
		s = strconv.FormatBool(v)
	case int:
		s = strconv.Itoa(v)
	case int64:
		s = strconv.FormatInt(v, 10)
	case uint32:
		s = strconv.FormatUint(uint64(v), 10)
	case float64:
		s = strconv.FormatFloat(v, 'g', -1, 64)
	case []string:
		return encodeList(v)
	case []int:
		return encodeList(v)
	case []int64:
		return encodeList(v)
	case []uint32:
		return encodeList(v)
	default:
		return nil, fmt.Errorf("the type %T is not supported", arg)
	}
	return &s, nil
}

func encodeList[T any](list []T) (*string, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, item := range list {
		if i > 0 {
			b.WriteByte(',')
		}
		s, err := encode(any(item))
		if err != nil {
			return nil, err
		}
		b.WriteByte('"')
		for j := 0; j < len(*s); j++ {
			if (*s)[j] == '"' || (*s)[j] == '\\' {
				b.WriteByte('\\')
			}
			b.WriteByte((*s)[j])
		}
		b.WriteByte('"')
	}
	b.WriteByte('}')
	text := b.String()
	return &text, nil
}

// parseArray reads a flat array. NULL in it becomes "".
func parseArray(s string) []string {
	if len(s) < 2 || s[0] != '{' {
		return nil
	}
	s = s[1 : len(s)-1]
	if s == "" {
		return nil
	}
	var items []string
	var item strings.Builder
	quoted, wasQuoted := false, false
	end := func() {
		text := item.String()
		if !wasQuoted && text == "NULL" {
			text = ""
		}
		items = append(items, text)
		item.Reset()
		wasQuoted = false
	}
	for i := 0; i < len(s); i++ {
		switch ch := s[i]; {
		case ch == '\\' && i+1 < len(s):
			i++
			item.WriteByte(s[i])
		case ch == '"':
			quoted, wasQuoted = !quoted, true
		case ch == ',' && !quoted:
			end()
		default:
			item.WriteByte(ch)
		}
	}
	end()
	return items
}

// Alive tells, without waiting, if the server closed the connection.
func (c *Conn) Alive() bool {
	if c.broken != nil {
		return false
	}
	c.nc.SetReadDeadline(time.Now().Add(time.Millisecond))
	defer c.nc.SetReadDeadline(time.Time{})
	_, err := c.r.Peek(1)
	var timeout net.Error
	return err == nil || errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout())
}
