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
