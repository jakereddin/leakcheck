package leakcheck_test

import (
	"crypto/hmac"
	"strings"
	"testing"
	"unsafe"

	"github.com/jakereddin/leakcheck"
)

// A worked example from a real bug: CVE-2015-10004 / GO-2020-0023 in
// github.com/robbert229/jwt. Token validation compared the expected signature
// with strings.Compare, and the fix (commit ca1404ee6e83) switched to
// hmac.Equal. See "Worked example" in the README for the full story.
//
// This test reproduces just the comparison, so it needs no third-party code.
// The input is a 43-byte string, the length of a base64url HMAC-SHA256
// signature.

var realWorldSink int

func asString(b []byte) string { return unsafe.String(&b[0], len(b)) }

const sigLen = 43

func realWorldInputs() (secret, fixed []byte) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	secret = make([]byte, sigLen)
	for i := range secret {
		secret[i] = alphabet[(i*5+3)&63]
	}
	// Fixed class: matches the secret in all but the last byte. Random inputs
	// differ at the first byte. Both are rejected, so the only difference left
	// is how many leading bytes match. Using the fully correct secret as the
	// fixed class would also test the accept path against the reject path,
	// and any difference there is expected, not a bug.
	fixed = append([]byte(nil), secret...)
	fixed[sigLen-1] ^= 1
	return secret, fixed
}

// TestRealWorldVulnerableComparison records what leakcheck reports for the
// comparison that was fixed. It does not assert anything: the size of the leak
// depends on the Go version and CPU, so it is not a stable pass/fail signal.
func TestRealWorldVulnerableComparison(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	secret, fixed := realWorldInputs()
	res, err := leakcheck.Run(leakcheck.Config{Fixed: fixed}, func(in []byte) {
		if strings.Compare(asString(secret), asString(in)) != 0 {
			realWorldSink++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("strings.Compare (the vulnerable line):\n%s", res)
}

// TestRealWorldFixedComparison checks the replacement. hmac.Equal must not be
// flagged.
func TestRealWorldFixedComparison(t *testing.T) {
	secret, fixed := realWorldInputs()
	leakcheck.Check(t, leakcheck.Config{Fixed: fixed}, func(in []byte) {
		if !hmac.Equal(secret, in) {
			realWorldSink++
		}
	})
}
