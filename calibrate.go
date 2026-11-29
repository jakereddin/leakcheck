package leakcheck

import (
	"math"
	"sort"
)

const (
	// A timed sample should last at least this many clock steps, or the
	// quantisation of the clock swamps the signal and the test goes blind.
	minSampleOverStep = 10.0

	// When choosing Reps automatically, aim for samples this many clock steps
	// long, bounded below and above in nanoseconds. The upper bound keeps a
	// round to about a second even when the clock is coarse.
	targetSampleOverStep = 100.0
	minTargetSampleNs    = 1000.0
	maxTargetSampleNs    = 100000.0
)

// clockGranularity returns the typical smallest step of the clock in
// nanoseconds, measured by spinning until the reading changes.
func clockGranularity() float64 {
	const trials = 50
	steps := make([]float64, 0, trials)
	for i := 0; i < trials; i++ {
		a := clockNow()
		b := clockNow()
		for b == a {
			b = clockNow()
		}
		steps = append(steps, clockToNs(b-a))
	}
	sort.Float64s(steps)
	return steps[len(steps)/2]
}

// calibrateReps picks how many calls to put inside one timed sample so that a
// sample is long compared with the clock step.
func calibrateReps(op func([]byte), in []byte, step float64) int {
	minBatch := math.Max(20*step, 20000)
	reps := 1
	perCall := 0.0
	for {
		start := clockNow()
		for r := 0; r < reps; r++ {
			op(in)
		}
		elapsed := clockToNs(clockNow() - start)
		if elapsed >= minBatch || reps >= 1<<24 {
			perCall = elapsed / float64(reps)
			break
		}
		reps *= 2
	}
	if perCall <= 0 {
		perCall = 1
	}
	target := math.Min(math.Max(targetSampleOverStep*step, minTargetSampleNs), maxTargetSampleNs)
	n := int(math.Ceil(target / perCall))
	if n < 1 {
		n = 1
	}
	return n
}
