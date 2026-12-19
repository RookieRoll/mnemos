//go:build !windows

package mcp

import "context"

// StopEventName is only implemented on Windows; kept for callers that format
// diagnostics portably.
func StopEventName(pid int) string { return "" }

func watchStopTrigger(ctx context.Context, onSignal func()) (func(), error) {
	return func() {}, nil
}
