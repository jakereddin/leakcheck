// Package leakcheck detects timing side channels in Go code using a
// statistical "fixed vs random input" test, in the style of dudect.
//
// It times your function on two classes of input, a fixed input and fresh
// random inputs, interleaved in random order. If the running time depends on
// the input, Welch's t-test between the two timing distributions diverges as
// more samples arrive. If it does not, the t-statistic stays near zero.
//
// A pass means "no leak detected with this many samples on this machine". It is
// never a proof of constant-time behaviour. See the README for limitations.
package leakcheck

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// Verdict is the outcome of a run.
type Verdict int

const (
	// NoLeakDetected means no statistically significant timing difference was
	// found. It does not prove the code is constant-time.
	NoLeakDetected Verdict = iota
	// Inconclusive means the t-statistic crossed WarnT but never stayed above
	// FailT for Confirm consecutive rounds, or the timer was too coarse to
	// trust a clean result. Re-run with more rounds, a larger Reps, or on a
	// quieter machine.
	Inconclusive
	// Leak means |t| stayed above FailT for Confirm consecutive rounds.
	Leak
)

func (v Verdict) String() string {
	switch v {
	case NoLeakDetected:
		return "no leak detected"
	case Inconclusive:
		return "inconclusive"
	case Leak:
		return "LEAK DETECTED"
	}
	return "unknown"
}

// Config controls a run. The zero value is not usable: set InputSize or Fixed.
type Config struct {
	// InputSize is the length in bytes of each input handed to the function
	// under test. Ignored if Fixed is set.
	InputSize int

	// Fixed is the input used for the "fixed" class. If nil, it is InputSize
	// zero bytes. For comparison functions, set it to the secret so the fixed
	// class is the full-match case.
	Fixed []byte

	// Reps is how many calls are made inside each timed sample. Zero (the
	// default) picks a value automatically from the measured clock resolution
	// and the cost of one call. Set it explicitly to override.
	Reps int

	// SamplesPerRound is the number of timed samples per round, split across
	// both classes. Default 10000.
	SamplesPerRound int

	// MaxRounds bounds the run. Default 30.
	MaxRounds int

	// WarnT and FailT are |t| thresholds. Defaults 5 and 10.
	WarnT, FailT float64

	// Confirm is how many consecutive rounds |t| must exceed FailT before a
	// leak is declared. This guards against one-off noise spikes. Default 3.
	Confirm int

	// Crops are timing percentiles. Samples above the percentile are dropped
	// before testing, because scheduler and interrupt noise inflates the upper
	// tail. The statistic reported is the largest |t| over all crops, and 1.0
	// means "no crop". Default {1, 0.99, 0.95, 0.9, 0.75}.
	Crops []float64

	// Seed makes the input sequence reproducible. Zero picks a fixed default.
	Seed uint64
}

// Result describes a finished run.
type Result struct {
	Verdict   Verdict
	MaxT      float64    // largest |t| over all crops at the final round
	WorstCrop float64    // the crop percentile that produced MaxT
	Rounds    int        // rounds actually executed
	Samples   [2]int     // samples collected per class (0 = fixed, 1 = random)
	MeanNs    [2]float64 // mean time per call in ns, uncropped, per class
	History   []float64  // max |t| after each round

	Reps               int      // calls per timed sample actually used
	Clock              string   // which clock was used
	ClockGranularityNs float64  // typical smallest step of that clock
	TimerTooCoarse     bool     // samples were too short to measure reliably
	Warnings           []string // problems that affect how far to trust the verdict

	Config       Config
	StoppedEarly bool
}

