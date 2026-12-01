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
	"sort"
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

// Class is one named fixed input. The random baseline is always present as
// well, under the reserved name "random".
type Class struct {
	Name  string
	Input []byte
}

const (
	randomClass = "random"
	maxClasses  = 16 // keeps the number of pairwise comparisons small
)

// Config controls a run. The zero value is not usable: set InputSize, Fixed
// or Classes.
type Config struct {
	// InputSize is the length in bytes of each input handed to the function
	// under test. Ignored if Fixed is set.
	InputSize int

	// Fixed is the input used for the single "fixed" class. If nil, it is
	// InputSize zero bytes. For comparison functions, set it to the secret so
	// the fixed class is the full-match case. Use Classes instead to test
	// several fixed inputs in one run; setting both is an error.
	Fixed []byte

	// Classes lists several named fixed inputs to test in one run, all the
	// same length. Each is compared with the random baseline and with every
	// other class, and the result says which pair differs. Samples are split
	// evenly across the classes and the random baseline. At most maxClasses.
	Classes []Class

	// Reps is how many calls are made inside each timed sample. Zero (the
	// default) picks a value automatically from the measured clock resolution
	// and the cost of one call. Set it explicitly to override.
	Reps int

	// Warmup is how many untimed calls are made before measuring, so caches,
	// branch predictors and CPU frequency settle. Zero picks 2000. A negative
	// value skips the warm-up, which suits operations that take milliseconds.
	Warmup int

	// SamplesPerRound is the number of timed samples per round, split evenly
	// across all classes and the random baseline. Default 10000.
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

	// SecondOrder also tests the spread of the timings, not only their mean.
	// Each sample is replaced by its squared distance from its class's mean
	// (the centred product used by dudect) and the same t-test is run on those
	// values. This finds leaks that make a class's timings more or less
	// variable without moving the average, which the first-order test cannot
	// see. It adds comparisons, so it slightly raises the chance of a false
	// alarm; see the README. Off by default.
	SecondOrder bool

	// Seed makes the input sequence reproducible. Zero picks a fixed default.
	Seed uint64
}

// ClassStats summarises one class over a whole run.
type ClassStats struct {
	Name    string
	Samples int
	MeanNs  float64 // mean time per call in ns, uncropped
}

// Comparison is the final test between two classes.
type Comparison struct {
	A, B string
	T    float64 // |t|, the largest over all crops (and both orders if SecondOrder)
	Crop float64 // the crop percentile that produced T

	// SecondOrder is true when T came from the test on squared deviations
	// rather than on the timings themselves.
	SecondOrder bool
}

func cropLabel(crop float64, second bool) string {
	if second {
		return fmt.Sprintf("crop %.2f, second-order", crop)
	}
	return fmt.Sprintf("crop %.2f", crop)
}

