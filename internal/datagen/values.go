package datagen

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/MohamedElGourany/drydock/internal/catalog"
	"github.com/MohamedElGourany/drydock/internal/stats"
)

// typeInfo is what the generator has to know about a type.
type typeInfo struct {
	oid    uint32
	name   string // of the base type, such as int4
	sql    string // the type itself, for casts
	kind   string // typtype: b, e, d, r, c
	group  string // typcategory: S for text, N for numbers, D for dates
	base   uint32 // of a domain
	elem   uint32 // of an array
	labels int    // of an enum
	checks []string
}

// generator makes a value out of a row number.
type generator struct {
	// expr is an SQL expression with %s in the place of the number, which is a
	// bigint that begins at 1. Different numbers give different values, as long
	// as they are not above size.
	expr string
	// size is how many values there are, or 0 if there are plenty.
	size int64
}

func (g generator) at(number string) string { return strings.ReplaceAll(g.expr, "%s", number) }

var modifier = regexp.MustCompile(`\((\d+)(?:,(-?\d+))?\)`)

// forType returns a generator for a type, or false if there is none.
func (f *filler) forType(c *catalog.Column, width int) (generator, bool) {
	t, ok := f.types[c.TypeOID]
	if !ok {
		return generator{}, false
	}
	limit, scale := 0, 0
	if m := modifier.FindStringSubmatch(c.Type); m != nil {
		limit, _ = strconv.Atoi(m[1])
		scale, _ = strconv.Atoi(m[2])
	}
	g, ok := f.forInfo(t, strings.ToLower(c.Name), limit, scale, width)
	if !ok {
		return g, false
	}
	g.expr = "(" + g.expr + ")::" + c.Type
	return g, true
}

func (f *filler) forInfo(t typeInfo, name string, limit, scale, width int) (generator, bool) {
	switch t.kind {
	case "e":
		if t.labels == 0 {
			return generator{}, false
		}
		return generator{fmt.Sprintf("(enum_range(NULL::%s))[1 + (%%s - 1) %% %d]", t.sql, t.labels), int64(t.labels)}, true
	case "d":
		base, ok := f.types[t.base]
		if !ok {
			return generator{}, false
		}
		if m := modifier.FindStringSubmatch(t.name); m != nil {
			limit, _ = strconv.Atoi(m[1])
			scale, _ = strconv.Atoi(m[2])
		}
		g, ok := f.forInfo(base, name, limit, scale, width)
		if ok && len(t.checks) > 0 {
			hint := readChecks("value", t.checks)
			g = hint.apply(g, base.name)
		}
		return g, ok
	}
	if t.elem != 0 && strings.HasPrefix(t.name, "_") {
		g, ok := f.forInfo(f.types[t.elem], name, 0, 0, 0)
		g.expr = "ARRAY[" + g.expr + "]"
		return g, ok
	}
	plenty := func(expr string) (generator, bool) { return generator{expr, 0}, true }
	switch t.name {
	case "int2":
		return generator{"%s", 32767}, true
	case "int4":
		return generator{"%s", 2147483647}, true
	case "int8", "oid", "float8":
		return plenty("%s")
	case "float4":
		return generator{"%s", 1 << 24}, true
	case "numeric":
		if digits := limit - scale; limit > 0 && digits < 18 {
			size := int64(1)
			for range digits {
				size *= 10
			}
			return generator{"%s", max(size-1, 1)}, true
		}
		return plenty("%s")
	case "money":
		return plenty("%s::numeric")
	case "bool":
		return generator{"%s % 2 = 0", 2}, true
	case "text", "varchar", "bpchar", "citext", "name":
		return textGenerator(name, limit, width), true
	case "date":
		return generator{"date '2020-01-01' + %s::int", 1_000_000}, true
	case "timestamp", "timestamptz":
		return plenty("timestamptz '2020-01-01 00:00:00+00' + %s * interval '37 seconds'")
	case "time", "timetz":
		return generator{"time '00:00' + %s * interval '1 second'", 86399}, true
	case "interval":
		return plenty("%s * interval '1 second'")
	case "uuid":
		return plenty("md5(%s::text)::uuid")
	case "json", "jsonb":
		return plenty("jsonb_build_object('id', %s, 'note', md5(%s::text))")
	case "bytea":
		return plenty("decode(md5(%s::text), 'hex')")
	case "inet", "cidr":
		return generator{"inet '10.0.0.0' + %s", 1 << 24}, true
	case "macaddr":
		return plenty("left(md5(%s::text), 12)")
	case "int4range":
		return generator{"int4range(%s::int, %s::int + 1)", 2147483646}, true
	case "int8range":
		return plenty("int8range(%s, %s + 1)")
	case "numrange":
		return plenty("numrange(%s, %s + 1)")
	case "daterange":
		return generator{"daterange(date '2020-01-01' + %s::int, date '2020-01-01' + %s::int + 1)", 1_000_000}, true
	case "tsrange":
		return plenty("tsrange(timestamp '2020-01-01' + %s * interval '1 hour', timestamp '2020-01-01' + (%s + 1) * interval '1 hour')")
	case "tstzrange":
		return plenty("tstzrange(timestamptz '2020-01-01 00:00:00+00' + %s * interval '1 hour', timestamptz '2020-01-01 00:00:00+00' + (%s + 1) * interval '1 hour')")
	case "tsvector":
		return plenty("to_tsvector('simple', 'word' || %s)")
	case "point":
		return plenty("point(%s, %s)")
	}
	return generator{}, false
}