func (r Result) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: max|t| = %.2f (crop %.2f) after %d rounds, %d fixed / %d random samples\n",
		r.Verdict, r.MaxT, r.WorstCrop, r.Rounds, r.Samples[0], r.Samples[1])
	fmt.Fprintf(&b, "mean per call: fixed %.1f ns, random %.1f ns (diff %.1f ns)\n",
		r.MeanNs[0], r.MeanNs[1], r.MeanNs[0]-r.MeanNs[1])
	fmt.Fprintf(&b, "clock: %s, step ~%.0f ns, %d calls per sample\n",
		r.Clock, r.ClockGranularityNs, r.Reps)
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	fmt.Fprintf(&b, "max|t| per round:")
	for _, t := range r.History {
		fmt.Fprintf(&b, " %.1f", t)
	}
	return b.String()
}

func (c *Config) applyDefaults() error {
	if c.Fixed == nil {
		if c.InputSize <= 0 {
			return errors.New("leakcheck: set Config.InputSize or Config.Fixed")
		}
		c.Fixed = make([]byte, c.InputSize)
	} else {
		c.Fixed = append([]byte(nil), c.Fixed...)
		c.InputSize = len(c.Fixed)
	}
	if c.InputSize == 0 {
		return errors.New("leakcheck: input size must be positive")
	}
	if c.Reps < 0 {
		return errors.New("leakcheck: Reps must not be negative")
	}
	if c.SamplesPerRound <= 0 {
		c.SamplesPerRound = 10000
	}
	if c.SamplesPerRound < 100 {
		return errors.New("leakcheck: SamplesPerRound must be at least 100")
	}
	if c.MaxRounds <= 0 {
		c.MaxRounds = 30
	}
	if c.WarnT <= 0 {
		c.WarnT = 5
	}
	if c.FailT <= 0 {
		c.FailT = 10
	}
	if c.FailT < c.WarnT {
		return errors.New("leakcheck: FailT must be >= WarnT")
	}
	if c.Confirm <= 0 {
		c.Confirm = 3
	}
	if len(c.Crops) == 0 {
		c.Crops = []float64{1, 0.99, 0.95, 0.9, 0.75}
	}
	for _, p := range c.Crops {
		if p <= 0 || p > 1 {
			return fmt.Errorf("leakcheck: crop %v out of range (0, 1]", p)
		}
	}
	if c.Seed == 0 {
		c.Seed = 0x9e3779b97f4a7c15
	}
	return nil
}

