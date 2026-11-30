package leakcheck_test

import (
	"crypto/subtle"
	"testing"

	"github.com/jakereddin/leakcheck"
)

// Check a comparison function inside an ordinary `go test` run. The fixed class
// is set to the secret, so it exercises the full-match path; random inputs
// exercise the early-mismatch path.
func ExampleCheck() {
	var t testing.T // in real code this is the *testing.T of your test
	secret := []byte("0123456789abcdef0123456789abcdef")

	leakcheck.Check(&t, leakcheck.Config{Fixed: secret, Reps: 100}, func(in []byte) {
		subtle.ConstantTimeCompare(secret, in)
	})
}

// Classes tests several fixed inputs in one run, so the report can say which of
// them behave differently. Every class is compared with the random baseline and
// with every other class. Here the classes are the secret with one byte wrong,
// at the start, the middle and the end, which separates a comparison that exits
// at the first mismatch from one that does not.
func ExampleConfig_classes() {
	var t testing.T // in real code this is the *testing.T of your test
	secret := []byte("0123456789abcdef0123456789abcdef")
	wrongAt := func(i int) []byte {
		c := append([]byte(nil), secret...)
		c[i] ^= 1
		return c
	}

	leakcheck.Check(&t, leakcheck.Config{
		Classes: []leakcheck.Class{
			{Name: "first-byte-wrong", Input: wrongAt(0)},
			{Name: "middle-byte-wrong", Input: wrongAt(16)},
			{Name: "last-byte-wrong", Input: wrongAt(31)},
		},
	}, func(in []byte) {
		subtle.ConstantTimeCompare(secret, in)
	})
}

// Run returns the raw result instead of failing a test, which is useful for
// tools and benchmarks.
func ExampleRun() {
	res, err := leakcheck.Run(leakcheck.Config{InputSize: 32, Reps: 100}, func(in []byte) {
		// call the function under test with in
	})
	if err != nil {
		panic(err)
	}
	_ = res.Verdict // NoLeakDetected, Inconclusive or Leak
}
