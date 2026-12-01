# leakcheck

Statistical timing-leak testing for Go, built to run inside `go test` and CI.

`leakcheck` times your function on two classes of input, one fixed and one random,
interleaved in random order. If running time depends on the input, Welch's t-test
between the two timing distributions grows as samples accumulate. If it does not,
the statistic stays near zero. The approach follows
[dudect](https://github.com/oreparaz/dudect) ("Dude, is my code constant time?"),
with defaults aimed at CI use rather than manual analysis.

> **A pass means "no leak detected with this many samples on this machine."**
> It is never a proof of constant-time behaviour. Read [Limitations](#limitations).

## Usage

```go
func TestCompareIsConstantTime(t *testing.T) {
    secret := loadTestSecret()

    leakcheck.Check(t, leakcheck.Config{
        Fixed: secret, // fixed class = the full-match case
        // Reps (calls per timed sample) is chosen automatically when left at 0
    }, func(in []byte) {
        subtle.ConstantTimeCompare(secret, in)
    })
}
```

`Check` fails the test on a confirmed leak, logs on an inconclusive result, skips
when the timer is too coarse to give a trustworthy answer, and skips under
`go test -short` because a run takes a few seconds. `Run` returns the raw `Result`
if you want to build your own reporting.

Example output for a comparison that exits at the first mismatch:

```
LEAK DETECTED: max|t| = 5672.57 (crop 0.75) after 3 rounds, 14971 fixed / 15029 random samples
mean per call: fixed 11.8 ns, random 2.5 ns (diff 9.3 ns)
clock: time.Now (monotonic), step ~26 ns, 100 calls per sample
```

## Several fixed inputs in one run

A single fixed class can only show that two kinds of input behave differently. To find
out *which* inputs differ, give `Classes` instead of `Fixed`:

```go
leakcheck.Check(t, leakcheck.Config{
    Classes: []leakcheck.Class{
        {Name: "first-byte-wrong", Input: wrongAt(secret, 0)},
        {Name: "middle-byte-wrong", Input: wrongAt(secret, 16)},
        {Name: "last-byte-wrong", Input: wrongAt(secret, 31)},
    },
}, func(in []byte) {
    compare(secret, in)
})
```

Every class is compared with the random baseline and with every other class, and the
report names the pair that differs. For a comparison that exits at the first mismatch:

```
LEAK DETECTED: max|t| = 370.27 (crop 0.90, first-byte-wrong vs last-byte-wrong) after 3 rounds
  first-byte-wrong            7543 samples, mean 4.2 ns per call
  middle-byte-wrong           7492 samples, mean 17.4 ns per call
  last-byte-wrong             7587 samples, mean 29.1 ns per call
  random                      7378 samples, mean 4.2 ns per call
  first-byte-wrong vs last-byte-wrong: |t| = 370.27 (crop 0.90)
  last-byte-wrong vs random: |t| = 366.83 (crop 0.90)
  ...
  first-byte-wrong vs random: |t| = 1.31 (crop 0.95)
```

The last line is the useful part: random inputs also mismatch at the first byte, so
those two classes behave alike, and the cost grows with how far the input matches.

- All classes must be the same length, names must be unique, `random` is reserved, and
  there can be at most 16 classes.
- Samples are split evenly, so each class gets fewer samples than in a single-class
  run of the same size. Raise `SamplesPerRound` or `MaxRounds` to compensate.
- The thresholds are **not** adjusted for the number of comparisons. Under normally
  distributed noise the chance of `|t|` above 10 is about 1.5e-23 per test, so even
  hundreds of tests do not matter. Real timing noise is not normal, which is what
  cropping and confirmation are for. In practice, 80 runs of a constant-time
  comparison with four classes (six comparisons), half of them with both cores busy,
  produced no leak reports and no inconclusive results.

## What it does to limit false alarms

- **Randomised interleaving.** Class order is random per sample, so clock drift,
  thermal changes and noisy neighbours affect both classes equally.
- **Cropping.** The upper tail of timing data is dominated by interrupts and
  scheduling. The test is repeated at several percentile crops and the worst is
  reported.
- **Confirmation.** A leak is declared only when `|t|` stays above `FailT` for
  `Confirm` consecutive rounds (default 10 and 3). A real leak keeps growing with
  more samples; a noise spike does not.
- **Quieter runtime.** The goroutine is locked to one OS thread, inputs are
  generated before timing starts, and the garbage collector is paused during each
  round.

## What it does to avoid false reassurance

A test that cannot see anything also reports no leak, so `leakcheck` checks that it
can see.

- **Clock resolution check.** Before measuring, it finds the smallest step of the
  clock. If `Reps` is 0 it picks enough calls per sample to make each sample long
  compared with that step.
- **No clean pass on a blind timer.** If samples are still too short compared with
  the clock step (for example, a very small explicit `Reps`), the result is
  downgraded to inconclusive with a warning, and `Check` skips instead of passing.
  A confirmed leak still counts, because noise cannot create one.
- **Windows.** The standard Go clock can tick as coarsely as about a millisecond on
  Windows, so the Windows build reads the performance counter directly.

## Measured behaviour

On a 2-core Linux VM (Go 1.24):

| Scenario | Result |
|---|---|
| Early-exit byte comparison | Leak, 3 rounds, `\|t\|` in the thousands |
| Secret-dependent branch | Leak, 3 rounds |
| Leak averaging 0.28 ns per call (one extra loop iteration on half the inputs, `Reps=100`) | Leak, 3 rounds, `\|t\|` ≈ 112 |
| `subtle.ConstantTimeCompare`, 40 runs on an idle machine | 40 of 40 passed |
| Same, with both cores busy with other work | 40 of 40 passed |

These are synthetic in-process tests on one machine. Treat them as a sanity check,
not a guarantee for your hardware. The repository's CI also runs the suite on macOS
and Windows.

## Worked example: a real timing bug

[CVE-2015-10004 / GO-2020-0023](https://pkg.go.dev/vuln/GO-2020-0023) was a timing
side channel in [`robbert229/jwt`](https://github.com/robbert229/jwt). Token
validation compared the expected HMAC signature with `strings.Compare`. The fix, in
commit `ca1404ee6e83` (a merge of PR #13), is a single line: `hmac.Equal`. The
vulnerable parent commit is `2eb16e9`. Both are public, so the library can be tested
before and after the fix.

The signature is attacker-controlled and the comparison reports how far a guess
matched, so a **good test uses two classes that are both rejected**: the real
signature with only its last character wrong, against random signatures. If you use
the fully correct signature as the fixed class you are comparing the accept path with
the reject path, and any difference there is expected, not a bug. In this library the
reject path also builds an error that records a stack trace, which is extra work the
accept path does not do.

[`realworld_test.go`](realworld_test.go) reproduces just the comparison, with no
third-party code. What `leakcheck` reported (2-core Linux VM, Go 1.24):

| Test | Result |
|---|---|
| `strings.Compare` on a 43-byte signature (the vulnerable line) | Leak in 3 rounds, `\|t\|` 183 and 1,083 in two runs, about 1.5 to 2.4 ns per call |
| `hmac.Equal` (the fix) | No leak detected, `\|t\|` about 1.1 to 1.2 after 600k samples |

I also ran the whole library end to end (`Algorithm.Validate`, about 5 to 6 µs per
call), using the same two classes:

| Version | Samples | Result |
|---|---|---|
| Fixed (`ca1404ee6e83`) | 1.2 million | No leak detected, `\|t\|` 1.8 |
| Fixed (`ca1404ee6e83`) | 15 million | No leak detected, `\|t\|` 3.0 |
| Vulnerable (`2eb16e9`) | 1.2 million | **Not detected**, `\|t\|` 1.4 |
| Vulnerable (`2eb16e9`) | 13.4 million | Leak detected, `\|t\|` 10.14, only just over the threshold of 10 |
| Vulnerable (`2eb16e9`), second seed | 15 million | Inconclusive, `\|t\|` 8.15 |

**What this shows.** The leak is a couple of nanoseconds. Tested on its own,
`leakcheck` finds it in under a second. Buried inside a 5 to 6 µs call it is only
borderline detectable after about 15 million samples (around 90 seconds), and it
was not found at the default size. The vulnerable version separated from the fixed
one consistently (`|t|` 8 to 10 against 1.8 to 3), but a single run at that size
would not reliably fail a test. Test the comparison itself, not the whole request
path. These are one machine, one Go version and a small number of runs.

## Limitations

- **Small leaks inside big functions need many samples.** The noise in a timing
  measurement comes from everything the function does, not only the leaky part.
  The required sample count grows with the square of the noise divided by the
  leak. See the worked example above.
- **Statistics cannot prove absence.** Passing means no difference was found at the
  sample count used. A tiny leak may need far more rounds.
- **Only the classes you test.** Fixed vs random catches input-dependent timing
  broadly, but a leak that triggers only for specific rare inputs can be missed.
  Choose `Fixed` or `Classes` to hit the interesting paths (for example, the secret
  itself, or the secret with one byte wrong).
- **Timing only.** It does not look at cache lines, power, or speculative execution.
- **Machine specific.** Results reflect this CPU, compiler version and flags. The Go
  compiler and CPU can change timing behaviour between versions.
- **Closure overhead.** The function under test should do real work, and the
  automatic `Reps` keeps timer cost small relative to it. If you set `Reps`
  yourself, a "timer too coarse" warning means it is too low.
- **Shared CI runners are noisy.** If a check is inconclusive, raise `MaxRounds` or
  run it on a dedicated runner.

## Command line

`leakcheck` tests a separate program from the outside, so the code under test can be
written in any language.

```
go install github.com/jakereddin/leakcheck/cmd/leakcheck@latest
leakcheck -fixed 4242424242424242 -- ./my-harness
```

Choose the input with `-size N` (fixed input is all zeros), `-fixed HEX`, or several
`-class NAME=HEX`. Random inputs of the same length are always tested too.

**Loop mode (default).** The program is started once. For each sample leakcheck writes
one input of exactly the chosen length to its stdin and waits for one byte on its
stdout. Do the work between reading the input and writing that byte, flush the byte
at once, and exit when stdin closes. A harness is a few lines:

```go
buf := make([]byte, 16)
for {
    if _, err := io.ReadFull(os.Stdin, buf); err != nil { return }
    verify(buf)                 // the code under test
    os.Stdout.Write([]byte{1})  // unbuffered reply
}
```

**Spawn mode (`-mode spawn`).** The program is started again for every sample, so it
needs no changes. The input goes to stdin, or into the arguments as hex wherever
`{hex}` appears. The exit status is ignored.

Exit status: `0` no leak detected, `1` leak detected, `2` error, `3` inconclusive.
`-json` prints a machine-readable result.

### CI reports

`-junit FILE` and `-sarif FILE` write a report next to the normal output. The exit
status is unchanged.

- **JUnit XML:** one test case. A leak is a failure, an inconclusive run is skipped.
- **SARIF 2.1.0:** rule `LC001` (leak, error) or `LC002` (inconclusive, warning). A
  clean run has no results. GitHub code scanning needs a file in the repository to
  attach a result to, so pass one with `-sarif-source path/to/harness.go`.

```
leakcheck -fixed 4242424242424242 -sarif leakcheck.sarif -sarif-source cmd/harness/main.go -- ./harness
```

### How small a leak can it see?

The command times a pipe round trip or a whole process start, so it is much less
sensitive than the library. Measured on a 2-core Linux VM with a program that spins
for a fixed time only when the input equals the secret (a few runs per row, so treat
these as rough):

| Mode | Extra time on the secret | Result |
| --- | --- | --- |
| loop | none (8 runs) | no leak detected every time |
| loop | 500 ns | mostly no leak detected or inconclusive |
| loop | 1 µs | inconclusive (3 of 3) |
| loop | 2 µs and above | leak detected (6 of 6) |
| spawn | none (2 runs) | no leak detected |
| spawn | 100 µs | inconclusive (2 of 2) |
| spawn | 300 µs and above | leak detected (6 of 6) |

At the library's thresholds (inconclusive above 5, leak above 10) one of five
no-leak loop runs was reported as a leak, because pipe timing is noisy and drifts. The
command therefore defaults to 10 and 20. Change them with `-warn-t` and `-fail-t`.

So a clean result from the command does not rule out a leak below those sizes. For
small leaks such as a byte-by-byte comparison, test the function in-process with the
Go package instead.

## Second-order test

By default leakcheck compares the mean time of each class. A function can leak
without changing its average, for example when a secret input makes timing more
variable. `Config.SecondOrder` (`-second-order` on the command) also runs the same
t-test on each sample's squared distance from its class's mean (dudect's
centred-product preprocessing), which sees that kind of leak. The report says
"second-order" when that test produced the worst result.

In a test on an idle machine (crop 0.99) where the fixed input took 1 µs or 3 µs at
random and every other input took 2 µs, the first-order test saw nothing (|t| 1.7 to 4.8 over three runs) and the
second-order test reached |t| in the thousands within three rounds.

It is off by default because it adds comparisons. In 40 runs of constant-time
functions with it on (`subtle.ConstantTimeCompare` and a fixed 2 µs wait, 20 seeds
each) none was flagged and the largest final |t| was 2.7. In 8 runs of the command in
loop mode against a program with no leak, 7 were clean and one was inconclusive at
|t| 10.2. None was reported as a leak. Squaring amplifies outliers, so keep the
default cropping when you turn it on.

## Roadmap

- A shared test-methodology spec, with ports for Rust and Python

## Development

```
go vet ./...
go test ./...          # full suite, takes a few seconds
go test -short ./...   # statistics unit tests only
```

## License

MIT