func isNumber(name string) bool {
	switch name {
	case "int2", "int4", "int8", "numeric", "float4", "float8":
		return true
	}
	return false
}

// textGenerator writes something that fits the length and, if known, the usual
// width of the column.
func textGenerator(name string, limit, width int) generator {
	pattern, longest := "'item ' || %s", 17
	switch {
	case strings.Contains(name, "email"):
		pattern, longest = "'user' || %s || '@example.com'", 28
	case strings.Contains(name, "url"):
		pattern, longest = "'https://example.com/' || %s", 32
	}
	if width == 0 && regexp.MustCompile(`body|content|description|comment|note|message`).MatchString(name) {
		width = 160
	}
	if limit > 0 && limit < longest {
		if limit >= 18 {
			return generator{"%s::text", 0}
		}
		size := int64(1)
		for range limit {
			size *= 10
		}
		return generator{"%s::text", size - 1}
	}
	if limit > 0 {
		width = min(width, limit)
	}
	if width > longest {
		// Random letters and not a repeated one, which would compress to nothing.
		pattern = fmt.Sprintf("left(%s || ' ' || repeat(md5(%%s::text), %d), %d)", pattern, width/32+1, width)
	}
	return generator{pattern, 0}
}

// hint is what check constraints say about one column.
type hint struct {
	values           []string // SQL literals
	low, high        *float64
	from, until      string // literals of dates
	minChars, maxLen int
}

var (
	castPattern    = regexp.MustCompile(`::(?:"[^"]+"|[a-z_][a-z0-9_.]*)(?: varying| precision| with(?:out)? time zone)?(?:\(\d+(?:,\d+)?\))?(?:\[\])?`)
	listPattern    = regexp.MustCompile(`^(\S+) = ANY (?:ARRAY)?\[(.*)\]$`)
	equalPattern   = regexp.MustCompile(`^(\S+) = ('(?:[^']|'')*')$`)
	comparePattern = regexp.MustCompile(`^(\S+) (<=|>=|<|>) '?(-?\d+(?:\.\d+)?)'?$`)
	datePattern    = regexp.MustCompile(`^(\S+) (<=|>=|<|>) ('\d{4}-\d\d-\d\d[^']*')$`)
	lengthPattern  = regexp.MustCompile(`^(?:char_length|character_length|length) (\S+) (<=|>=|<|>|=) (\d+)$`)
)

