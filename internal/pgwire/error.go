package pgwire

import (
	"errors"
	"strconv"
	"strings"
)

// Error is an error, a warning or a notice from the server.
type Error struct {
	Severity string
	Code     string // SQLSTATE
	Message  string
	Detail   string
	Hint     string
	Where    string
	// Position counts characters of the query from 1, or is 0.
	Position   int
	Schema     string
	Table      string
	Column     string
	Constraint string
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Message)
	if e.Code != "" {
		b.WriteString(" (SQLSTATE " + e.Code + ")")
	}
	for _, extra := range []string{e.Detail, e.Hint} {
		if extra != "" {
			b.WriteString(". " + strings.TrimSuffix(extra, "."))
		}
	}
	return b.String()
}

// Code returns the SQLSTATE of an error from the server, or "".
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func parseError(m *message) *Error {
	e := &Error{}
	for {
		kind := m.byte()
		if kind == 0 {
			return e
		}
		value := m.string()
		switch kind {
		case 'V':
			e.Severity = value
		case 'S':
			if e.Severity == "" { // V is the same, but never translated
				e.Severity = value
			}
		case 'C':
			e.Code = value
		case 'M':
			e.Message = value
		case 'D':
			e.Detail = value
		case 'H':
			e.Hint = value
		case 'W':
			e.Where = value
		case 'P':
			e.Position, _ = strconv.Atoi(value)
		case 's':
			e.Schema = value
		case 't':
			e.Table = value
		case 'c':
			e.Column = value
		case 'n':
			e.Constraint = value
		}
	}
}