// Run times op on fixed and random inputs and returns the verdict. op
// receives a buffer that it must treat as read-only; the buffer is reused.
func Run(cfg Config, op func(input []byte)) (Result, error) {
	if op == nil {
		return Result{}, errors.New("leakcheck: nil op")
	}
	if err := cfg.applyDefaults(); err != nil {
		return Result{}, err
	}

	// Keep this goroutine on one OS thread so the scheduler does not move it
	// between samples, which would add noise unrelated to the code under test.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	rng := rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0xda3e39cb94b95bdb))

	n := cfg.SamplesPerRound
	size := cfg.InputSize
	buf := make([]byte, n*size)
	classes := make([]uint8, n)
	times := make([]float64, n)

	fill := func() {
		for i := 0; i < n; i++ {
			in := buf[i*size : (i+1)*size]
			if rng.Uint64()&1 == 0 {
				classes[i] = 0
				copy(in, cfg.Fixed)
			} else {
				classes[i] = 1
				for j := 0; j < size; j += 8 {
					v := rng.Uint64()
					for k := 0; k < 8 && j+k < size; k++ {
						in[j+k] = byte(v >> (8 * k))
					}
				}
			}
		}
	}

	measure := func() {
		old := debug.SetGCPercent(-1) // no GC pauses in the middle of a round
		defer debug.SetGCPercent(old)
		reps := cfg.Reps
		for i := 0; i < n; i++ {
			in := buf[i*size : (i+1)*size]
			start := clockNow()
			for r := 0; r < reps; r++ {
				op(in)
			}
			times[i] = clockToNs(clockNow()-start) / float64(reps)
		}
	}

	// Warm-up so caches, branch predictors and CPU frequency settle.
	warm := make([]byte, size)
	copy(warm, cfg.Fixed)
	for i := 0; i < 2000; i++ {
		op(warm)
	}

	// Find out how finely the clock can see, and size samples to suit it.
	step := clockGranularity()
	if cfg.Reps == 0 {
		cfg.Reps = calibrateReps(op, warm, step)
	}

	stats := make([]welch, len(cfg.Crops))
	thresholds := make([]float64, len(cfg.Crops))
	var rawSum [2]float64
	res := Result{
		Config:             cfg,
		Reps:               cfg.Reps,
		Clock:              clockName(),
		ClockGranularityNs: step,
	}
	above := 0

	for round := 1; round <= cfg.MaxRounds; round++ {
		runtime.GC()
		fill()
		measure()

		if round == 1 {
			sorted := sortedCopy(times)
			for i, p := range cfg.Crops {
				thresholds[i] = percentile(sorted, p)
			}
		}

		for i := 0; i < n; i++ {
			c := int(classes[i])
			x := times[i]
			res.Samples[c]++
			rawSum[c] += x
			for k := range stats {
				if x <= thresholds[k] {
					stats[k].push(c, x)
				}
			}
		}

		maxT, worst := 0.0, 1.0
		for k := range stats {
			if t := math.Abs(stats[k].t()); t > maxT {
				maxT, worst = t, cfg.Crops[k]
			}
		}
		res.History = append(res.History, maxT)
		res.MaxT, res.WorstCrop, res.Rounds = maxT, worst, round

		if maxT > cfg.FailT {
			above++
		} else {
			above = 0
		}
		if above >= cfg.Confirm {
			res.Verdict = Leak
			res.StoppedEarly = round < cfg.MaxRounds
			break
		}
	}

	for c := 0; c < 2; c++ {
		if res.Samples[c] > 0 {
			res.MeanNs[c] = rawSum[c] / float64(res.Samples[c])
		}
	}
	if res.Verdict != Leak {
		peak := 0.0
		for _, t := range res.History {
			peak = math.Max(peak, t)
		}
		if peak > cfg.WarnT {
			res.Verdict = Inconclusive
		}
	}

	// If a sample is not much longer than one clock step, quantisation noise
	// can hide a real leak, so a clean result cannot be trusted. A confirmed
	// leak stands, because noise does not create one.
	total := res.Samples[0] + res.Samples[1]
	if total > 0 {
		sampleNs := (rawSum[0] + rawSum[1]) / float64(total) * float64(cfg.Reps)
		if sampleNs < minSampleOverStep*step {
			res.TimerTooCoarse = true
			res.Warnings = append(res.Warnings, fmt.Sprintf(
				"timer too coarse for this function: a sample takes about %.0f ns but the clock steps in about %.0f ns; "+
					"raise Config.Reps (or leave it at 0 for automatic selection). A clean result at this resolution is not meaningful.",
				sampleNs, step))
			if res.Verdict == NoLeakDetected {
				res.Verdict = Inconclusive
			}
		}
	}

	res.Config = cfg
	return res, nil
}

// Check runs Run inside a test. It fails the test on Leak, logs a warning on
// Inconclusive, skips when the timer is too coarse to give a trustworthy
// clean result, and skips under `go test -short` because a run takes seconds.
func Check(tb testing.TB, cfg Config, op func(input []byte)) Result {
	tb.Helper()
	if testing.Short() {
		tb.Skip("leakcheck: skipped in -short mode")
	}
	res, err := Run(cfg, op)
	if err != nil {
		tb.Fatal(err)
	}
	switch {
	case res.Verdict == Leak:
		tb.Fatalf("timing leak detected\n%s", res)
	case res.TimerTooCoarse:
		tb.Skipf("timer too coarse to test this function reliably\n%s", res)
	case res.Verdict == Inconclusive:
		tb.Logf("inconclusive timing result (not failing)\n%s", res)
	default:
		tb.Logf("%s", res)
	}
	return res
}
