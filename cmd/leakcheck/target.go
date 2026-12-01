package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

// A target turns one input into one timed operation. op is called on the
// goroutine that runs the measurement, so errors need no locking; after the
// first failure op does nothing and err reports why.
type target interface {
	op(input []byte)
	// finish stops the target and returns the first failure, if any.
	finish() error
}

// ---- loop mode ----

// loopTarget runs the program once and talks to it over pipes. For every
// sample leakcheck writes exactly one input to the program's stdin and waits
// for exactly one byte on its stdout. The program must do the work between
// reading the input and writing that byte, and must not buffer its output.
type loopTarget struct {
	cmd      *exec.Cmd
	in       io.WriteCloser
	out      io.ReadCloser
	ack      [1]byte
	err      error
	progress atomic.Int64
	timedOut atomic.Bool
	timeout  time.Duration
	done     chan struct{}
}

func startLoop(args []string, stderr io.Writer, timeout time.Duration) (*loopTarget, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	t := &loopTarget{cmd: cmd, in: in, out: out, timeout: timeout, done: make(chan struct{})}
	go t.watch()
	return t, nil
}

func (t *loopTarget) op(input []byte) {
	if t.err != nil {
		return
	}
	if _, err := t.in.Write(input); err != nil {
		t.fail(fmt.Errorf("writing input to the program: %w", err))
		return
	}
	if _, err := io.ReadFull(t.out, t.ack[:]); err != nil {
		t.fail(fmt.Errorf("reading the program's reply byte: %w", err))
		return
	}
	t.progress.Add(1)
}

func (t *loopTarget) fail(err error) {
	t.err = err
	_ = t.cmd.Process.Kill()
}

// watch kills the program if it makes no progress for the whole timeout, so a
// target that never answers cannot hang the run.
func (t *loopTarget) watch() {
	tick := t.timeout / 4
	if tick > time.Second {
		tick = time.Second
	}
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	tk := time.NewTicker(tick)
	defer tk.Stop()
	last, changed := t.progress.Load(), time.Now()
	for {
		select {
		case <-t.done:
			return
		case <-tk.C:
			if cur := t.progress.Load(); cur != last {
				last, changed = cur, time.Now()
				continue
			}
			if time.Since(changed) >= t.timeout {
				t.timedOut.Store(true)
				_ = t.cmd.Process.Kill()
				return
			}
		}
	}
}

func (t *loopTarget) finish() error {
	close(t.done)
	_ = t.in.Close() // end of input tells a well-behaved program to exit
	waited := make(chan struct{})
	go func() {
		_ = t.cmd.Wait() // the exit status is not interesting
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		_ = t.cmd.Process.Kill()
		<-waited
	}
	if t.timedOut.Load() {
		return fmt.Errorf("the program did not reply for %s; it must write one byte to stdout after each input", t.timeout)
	}
	return t.err
}

// ---- spawn mode ----

// spawnTarget starts the program afresh for every sample, which works on
// programs that were not written for leakcheck. The input goes to stdin, or
// into the arguments as hex wherever {hex} appears. The exit status is
// ignored, because rejecting an input often exits non-zero.
type spawnTarget struct {
	name   string
	args   []string
	useArg bool
	err    error
}

func newSpawn(args []string) *spawnTarget {
	s := &spawnTarget{name: args[0], args: args[1:]}
	for _, a := range s.args {
		if strings.Contains(a, "{hex}") {
			s.useArg = true
		}
	}
	return s
}

func (s *spawnTarget) op(input []byte) {
	if s.err != nil {
		return
	}
	args := s.args
	if s.useArg {
		h := hex.EncodeToString(input)
		args = make([]string, len(s.args))
		for i, a := range s.args {
			args[i] = strings.ReplaceAll(a, "{hex}", h)
		}
	}
	cmd := exec.Command(s.name, args...)
	if !s.useArg {
		cmd.Stdin = bytes.NewReader(input)
	}
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			s.err = err
		}
	}
}

func (s *spawnTarget) finish() error { return s.err }
