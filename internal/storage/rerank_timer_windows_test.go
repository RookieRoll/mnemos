//go:build windows

package storage

import (
	"fmt"
	"math"
	"syscall"
	"testing"
	"unsafe"
)

// Test-only high-resolution clock for the rerank end-to-end latency
// evaluation: raw QueryPerformanceCounter ticks avoid this host's coarse Go
// time.Now readings. No production dependency is added.
var (
	rerankEvalKernel32 = syscall.NewLazyDLL("kernel32.dll")
	rerankEvalQPC      = rerankEvalKernel32.NewProc("QueryPerformanceCounter")
	rerankEvalQPF      = rerankEvalKernel32.NewProc("QueryPerformanceFrequency")
)

type rerankTestClock struct {
	name      string
	frequency int64
	nowFn     func() int64
}

func (c rerankTestClock) durationNs(ticks int64) int64 {
	return int64(math.Round(float64(ticks) * 1e9 / float64(c.frequency)))
}

func rerankEvalQPCNow() int64 {
	var counter int64
	r, _, err := rerankEvalQPC.Call(uintptr(unsafe.Pointer(&counter)))
	if r == 0 {
		panic(fmt.Sprintf("QueryPerformanceCounter failed: %v", err))
	}
	return counter
}

func newRerankTestClock(t *testing.T) rerankTestClock {
	t.Helper()
	var frequency int64
	r, _, err := rerankEvalQPF.Call(uintptr(unsafe.Pointer(&frequency)))
	if r == 0 || frequency <= 0 {
		t.Fatalf("QueryPerformanceFrequency failed: r=%d frequency=%d err=%v", r, frequency, err)
	}
	return rerankTestClock{name: "windows_qpc", frequency: frequency, nowFn: rerankEvalQPCNow}
}
