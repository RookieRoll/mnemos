//go:build !windows

package storage

import (
	"math"
	"testing"
	"time"
)

type rerankTestClock struct {
	name      string
	frequency int64
	nowFn     func() int64
}

func (c rerankTestClock) durationNs(ticks int64) int64 {
	return int64(math.Round(float64(ticks) * 1e9 / float64(c.frequency)))
}

func newRerankTestClock(t *testing.T) rerankTestClock {
	t.Helper()
	start := time.Now()
	return rerankTestClock{name: "time_monotonic", frequency: 1_000_000_000, nowFn: func() int64 {
		return int64(time.Since(start))
	}}
}

func readRerankProcessCPU() (userNs, kernelNs int64, ok bool) {
	return 0, 0, false
}
