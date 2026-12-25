package sqltext

import (
	"strings"
)

// Statement is one statement of a file.
type Statement struct {
	// Text has no semicolon, and no comments around it.
	Text string
	// Offset and Line say where Text begins in the file.
	Offset, Line int
	// Data is what follows a COPY ... FROM STDIN in a dump. It is nil elsewhere.
	Data *string
}

// Split cuts a file into statements. It fails on strings and comments that never
// end, and on commands that only psql understands.
func Split(src string) ([]Statement, error) {
	var statements []Statement
	start, end := -1, 0 // of the current statement
	parens := 0
	var body bodyTracker
	finish := func() {
		if start >= 0 {
			statements = append(statements, Statement{Text: src[start:end], Offset: start, Line: lineAt(src, start)})
		}
		start, parens, body = -1, 0, bodyTracker{}
	}
	for pos := 0; pos < len(src); {
		if start < 0 && src[pos] == '\\' {
			next, err := skipMeta(src, pos)
			if err != nil {
				return nil, err
			}
			pos = next
			continue
		}
		t, err := next(src, pos)
		if err != nil {
			return nil, err
		}
		pos = t.End
		if t.Kind == Space || t.Kind == Comment {
			continue
		}
		if t.Kind == Symbol {
			switch src[t.Start] {
			case '(':
				parens++
			case ')':
				parens = max(parens-1, 0)
			case ';':
				if parens > 0 || body.depth > 0 {
					break
				}
				finish()
				if n := len(statements); n > 0 && copiesFromStdin(statements[n-1].Text) {
					var data string
					data, pos = copyData(src, pos)
					statements[n-1].Data = &data
				}
				continue
			}
		}
		if t.Kind == Word && parens == 0 {
			body.word(src[t.Start:t.End])
		}
		if start < 0 {
			start = t.Start
		}
		end = t.End
	}
	finish()
	return statements, nil
}

// bodyTracker follows BEGIN ATOMIC ... END, the body of an SQL function that is
// not a string. The semicolons in it do not end the statement.
type bodyTracker struct {
	words    [4]string // the first ones of the statement
	count    int
	previous string
	depth    int
}

func (b *bodyTracker) word(w string) {
	w = strings.ToUpper(w)
	if b.count < len(b.words) {
		b.words[b.count] = w
	}
	b.count++
	defer func() { b.previous = w }()
	what := b.words[1]
	if what == "OR" && b.words[2] == "REPLACE" {
		what = b.words[3]
	}
	if b.words[0] != "CREATE" || what != "FUNCTION" && what != "PROCEDURE" {
		return
	}
	switch {
	case w == "ATOMIC" && b.previous == "BEGIN" && b.depth == 0:
		b.depth = 1
	case w == "CASE" && b.depth > 0:
		b.depth++
	case w == "END" && b.depth > 0:
		b.depth--
	}
}

// skipMeta passes over a psql command that changes nothing for us. pg_dump
// writes \restrict and \unrestrict around its output.
func skipMeta(src string, pos int) (int, error) {
	end := lineEnd(src, pos)
	name, _, _ := strings.Cut(src[pos:end], " ")
	switch strings.TrimSpace(name) {
	case `\restrict`, `\unrestrict`, `\set`, `\unset`, `\echo`, `\pset`, `\timing`, `\.`:
		return end, nil
	}
	return 0, &SyntaxError{lineAt(src, pos), "the psql command " + name + " is not supported, only SQL"}
}

func copiesFromStdin(text string) bool {
	words := Words(text, 0)
	if len(words) == 0 || words[0] != "COPY" {
		return false
	}
	for i := 1; i < len(words); i++ {
		if words[i] == "STDIN" && words[i-1] == "FROM" {
			return true
		}
	}
	return false
}

// copyData returns the lines behind a COPY statement, up to a line with \. only.
func copyData(src string, pos int) (string, int) {
	if i := strings.IndexByte(src[pos:], '\n'); i >= 0 {
		pos += i + 1
	} else {
		return "", len(src)
	}
	for at := pos; at < len(src); {
		end := len(src)
		if i := strings.IndexByte(src[at:], '\n'); i >= 0 {
			end = at + i + 1
		}
		if strings.TrimRight(src[at:end], "\r\n") == `\.` {
			return src[pos:at], end
		}
		at = end
	}
	return src[pos:], len(src)
}

// Words returns the first n keywords and names of a text in upper case, or all
// of them if n is 0. Quoted names are returned as they are, with the quotes.
func Words(text string, n int) []string {
	var words []string
	for pos := 0; pos < len(text) && (n == 0 || len(words) < n); {
		t, err := next(text, pos)
		if err != nil {
			break
		}
		pos = t.End
		switch t.Kind {
		case Word:
			words = append(words, strings.ToUpper(text[t.Start:t.End]))
		case Quoted:
			words = append(words, text[t.Start:t.End])
		}
	}
	return words
}

// Compact puts a statement on one line, without comments. Strings stay as they are.
func Compact(text string) string {
	var b strings.Builder
	gap := false
	for pos := 0; pos < len(text); {
		t, err := next(text, pos)
		if err != nil {
			b.WriteString(text[pos:])
			break
		}
		pos = t.End
		if t.Kind == Space || t.Kind == Comment {
			gap = b.Len() > 0
			continue
		}
		if gap {
			b.WriteByte(' ')
			gap = false
		}
		b.WriteString(text[t.Start:t.End])
	}
	return b.String()
}
