package check

import (
	"math"
)

// Measurement is how long something took with a number of rows.
type Measurement struct {
	Rows         int64   `json:"rows"`
	Milliseconds float64 `json:"ms"`
}

// Estimate is a guess for a table of another size.
type Estimate struct {
	Rows int64 `json:"rows"`
	// Low and High are the range, Mid is the value of the fitted line. All are in
	// milliseconds.
	Low  float64 `json:"low"`
	Mid  float64 `json:"mid"`
	High float64 `json:"high"`
	// Grows tells if the time depends on the number of rows.
	Grows bool `json:"grows"`
}

func (e Estimate) plus(other Estimate) Estimate {
	return Estimate{max(e.Rows, other.Rows), e.Low + other.Low, e.Mid + other.Mid, e.High + other.High, e.Grows || other.Grows}
}

func (e Estimate) times(share float64) Estimate {
	e.Low, e.Mid, e.High = e.Low*share, e.Mid*share, e.High*share
	return e
}

const (
	// closeFactor is the uncertainty of an estimate for a size that was measured.
	closeFactor = 1.3
	// farFactor widens the range for every factor of ten beyond what was measured.
	farFactor = 1.6
)

// slowerWithRows tells if the times alone say that more rows take longer, for a
// step that did nothing that would explain it.
func slowerWithRows(points []Measurement) bool {
	if len(points) == 0 {
		return false
	}
	first, last := points[0], points[len(points)-1]
	return last.Milliseconds > 20 && last.Milliseconds > 3*first.Milliseconds && last.Rows > first.Rows
}

// extrapolate fits a line through the measurements and follows it to another
// size. Building an index sorts, so its line runs over n*log(n).
//
// The range is a rule of thumb and not a confidence interval. Three points say
// nothing about the effects that only a large table has, such as leaving the
// cache. See DESIGN.md for how far off it was in a trial.
func extrapolate(points []Measurement, rows int64, grows, sorts bool) Estimate {
	if len(points) == 0 {
		return Estimate{Rows: rows}
	}
	first, last := points[0], points[len(points)-1]
	if !grows && !slowerWithRows(points) {
		// It takes the same time for any size. What differs is noise.
		low, high := first.Milliseconds, first.Milliseconds
		for _, p := range points {
			low, high = min(low, p.Milliseconds), max(high, p.Milliseconds)
		}
		return Estimate{rows, low, last.Milliseconds, high, false}
	}
	x := func(n int64) float64 {
		if sorts {
			return float64(n) * math.Log2(float64(max(n, 2)))
		}
		return float64(n)
	}
	// Least squares of the relative error, so that the small sizes count as well.
	var sw, sx, sxx, sy, sxy float64
	for _, p := range points {
		t := max(p.Milliseconds, 0.01)
		w := 1 / (t * t)
		sw += w
		sx += w * x(p.Rows)
		sxx += w * x(p.Rows) * x(p.Rows)
		sy += w * t
		sxy += w * x(p.Rows) * t
	}
	slope := (sw*sxy - sx*sy) / (sw*sxx - sx*sx)
	start := (sy - slope*sx) / sw
	if len(points) < 2 || slope <= 0 || math.IsNaN(slope) || math.IsInf(slope, 0) || start < 0 {
		// A line through zero and the largest size.
		start, slope = 0, last.Milliseconds/x(last.Rows)
	}
	mid := start + slope*x(rows)
	factor := closeFactor
	if beyond := float64(rows) / float64(max(last.Rows, 1)); beyond > 1 {
		factor *= math.Pow(farFactor, math.Log10(beyond))
	}
	// If the line misses the largest size, that counts as uncertainty, too.
	if miss := (start + slope*x(last.Rows)) / max(last.Milliseconds, 0.01); miss > 0 {
		factor *= max(miss, 1/miss)
	}
	return Estimate{rows, mid / factor, mid, mid * factor, true}
}
