// Command leakcheck tests a program for timing side channels.
//
// It runs the same statistical fixed-versus-random test as the leakcheck Go
// package, but times a separate program from the outside. There are two ways
// to do that, and they differ a lot in how small a leak they can see:
//
//	loop   the program starts once and answers one input per round trip
//	spawn  the program is started again for every sample
//
// Run "leakcheck -h" for the protocol and the flags, and see the README for
// how large a leak has to be before each mode can detect it.
package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/jakereddin/leakcheck"
)

// Exit codes. A CI job that wants to tolerate an inconclusive run can accept 3.
const (
	exitOK           = 0 // no leak detected
	exitLeak         = 1 // a leak was detected
	exitError        = 2 // bad usage, or the program could not be tested
	exitInconclusive = 3 // neither a leak nor a trustworthy clean result
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

type classFlags []leakcheck.Class

func (c *classFlags) String() string {
	names := make([]string, len(*c))
	for i, cl := range *c {
		names[i] = cl.Name
	}
	return strings.Join(names, ",")
}

func (c *classFlags) Set(s string) error {
	name, h, ok := strings.Cut(s, "=")
	if !ok || name == "" {
		return errors.New("want NAME=HEX")
	}
	b, err := hex.DecodeString(h)
	if err != nil {
		return fmt.Errorf("class %q: %v", name, err)
	}
	*c = append(*c, leakcheck.Class{Name: name, Input: b})
	return nil
}

const usageText = `leakcheck tests a program for timing side channels.

Usage:
  leakcheck [flags] -- PROGRAM [ARGS...]

Inputs (choose one): -size N, -fixed HEX, or one or more -class NAME=HEX.
Every input is the same length. Random inputs are always tested as well.

Modes:
  loop (default)  PROGRAM is started once. For every sample leakcheck writes one
                  input of exactly the chosen length to its stdin, then waits for
                  one byte on its stdout. PROGRAM must do the work between
                  reading the input and writing that byte, and must flush the
                  byte straight away. It should exit when stdin closes.
  spawn           PROGRAM is started again for every sample, so it needs no
                  changes. The input goes to stdin, or into the arguments as
                  hex wherever {hex} appears. The exit status is ignored.

Spawn mode times a whole process start, so it only sees large leaks. See the
README for measured limits.

Exit status: 0 no leak detected, 1 leak detected, 2 error, 3 inconclusive.

Flags:
`

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("leakcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		mode     = fs.String("mode", "loop", "loop or spawn")
		size     = fs.Int("size", 0, "input size in bytes; the fixed input is all zero bytes")
		fixedHex = fs.String("fixed", "", "fixed input, as hex")
		classes  classFlags
		samples  = fs.Int("samples", 0, "samples per round (default 10000, or 200 in spawn mode)")
		rounds   = fs.Int("rounds", 0, "maximum rounds (default 30, or 15 in spawn mode)")
		confirm  = fs.Int("confirm", 0, "consecutive rounds above -fail-t that confirm a leak (default 3)")
		reps     = fs.Int("reps", 0, "calls per timed sample (default: chosen automatically; 1 in spawn mode)")
		warmup   = fs.Int("warmup", 0, "untimed calls before measuring (default 2000, or none in spawn mode)")
		warnT    = fs.Float64("warn-t", 0, "|t| above which a result is inconclusive (default 10)")
		failT    = fs.Float64("fail-t", 0, "|t| above which a leak is confirmed (default 20)")
		second   = fs.Bool("second-order", false, "also test the spread of the timings, to find leaks that leave the mean unchanged")
		seed     = fs.Uint64("seed", 0, "seed for the input sequence (default: fixed)")
		timeout  = fs.Duration("timeout", 10*time.Second, "loop mode: give up if the program makes no progress for this long")
		asJSON   = fs.Bool("json", false, "print the result as JSON")
		junit    = fs.String("junit", "", "also write a JUnit XML report to this file")
		sarif    = fs.String("sarif", "", "also write a SARIF 2.1.0 report to this file")
		source   = fs.String("sarif-source", "", "repository path a SARIF result is attached to (GitHub code scanning needs one)")
	)
	fs.Var(&classes, "class", "a named fixed input NAME=HEX; repeat for several classes")
	fs.Usage = func() {
		fmt.Fprint(stderr, usageText)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "leakcheck: "+format+"\n", a...)
		return exitError
	}

	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 {
		return fail("no program given; put it after --, for example: leakcheck -size 32 -- ./prog")
	}
	if *mode != "loop" && *mode != "spawn" {
		return fail("unknown mode %q; use loop or spawn", *mode)
	}

	cfg := leakcheck.Config{
		SamplesPerRound: *samples,
		MaxRounds:       *rounds,
		Confirm:         *confirm,
		Reps:            *reps,
		Warmup:          *warmup,
		WarnT:           *warnT,
		FailT:           *failT,
		Seed:            *seed,
		SecondOrder:     *second,
	}
	inputs := 0
	if *size != 0 {
		inputs++
	}
	if *fixedHex != "" {
		inputs++
	}
	if len(classes) > 0 {
		inputs++
	}
	switch {
	case inputs == 0:
		return fail("choose the input with -size, -fixed or -class")
	case inputs > 1:
		return fail("use only one of -size, -fixed and -class")
	}
	switch {
	case len(classes) > 0:
		cfg.Classes = classes
	case *fixedHex != "":
		b, err := hex.DecodeString(*fixedHex)
		if err != nil {
			return fail("-fixed: %v", err)
		}
		if len(b) == 0 {
			return fail("-fixed is empty")
		}
		cfg.Fixed = b
	default:
		if *size < 0 {
			return fail("-size must be positive")
		}
		cfg.InputSize = *size
	}
	// Pipe round trips and process starts are noisy and not stationary, which
	// produced a false alarm at the library's thresholds (|t| 11 with no leak),
	// so the command uses stricter ones unless told otherwise.
	if cfg.WarnT == 0 {
		cfg.WarnT = 10
	}
	if cfg.FailT == 0 {
		cfg.FailT = 20
	}
	if *mode == "spawn" {
		// A process start takes milliseconds, so smaller rounds and no warm-up
		// keep a run to a sensible length.
		if cfg.SamplesPerRound == 0 {
			cfg.SamplesPerRound = 200
		}
		if cfg.MaxRounds == 0 {
			cfg.MaxRounds = 15
		}
		if cfg.Reps == 0 {
			cfg.Reps = 1
		}
		if cfg.Warmup == 0 {
			cfg.Warmup = -1
		}
	}

	var t target
	if *mode == "loop" {
		lt, err := startLoop(cmdArgs, stderr, *timeout)
		if err != nil {
			return fail("cannot start %s: %v", cmdArgs[0], err)
		}
		t = lt
	} else {
		t = newSpawn(cmdArgs)
	}

	res, runErr := leakcheck.Run(cfg, t.op)
	targetErr := t.finish()
	if runErr != nil {
		return fail("%v", runErr)
	}
	if targetErr != nil {
		return fail("the program failed during the run: %v", targetErr)
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(toJSON(res, *mode, cmdArgs)); err != nil {
			return fail("%v", err)
		}
	} else {
		fmt.Fprintf(stdout, "mode: %s, program: %s\n%s\n", *mode, strings.Join(cmdArgs, " "), res)
	}

	if err := writeReports(*junit, *sarif, *source, res, cmdArgs); err != nil {
		return fail("%v", err)
	}

	switch res.Verdict {
	case leakcheck.Leak:
		return exitLeak
	case leakcheck.Inconclusive:
		return exitInconclusive
	}
	return exitOK
}

