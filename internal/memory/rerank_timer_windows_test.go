//go:build windows

package memory

import (
	"fmt"
	"math"
	"syscall"
	"testing"
	"unsafe"
)

// Test-only high-resolution clock: this host's Go time.Now returned 0ns for
// 218/300 ~200us measurements (and for all 1000 back-to-back calls), so the
// rerank latency acceptance uses raw QueryPerformanceCounter ticks instead.
var (
	rerankKernel32 = syscall.NewLazyDLL("kernel32.dll")
	rerankQPC      = rerankKernel32.NewProc("QueryPerformanceCounter")
	rerankQPF      = rerankKernel32.NewProc("QueryPerformanceFrequency")
)

type rerankTestClock struct {
	name      string
	frequency int64
	nowFn     func() int64
}

func (c rerankTestClock) durationNs(ticks int64) int64 {
	return int64(math.Round(float64(ticks) * 1e9 / float64(c.frequency)))
}

func rerankQPCNow() int64 {
	var counter int64
	r, _, err := rerankQPC.Call(uintptr(unsafe.Pointer(&counter)))
	if r == 0 {
		panic(fmt.Sprintf("QueryPerformanceCounter failed: %v", err))
	}
	return counter
}

func newRerankTestClock(t *testing.T) rerankTestClock {
	t.Helper()
	var frequency int64
	r, _, err := rerankQPF.Call(uintptr(unsafe.Pointer(&frequency)))
	if r == 0 || frequency <= 0 {
		t.Fatalf("QueryPerformanceFrequency failed: r=%d frequency=%d err=%v", r, frequency, err)
	}
	return rerankTestClock{name: "windows_qpc", frequency: frequency, nowFn: rerankQPCNow}
}
