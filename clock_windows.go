//go:build windows

package leakcheck

import (
	"syscall"
	"time"
	"unsafe"
)

// On Windows, Go's time.Now can tick as coarsely as about a millisecond, which
// makes microsecond-scale timing samples read as 0 or one whole tick. The
// performance counter is the high-resolution clock (typically 100 ns steps or
// better), so it is used directly.
var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	procQPC      = kernel32.NewProc("QueryPerformanceCounter")
	procQPF      = kernel32.NewProc("QueryPerformanceFrequency")
	qpcNsPerTick float64 // zero means the counter is unavailable
	clockEpoch   = time.Now()
)

func init() {
	var freq int64
	r, _, _ := procQPF.Call(uintptr(unsafe.Pointer(&freq)))
	if r != 0 && freq > 0 {
		qpcNsPerTick = 1e9 / float64(freq)
	}
}

// clockNow returns a monotonic reading in clock ticks.
func clockNow() int64 {
	if qpcNsPerTick == 0 {
		return int64(time.Since(clockEpoch))
	}
	var c int64
	procQPC.Call(uintptr(unsafe.Pointer(&c)))
	return c
}

// clockToNs converts a difference of two clockNow readings to nanoseconds.
func clockToNs(d int64) float64 {
	if qpcNsPerTick == 0 {
		return float64(d)
	}
	return float64(d) * qpcNsPerTick
}

func clockName() string {
	if qpcNsPerTick == 0 {
		return "time.Now (QueryPerformanceCounter unavailable)"
	}
	return "QueryPerformanceCounter"
}
