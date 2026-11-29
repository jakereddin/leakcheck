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

## Limitations

- **Statistics cannot prove absence.** Passing means no difference was found at the
  sample count used. A tiny leak may need far more rounds.
- **Only the two classes you test.** Fixed vs random catches input-dependent timing
  broadly, but a leak that triggers only for specific rare inputs can be missed.
  Choose `Fixed` to hit the interesting path (for example, the secret itself).
- **Timing only.** It does not look at cache lines, power, or speculative execution.
- **Machine specific.** Results reflect this CPU, compiler version and flags. The Go
  compiler and CPU can change timing behaviour between versions.
- **Closure overhead.** The function under test should do real work, and the
  automatic `Reps` keeps timer cost small relative to it. If you set `Reps`
  yourself, a "timer too coarse" warning means it is too low.
- **Shared CI runners are noisy.** If a check is inconclusive, raise `MaxRounds` or
  run it on a dedicated runner.

## Roadmap

- Multiple fixed classes in one run
- Second-order (centred-product) preprocessing, as in dudect
- JUnit and SARIF output for CI dashboards
- A shared test-methodology spec, with ports for Rust and Python
- A `leakcheck` command for testing a binary through a small stdin harness

## Development

```
go vet ./...
go test ./...          # full suite, takes a few seconds
go test -short ./...   # statistics unit tests only
```

## License

MIT
