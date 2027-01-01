package main

import (
	"math"
	"slices"
)

// Summary holds robust descriptive statistics over paired benchmark samples.
type Summary struct {
	Count   int       `json:"count"`
	Median  float64   `json:"median"`
	Q1      float64   `json:"q1"`
	Q3      float64   `json:"q3"`
	IQR     float64   `json:"iqr"`
	Min     float64   `json:"min"`
	Max     float64   `json:"max"`
	Mean    float64   `json:"mean"`
	Samples []float64 `json:"samples"`
}

// Summarize computes median, quartiles, IQR, min, max, and mean without
// mutating the input slice.
func Summarize(values []float64) Summary {
	if len(values) == 0 {
		return Summary{}
	}
	ordered := slices.Clone(values)
	slices.Sort(ordered)

	var total float64
	for _, v := range ordered {
		total += v
	}
	q1 := percentileSorted(ordered, 0.25)
	med := percentileSorted(ordered, 0.50)
	q3 := percentileSorted(ordered, 0.75)

	return Summary{
		Count:   len(ordered),
		Median:  med,
		Q1:      q1,
		Q3:      q3,
		IQR:     q3 - q1,
		Min:     ordered[0],
		Max:     ordered[len(ordered)-1],
		Mean:    total / float64(len(ordered)),
		Samples: slices.Clone(values),
	}
}

// percentileSorted computes a linear-interpolated quantile (type-7) over a
// non-empty sorted slice for q in [0, 1].
func percentileSorted(sorted []float64, q float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 || q <= 0 {
		return sorted[0]
	}
	if q >= 1 {
		return sorted[n-1]
	}
	pos := q * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

// ABBAOrder produces a balanced palindromic execution schedule across nTargets
// toolchains repeated for rounds rounds.
//
// For 2 targets and 1 round this yields [0, 1, 1, 0] (classic ABBA).
// For 3 targets and 1 round this yields [0, 1, 2, 2, 1, 0] (mirrored ABCCBA).
// Every target runs 2*rounds times with identical mean position in the sequence,
// canceling linear thermal or background-load drift.
func ABBAOrder(nTargets, rounds int) []int {
	if nTargets <= 0 || rounds <= 0 {
		return nil
	}
	order := make([]int, 0, nTargets*2*rounds)
	for range rounds {
		for i := range nTargets {
			order = append(order, i)
		}
		for i := nTargets - 1; i >= 0; i-- {
			order = append(order, i)
		}
	}
	return order
}

// safeRatio returns a / b, or 0 if b is zero or non-finite.
func safeRatio(a, b float64) float64 {
	if b == 0 || math.IsNaN(a) || math.IsNaN(b) || math.IsInf(a, 0) || math.IsInf(b, 0) {
		return 0
	}
	return a / b
}
