// Package sqltext reads SQL the way PostgreSQL's own lexer does, as far as it
// takes to find out where a statement ends and which words it is made of.
//
// It is not a parser. What a statement does is for the server to say. The one
// decision that has to be made on the text is which statements refuse to run in
// a transaction, because that is a decision about how to run them.
package sqltext

import (
	"fmt"
	"strings"
)

// Kind is the kind of a token.
type Kind int

const (
	Space   Kind = iota
	Comment      // -- to the end of the line, or /* nested */
	Word         // a keyword or a name without quotes
	Quoted       // a "name"
	String       // 'text', E'text', B'01', $tag$text$tag$
	Number
	Param  // $1
	Symbol // one character of punctuation or of an operator
)

// Token is a piece of the source.
type Token struct {
	Kind       Kind
	Start, End int
}

// SyntaxError is something that never ends, or that Drydock cannot run.
type SyntaxError struct {
	Line    int
	Message string
}

func (e *SyntaxError) Error() string { return fmt.Sprintf("line %d: %s", e.Line, e.Message) }

func lineAt(src string, offset int) int { return 1 + strings.Count(src[:offset], "\n") }

func isSpace(c byte) bool { return strings.IndexByte(" \t\n\r\f\v", c) >= 0 }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isNameStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isNamePart(c byte) bool { return isNameStart(c) || isDigit(c) || c == '$' }

// Tokens splits src completely: the tokens, joined, give src again.
func Tokens(src string) ([]Token, error) {
	var tokens []Token
	for pos := 0; pos < len(src); {
		t, err := next(src, pos)
		if err != nil {
			return tokens, err
		}
		tokens = append(tokens, t)
		pos = t.End
	}
	return tokens, nil
}

// next reads the token at pos, which must be inside src.
func next(src string, pos int) (Token, error) {
	c := src[pos]
	rest := src[pos:]
	token := func(kind Kind, end int) (Token, error) {
		if end < 0 {
			what := map[Kind]string{Comment: "comment", Quoted: "quoted name", String: "string"}[kind]
			return Token{}, &SyntaxError{lineAt(src, pos), "this " + what + " never ends"}
		}
		return Token{kind, pos, end}, nil
	}
	switch {
	case isSpace(c):
		end := pos + 1
		for end < len(src) && isSpace(src[end]) {
			end++
		}
		return token(Space, end)
	case strings.HasPrefix(rest, "--"):
		return token(Comment, lineEnd(src, pos))
	case strings.HasPrefix(rest, "/*"):
		return token(Comment, blockCommentEnd(src, pos))
	case c == '\'':
		return token(String, quotedEnd(src, pos, '\'', false))
	case c == '"':
		return token(Quoted, quotedEnd(src, pos, '"', false))
	case c == '$':
		if tag := dollarTag(rest); tag != "" {
			end := strings.Index(rest[len(tag):], tag)
			if end < 0 {
				return token(String, -1)
			}
			return token(String, pos+2*len(tag)+end)
		}
		end := pos + 1
		for end < len(src) && isDigit(src[end]) {
			end++
		}
		if end > pos+1 {
			return token(Param, end)
		}
		return token(Symbol, end)
	case len(rest) > 1 && rest[1] == '\'' && strings.IndexByte("eEbBxXnN", c) >= 0:
		return token(String, quotedEnd(src, pos+1, '\'', c == 'e' || c == 'E'))
	case len(rest) > 2 && (c == 'u' || c == 'U') && rest[1] == '&' && rest[2] == '\'':
		return token(String, quotedEnd(src, pos+2, '\'', false))
	case len(rest) > 2 && (c == 'u' || c == 'U') && rest[1] == '&' && rest[2] == '"':
		return token(Quoted, quotedEnd(src, pos+2, '"', false))
	case isNameStart(c):
		end := pos + 1
		for end < len(src) && isNamePart(src[end]) {
			end++
		}
		return token(Word, end)
	case isDigit(c) || c == '.' && len(rest) > 1 && isDigit(rest[1]):
		return token(Number, numberEnd(src, pos))
	}
	return token(Symbol, pos+1)
}

func lineEnd(src string, pos int) int {
	if i := strings.IndexAny(src[pos:], "\r\n"); i >= 0 {
		return pos + i
	}
	return len(src)
}

// blockCommentEnd knows that comments nest, unlike in C.
func blockCommentEnd(src string, pos int) int {
	depth := 0
	for pos < len(src) {
		switch {
		case strings.HasPrefix(src[pos:], "/*"):
			depth++
			pos += 2
		case strings.HasPrefix(src[pos:], "*/"):
			depth--
			pos += 2
			if depth == 0 {
				return pos
			}
		default:
			pos++
		}
	}
	return -1
}

// quotedEnd finds the end of a string or name that opens at pos. A doubled quote
// is a part of it. With escapes, so is a quote behind a backslash.
func quotedEnd(src string, pos int, quote byte, escapes bool) int {
	for pos++; pos < len(src); pos++ {
		switch {
		case escapes && src[pos] == '\\':
			pos++
		case src[pos] != quote:
		case pos+1 < len(src) && src[pos+1] == quote:
			pos++
		case escapes:
			// A string goes on behind a line break, and an E string stays one.
			if next := continuation(src, pos+1); next >= 0 {
				pos = next
				continue
			}
			return pos + 1
		default:
			return pos + 1
		}
	}
	return -1
}

// continuation returns the position of the quote that continues a string which
// closed just before pos, or -1. At least one line break has to lie between them.
func continuation(src string, pos int) int {
	broken := false
	for pos < len(src) {
		switch {
		case src[pos] == '\n' || src[pos] == '\r':
			broken = true
			pos++
		case isSpace(src[pos]):
			pos++
		case strings.HasPrefix(src[pos:], "--"):
			pos = lineEnd(src, pos)
		case src[pos] == '\'' && broken:
			return pos
		default:
			return -1
		}
	}
	return -1
}

// dollarTag returns the $tag$ at the beginning of s, or "".
func dollarTag(s string) string {
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == '$':
			return s[:i+1]
		case i == 1 && !isNameStart(s[i]), !isNameStart(s[i]) && !isDigit(s[i]):
			return ""
		}
	}
	return ""
}

func numberEnd(src string, pos int) int {
	start := pos
	for pos < len(src) {
		c := src[pos]
		switch {
		case isDigit(c) || c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
		case c == '.' && !strings.HasPrefix(src[pos:], ".."):
		case (c == '+' || c == '-') && (src[pos-1] == 'e' || src[pos-1] == 'E') &&
			pos+1 < len(src) && isDigit(src[pos+1]) && !strings.HasPrefix(src[start:], "0x"):
		default:
			return pos
		}
		pos++
	}
	return pos
}