// Result describes a finished run.
type Result struct {
	Verdict   Verdict
	MaxT      float64    // largest |t| over all crops and comparisons at the final round
	WorstCrop float64    // the crop percentile that produced MaxT
	Rounds    int        // rounds actually executed
	Samples   [2]int     // samples collected: [0] first fixed class, [1] random baseline
	MeanNs    [2]float64 // mean time per call in ns, uncropped, for the same two classes
	History   []float64  // max |t| after each round

	Classes     []ClassStats // every class, fixed ones first, then "random"
	Comparisons []Comparison // every pair at the final round, largest |t| first
	Worst       Comparison   // the pair that produced MaxT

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
	if len(r.Classes) > 2 {
		fmt.Fprintf(&b, "%s: max|t| = %.2f (%s, %s vs %s) after %d rounds\n",
			r.Verdict, r.MaxT, cropLabel(r.WorstCrop, r.Worst.SecondOrder), r.Worst.A, r.Worst.B, r.Rounds)
		for _, c := range r.Classes {
			fmt.Fprintf(&b, "  %-24s %7d samples, mean %.1f ns per call\n", c.Name, c.Samples, c.MeanNs)
		}
		for i, c := range r.Comparisons {
			if i == 8 {
				fmt.Fprintf(&b, "  ... and %d more comparisons\n", len(r.Comparisons)-i)
				break
			}
			fmt.Fprintf(&b, "  %s vs %s: |t| = %.2f (%s)\n", c.A, c.B, c.T, cropLabel(c.Crop, c.SecondOrder))
		}
	} else {
		fmt.Fprintf(&b, "%s: max|t| = %.2f (%s) after %d rounds, %d fixed / %d random samples\n",
			r.Verdict, r.MaxT, cropLabel(r.WorstCrop, r.Worst.SecondOrder), r.Rounds, r.Samples[0], r.Samples[1])
		fmt.Fprintf(&b, "mean per call: fixed %.1f ns, random %.1f ns (diff %.1f ns)\n",
			r.MeanNs[0], r.MeanNs[1], r.MeanNs[0]-r.MeanNs[1])
	}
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
	if len(c.Classes) > 0 {
		if c.Fixed != nil {
			return errors.New("leakcheck: set either Config.Fixed or Config.Classes, not both")
		}
		if len(c.Classes) > maxClasses {
			return fmt.Errorf("leakcheck: at most %d classes, got %d", maxClasses, len(c.Classes))
		}
		classes := make([]Class, len(c.Classes))
		seen := map[string]bool{}
		for i, cl := range c.Classes {
			switch {
			case cl.Name == "":
				return fmt.Errorf("leakcheck: class %d has no name", i)
			case cl.Name == randomClass:
				return fmt.Errorf("leakcheck: class name %q is reserved for the random baseline", randomClass)
			case seen[cl.Name]:
				return fmt.Errorf("leakcheck: duplicate class name %q", cl.Name)
			case len(cl.Input) == 0:
				return fmt.Errorf("leakcheck: class %q has an empty input", cl.Name)
			case len(cl.Input) != len(c.Classes[0].Input):
				return fmt.Errorf("leakcheck: class %q has %d bytes but class %q has %d; all classes must be the same length",
					cl.Name, len(cl.Input), c.Classes[0].Name, len(c.Classes[0].Input))
			}
			seen[cl.Name] = true
			classes[i] = Class{Name: cl.Name, Input: append([]byte(nil), cl.Input...)}
		}
		if c.InputSize > 0 && c.InputSize != len(classes[0].Input) {
			return fmt.Errorf("leakcheck: InputSize %d does not match the class inputs (%d bytes)",
				c.InputSize, len(classes[0].Input))
		}
		c.Classes = classes
		c.InputSize = len(classes[0].Input)
	} else {
		if c.Fixed == nil {
			if c.InputSize <= 0 {
				return errors.New("leakcheck: set Config.InputSize, Config.Fixed or Config.Classes")
			}
			c.Fixed = make([]byte, c.InputSize)
		} else {
			c.Fixed = append([]byte(nil), c.Fixed...)
			c.InputSize = len(c.Fixed)
		}
		if c.InputSize == 0 {
			return errors.New("leakcheck: input size must be positive")
		}
		c.Classes = []Class{{Name: "fixed", Input: c.Fixed}}
	}
	c.Fixed = nil // from here on, Classes is the single source of truth
	if c.Reps < 0 {
		return errors.New("leakcheck: Reps must not be negative")
	}
	if c.Warmup == 0 {
		c.Warmup = 2000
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
	k := len(cfg.Classes) // fixed classes; index k is the random baseline
	buf := make([]byte, n*size)
	classes := make([]uint8, n)
	times := make([]float64, n)

	fill := func() {
		for i := 0; i < n; i++ {
			in := buf[i*size : (i+1)*size]
			c := rng.IntN(k + 1)
			classes[i] = uint8(c)
			if c < k {
				copy(in, cfg.Classes[c].Input)
				continue
			}
			for j := 0; j < size; j += 8 {
				v := rng.Uint64()
				for b := 0; b < 8 && j+b < size; b++ {
					in[j+b] = byte(v >> (8 * b))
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
	copy(warm, cfg.Classes[0].Input)
	for i := 0; i < cfg.Warmup; i++ {
		op(warm)
	}

	// Find out how finely the clock can see, and size samples to suit it.
	step := clockGranularity()
	if cfg.Reps == 0 {
		cfg.Reps = calibrateReps(op, warm, step)
	}

	names := make([]string, k+1)
	for i, c := range cfg.Classes {
		names[i] = c.Name
	}
	names[k] = randomClass

	// Every fixed class against the random baseline, and every pair of fixed
	// classes against each other.
	type pair struct{ a, b int }
	var pairs []pair
	for i := 0; i < k; i++ {
		pairs = append(pairs, pair{i, k})
	}
	for i := 0; i < k; i++ {
		for j := i + 1; j < k; j++ {
			pairs = append(pairs, pair{i, j})
		}
	}

	accs := make([][]acc, len(cfg.Crops)) // [crop][class]
	for i := range accs {
		accs[i] = make([]acc, k+1)
	}
	var accs2 [][]acc // squared deviations, same shape; only used with SecondOrder
	var centers, pre [][]acc
	if cfg.SecondOrder {
		accs2 = make([][]acc, len(cfg.Crops))
		centers = make([][]acc, len(cfg.Crops))
		pre = make([][]acc, len(cfg.Crops))
		for i := range accs2 {
			accs2[i] = make([]acc, k+1)
			centers[i] = make([]acc, k+1)
			pre[i] = make([]acc, k+1)
		}
	}
	pairOrder2 := make([]bool, len(pairs))
	thresholds := make([]float64, len(cfg.Crops))
	counts := make([]int, k+1)
	rawSum := make([]float64, k+1)
	pairT := make([]float64, len(pairs))
	pairCrop := make([]float64, len(pairs))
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

		if cfg.SecondOrder {
			// Centre on each class's mean so far. The first round has none yet,
			// so it uses that round's own class means.
			for ci := range accs {
				copy(centers[ci], accs[ci])
			}
			if round == 1 {
				for i := 0; i < n; i++ {
					for ci := range accs {
						if times[i] <= thresholds[ci] {
							pre[ci][classes[i]].push(times[i])
						}
					}
				}
				for ci := range accs {
					copy(centers[ci], pre[ci])
				}
			}
		}
		for i := 0; i < n; i++ {
			c := int(classes[i])
			x := times[i]
			counts[c]++
			rawSum[c] += x
			for ci := range accs {
				if x <= thresholds[ci] {
					accs[ci][c].push(x)
					if cfg.SecondOrder {
						d := x - centers[ci][c].mean
						accs2[ci][c].push(d * d)
					}
				}
			}
		}

		maxT, worst := 0.0, 0
		for pi, p := range pairs {
			pairT[pi], pairCrop[pi], pairOrder2[pi] = 0, 1, false
			for ci := range accs {
				t := math.Abs(welchT(&accs[ci][p.a], &accs[ci][p.b]))
				if t > pairT[pi] {
					pairT[pi], pairCrop[pi], pairOrder2[pi] = t, cfg.Crops[ci], false
				}
				if cfg.SecondOrder {
					t2 := math.Abs(welchT(&accs2[ci][p.a], &accs2[ci][p.b]))
					if t2 > pairT[pi] {
						pairT[pi], pairCrop[pi], pairOrder2[pi] = t2, cfg.Crops[ci], true
					}
				}
			}
			if pairT[pi] > maxT {
				maxT, worst = pairT[pi], pi
			}
		}
		res.History = append(res.History, maxT)
		res.MaxT, res.WorstCrop, res.Rounds = maxT, pairCrop[worst], round
		res.Worst = Comparison{
			A: names[pairs[worst].a], B: names[pairs[worst].b],
			T: pairT[worst], Crop: pairCrop[worst], SecondOrder: pairOrder2[worst],
		}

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

	for i := range names {
		cs := ClassStats{Name: names[i], Samples: counts[i]}
		if counts[i] > 0 {
			cs.MeanNs = rawSum[i] / float64(counts[i])
		}
		res.Classes = append(res.Classes, cs)
	}
	// The legacy two-class fields describe the first fixed class and the
	// random baseline.
	res.Samples = [2]int{res.Classes[0].Samples, res.Classes[k].Samples}
	res.MeanNs = [2]float64{res.Classes[0].MeanNs, res.Classes[k].MeanNs}
	for pi, p := range pairs {
		res.Comparisons = append(res.Comparisons, Comparison{
			A: names[p.a], B: names[p.b], T: pairT[pi], Crop: pairCrop[pi], SecondOrder: pairOrder2[pi],
		})
	}
	sort.SliceStable(res.Comparisons, func(i, j int) bool {
		return res.Comparisons[i].T > res.Comparisons[j].T
	})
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
	total, sum := 0, 0.0
	for i := range counts {
		total += counts[i]
		sum += rawSum[i]
	}
	if total > 0 {
		sampleNs := sum / float64(total) * float64(cfg.Reps)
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
