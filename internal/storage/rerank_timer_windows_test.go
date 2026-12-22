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
	rerankEvalKernel32          = syscall.NewLazyDLL("kernel32.dll")
	rerankEvalQPC               = rerankEvalKernel32.NewProc("QueryPerformanceCounter")
	rerankEvalQPF               = rerankEvalKernel32.NewProc("QueryPerformanceFrequency")
	rerankEvalGetCurrentProcess = rerankEvalKernel32.NewProc("GetCurrentProcess")
	rerankEvalGetProcessTimes   = rerankEvalKernel32.NewProc("GetProcessTimes")
)

type rerankEvalFiletime struct {
	LowPart  uint32
	HighPart uint32
}

func readRerankProcessCPU() (userNs, kernelNs int64, ok bool) {
	process, _, _ := rerankEvalGetCurrentProcess.Call()
	if process == 0 {
		return 0, 0, false
	}
	var creation, exit, kernel, user rerankEvalFiletime
	r, _, _ := rerankEvalGetProcessTimes.Call(
		process,
		uintptr(unsafe.Pointer(&creation)),
		uintptr(unsafe.Pointer(&exit)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)),
	)
	if r == 0 {
		return 0, 0, false
	}
	toNs := func(ft rerankEvalFiletime) int64 {
		return int64(((uint64(ft.HighPart) << 32) | uint64(ft.LowPart)) * 100)
	}
	return toNs(user), toNs(kernel), true
}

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
