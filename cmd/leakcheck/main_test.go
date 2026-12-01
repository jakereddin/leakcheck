package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The tests run this test binary as the program under test. TestMain turns it
// into a leaky or constant-time program when LEAKCHECK_HELPER is set, so no
// other binary is needed and the same code runs on every platform.

var helperSecret = bytes.Repeat([]byte{0x42}, 16)

func TestMain(m *testing.M) {
	if mode := os.Getenv("LEAKCHECK_HELPER"); mode != "" {
		helper(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func spin(d time.Duration) {
	for start := time.Now(); time.Since(start) < d; {
	}
}

// work takes extra time when the input equals the secret (the leak), or a
// fixed time whatever the input is (constant).
func work(mode string, in []byte, d time.Duration) {
	if strings.HasSuffix(mode, "-leaky") {
		if bytes.Equal(in, helperSecret) {
			spin(d)
		}
		return
	}
	spin(d / 2)
}

func helper(mode string) {
	ns, _ := strconv.Atoi(os.Getenv("LEAKCHECK_SPIN_NS"))
	d := time.Duration(ns)
	switch {
	case mode == "die":
		os.Exit(3)
	case mode == "hang":
		_, _ = io.Copy(io.Discard, os.Stdin) // reads inputs, never answers
	case strings.HasPrefix(mode, "loop-"):
		buf := make([]byte, len(helperSecret))
		for {
			if _, err := io.ReadFull(os.Stdin, buf); err != nil {
				return
			}
			work(mode, buf, d)
			_, _ = os.Stdout.Write([]byte{1})
		}
	case strings.HasPrefix(mode, "spawn-"):
		in, _ := io.ReadAll(os.Stdin)
		work(mode, in, d)
		os.Exit(1) // a non-zero exit must not count as a failure
	}
}

func runCLI(t *testing.T, helperMode, spinNs string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv("LEAKCHECK_HELPER", helperMode)
	t.Setenv("LEAKCHECK_SPIN_NS", spinNs)
	var out, errb bytes.Buffer
	code = run(args, &out, &errb)
	return code, out.String(), errb.String()
}

var secretHex = hex.EncodeToString(helperSecret)

func TestLoopModeDetectsLeak(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	code, out, errs := runCLI(t, "loop-leaky", "50000",
		"-fixed", secretHex, "-samples", "3000", "-rounds", "10", "--", os.Args[0])
	t.Logf("exit %d\n%s%s", code, out, errs)
	if code != exitLeak {
		t.Fatalf("exit code %d, want %d (leak)", code, exitLeak)
	}
	if !strings.Contains(out, "LEAK DETECTED") {
		t.Fatalf("output does not report a leak:\n%s", out)
	}
}

func TestLoopModeConstantNotFlagged(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	code, out, errs := runCLI(t, "loop-constant", "50000",
		"-fixed", secretHex, "-samples", "3000", "-rounds", "10", "--", os.Args[0])
	t.Logf("exit %d\n%s%s", code, out, errs)
	if code == exitLeak || code == exitError {
		t.Fatalf("exit code %d for a constant-time program", code)
	}
}

func TestLoopModeSeveralClasses(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	other := append([]byte(nil), helperSecret...)
	other[0] ^= 1
	code, out, errs := runCLI(t, "loop-leaky", "50000",
		"-class", "secret="+secretHex, "-class", "first-wrong="+hex.EncodeToString(other),
		"-samples", "3000", "-rounds", "10", "--", os.Args[0])
	t.Logf("exit %d\n%s%s", code, out, errs)
	if code != exitLeak {
		t.Fatalf("exit code %d, want %d", code, exitLeak)
	}
	if !strings.Contains(out, "secret vs first-wrong") && !strings.Contains(out, "first-wrong vs secret") {
		t.Fatalf("report does not compare the two named classes:\n%s", out)
	}
}

func TestSpawnModeDetectsLeak(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	code, out, errs := runCLI(t, "spawn-leaky", "8000000",
		"-mode", "spawn", "-fixed", secretHex, "-samples", "100", "-rounds", "8", "-confirm", "2",
		"--", os.Args[0])
	t.Logf("exit %d\n%s%s", code, out, errs)
	if code != exitLeak {
		t.Fatalf("exit code %d, want %d (leak)", code, exitLeak)
	}
}

func TestJSONOutput(t *testing.T) {
	code, out, errs := runCLI(t, "loop-constant", "20000",
		"-fixed", secretHex, "-samples", "200", "-rounds", "2", "-warmup", "-1", "-reps", "1",
		"-json", "--", os.Args[0])
	if code == exitError {
		t.Fatalf("exit code %d\n%s", code, errs)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	for _, key := range []string{"verdict", "mode", "max_abs_t", "worst", "classes", "comparisons", "history", "warnings"} {
		if _, ok := got[key]; !ok {
			t.Errorf("JSON is missing %q", key)
		}
	}
	if v, _ := got["verdict"].(string); v == "" || strings.Contains(v, " ") {
		t.Errorf("verdict %q should be a single word", v)
	}
	if cl, _ := got["classes"].([]any); len(cl) != 2 {
		t.Errorf("want 2 classes (fixed and random), got %d", len(cl))
	}
}

func TestUsageErrors(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		message string
	}{
		{"no program", []string{"-size", "4"}, "no program"},
		{"no input choice", []string{"--", "x"}, "choose the input"},
		{"two input choices", []string{"-size", "4", "-fixed", "00", "--", "x"}, "only one of"},
		{"bad hex", []string{"-fixed", "zz", "--", "x"}, "-fixed"},
		{"bad mode", []string{"-mode", "nope", "-size", "4", "--", "x"}, "unknown mode"},
		{"bad class syntax", []string{"-class", "noequals", "-size", "4", "--", "x"}, "NAME=HEX"},
		{"missing program", []string{"-size", "4", "--", "/nonexistent/leakcheck-test-program"}, "cannot start"},
	}
	for _, c := range cases {
		code, _, errs := runCLI(t, "", "", c.args...)
		if code != exitError {
			t.Errorf("%s: exit code %d, want %d", c.name, code, exitError)
		}
		if !strings.Contains(errs, c.message) {
			t.Errorf("%s: message does not mention %q:\n%s", c.name, c.message, errs)
		}
	}
	if code, _, _ := runCLI(t, "", "", "-h"); code != exitOK {
		t.Errorf("-h exit code %d, want %d", code, exitOK)
	}
}

func TestProgramThatExitsIsAnError(t *testing.T) {
	code, _, errs := runCLI(t, "die", "0", "-size", "16", "-samples", "200", "-rounds", "1", "--", os.Args[0])
	if code != exitError || !strings.Contains(errs, "failed during the run") {
		t.Fatalf("exit %d, stderr:\n%s", code, errs)
	}
}

func TestProgramThatNeverRepliesIsStopped(t *testing.T) {
	start := time.Now()
	code, _, errs := runCLI(t, "hang", "0",
		"-timeout", "1s", "-size", "16", "-samples", "100", "-rounds", "1", "--", os.Args[0])
	if code != exitError || !strings.Contains(errs, "did not reply") {
		t.Fatalf("exit %d, stderr:\n%s", code, errs)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("took %s to give up on a program that never replies", took)
	}
}
