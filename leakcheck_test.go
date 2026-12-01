package leakcheck

import (
	"crypto/rand"
	"crypto/subtle"
	"math"
	mrand "math/rand/v2"
	"strings"
	"testing"
)

var sink int

// ---- statistics unit tests (fast, always run) ----

func TestWelchIdenticalDistributions(t *testing.T) {
	r := mrand.New(mrand.NewPCG(1, 2))
	var w welch
	for i := 0; i < 20000; i++ {
		w.push(i&1, r.NormFloat64())
	}
	if got := math.Abs(w.t()); got > 4 {
		t.Fatalf("identical distributions gave |t| = %.2f, want small", got)
	}
}

func TestWelchShiftedDistributions(t *testing.T) {
	r := mrand.New(mrand.NewPCG(3, 4))
	var w welch
	for i := 0; i < 20000; i++ {
		c := i & 1
		w.push(c, r.NormFloat64()+0.2*float64(c))
	}
	if got := math.Abs(w.t()); got < 10 {
		t.Fatalf("0.2 sigma shift gave |t| = %.2f, want large", got)
	}
}

func TestWelchZeroVariance(t *testing.T) {
	var w welch
	for i := 0; i < 10; i++ {
		w.push(0, 5)
		w.push(1, 7)
	}
	if !math.IsInf(w.t(), -1) {
		t.Fatalf("zero variance with different means: t = %v, want -Inf", w.t())
	}
}

func TestPercentile(t *testing.T) {
	s := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if got := percentile(s, 0.5); got != 5 {
		t.Fatalf("p50 = %v, want 5", got)
	}
	if got := percentile(s, 1); !math.IsInf(got, 1) {
		t.Fatalf("p100 = %v, want +Inf (no crop)", got)
	}
}