// readChecks understands the most common conditions: a list of values, bounds of
// numbers, and the length of text. What it does not understand is found out by
// trying, see plan.
func readChecks(column string, checks []string) hint {
	var h hint
	for _, check := range checks {
		// Take off the casts and parentheses that the server adds everywhere.
		text := castPattern.ReplaceAllString(check, "")
		for _, part := range strings.Split(text, " AND ") {
			var equals []string
			alternatives := strings.Split(part, " OR ")
			for _, alternative := range alternatives {
				a := strings.TrimSpace(plainCondition(alternative))
				if m := listPattern.FindStringSubmatch(a); m != nil && sameName(m[1], column) {
					h.values = append(h.values, splitLiterals(m[2])...)
				} else if m := equalPattern.FindStringSubmatch(a); m != nil && sameName(m[1], column) {
					equals = append(equals, m[2])
				} else if len(alternatives) > 1 {
					continue
				} else if m := comparePattern.FindStringSubmatch(a); m != nil && sameName(m[1], column) {
					value, _ := strconv.ParseFloat(m[3], 64)
					switch m[2] {
					case ">":
						value++
						h.low = &value
					case ">=":
						h.low = &value
					case "<":
						value--
						h.high = &value
					case "<=":
						h.high = &value
					}
				} else if m := datePattern.FindStringSubmatch(a); m != nil && sameName(m[1], column) {
					if m[2][0] == '>' {
						h.from = m[3]
					} else {
						h.until = m[3]
					}
				} else if m := lengthPattern.FindStringSubmatch(a); m != nil && sameName(m[1], column) {
					n, _ := strconv.Atoi(m[3])
					switch m[2] {
					case ">":
						h.minChars = n + 1
					case ">=":
						h.minChars = n
					case "<":
						h.maxLen = n - 1
					case "<=":
						h.maxLen = n
					case "=":
						h.minChars, h.maxLen = n, n
					}
				}
			}
			h.values = append(h.values, equals...)
		}
	}
	return h
}

// plainCondition removes parentheses outside of strings.
func plainCondition(s string) string {
	var b strings.Builder
	quoted := false
	for i := range len(s) {
		switch {
		case s[i] == '\'':
			quoted = !quoted
		case quoted:
		case s[i] == '(':
			if n := b.Len(); n > 0 && b.String()[n-1] != ' ' {
				b.WriteByte(' ') // length(name)
			}
			continue
		case s[i] == ')':
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func sameName(written, column string) bool {
	return strings.EqualFold(strings.Trim(written, `"`), column)
}

// splitLiterals cuts 'a', 'b,c' at the commas between strings.
func splitLiterals(s string) []string {
	var list []string
	start, quoted := 0, false
	for i := range len(s) {
		switch {
		case s[i] == '\'':
			quoted = !quoted
		case s[i] == ',' && !quoted:
			list = append(list, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	return append(list, strings.TrimSpace(s[start:]))
}

// apply narrows a generator down to what the checks allow.
func (h hint) apply(g generator, kind string) generator {
	number := isNumber(kind)
	switch {
	case len(h.values) > 0:
		return generator{fmt.Sprintf("(ARRAY[%s])[1 + (%%s - 1) %% %d]", strings.Join(h.values, ", "), len(h.values)), int64(len(h.values))}
	case number && (h.low != nil || h.high != nil):
		low, size := int64(1), g.size
		if h.low != nil {
			low = int64(*h.low)
			if float64(low) < *h.low {
				low++
			}
		} else if *h.high < 1 {
			low = int64(*h.high) - 1000
		}
		if h.high != nil {
			size = max(int64(*h.high)-low+1, 1)
		}
		number := fmt.Sprintf("(%d + (%%s - 1))", low)
		if size > 0 {
			number = fmt.Sprintf("(%d + (%%s - 1) %% %d)", low, size)
		}
		return generator{number, size}
	case h.from+h.until != "" && strings.HasPrefix(kind, "timestamp"), h.from+h.until != "" && kind == "date":
		return generator{between(kind, cmpOr(h.from, "MINVALUE"), cmpOr(h.until, "MAXVALUE")), 1}
	case h.minChars > 0 || h.maxLen > 0:
		width := max(h.minChars, min(h.maxLen, 12))
		size := int64(0)
		if width < 18 {
			size = 1
			for range width {
				size *= 10
			}
			size--
		}
		return generator{fmt.Sprintf("lpad(%%s::text, %d, '0')", width), size}
	}
	return g
}

// shape is what the statistics say about a column.
func shape(s *stats.Stats, t *catalog.Table, c *catalog.Column) stats.Column {
	known, _ := s.Column(t.Schema, t.Name, c.Name)
	return known
}
