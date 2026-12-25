package advise

import (
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/sqltext"
)

// maxName is the length at which PostgreSQL cuts names off.
const maxName = 63

// derived makes a new name out of an old one.
func derived(name, suffix string) string {
	if len(name)+len(suffix) > maxName {
		name = strings.ToValidUTF8(name[:maxName-len(suffix)], "")
	}
	return name + suffix
}

// isName tells if a token stands for a name.
func isName(src string, t sqltext.Token, name string) bool {
	text := src[t.Start:t.End]
	switch t.Kind {
	case sqltext.Word:
		return strings.ToLower(text) == name
	case sqltext.Quoted:
		return text == `"`+strings.ReplaceAll(name, `"`, `""`)+`"`
	}
	return false
}

// rename replaces a name in an expression that the server has written. A name
// behind a dot or in front of a parenthesis is something else, such as the
// column of another table or a function.
func rename(src, from, to string) string {
	tokens, err := sqltext.Tokens(src)
	if err != nil {
		return src
	}
	var b strings.Builder
	for i, t := range tokens {
		text := src[t.Start:t.End]
		afterDot := i > 0 && src[tokens[i-1].Start:tokens[i-1].End] == "."
		called := i+1 < len(tokens) && src[tokens[i+1].Start:tokens[i+1].End] == "("
		if isName(src, t, from) && !afterDot && !called {
			text = to
		}
		b.WriteString(text)
	}
	return b.String()
}

// indexParts takes a definition of pg_get_indexdef apart, which always looks like
// CREATE [UNIQUE] INDEX name ON [ONLY] table USING method (columns) ...
func indexParts(def string) (head, name, rest string) {
	tokens, err := sqltext.Tokens(def)
	if err != nil {
		return "", "", ""
	}
	seen := false
	for _, t := range tokens {
		if seen && (t.Kind == sqltext.Word || t.Kind == sqltext.Quoted) {
			return def[:t.Start], def[t.Start:t.End], def[t.End:]
		}
		seen = seen || isName(def, t, "index")
	}
	return "", "", ""
}

// concurrently turns the definition of an index into a command that does not
// block writes, with another name and, if from is given, another column.
func concurrently(def, name, from, to string) string {
	head, _, rest := indexParts(def)
	if from != "" {
		if on, columns, ok := strings.Cut(rest, " USING "); ok {
			rest = on + " USING " + rename(columns, from, catalog.Quote(to))
		}
	}
	return head + "CONCURRENTLY " + catalog.Quote(name) + rest
}

// using finds the expression behind USING in ALTER COLUMN ... TYPE ... USING. It
// returns "" if there is none, and false if there are several.
func using(statement string) (string, bool) {
	tokens, err := sqltext.Tokens(statement)
	if err != nil {
		return "", false
	}
	found, start, depth := "", -1, 0
	count := 0
	for _, t := range tokens {
		text := statement[t.Start:t.End]
		switch {
		case text == "(":
			depth++
		case text == ")":
			depth--
		case depth == 0 && start < 0 && isName(statement, t, "using"):
			start = t.End
			count++
		case depth == 0 && start >= 0 && text == ",":
			found, start = statement[start:t.Start], -1
		}
	}
	if start >= 0 {
		found = statement[start:]
	}
	return strings.TrimSpace(found), count <= 1
}

// clauses splits UPDATE t SET ... WHERE ... or DELETE FROM t WHERE .... It
// returns false for anything with joins, CTEs or RETURNING.
func clauses(statement string) (head, where string, ok bool) {
	tokens, err := sqltext.Tokens(statement)
	if err != nil {
		return "", "", false
	}
	depth, from := 0, 0
	head = statement
	for _, t := range tokens {
		switch text := statement[t.Start:t.End]; {
		case text == "(":
			depth++
		case text == ")":
			depth--
		case t.Kind != sqltext.Word || depth > 0:
		case strings.EqualFold(text, "from"):
			from++
		case strings.EqualFold(text, "using"), strings.EqualFold(text, "returning"), strings.EqualFold(text, "with"):
			return "", "", false
		case strings.EqualFold(text, "where"):
			head, where = statement[:t.Start], strings.TrimSpace(statement[t.End:])
		}
	}
	switch words := sqltext.Words(statement, 1); {
	case len(words) == 0:
		return "", "", false
	case words[0] == "UPDATE" && from == 0, words[0] == "DELETE" && from == 1:
		return strings.TrimSpace(head), where, true
	}
	return "", "", false
}

// insertWord puts a word behind the first token with a given name.
func insertWord(statement, after, word string) string {
	tokens, err := sqltext.Tokens(statement)
	if err != nil {
		return statement
	}
	for _, t := range tokens {
		if isName(statement, t, after) {
			return statement[:t.End] + " " + word + statement[t.End:]
		}
	}
	return statement
}

// dollarQuote wraps a function body in a quote that it does not contain.
func dollarQuote(body string) string {
	tag := "$$"
	for strings.Contains(body, tag) {
		tag = "$x" + tag[1:]
	}
	return tag + body + tag
}