func TestConfigValidation(t *testing.T) {
	op := func([]byte) {}
	cases := map[string]Config{
		"no input size":   {},
		"bad crop":        {InputSize: 8, Crops: []float64{1.5}},
		"fail below warn": {InputSize: 8, WarnT: 10, FailT: 5},
		"tiny rounds":     {InputSize: 8, SamplesPerRound: 10},
	}
	for name, cfg := range cases {
		if _, err := Run(cfg, op); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := Run(Config{InputSize: 8}, nil); err == nil {
		t.Error("nil op: expected error")
	}
}

// ---- end-to-end detection tests (take seconds, skipped with -short) ----

// leakyEqual returns as soon as a byte differs, the classic comparison bug.
//
//go:noinline
func leakyEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func newSecret(t testing.TB, n int) []byte {
	t.Helper()
	s := make([]byte, n)
	if _, err := rand.Read(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDetectsEarlyExitCompare(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	secret := newSecret(t, 32)
	res, err := Run(Config{Fixed: secret, Reps: 100, MaxRounds: 10}, func(in []byte) {
		if leakyEqual(secret, in) {
			sink++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(res)
	if res.Verdict != Leak {
		t.Fatalf("early-exit comparison not detected: %s", res.Verdict)
	}
	if res.MeanNs[0] <= res.MeanNs[1] {
		t.Fatalf("expected fixed (full match) class to be slower: %.1f vs %.1f ns",
			res.MeanNs[0], res.MeanNs[1])
	}
}

func TestDetectsSecretDependentBranch(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	res, err := Run(Config{InputSize: 16, Reps: 50, MaxRounds: 10}, func(in []byte) {
		// Fixed class is all zeros, so this branch is always taken for it
		// and almost never for random input.
		if in[0] == 0 && in[1] == 0 {
			x := 1
			for i := 0; i < 64; i++ {
				x = x*31 + i
			}
			sink += x
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(res)
	if res.Verdict != Leak {
		t.Fatalf("secret-dependent branch not detected: %s", res.Verdict)
	}
}

func TestConstantTimeCompareNotFlagged(t *testing.T) {
	secret := newSecret(t, 32)
	res := Check(t, Config{Fixed: secret, Reps: 100}, func(in []byte) {
		sink += subtle.ConstantTimeCompare(secret, in)
	})
	if res.Verdict == Leak {
		t.Fatal("subtle.ConstantTimeCompare was flagged as leaking")
	}
}

func TestDeterministicInputsForSameSeed(t *testing.T) {
	collect := func() []byte {
		var seen []byte
		// Reps is fixed so calibration, which depends on timing, cannot change
		// how many times op is called between runs.
		_, err := Run(Config{InputSize: 4, Reps: 1, SamplesPerRound: 100, MaxRounds: 1, Seed: 42}, func(in []byte) {
			seen = append(seen, in...)
		})
		if err != nil {
			t.Fatal(err)
		}
		return seen
	}
	a, b := collect(), collect()
	if len(a) != len(b) {
		t.Fatalf("different lengths: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("input streams diverge at byte %d", i)
		}
	}
}

func TestAutoRepsBatchesVeryFastFunctions(t *testing.T) {
	res, err := Run(Config{InputSize: 8, SamplesPerRound: 200, MaxRounds: 1}, func(in []byte) {
		sink += int(in[0])
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(res)
	if res.Clock == "" || res.ClockGranularityNs <= 0 {
		t.Fatalf("clock details missing: %q, %v ns", res.Clock, res.ClockGranularityNs)
	}
	if res.Reps < 2 {
		t.Fatalf("automatic Reps should batch a very fast function, got %d", res.Reps)
	}
}

func TestTooCoarseTimerNeverReportsCleanPass(t *testing.T) {
	// A single call of a trivial function per sample is shorter than the
	// timer's own step, so the tool cannot see anything. It must say so
	// instead of reporting that no leak was found.
	res, err := Run(Config{InputSize: 8, Reps: 1, SamplesPerRound: 2000, MaxRounds: 2}, func(in []byte) {
		sink++
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(res)
	if !res.TimerTooCoarse {
		t.Fatal("expected TimerTooCoarse for samples shorter than the clock step")
	}
	if res.Verdict == NoLeakDetected {
		t.Fatal("a too-coarse timer must not produce a clean pass")
	}
	if len(res.Warnings) == 0 {
		t.Fatal("expected a warning explaining the problem")
	}
}

// ---- multiple fixed classes ----

func TestClassesValidation(t *testing.T) {
	op := func([]byte) {}
	a, b := []byte("aaaa"), []byte("bbbb")
	cases := map[string]Config{
		"both Fixed and Classes": {Fixed: a, Classes: []Class{{"x", a}}},
		"empty name":             {Classes: []Class{{"", a}}},
		"reserved name":          {Classes: []Class{{"random", a}}},
		"duplicate name":         {Classes: []Class{{"x", a}, {"x", b}}},
		"empty input":            {Classes: []Class{{"x", []byte{}}}},
		"mismatched lengths":     {Classes: []Class{{"x", a}, {"y", []byte("bbbbb")}}},
		"InputSize mismatch":     {InputSize: 9, Classes: []Class{{"x", a}}},
	}
	many := make([]Class, maxClasses+1)
	for i := range many {
		many[i] = Class{Name: string(rune('a' + i)), Input: a}
	}
	cases["too many classes"] = Config{Classes: many}
	for name, cfg := range cases {
		if _, err := Run(cfg, op); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestClassesDoNotMutateCallerSlices(t *testing.T) {
	in := []byte("abcd")
	cfg := Config{Classes: []Class{{"x", in}}, SamplesPerRound: 100, MaxRounds: 1, Reps: 1}
	if _, err := Run(cfg, func(b []byte) { b[0] = 'Z' }); err != nil {
		t.Fatal(err)
	}
	if string(in) != "abcd" || cfg.Classes[0].Name != "x" {
		t.Fatalf("caller's config was modified: %q", in)
	}
}

func flipAt(secret []byte, i int) []byte {
	c := append([]byte(nil), secret...)
	c[i] ^= 0x01
	return c
}

func compareT(res Result, a, b string) float64 {
	for _, c := range res.Comparisons {
		if (c.A == a && c.B == b) || (c.A == b && c.B == a) {
			return c.T
		}
	}
	return math.NaN()
}

func prefixClasses(secret []byte) []Class {
	return []Class{
		{"first-byte-wrong", flipAt(secret, 0)},
		{"middle-byte-wrong", flipAt(secret, len(secret)/2)},
		{"last-byte-wrong", flipAt(secret, len(secret)-1)},
	}
}

func TestMultiClassLocatesEarlyExitLeak(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	secret := newSecret(t, 32)
	res, err := Run(Config{Classes: prefixClasses(secret), MaxRounds: 10}, func(in []byte) {
		if leakyEqual(secret, in) {
			sink++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(res)
	if res.Verdict != Leak {
		t.Fatalf("early-exit comparison not detected with several classes: %s", res.Verdict)
	}
	if res.Worst.A != "last-byte-wrong" && res.Worst.B != "last-byte-wrong" {
		t.Fatalf("worst pair should involve the class that matches the longest prefix, got %s vs %s",
			res.Worst.A, res.Worst.B)
	}
	// Random inputs also mismatch at the first byte, so these two classes
	// behave alike and should not stand out.
	if got := compareT(res, "first-byte-wrong", "random"); !(got < res.Config.FailT) {
		t.Fatalf("first-byte-wrong vs random |t| = %.1f, expected an unremarkable value", got)
	}
	if len(res.Classes) != 4 || len(res.Comparisons) != 6 {
		t.Fatalf("expected 4 classes and 6 comparisons, got %d and %d", len(res.Classes), len(res.Comparisons))
	}
	for i := 1; i < len(res.Comparisons); i++ {
		if res.Comparisons[i].T > res.Comparisons[i-1].T {
			t.Fatal("comparisons are not sorted by |t| descending")
		}
	}
	if s := res.String(); !strings.Contains(s, "last-byte-wrong") || !strings.Contains(s, " vs ") {
		t.Fatalf("report does not name the classes:\n%s", s)
	}
}

func TestMultiClassConstantTimeNotFlagged(t *testing.T) {
	secret := newSecret(t, 32)
	res := Check(t, Config{Classes: prefixClasses(secret)}, func(in []byte) {
		sink += subtle.ConstantTimeCompare(secret, in)
	})
	if res.Verdict == Leak {
		t.Fatal("subtle.ConstantTimeCompare was flagged with several classes")
	}
}

func TestWarmupControlsUntimedCalls(t *testing.T) {
	calls := func(warmup int) int {
		n := 0
		// Reps is fixed so calibration does not add calls of its own.
		_, err := Run(Config{InputSize: 4, Reps: 1, Warmup: warmup, SamplesPerRound: 100, MaxRounds: 1},
			func([]byte) { n++ })
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	def, none, some := calls(0), calls(-1), calls(50)
	if def-none != 2000 {
		t.Fatalf("default warm-up should be 2000 calls, got %d", def-none)
	}
	if some-none != 50 {
		t.Fatalf("Warmup: 50 should add 50 calls, got %d", some-none)
	}
}
