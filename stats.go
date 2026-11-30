package leakcheck

import (
	"math"
	"sort"
)

// acc accumulates a running mean and variance for one class using Welford's
// online algorithm, so a t-statistic can be read at any time without keeping
// every sample in memory.
type acc struct {
	n, mean, m2 float64
}

func (a *acc) push(x float64) {
	a.n++
	d := x - a.mean
	a.mean += d / a.n
	a.m2 += d * (x - a.mean)
}

// welchT returns Welch's t-statistic for the difference between the means of
// two classes. The sign is mean(a) - mean(b).
func welchT(a, b *acc) float64 {
	if a.n < 2 || b.n < 2 {
		return 0
	}
	va := a.m2 / (a.n - 1)
	vb := b.m2 / (b.n - 1)
	den := math.Sqrt(va/a.n + vb/b.n)
	diff := a.mean - b.mean
	if den == 0 {
		switch {
		case diff > 0:
			return math.Inf(1)
		case diff < 0:
			return math.Inf(-1)
		}
		return 0
	}
	return diff / den
}

// welch holds the accumulators for two classes.
type welch struct {
	c [2]acc
}

func (w *welch) push(class int, x float64) { w.c[class].push(x) }

// t returns Welch's t-statistic for mean(class 0) - mean(class 1).
func (w *welch) t() float64 { return welchT(&w.c[0], &w.c[1]) }

// percentile returns the p-quantile (0 < p <= 1) of sorted data.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return math.Inf(1)
	}
	if p >= 1 {
		return math.Inf(1)
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	return sorted[idx]
}

func sortedCopy(xs []float64) []float64 {
	c := make([]float64, len(xs))
	copy(c, xs)
	sort.Float64s(c)
	return c
}