// ---- JSON output ----

type comparisonJSON struct {
	A    string  `json:"a"`
	B    string  `json:"b"`
	T    float64 `json:"abs_t"`
	Crop float64 `json:"crop"`

	SecondOrder bool `json:"second_order"`
}

type classJSON struct {
	Name    string  `json:"name"`
	Samples int     `json:"samples"`
	MeanNs  float64 `json:"mean_ns"`
}

type resultJSON struct {
	Verdict            string           `json:"verdict"`
	Mode               string           `json:"mode"`
	Program            []string         `json:"program"`
	MaxT               float64          `json:"max_abs_t"`
	Worst              comparisonJSON   `json:"worst"`
	Rounds             int              `json:"rounds"`
	Reps               int              `json:"reps"`
	Clock              string           `json:"clock"`
	ClockGranularityNs float64          `json:"clock_granularity_ns"`
	TimerTooCoarse     bool             `json:"timer_too_coarse"`
	Warnings           []string         `json:"warnings"`
	Classes            []classJSON      `json:"classes"`
	Comparisons        []comparisonJSON `json:"comparisons"`
	History            []float64        `json:"history"`
}

// finite keeps JSON valid: a test with zero variance can give an infinite t.
func finite(x float64) float64 {
	switch {
	case math.IsNaN(x):
		return 0
	case math.IsInf(x, 1):
		return math.MaxFloat64
	case math.IsInf(x, -1):
		return -math.MaxFloat64
	}
	return x
}

func cmpJSON(c leakcheck.Comparison) comparisonJSON {
	return comparisonJSON{A: c.A, B: c.B, T: finite(c.T), Crop: c.Crop, SecondOrder: c.SecondOrder}
}

func toJSON(r leakcheck.Result, mode string, program []string) resultJSON {
	out := resultJSON{
		Verdict:            strings.ReplaceAll(strings.ToLower(r.Verdict.String()), " ", "_"),
		Mode:               mode,
		Program:            program,
		MaxT:               finite(r.MaxT),
		Worst:              cmpJSON(r.Worst),
		Rounds:             r.Rounds,
		Reps:               r.Reps,
		Clock:              r.Clock,
		ClockGranularityNs: r.ClockGranularityNs,
		TimerTooCoarse:     r.TimerTooCoarse,
		Warnings:           append([]string{}, r.Warnings...),
		History:            make([]float64, len(r.History)),
	}
	for i, h := range r.History {
		out.History[i] = finite(h)
	}
	for _, c := range r.Classes {
		out.Classes = append(out.Classes, classJSON{Name: c.Name, Samples: c.Samples, MeanNs: c.MeanNs})
	}
	for _, c := range r.Comparisons {
		out.Comparisons = append(out.Comparisons, cmpJSON(c))
	}
	return out
}
