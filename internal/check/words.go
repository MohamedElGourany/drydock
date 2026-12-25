package check

import (
	"fmt"
	"math"
	"strings"
)

// Duration writes milliseconds as a person would say them.
func Duration(ms float64) string {
	switch {
	case ms < 1:
		return "under 1 ms"
	case ms < 10:
		return fmt.Sprintf("%.0f ms", ms)
	case ms < 1000:
		return fmt.Sprintf("%d ms", int(rounded(ms)))
	case ms < 10_000:
		return fmt.Sprintf("%.1f s", ms/1000)
	case ms < 120_000:
		return fmt.Sprintf("%.0f s", ms/1000)
	case ms < 2*3600_000:
		return fmt.Sprintf("%.0f min", ms/60_000)
	}
	return fmt.Sprintf("%.0f h", ms/3600_000)
}

// rounded keeps two digits, as more would pretend to know more.
func rounded(v float64) float64 {
	if v <= 0 {
		return 0
	}
	unit := math.Pow(10, math.Floor(math.Log10(v))-1)
	return math.Round(v/unit) * unit
}

// Range writes an estimate as a range.
func Range(e Estimate) string {
	low, high := Duration(e.Low), Duration(e.High)
	if low == high {
		return low
	}
	// 3 to 9 s, and not 3 s to 9 s.
	if a, unit, ok := strings.Cut(low, " "); ok && strings.HasSuffix(high, " "+unit) && !strings.HasPrefix(low, "under") {
		return a + " to " + high
	}
	return low + " to " + high
}

// Count writes a number with separators.
func Count(n int64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Bytes writes a volume of data.
func Bytes(n int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB"}
	v, i := float64(n), 0
	for v >= 1000 && i < len(units)-1 {
		v, i = v/1000, i+1
	}
	if v < 10 && i > 0 {
		return fmt.Sprintf("%.1f %s", v, units[i])
	}
	return fmt.Sprintf("%.0f %s", v, units[i])
}

// list joins names as in a sentence.
func list(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return Count(n) + " " + many
}
