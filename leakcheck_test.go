package leakcheck

import (
	"crypto/rand"
	"crypto/subtle"
	"math"
	mrand "math/rand/v2"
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
