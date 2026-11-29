//go:build !windows

package leakcheck

import "time"

var clockEpoch = time.Now()

// clockNow returns a monotonic reading in clock ticks. Here one tick is one
// nanosecond.
func clockNow() int64 { return int64(time.Since(clockEpoch)) }

// clockToNs converts a difference of two clockNow readings to nanoseconds.
func clockToNs(d int64) float64 { return float64(d) }

func clockName() string { return "time.Now (monotonic)" }
